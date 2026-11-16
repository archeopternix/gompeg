package mpeg2

import (
	"fmt"
	"io"
	"sort"
)

// MaxGOPPictures bounds retained metadata, including separately coded fields.
// Exceeding this limit returns an error; compressed payloads are never buffered.
const MaxGOPPictures = 4096

// CutSafety describes structural independence for supported, conforming MPEG-2
// syntax. It is not a validation of opaque slice data or a decoder guarantee for
// corrupt input. Unknown is the zero value and is never accepted by CopyGOP.
type CutSafety uint8

const (
	CutUnknown CutSafety = iota
	CutUnsafe
	CutSafe
)

func (s CutSafety) String() string {
	switch s {
	case CutUnknown:
		return "unknown"
	case CutUnsafe:
		return "unsafe"
	case CutSafe:
		return "safe"
	default:
		return fmt.Sprintf("CutSafety(%d)", uint8(s))
	}
}

// Picture describes one coded frame or field, from its picture start code to
// the next picture, sequence/GOP header or sequence end. Size includes associated
// extensions, user data and slices, but not sequence/GOP headers or sequence end.
type Picture struct {
	Offset            int64
	Size              int64
	Type              PictureType
	TemporalReference uint16
	VBVDelay          uint16
	Coding            PictureCodingExtension
	Slices            int64
	PairIndex         int // other field's index in GOP.Pictures; -1 for frames/unpaired fields
}

// GOP is an owned metadata snapshot. Offset/Size describe one contiguous source
// range, including any leading sequence headers/extensions/user data and any
// terminating sequence end. HeaderOffset is -1 and Header is nil for pictures
// before the first GOP header; no missing header is synthesized.
//
// Pictures remain in coded order. DisplayOrder indexes Pictures, keeping paired
// fields in their coded order. It is nil when OrderKnown is false. Complete means
// an explicit boundary, coding extensions, slice payloads and complete field
// pairs were observed, not that slice contents have been validated.
type GOP struct {
	Offset            int64
	Size              int64
	HeaderOffset      int64
	Header            *GOPHeader
	Sequence          Sequence // may be inherited from a preceding GOP
	HasSequenceHeader bool     // complete sequence configuration is present in this range
	Pictures          []Picture
	DisplayOrder      []int
	OrderKnown        bool
	Complete          bool
	Safety            CutSafety
	SafetyReason      string
}

// GOPReader assembles header events without retaining compressed payloads. It
// owns its header iterator, does not close the input, and is not concurrency-safe.
// Memory is bounded by MaxGOPPictures plus a fixed-size I/O buffer.
type GOPReader struct {
	headers       *Reader
	pending       *Header
	err           error
	sequence      Sequence
	lastSequence  Sequence
	boundaryAtEOF bool // private: CopyGOP verified a following source boundary
}

// NewGOPReader constructs a GOP iterator over an elementary video stream.
// Use a separate Reader if header iteration is also needed.
func NewGOPReader(src io.Reader) *GOPReader {
	return &GOPReader{headers: NewReader(src)}
}

// Sequence returns the sequence snapshot of the last successfully returned GOP.
// Before the first GOP the boolean is false. Lookahead never changes this value.
func (r *GOPReader) Sequence() (Sequence, bool) {
	return r.lastSequence, r.lastSequence.HasExtension
}

