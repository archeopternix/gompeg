package mp2

import (
	"bufio"
	"fmt"
	"io"
	"math"
)

// Reader iterates frames using a fixed I/O buffer and one owned frame at a time.
// A stream has one sample rate; bitrate, mode, CRC presence and padding may
// change between frames. Reader does not close src and is not concurrency-safe.
type Reader struct {
	src        *bufio.Reader
	header     [4]byte
	haveHeader bool
	offset     int64 // next frame start, excluding lookahead
	position   int64 // bytes consumed from src, including lookahead
	samples    int64
	sampleRate int
	err        error
}

// NewReader constructs a reader for frame-aligned elementary MP2 audio.
// It does not skip leading tags, junk, other codecs or damaged frames.
func NewReader(src io.Reader) *Reader {
	r := &Reader{}
	if src == nil {
		r.err = fmt.Errorf("mp2: nil input reader")
		return r
	}
	r.src = bufio.NewReaderSize(src, 4096)
	return r
}

// NextFrame returns a complete frame with owned bytes and an exact sample
// position. Before emitting it, the reader validates the next four-byte header
// when present. A complete final frame at clean EOF is accepted. A bad/truncated
// following header prevents the current frame from being emitted; its offset is
// included in the error. This conservative lookahead reduces false sync matches.
//
// Empty input and calls after the final complete frame return io.EOF. Truncated
// headers/payloads wrap io.ErrUnexpectedEOF; all source errors retain their cause.
// After an error all later calls return the same error. No partial frame or
// silently resynchronized output is returned.
func (r *Reader) NextFrame() (Frame, error) {
	if r.err != nil {
		return Frame{}, r.err
	}
	if r.src == nil {
		return r.fail(fmt.Errorf("mp2: reader must be constructed with NewReader"))
	}
	if !r.haveHeader {
		n, err := r.readFull(r.header[:])
		if err == io.EOF && n == 0 {
			return r.fail(io.EOF)
		}
		if err != nil {
			return r.fail(fmt.Errorf("mp2: header at offset %d: %w", r.offset, err))
		}
	}
	h, err := parseHeader(r.header[:])
	if err != nil {
		return r.fail(fmt.Errorf("mp2: header at offset %d: %w", r.offset, err))
	}
	if r.sampleRate != 0 && h.SampleRate != r.sampleRate {
		return r.fail(fmt.Errorf("mp2: sample rate changed from %d to %d at offset %d", r.sampleRate, h.SampleRate, r.offset))
	}
	if r.offset > math.MaxInt64-int64(h.FrameSize) || r.samples > math.MaxInt64-SamplesPerFrame {
		return r.fail(fmt.Errorf("mp2: byte or sample position exceeds int64 at frame offset %d", r.offset))
	}
	data := make([]byte, h.FrameSize)
	copy(data, r.header[:])
	if _, err := r.readFull(data[4:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return r.fail(fmt.Errorf("mp2: frame at offset %d, payload near offset %d: %w", r.offset, r.position, err))
	}
	nextOffset := r.offset + int64(h.FrameSize)
	n, err := r.readFull(r.header[:])
	if err == io.EOF && n == 0 {
		r.err = io.EOF
		r.haveHeader = false
	} else {
		if err != nil {
			return r.fail(fmt.Errorf("mp2: following header at offset %d: %w", nextOffset, err))
		}
		next, err := parseHeader(r.header[:])
		if err != nil {
			return r.fail(fmt.Errorf("mp2: following header at offset %d: %w", nextOffset, err))
		}
		if next.SampleRate != h.SampleRate {
			return r.fail(fmt.Errorf("mp2: sample rate changed from %d to %d at offset %d", h.SampleRate, next.SampleRate, nextOffset))
		}
		r.haveHeader = true
	}
	f := Frame{Offset: r.offset, SampleOffset: r.samples, Header: h, Data: data}
	r.offset, r.samples, r.sampleRate = nextOffset, r.samples+SamplesPerFrame, h.SampleRate
	return f, nil
}

func (r *Reader) fail(err error) (Frame, error) {
	r.err = err
	return Frame{}, err
}

// ReadByte drains bytes before exposing a stored source error, including when
// an underlying read returns both bytes and an error. Avoid Peek/ReadFull error
// suppression at lookahead boundaries and count every consumed byte exactly.
func (r *Reader) readFull(dst []byte) (int, error) {
	for i := range dst {
		if r.position == math.MaxInt64 {
			return i, fmt.Errorf("source byte position exceeds int64")
		}
		c, err := r.src.ReadByte()
		if err != nil {
			if err == io.EOF && i != 0 {
				err = io.ErrUnexpectedEOF
			}
			return i, err
		}
		dst[i] = c
		r.position++
	}
	return len(dst), nil
}
