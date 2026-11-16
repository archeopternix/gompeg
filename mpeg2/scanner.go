package mpeg2

import (
	"bufio"
	"fmt"
	"io"
	"math"
)

// scanner retains only its fixed-size I/O buffer. Even opaque multi-gigabyte
// units and variable-length picture extra information never accumulate in RAM.
type scanner struct {
	src     *bufio.Reader
	offset  int64
	peekErr error // deferred until bytes returned by a short Peek are consumed
}

type start struct {
	offset int64
	code   StartCode
}

func (s *scanner) readByte() (byte, error) {
	if s.peekErr != nil && s.src.Buffered() == 0 {
		return 0, s.peekErr
	}
	if s.offset == math.MaxInt64 {
		return 0, fmt.Errorf("stream offset exceeds int64")
	}
	c, err := s.src.ReadByte()
	if err == nil {
		s.offset++
	}
	return c, err
}

// nextStart consumes a prefix and its code. For parsed headers only zero
// stuffing is allowed after byte alignment; opaque units permit arbitrary data.
func (s *scanner) nextStart(onlyZero bool) (start, error) {
	zeros := 0
	for {
		c, err := s.readByte()
		if err != nil {
			return start{}, err
		}
		if c == 0 {
			if zeros < 2 {
				zeros++
			}
			continue
		}
		if c == 1 && zeros == 2 {
			offset := s.offset - 3
			code, err := s.readByte()
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return start{offset: offset, code: StartCode(code)}, err
		}
		if onlyZero {
			return start{}, fmt.Errorf("nonzero stuffing byte 0x%02x at offset %d", c, s.offset-1)
		}
		zeros = 0
	}
}

// payloadByte prevents a truncated header from consuming the following start
// code as header bits. Peek also works across underlying Reader boundaries.
func (s *scanner) payloadByte() (byte, error) {
	if s.peekErr == nil {
		p, err := s.src.Peek(3)
		// Peek consumes bufio's stored error on a short result. Preserve it
		// while draining buffered bytes and do not read past that failure.
		s.peekErr = err
		if len(p) == 3 && p[0] == 0 && p[1] == 0 && p[2] == 1 {
			return 0, io.ErrUnexpectedEOF
		}
	}
	c, err := s.readByte()
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return c, err
}

// bits is an MSB-first reader with a sticky error, so parsers can follow the
// syntax directly without losing the original I/O or truncation error.
type bits struct {
	s   *scanner
	c   byte
	n   uint8
	err error
}

func (b *bits) read(n uint8) uint32 {
	var value uint32
	for ; n > 0 && b.err == nil; n-- {
		if b.n == 0 {
			b.c, b.err = b.s.payloadByte()
			if b.err != nil {
				break
			}
			b.n = 8
		}
		b.n--
		value = value<<1 | uint32((b.c>>b.n)&1)
	}
	return value
}

func (b *bits) flag() bool { return b.read(1) != 0 }

func (b *bits) require(ok bool, message string) {
	if !ok && b.err == nil {
		b.err = fmt.Errorf("%s", message)
	}
}

func (b *bits) marker() { b.require(b.flag(), "invalid marker bit") }

func (b *bits) align() {
	b.require(b.c&byte((1<<b.n)-1) == 0, "nonzero alignment bits")
	b.n = 0
}
