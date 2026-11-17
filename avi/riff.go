package avi

import (
	"fmt"
	"io"
)

type chunk struct {
	id                          FourCC
	header, payload, size, next int64
}

type cursor struct {
	pos, end int64
	kind     string
	stream   int
}

type mediaRange struct{ start, end int64 }
type indexChunk struct {
	c      chunk
	stream int
}

// sourceError distinguishes failed I/O from malformed advisory index syntax.
type sourceError struct{ err error }

func (e *sourceError) Error() string { return e.err.Error() }
func (e *sourceError) Unwrap() error { return e.err }

func (r *Reader) read(b []byte, offset int64) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if offset < 0 || offset > r.size || int64(len(b)) > r.size-offset {
		return fmt.Errorf("avi: read outside source at offset %d: %w", offset, io.ErrUnexpectedEOF)
	}
	n, err := r.src.ReadAt(b, offset)
	if n < 0 || n > len(b) {
		return &sourceError{fmt.Errorf("avi: invalid source read count %d at offset %d", n, offset)}
	}
	if n != len(b) && (err == nil || err == io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return &sourceError{fmt.Errorf("avi: reading at offset %d: %w", offset, err)}
	}
	return nil
}

func (r *Reader) chunkAt(pos, end int64) (chunk, error) {
	if pos < 0 || end > r.size || pos > end || end-pos < 8 {
		return chunk{}, fmt.Errorf("avi: partial chunk header at offset %d: %w", pos, io.ErrUnexpectedEOF)
	}
	var b [8]byte
	if err := r.read(b[:], pos); err != nil {
		return chunk{}, err
	}
	return chunkBounds(b, pos, end)
}

func chunkBounds(b [8]byte, pos, end int64) (chunk, error) {
	n := int64(u32(b[4:]))
	if end-pos-8 < n+(n&1) {
		return chunk{}, fmt.Errorf("avi: chunk %q exceeds enclosing boundary at offset %d: %w", b[:4], pos, io.ErrUnexpectedEOF)
	}
	return chunk{FourCC(b[:4]), pos, pos + 8, n, pos + 8 + n + (n & 1)}, nil
}

func (r *Reader) enter(c chunk, kind string, stream int) error {
	if len(r.stack) >= MaxDepth+2 {
		return fmt.Errorf("avi: LIST depth exceeds %d at offset %d", MaxDepth, c.header)
	}
	r.stack = append(r.stack, cursor{c.payload + 4, c.payload + c.size, kind, stream})
	return nil
}

func (r *Reader) nextChunk() (chunk, string, int, error) {
	for len(r.stack) > 0 {
		i := len(r.stack) - 1
		f := r.stack[i]
		if f.pos == f.end {
			r.stack = r.stack[:i]
			continue
		}
		c, err := r.chunkAt(f.pos, f.end)
		if err != nil {
			return chunk{}, "", 0, err
		}
		r.stack[i].pos = c.next
		return c, f.kind, f.stream, nil
	}
	return chunk{}, "", 0, io.EOF
}

func (r *Reader) retain(c chunk) ([]byte, error) {
	// Include per-chunk overhead to also bound slices of tiny metadata entries.
	if c.size+32 > MaxHeaderBytes-r.headerBytes {
		return nil, fmt.Errorf("avi: header/metadata exceeds %d bytes at offset %d", MaxHeaderBytes, c.header)
	}
	b := make([]byte, int(c.size))
	if err := r.read(b, c.payload); err != nil {
		return nil, err
	}
	r.headerBytes += c.size + 32
	return b, nil
}

func (r *Reader) rememberIndex(c chunk, stream int) {
	r.inspection.IndexStatus = IndexUnverified
	if len(r.indexes) == MaxIndexChunks {
		if !r.indexOverflow {
			r.diagnostic("index_limit", c.header, stream, "optional index descriptor limit reached; remaining indexes unverified")
		}
		r.indexOverflow = true
		return
	}
	r.indexes = append(r.indexes, indexChunk{c, stream})
}
