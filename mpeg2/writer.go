package mpeg2

import (
	"fmt"
	"io"
	"math"
)

// CopyGOP copies exactly the selected source range, without reconstructing
// headers or encoding pictures. Only Offset and Size are taken from g: all
// metadata, boundaries and structural cut safety are revalidated against src
// before writing any bytes. Unknown/unsafe cuts return an error and write zero
// bytes. Slice payload integrity is outside this structural validation.
//
// src must remain unchanged throughout validation and copying. src and dst must
// not overlap. The caller owns both and handles any partial destination after an
// I/O failure. The returned count includes bytes successfully written on error.
func CopyGOP(dst io.Writer, src io.ReaderAt, g GOP) (int64, error) {
	if dst == nil || src == nil {
		return 0, fmt.Errorf("mpeg2: CopyGOP requires a source and destination")
	}
	if g.Offset < 0 || g.Size <= 0 || g.Offset > math.MaxInt64-g.Size {
		return 0, fmt.Errorf("mpeg2: invalid GOP range offset=%d length=%d", g.Offset, g.Size)
	}
	end := g.Offset + g.Size
	var last [1]byte
	n, err := src.ReadAt(last[:], end-1)
	if err == io.EOF || (err == nil && n != len(last)) {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return 0, fmt.Errorf("mpeg2: requested GOP range ends beyond readable input at offset %d: %w", end, err)
	}
	// A range delimited by a following sequence/GOP prefix is complete even
	// though a section reader ends at that boundary. Verify the actual source
	// prefix; never mistake an arbitrary caller-imposed EOF for a boundary.
	var next [4]byte
	boundary := false
	if end <= math.MaxInt64-int64(len(next)) {
		n, err = src.ReadAt(next[:], end)
		if err != nil && err != io.EOF {
			return 0, fmt.Errorf("mpeg2: reading GOP boundary at offset %d: %w", end, err)
		}
		boundary = n == len(next) && next[0] == 0 && next[1] == 0 && next[2] == 1 &&
			(StartCode(next[3]) == CodeSequence || StartCode(next[3]) == CodeGOP)
	}
	r := NewGOPReader(io.NewSectionReader(src, g.Offset, g.Size))
	r.boundaryAtEOF = boundary
	checked, err := r.NextGOP()
	if err != nil {
		return 0, fmt.Errorf("mpeg2: validating GOP range at offset %d: %w", g.Offset, err)
	}
	if checked.Offset != 0 || checked.Size != g.Size {
		return 0, fmt.Errorf("mpeg2: requested range at offset %d is not exactly one whole GOP", g.Offset)
	}
	if checked.Safety != CutSafe {
		return 0, fmt.Errorf("mpeg2: refusing %s cut at offset %d: %s", checked.Safety, g.Offset, checked.SafetyReason)
	}
	nwritten, err := copyRange(dst, src, g.Offset, g.Size)
	if err != nil {
		return nwritten, fmt.Errorf("mpeg2: copying GOP at offset %d after %d bytes: %w", g.Offset, nwritten, err)
	}
	return nwritten, nil
}

func copyRange(dst io.Writer, src io.ReaderAt, offset, length int64) (int64, error) {
	n, err := io.Copy(dst, io.NewSectionReader(src, offset, length))
	if err == nil && n != length {
		err = io.ErrUnexpectedEOF
	}
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}