// NextGOP returns the next owned GOP descriptor, including leading pictures with
// no GOP header. A final GOP ending at bare EOF is returned with Complete false
// and cannot be copied as an independent cut. Missing picture coding extensions,
// missing slice data and header-only groups are errors. Ambiguous field pairing
// or ordering is reported in the descriptor's safety reason. Errors are terminal.
func (r *GOPReader) NextGOP() (GOP, error) {
	if r.err != nil {
		return GOP{}, r.err
	}
	if r.headers == nil {
		r.err = fmt.Errorf("mpeg2: GOP reader must be constructed with NewGOPReader")
		return GOP{}, r.err
	}
	b := gopBuilder{g: GOP{HeaderOffset: -1, Sequence: r.sequence}}
	for {
		h, err := r.nextHeader()
		if err != nil {
			if err == io.EOF && b.started && len(b.g.Pictures) != 0 {
				g, finishErr := b.finish(b.end, r.boundaryAtEOF)
				if finishErr == nil {
					r.err, r.lastSequence = io.EOF, g.Sequence
					return g, nil
				}
				err = finishErr
			} else if err == io.EOF && b.started {
				err = fmt.Errorf("mpeg2: headers without pictures at offset %d: %w", b.g.Offset, io.ErrUnexpectedEOF)
			}
			r.err = err
			return GOP{}, err
		}
		if len(b.g.Pictures) != 0 && (h.Code == CodeSequence || h.Code == CodeGOP) {
			r.pending = &h
			g, err := b.finish(h.Offset, true)
			if err != nil {
				r.err = err
				return GOP{}, err
			}
			r.lastSequence = g.Sequence
			return g, nil
		}
		if !b.started {
			b.g.Offset, b.started = h.Offset, true
		}
		b.end = h.Offset + h.Size // header scanner has already checked int64 offsets
		if err := b.add(h); err != nil {
			r.err = fmt.Errorf("mpeg2: GOP at offset %d: %w", b.g.Offset, err)
			return GOP{}, r.err
		}
		if h.Sequence != nil {
			r.sequence = *h.Sequence
		}
		if h.Code == CodeSequenceEnd {
			r.sequence = Sequence{}
			// Sequence end belongs to the GOP, but not to the last picture.
			if err := b.finishPicture(h.Offset); err != nil {
				r.err = err
				return GOP{}, err
			}
			g, err := b.finish(b.end, true)
			if err != nil {
				r.err = err
				return GOP{}, err
			}
			r.lastSequence = g.Sequence
			return g, nil
		}
	}
}

func (r *GOPReader) nextHeader() (Header, error) {
	if r.pending != nil {
		h := *r.pending
		r.pending = nil
		return h, nil
	}
	return r.headers.NextHeader()
}

type gopBuilder struct {
	g                GOP
	started          bool
	end              int64
	haveSequence     bool
	unknownExtension bool
}

func (b *gopBuilder) add(h Header) error {
	switch h.Code {
	case CodeSequence:
		if b.haveSequence || b.g.Header != nil {
			return fmt.Errorf("unexpected sequence header before any picture at offset %d", h.Offset)
		}
		b.haveSequence = true
		b.g.Sequence = *h.Sequence
	case CodeGOP:
		if b.g.Header != nil {
			return fmt.Errorf("GOP header without pictures at offset %d", b.g.HeaderOffset)
		}
		b.g.HeaderOffset, b.g.Header = h.Offset, h.GOP
	case CodePicture:
		if err := b.finishPicture(h.Offset); err != nil {
			return err
		}
		if len(b.g.Pictures) == MaxGOPPictures {
			return fmt.Errorf("more than %d pictures in a GOP at offset %d", MaxGOPPictures, h.Offset)
		}
		p := h.Picture
		b.g.Pictures = append(b.g.Pictures, Picture{
			Offset: h.Offset, Type: p.Type, TemporalReference: p.TemporalReference,
			VBVDelay: p.VBVDelay, PairIndex: -1,
		})
	case CodeExtension:
		switch h.ExtensionID {
		case 1:
			b.g.Sequence = *h.Sequence
			b.g.HasSequenceHeader = b.haveSequence && h.Sequence.HasExtension
		case 8:
			if len(b.g.Pictures) == 0 {
				return fmt.Errorf("picture extension without picture at offset %d", h.Offset)
			}
			b.g.Pictures[len(b.g.Pictures)-1].Coding = *h.PictureCoding
		case 2, 3, 4, 7:
			// Display, quantisation and copyright data do not select external
			// reference pictures. Their original bytes remain in the range.
		default:
			b.unknownExtension = true
		}
	default:
		if h.Code.IsSlice() {
			if len(b.g.Pictures) == 0 || h.Size <= 4 {
				return fmt.Errorf("missing slice payload at offset %d: %w", h.Offset, io.ErrUnexpectedEOF)
			}
			b.g.Pictures[len(b.g.Pictures)-1].Slices++
		}
	}
	return nil
}

func (b *gopBuilder) finishPicture(end int64) error {
	if len(b.g.Pictures) == 0 {
		return nil
	}
	p := &b.g.Pictures[len(b.g.Pictures)-1]
	if p.Size != 0 {
		return nil
	}
	if p.Coding.Structure == 0 || p.Slices == 0 {
		return fmt.Errorf("mpeg2: picture at offset %d lacks coding extension or slice payload: %w", p.Offset, io.ErrUnexpectedEOF)
	}
	p.Size = end - p.Offset
	return nil
}

