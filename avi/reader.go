// Copyright (c) 2026 Andreas Eisner. Adapted in part from dvsplit; see LICENSE.
package avi

import (
	"context"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/archeopternix/gompeg/dv"
)

// Reader iterates DV25 AVI media using a caller-owned ReaderAt. Header snapshots
// are available after construction; source-wide validation finishes only at EOF.
// It retains bounded descriptors and one packet, not a recording-wide packet map.
type Reader struct {
	ctx                                    context.Context
	src                                    io.ReaderAt
	size                                   int64
	header                                 Header
	l                                      layout
	stack                                  []cursor
	movi                                   []mediaRange
	indexes                                []indexChunk
	headerBytes                            int64
	segments                               int
	haveHDRL, ready, closed, indexOverflow bool
	dmlFrames                              uint32
	haveDML                                bool
	media                                  chunk
	mediaRead                              int64
	mediaStream                            int
	counts, streamBytes                    []int64
	inspection                             Inspection
	err                                    error
}

// NewReader reads bounded initial headers through the first media list. src must
// remain unchanged and contain size bytes; it is never closed by this package.
func NewReader(ctx context.Context, src io.ReaderAt, size int64) (*Reader, error) {
	if ctx == nil || src == nil || size < 0 {
		return nil, fmt.Errorf("avi: context, source and nonnegative size are required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if size < 12 {
		return nil, fmt.Errorf("avi: truncated RIFF header (%d bytes): %w", size, io.ErrUnexpectedEOF)
	}
	r := &Reader{ctx: ctx, src: src, size: size, stack: []cursor{{0, size, "file", -1}}}
	for !r.ready {
		c, parent, stream, err := r.nextChunk()
		if err == io.EOF {
			return nil, fmt.Errorf("avi: EOF before headers and movi: %w", io.ErrUnexpectedEOF)
		}
		if err != nil {
			return nil, err
		}
		if _, err = r.consume(c, parent, stream); err != nil {
			return nil, err
		}
	}
	l, err := validateHeader(r.header, false)
	if err != nil {
		return nil, fmt.Errorf("avi: %w", err)
	}
	r.l = l
	r.counts = make([]int64, len(r.header.Streams))
	r.streamBytes = make([]int64, len(r.header.Streams))
	r.inspection.DVType = l.dvType
	return r, nil
}

// Header returns an owned current snapshot. Trailing INFO chunks encountered
// later are included in subsequent snapshots; preflight to EOF for all metadata.
func (r *Reader) Header() Header { return cloneHeader(r.header) }

// Streams returns owned stream configurations in source stream-number order.
func (r *Reader) Streams() []Stream { return cloneStreams(r.header.Streams) }

// Inspection returns owned observed totals and diagnostics. Complete is false
// until clean EOF and final validation; counts never substitute declared lengths.
func (r *Reader) Inspection() Inspection {
	s := r.inspection
	s.Samples = make([]int64, len(r.counts))
	for i, n := range r.counts {
		if i != r.l.video {
			s.Samples[i] = n
		}
	}
	if r.l.video >= 0 && r.l.video < len(r.counts) {
		s.Frames = r.counts[r.l.video]
	}
	s.Diagnostics = append([]Diagnostic(nil), s.Diagnostics...)
	return s
}

func (r *Reader) diagnostic(code string, offset int64, stream int, message string) {
	if len(r.inspection.Diagnostics) < MaxDiagnostics {
		r.inspection.Diagnostics = append(r.inspection.Diagnostics, Diagnostic{code, offset, stream, message})
	} else if r.inspection.SuppressedDiagnostics < math.MaxInt64 {
		r.inspection.SuppressedDiagnostics++
	}
}

func (r *Reader) consume(c chunk, parent string, stream int) (bool, error) {
	if parent == "file" {
		if c.id != cc("RIFF") || c.size < 4 {
			return false, fmt.Errorf("avi: expected RIFF at offset %d", c.header)
		}
		var form [4]byte
		if err := r.read(form[:], c.payload); err != nil {
			return false, err
		}
		expect := "AVI "
		if r.segments > 0 {
			expect = "AVIX"
			r.inspection.OpenDML = true
		}
		if string(form[:]) != expect {
			return false, fmt.Errorf("avi: RIFF form %q at offset %d, expected %q", form, c.header, expect)
		}
		r.segments++
		if r.segments > MaxSegments {
			return false, fmt.Errorf("avi: more than %d RIFF segments", MaxSegments)
		}
		return false, r.enter(c, "riff", -1)
	}
	if c.id == cc("LIST") {
		if c.size < 4 {
			return false, fmt.Errorf("avi: truncated LIST at offset %d: %w", c.header, io.ErrUnexpectedEOF)
		}
		var b [4]byte
		if err := r.read(b[:], c.payload); err != nil {
			return false, err
		}
		kind := string(b[:])
		if (parent == "movi" || parent == "rec ") && kind != "rec " {
			return false, fmt.Errorf("avi: unsupported media LIST %q at offset %d", kind, c.header)
		}
		switch kind {
		case "hdrl":
			if parent != "riff" || r.haveHDRL || r.ready || r.segments != 1 {
				return false, fmt.Errorf("avi: duplicate or misplaced hdrl at offset %d", c.header)
			}
			r.haveHDRL = true
		case "strl":
			if parent != "hdrl" || r.ready || len(r.header.Streams) >= MaxStreams {
				return false, fmt.Errorf("avi: invalid stream list at offset %d", c.header)
			}
			stream = len(r.header.Streams)
			r.header.Streams = append(r.header.Streams, Stream{})
		case "movi":
			if parent != "riff" || !r.haveHDRL || len(r.movi) >= MaxSegments {
				return false, fmt.Errorf("avi: misplaced/excess movi at offset %d", c.header)
			}
			r.movi = append(r.movi, mediaRange{c.payload + 4, c.payload + c.size})
			r.ready = true
		case "rec ":
			if parent != "movi" && parent != "rec " {
				return false, fmt.Errorf("avi: misplaced record list at offset %d", c.header)
			}
		case "odml":
			if parent != "hdrl" {
				return false, fmt.Errorf("avi: misplaced odml at offset %d", c.header)
			}
			r.inspection.OpenDML = true
		case "INFO":
			if parent == "riff" {
				data, err := r.retain(c)
				if err != nil {
					return false, err
				}
				r.header.Metadata = append(r.header.Metadata, MetadataChunk{c.id, data})
				return false, nil
			}
			fallthrough
		default:
			r.diagnostic("ancillary_omitted", c.header, stream, fmt.Sprintf("LIST %q is outside metadata preservation scope", kind))
			return false, nil
		}
		return false, r.enter(c, kind, stream)
	}
	switch {
	case c.id == cc("avih") && parent == "hdrl":
		if r.header.Main != nil {
			return false, fmt.Errorf("avi: duplicate avih at offset %d", c.header)
		}
		b, err := r.retain(c)
		if err != nil {
			return false, err
		}
		if len(b) < 56 {
			return false, fmt.Errorf("avi: truncated avih: %w", io.ErrUnexpectedEOF)
		}
		r.header.Main = b
	case c.id == cc("strh") && parent == "strl":
		s := &r.header.Streams[stream]
		if s.Header != nil {
			return false, fmt.Errorf("avi: duplicate strh in stream %d", stream)
		}
		b, err := r.retain(c)
		if err != nil {
			return false, err
		}
		if len(b) < 56 {
			return false, fmt.Errorf("avi: truncated strh: %w", io.ErrUnexpectedEOF)
		}
		s.Header = b
		s.Kind = FourCC(b[:4])
		s.Handler = FourCC(b[4:8])
		s.Scale = u32(b[20:])
		s.Rate = u32(b[24:])
	case c.id == cc("strf") && parent == "strl":
		s := &r.header.Streams[stream]
		if s.Header == nil || s.Format != nil {
			return false, fmt.Errorf("avi: duplicate strf or missing preceding strh in stream %d", stream)
		}
		b, err := r.retain(c)
		if err != nil {
			return false, err
		}
		s.Format = b
	case (c.id == cc("strn") || c.id == cc("strd") || c.id == cc("vprp")) && parent == "strl":
		b, err := r.retain(c)
		if err != nil {
			return false, err
		}
		r.header.Streams[stream].Metadata = append(r.header.Streams[stream].Metadata, MetadataChunk{c.id, b})
	case c.id == cc("dmlh") && parent == "odml":
		if r.haveDML || c.size < 4 {
			return false, fmt.Errorf("avi: duplicate/truncated dmlh at offset %d", c.header)
		}
		var b [4]byte
		if err := r.read(b[:], c.payload); err != nil {
			return false, err
		}
		r.dmlFrames = u32(b[:])
		r.haveDML = true
	case c.id == cc("idx1") && parent == "riff":
		r.rememberIndex(c, -1)
	case c.id == cc("indx") && parent == "strl":
		r.inspection.OpenDML = true
		r.rememberIndex(c, stream)
	case strings.HasPrefix(c.id.String(), "ix") && (parent == "riff" || parent == "movi" || parent == "rec "):
		r.inspection.OpenDML = true
		r.rememberIndex(c, -1)
	case parent == "movi" || parent == "rec ":
		if c.id == cc("JUNK") || c.id == cc("PAD ") {
			return false, nil
		}
		id, suffix, ok := streamID(c.id)
		if !ok || id >= len(r.header.Streams) {
			return false, fmt.Errorf("avi: undeclared media chunk %q at offset %d", c.id, c.header)
		}
		if id == r.l.video {
			if (suffix != "dc" && suffix != "db") || (c.size != 120000 && c.size != 144000) {
				return false, fmt.Errorf("avi: complete DV25 frame required at offset %d", c.payload)
			}
		} else {
			align := int64(r.l.pcm[id].align)
			if suffix != "wb" || align == 0 || c.size%align != 0 {
				return false, fmt.Errorf("avi: non-PCM or unaligned media on stream %d at offset %d", id, c.payload)
			}
			if c.size == 0 {
				return false, nil
			}
		}
		r.media = c
		r.mediaRead = 0
		r.mediaStream = id
		return true, nil
	case c.id == cc("JUNK") || c.id == cc("PAD "):
	default:
		if _, suffix, ok := streamID(c.id); ok && (suffix == "dc" || suffix == "db" || suffix == "wb") {
			return false, fmt.Errorf("avi: media chunk %q outside movi/rec at offset %d", c.id, c.header)
		}
		r.diagnostic("ancillary_omitted", c.header, stream, fmt.Sprintf("chunk %q is outside metadata preservation scope", c.id))
	}
	return false, nil
}

// Next returns one owned DV frame or bounded PCM span in source traversal order.
// Source-wide confirmation, sample totals and indexes are checked at EOF. Errors
// are terminal; earlier packets do not imply a complete validated recording.
func (r *Reader) Next() (Packet, error) {
	if r.err != nil {
		return Packet{}, r.err
	}
	if r.closed || r.ctx == nil {
		return Packet{}, fmt.Errorf("avi: reader is closed or uninitialized")
	}
	if err := r.ctx.Err(); err != nil {
		return r.fail(err)
	}
	for r.media.size == 0 || r.mediaRead == r.media.size {
		c, parent, stream, err := r.nextChunk()
		if err == io.EOF {
			if err = r.finish(); err != nil {
				return r.fail(err)
			}
			r.inspection.Complete = true
			r.err = io.EOF
			return Packet{}, io.EOF
		}
		if err != nil {
			return r.fail(err)
		}
		media, err := r.consume(c, parent, stream)
		if err != nil {
			return r.fail(err)
		}
		if media {
			break
		}
	}
	id := r.mediaStream
	n := r.media.size - r.mediaRead
	duration := int64(1)
	if id != r.l.video {
		align := int64(r.l.pcm[id].align)
		n = min(n, int64(MaxPacketSize)/align*align)
		duration = n / align
	}
	if r.counts[id] > math.MaxInt64-duration || r.streamBytes[id] > math.MaxInt64-n {
		return r.fail(fmt.Errorf("avi: stream %d position overflow", id))
	}
	data := make([]byte, int(n))
	offset := r.media.payload + r.mediaRead
	if err := r.read(data, offset); err != nil {
		return r.fail(err)
	}
	if id == r.l.video {
		info, err := dv.InspectFrame(data)
		if err != nil {
			return r.fail(fmt.Errorf("avi: stream %d frame %d at offset %d: %w", id, r.counts[id], offset, err))
		}
		if r.counts[id] > 0 && info.Profile != r.inspection.Profile {
			return r.fail(fmt.Errorf("avi: DV profile changes at offset %d", offset))
		}
		if err = checkProfile(r.header, id, info.Profile); err != nil {
			return r.fail(fmt.Errorf("avi: frame at offset %d: %w", offset, err))
		}
		r.inspection.Profile = info.Profile
		r.inspection.DVConfirmed = r.inspection.DVConfirmed || info.SourceConfirmed
	}
	p := Packet{id, offset, r.counts[id], duration, data}
	r.counts[id] += duration
	r.streamBytes[id] += n
	r.mediaRead += n
	return p, nil
}

func (r *Reader) finish() error {
	v := r.l.video
	if r.counts[v] == 0 || !r.inspection.DVConfirmed {
		return fmt.Errorf("avi: EOF without complete, VAUX-confirmed DV25 frames")
	}
	if _, err := validateHeader(r.header, false); err != nil {
		return fmt.Errorf("avi: %w", err)
	}
	video := r.header.Streams[v]
	for i, s := range r.header.Streams {
		if i == v {
			if int64(u32(s.Header[32:])) != r.counts[i] {
				r.diagnostic("declared_frames", -1, i, "stream declared frame count differs from traversal")
			}
			continue
		}
		if r.counts[i] != int64(u32(s.Header[32:])) {
			return fmt.Errorf("avi: stream %d declared sample count differs from traversal", i)
		}
		_, delta, err := pcmTiming(r.counts[v], r.counts[i], r.l.pcm[i].rate, video.Rate, video.Scale)
		if err != nil {
			return fmt.Errorf("avi: stream %d: %w", i, err)
		}
		if delta != 0 {
			r.diagnostic("pcm_duration", -1, i, fmt.Sprintf("PCM duration differs from video by %+d samples at %d Hz", delta, r.l.pcm[i].rate))
		}
	}
	if r.haveDML {
		if int64(r.dmlFrames) != r.counts[v] {
			r.diagnostic("declared_frames", -1, v, "dmlh frame count differs from traversal")
		}
	} else if !r.inspection.OpenDML && int64(u32(r.header.Main[16:])) != r.counts[v] {
		r.diagnostic("declared_frames", -1, v, "main frame count differs from traversal")
	}
	return r.inspectIndexes()
}

func (r *Reader) fail(err error) (Packet, error) { r.err = err; return Packet{}, err }

// Close abandons pending traversal without completing validation or closing src.
// Owned results and current snapshots remain usable. Repeated calls are harmless.
func (r *Reader) Close() error {
	r.closed = true
	r.src = nil
	r.stack = nil
	r.indexes = nil
	r.movi = nil
	r.media = chunk{}
	return nil
}
