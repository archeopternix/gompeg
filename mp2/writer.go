package mp2

import (
	"fmt"
	"io"
)

// WriteFrame writes one complete compressed frame, not encoded PCM. It reparses
// Data's header and checks its exact length and Header metadata before writing.
// Invalid/unsupported frames write zero bytes. CRC and payload contents are
// preserved without integrity verification; offsets are informational only.
//
// The caller must not modify Data during this call. I/O failures can leave partial
// output; the count reports bytes written and the caller owns cleanup. Neither
// destination lifetime nor stream-wide sample-rate consistency is managed here.
func WriteFrame(dst io.Writer, frame Frame) (int, error) {
	if dst == nil {
		return 0, fmt.Errorf("mp2: nil frame destination")
	}
	h, err := parseHeader(frame.Data)
	if err != nil {
		return 0, fmt.Errorf("mp2: frame at offset %d: %w", frame.Offset, err)
	}
	if len(frame.Data) < h.FrameSize {
		return 0, fmt.Errorf("mp2: frame at offset %d has %d bytes, needs %d: %w", frame.Offset, len(frame.Data), h.FrameSize, io.ErrUnexpectedEOF)
	}
	if len(frame.Data) != h.FrameSize {
		return 0, fmt.Errorf("mp2: frame at offset %d has %d bytes, expected exactly %d", frame.Offset, len(frame.Data), h.FrameSize)
	}
	if frame.Header != h {
		return 0, fmt.Errorf("mp2: frame metadata disagrees with raw header at offset %d", frame.Offset)
	}
	n, err := dst.Write(frame.Data)
	if n < 0 || n > len(frame.Data) {
		return 0, fmt.Errorf("mp2: invalid writer byte count %d for frame at offset %d", n, frame.Offset)
	}
	if err == nil && n != len(frame.Data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, fmt.Errorf("mp2: writing frame at offset %d after %d bytes: %w", frame.Offset, n, err)
	}
	return n, nil
}