func (b *gopBuilder) finish(end int64, boundary bool) (GOP, error) {
	if len(b.g.Pictures) == 0 {
		return GOP{}, fmt.Errorf("mpeg2: GOP at offset %d has no pictures: %w", b.g.Offset, io.ErrUnexpectedEOF)
	}
	if err := b.finishPicture(end); err != nil {
		return GOP{}, err
	}
	b.g.Size = end - b.g.Offset
	frames, pairReason := pairFields(b.g.Pictures)
	b.g.Complete = boundary && pairReason == ""
	b.g.DisplayOrder, b.g.OrderKnown = displayOrder(frames, b.g.Header != nil && !b.g.Sequence.LowDelay && pairReason == "")
	b.g.Safety, b.g.SafetyReason = classifyGOP(b.g, frames, boundary, pairReason, b.unknownExtension)
	return b.g, nil
}

// codedFrame represents a frame picture or a pair of field pictures. No
// decoded frames or media payloads are created by the assembler.
type codedFrame struct {
	first, last int
	ref         uint16
	typeCode    PictureType
}

func pairFields(pictures []Picture) ([]codedFrame, string) {
	frames := make([]codedFrame, 0, len(pictures))
	for i := 0; i < len(pictures); i++ {
		p := &pictures[i]
		f := codedFrame{first: i, last: i, ref: p.TemporalReference, typeCode: p.Type}
		if p.Coding.Structure != FramePicture {
			if i+1 == len(pictures) {
				return frames, fmt.Sprintf("unpaired field picture at offset %d", p.Offset)
			}
			q := &pictures[i+1]
			if q.Coding.Structure == FramePicture || q.Coding.Structure == p.Coding.Structure || q.TemporalReference != p.TemporalReference {
				return frames, fmt.Sprintf("ambiguous field pair at offsets %d and %d", p.Offset, q.Offset)
			}
			if p.Type != q.Type && !(p.Type == PictureI && q.Type == PictureP) {
				return frames, fmt.Sprintf("incompatible field coding types at offsets %d and %d", p.Offset, q.Offset)
			}
			p.PairIndex, q.PairIndex = i+1, i
			f.last = i + 1
			i++
		}
		frames = append(frames, f)
	}
	return frames, ""
}

func displayOrder(frames []codedFrame, eligible bool) ([]int, bool) {
	if !eligible || len(frames) == 0 || len(frames) > 1024 {
		return nil, false
	}
	ordered := append([]codedFrame(nil), frames...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ref < ordered[j].ref })
	order := make([]int, 0, len(frames)*2)
	for i, f := range ordered {
		// Gaps, duplicates and wrapped temporal references are ambiguous. Do
		// not silently sort them into an asserted display timeline.
		if int(f.ref) != i {
			return nil, false
		}
		order = append(order, f.first)
		if f.last != f.first {
			order = append(order, f.last)
		}
	}
	return order, true
}

func classifyGOP(g GOP, frames []codedFrame, boundary bool, pairReason string, unknownExtension bool) (CutSafety, string) {
	if pairReason != "" {
		return CutUnknown, pairReason
	}
	if !boundary {
		return CutUnknown, "bare EOF does not establish the final picture boundary"
	}
	if !g.HasSequenceHeader {
		return CutUnsafe, "range lacks its own sequence header and extension"
	}
	if unknownExtension {
		return CutUnknown, "uninterpreted extension may change dependency semantics"
	}
	if g.Header == nil {
		return CutUnknown, "no GOP header to establish temporal-reference origin"
	}
	if g.Header.BrokenLink {
		return CutUnknown, "GOP has broken_link set"
	}
	if !g.OrderKnown {
		return CutUnknown, "display order is ambiguous (temporal-reference gap, wrap, duplicate or low-delay syntax)"
	}
	if len(frames) == 0 || frames[0].typeCode != PictureI {
		return CutUnknown, "first coded frame is not independently intra-coded"
	}
	first := frames[0]
	if first.first != first.last && g.Pictures[first.last].Type != PictureI {
		return CutUnknown, "initial I/P field pair requires slice-level reference validation"
	}
	// H.262 7.6.2: P prediction uses the latest reference frame/fields; B
	// prediction can use the last two reference frames. Reject leading B
	// pictures even when closed_gop is set, since slices remain opaque.
	older, newer := -1, -1
	for _, f := range frames {
		ref := int(f.ref)
		if f.typeCode == PictureB {
			if older < 0 {
				return CutUnknown, "leading B-pictures may reference the preceding GOP"
			}
			if ref <= older || ref >= newer {
				return CutUnknown, "B-picture temporal reference is outside its internal reference interval"
			}
			continue
		}
		if ref <= newer {
			return CutUnknown, "reference-frame coded order contradicts display order"
		}
		older, newer = newer, ref
	}
	return CutSafe, "sequence configuration and all possible picture references are contained in the range"
}
