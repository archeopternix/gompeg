package mpeg2

import (
	"bufio"
	"fmt"
	"io"
)

// Reader iterates start-code headers from an MPEG-2 video elementary stream.
// It uses bounded memory, does not own or close src, and is not concurrency-safe.
// Use NewReader to construct it; the zero value is not ready for use.
type Reader struct {
	scan         scanner
	pending      start
	havePending  bool
	pendingErr   error
	err          error
	sequence     Sequence
	haveSequence bool
	havePicture  bool
	expect       uint8 // required immediately following extension ID, or zero
	expectOffset int64
}

// NewReader constructs a header reader. src must contain elementary video, not
// transport/program stream packets. The reader uses a 32 KiB I/O buffer.
func NewReader(src io.Reader) *Reader {
	r := &Reader{}
	if src == nil {
		r.err = fmt.Errorf("mpeg2: nil input reader")
		return r
	}
	r.scan.src = bufio.NewReaderSize(src, 32*1024)
	return r
}

// Sequence returns an owned value snapshot of the current configuration.
// The boolean is false before a sequence header or after a sequence end.
// Check HasExtension before using FrameRate or MPEG-2 extension fields.
func (r *Reader) Sequence() (Sequence, bool) { return r.sequence, r.haveSequence }

// NextHeader reads one start-code unit in coded order, scanning to its end to
// determine Size. Slice, user-data and optional/unknown extension contents are
// skipped without interpretation and remain accessible in the original source
// via Offset and Size. No payload bytes are retained or changed.
//
// io.EOF means no more headers, not that the final compressed picture is valid:
// slice contents are opaque. A sequence_end_code is not required at file EOF.
// Truncated parsed headers wrap io.ErrUnexpectedEOF. All other input errors are
// wrapped with offsets. After any error, further calls return the same error.
func (r *Reader) NextHeader() (Header, error) {
	if r.err != nil {
		return Header{}, r.err
	}
	if r.scan.src == nil {
		r.err = fmt.Errorf("mpeg2: reader must be constructed with NewReader")
		return Header{}, r.err
	}
	st, err := r.nextStart()
	if err != nil {
		if err == io.EOF && r.expect != 0 {
			err = fmt.Errorf("mpeg2: missing required extension %d after header at offset %d: %w", r.expect, r.expectOffset, io.ErrUnexpectedEOF)
		} else if err != io.EOF {
			err = fmt.Errorf("mpeg2: start code near offset %d: %w", r.scan.offset, err)
		}
		r.err = err
		return Header{}, err
	}
	h := Header{Offset: st.offset, Code: st.code}
	opaque, err := r.parse(&h)
	if err != nil {
		r.err = fmt.Errorf("mpeg2: start code 0x%02x at offset %d: %w", uint8(st.code), st.offset, err)
		return Header{}, r.err
	}
	// A single pending start code is sufficient to delimit a unit; no picture
	// or GOP buffering, seek support, or source-size-dependent allocation.
	r.pending, r.pendingErr = r.scan.nextStart(!opaque)
	if r.pendingErr != nil && r.pendingErr != io.EOF {
		r.err = fmt.Errorf("mpeg2: unit 0x%02x at offset %d, scanning near offset %d: %w", uint8(st.code), st.offset, r.scan.offset, r.pendingErr)
		return Header{}, r.err
	}
	r.havePending = r.pendingErr == nil
	if r.havePending {
		h.Size = r.pending.offset - h.Offset
	} else {
		h.Size = r.scan.offset - h.Offset
	}
	return h, nil
}

func (r *Reader) nextStart() (start, error) {
	if r.havePending {
		r.havePending = false
		return r.pending, nil
	}
	if r.pendingErr != nil {
		return start{}, r.pendingErr
	}
	return r.scan.nextStart(true)
}

func (r *Reader) parse(h *Header) (opaque bool, err error) {
	if r.expect != 0 && h.Code != CodeExtension {
		if r.expect == 1 {
			return false, fmt.Errorf("missing sequence extension after offset %d (MPEG-1 video is unsupported)", r.expectOffset)
		}
		return false, fmt.Errorf("missing picture coding extension after offset %d", r.expectOffset)
	}
	b := bits{s: &r.scan}
	switch h.Code {
	case CodeSequence:
		s := parseSequence(&b)
		r.sequence, r.haveSequence, r.havePicture = s, true, false
		h.Sequence = &s
		r.expect, r.expectOffset = 1, h.Offset
	case CodeExtension:
		h.ExtensionID = uint8(b.read(4))
		if b.err != nil {
			return false, b.err
		}
		if r.expect != 0 && h.ExtensionID != r.expect {
			return false, fmt.Errorf("expected extension %d after offset %d, got %d", r.expect, r.expectOffset, h.ExtensionID)
		}
		switch h.ExtensionID {
		case 1:
			if r.expect != 1 {
				return false, fmt.Errorf("sequence extension must immediately follow a sequence header")
			}
			s := parseSequenceExtension(&b, r.sequence)
			r.sequence, h.Sequence, r.expect = s, &s, 0
		case 8:
			if r.expect != 8 {
				return false, fmt.Errorf("picture coding extension must immediately follow a picture header")
			}
			p := parsePictureCoding(&b, r.sequence)
			h.PictureCoding, r.expect = &p, 0
		case 5, 9, 10:
			return false, fmt.Errorf("unsupported scalable extension %d", h.ExtensionID)
		default:
			// Optional and reserved extension contents are intentionally opaque.
			return true, nil
		}
	case CodeGOP:
		if err := r.requireSequence(); err != nil {
			return false, err
		}
		g := parseGOP(&b)
		h.GOP, r.havePicture = &g, false
	case CodePicture:
		if err := r.requireSequence(); err != nil {
			return false, err
		}
		p := parsePicture(&b, r.sequence)
		h.Picture, r.havePicture = &p, true
		r.expect, r.expectOffset = 8, h.Offset
	case CodeSequenceEnd:
		if err := r.requireSequence(); err != nil {
			return false, err
		}
		r.sequence, r.haveSequence, r.havePicture = Sequence{}, false, false
	case CodeUserData:
		return true, nil
	default:
		if !h.Code.IsSlice() {
			return false, fmt.Errorf("unsupported or reserved video start code 0x%02x", uint8(h.Code))
		}
		if !r.havePicture {
			return false, fmt.Errorf("slice without a picture header and coding extension")
		}
		return true, nil
	}
	b.align()
	return false, b.err
}

func (r *Reader) requireSequence() error {
	if !r.haveSequence || !r.sequence.HasExtension {
		return fmt.Errorf("missing MPEG-2 sequence header and extension")
	}
	return nil
}
