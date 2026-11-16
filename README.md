# gompeg

A standalone Go library for inspecting compressed MPEG elementary streams.
Requires Go 1.27 and works with `CGO_ENABLED=0` using only the standard library.

Phase 1 implements MPEG-2 video header inspection in
`github.com/archeopternix/gompeg/mpeg2`. It does not decode or encode video.

## Inspect an MPEG-2 elementary stream

The following library function traverses a real `.m2v` file. MPEG transport
streams (`.m2t`, `.ts`) and program streams (`.mpg`, `.vob`) must first be
demultiplexed by the caller; container support is outside phase 1.

```go
package example

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/archeopternix/gompeg/mpeg2"
)

func DescribeVideo(path string) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()

	r := mpeg2.NewReader(src)
	for {
		h, err := r.NextHeader()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case h.Sequence != nil && h.Sequence.HasExtension:
			s := h.Sequence
			fmt.Printf("sequence extension at %d: %dx%d rate=%d/%d progressive=%t\n",
				h.Offset, s.Width, s.Height, s.FrameRate.Num, s.FrameRate.Den, s.Progressive)
		case h.GOP != nil:
			g := h.GOP
			fmt.Printf("GOP at %d: %02d:%02d:%02d:%02d closed=%t broken=%t\n",
				h.Offset, g.Hours, g.Minutes, g.Seconds, g.Pictures, g.Closed, g.BrokenLink)
		case h.Picture != nil:
			fmt.Printf("picture at %d: type=%s temporal_reference=%d\n",
				h.Offset, h.Picture.Type, h.Picture.TemporalReference)
		case h.PictureCoding != nil:
			p := h.PictureCoding
			fmt.Printf("picture coding extension at %d: structure=%d top_first=%t repeat=%t progressive=%t\n",
				h.Offset, p.Structure, p.TopFieldFirst, p.RepeatFirstField, p.ProgressiveFrame)
		}
	}
}
```

## Reader contract

- `NewReader(io.Reader)` and `NextHeader()` inspect headers in coded stream order.
  `Sequence()` returns the current sequence snapshot and whether one is present.
- Parsed metadata includes sequence dimensions, aspect ratio code, bitrate and
  VBV size; sequence extension profile/level, chroma and rate extensions; GOP
  timecode and flags; picture coding type and temporal reference; and picture
  coding extension field/frame and prediction flags.
- `Sequence.FrameRate` is unknown (`Den == 0`) until `HasExtension` is true.
  `BaseFrameRate` reports the base header's rate. The effective frame rate applies
  both extension factors and is reduced using integer arithmetic. Sequence headers
  reset this state; a sequence end clears it. Bitrate is the signalled VBV bound,
  not a measured average.
- Every event has a start-code byte, absolute `int64` offset and byte size. Offset
  points to `00 00 01`; size includes the prefix, code and bytes up to the next
  prefix or EOF. Zero stuffing before the next prefix belongs to the preceding
  unit. Leading zero stuffing is skipped. A header event is not an assembled
  picture or GOP, and its size is not a complete access-unit size.
- Picture coding extensions are separate events immediately after their picture
  headers. `TopField`, `BottomField` and `FramePicture` describe the coded picture;
  no field pairing or display-order calculation is performed.
- All returned metadata is owned by the caller and remains valid across later
  reads. Changing a returned value does not change the reader's sequence state.
  Readers are not concurrency-safe and do not close their input.
- Memory stays bounded by a 32 KiB I/O buffer and fixed-size metadata, independent
  of input length, picture size or opaque payload size. Each call scans to the
  next start code or EOF to determine the current unit's size.
- Truncated parsed headers and incomplete start codes wrap `io.ErrUnexpectedEOF`.
  Other malformed syntax, missing configuration, unsupported formats and source
  I/O failures return errors with offsets. Errors are terminal; no resynchronizing
  recovery silently drops data. Empty input returns `io.EOF`.

## Supported syntax and limits

Phase 1 supports non-scalable MPEG-2 Main profile and Simple profile with 4:2:0
chroma, including progressive sequences, interlaced frame pictures and field
picture metadata. It reads optional sequence quantiser matrices and variable
picture extra information without retaining them. Required sequence and picture
coding extensions, marker bits, alignment and selected header constraints are
validated. MPEG-1 video, other profiles, scalable extensions, reserved start codes
and container start codes return explicit errors. This is a header inspector,
not a complete bitstream-conformance validator.

Slices, user data and optional/unknown extensions are reported as opaque ranges;
only sequence extension ID 1 and picture coding extension ID 8 are interpreted.
Their original bytes remain in the source; this API returns no payload buffer and
never reconstructs or alters compressed data. A caller needing these bytes should
retain an `io.ReaderAt` source and use the reported ranges. Non-seekable inputs can
be inspected, but the reader does not retain previously consumed payloads.

`io.EOF` means header traversal finished. It does not verify the last slice,
picture completeness or independent decodability. A final sequence-end code is
optional for traversal. Opaque payload truncation cannot be detected without
parsing that payload. No real HDV capture has yet been validated.

GOP assembly, field pairing, cut-safety classification and copying belong to
phase 2. The selected copying design is a bounded `io.ReaderAt` range helper using
`io.NewSectionReader`; it is not implemented in phase 1. An I-picture or a closed
GOP flag does not establish a safe cut. MP2 audio and MPEG-TS adapters are later
phases; no transport dependency is added yet.

## Development

```powershell
$env:CGO_ENABLED = "0"
go fmt ./...
go build ./...
go vet ./...
```

Do not create unit or integration tests without the repository owner's explicit
request. A manual acceptance run consists of calling `DescribeVideo` on an
available `.m2v` and reviewing the sequence, GOP and picture metadata.

The README example was manually run on the public
[`detect.m2v` sample](https://samples.ffmpeg.org/MPEG-VOB/mpeg2-ES/detect.m2v)
(4,194,304 bytes): 480x480 at 30000/1001 fps, 27 GOP headers and 471 picture
headers with coding extensions. This verifies header traversal, not complete
picture validity or HDV compatibility. The sample is not included in the module.

Header syntax follows [ITU-T H.262](https://www.itu.int/rec/T-REC-H.262), clauses
6.2 and 6.3. The phase scope and later work are described in
[the implementation specification](gompeg_codex_specification.md).

Licensed under the [MIT License](LICENSE).
