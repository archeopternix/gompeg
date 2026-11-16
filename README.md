# gompeg

A standalone Go library for inspecting compressed MPEG elementary streams.
Requires Go 1.27 and works with `CGO_ENABLED=0` using only the standard library.

The `github.com/archeopternix/gompeg/mpeg2` package provides header inspection,
GOP assembly, conservative cut classification and lossless range copying
(implementation phases 1 and 2). It does not decode or encode video.

## Inspect an MPEG-2 elementary stream

The following library function traverses a real `.m2v` file. MPEG transport
streams (`.m2t`, `.ts`) and program streams (`.mpg`, `.vob`) must first be
demultiplexed by the caller; container support is a later phase.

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

The header parser supports non-scalable MPEG-2 Main profile and Simple profile with 4:2:0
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

## Inspect and copy GOPs

Use a separate `GOPReader` for GOP iteration. It owns a header iterator so header
iteration and GOP iteration cannot accidentally consume each other's data.

```go
package example

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/archeopternix/gompeg/mpeg2"
)

func DescribeGOPs(src io.Reader) error {
	r := mpeg2.NewGOPReader(src)
	for {
		g, err := r.NextGOP()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Printf("GOP at %d, bytes=%d pictures=%d complete=%t safety=%s: %s\n",
			g.Offset, g.Size, len(g.Pictures), g.Complete, g.Safety, g.SafetyReason)
		if g.OrderKnown {
			fmt.Printf("picture indices in display order: %v\n", g.DisplayOrder)
		}
	}
}

// src must be an unchanged file; dst must be a separate destination.
// This example selects the first independently copyable GOP in the file.
func CopyFirstIndependentGOP(src *os.File, dst io.Writer) (int64, error) {
	info, err := src.Stat()
	if err != nil {
		return 0, err
	}
	r := mpeg2.NewGOPReader(io.NewSectionReader(src, 0, info.Size()))
	for {
		g, err := r.NextGOP()
		if errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("no verified independent GOP found")
		}
		if err != nil {
			return 0, err
		}
		if g.Safety == mpeg2.CutSafe {
			return mpeg2.CopyGOP(dst, src, g)
		}
	}
}
```

`GOP.Offset`/`Size` include leading sequence headers, extensions and user data,
the GOP header if present, and all picture bytes. A terminating sequence-end code
also belongs to that range. `HeaderOffset` identifies the actual GOP header;
it is -1 and `Header` is nil for pictures preceding the first GOP header. No
missing header is synthesized. A new sequence header starts the next group.
`Sequence` is the configuration for that group; `HasSequenceHeader` distinguishes
configuration in the range from configuration inherited from an earlier group.
`GOPReader.Sequence()` describes the last returned GOP, unaffected by lookahead.

Pictures are stored in coded order with complete structural byte ranges, coding
extensions, slice counts and `PairIndex` links for paired field pictures. Frame
pictures and unpaired fields use -1. Fields must be adjacent, opposite in parity,
have matching temporal references and compatible coding types. Ambiguous pairs
are reported as incomplete/unknown. `DisplayOrder` indexes the pictures in display
order and keeps the two fields in coded order. It is only populated when
`OrderKnown` is true: a GOP header establishes the origin and temporal references
are unique, contiguous from zero, and do not wrap. Low-delay/big-picture ordering
is left unknown. No timestamps or decoded frames are synthesized.

The iterator buffers metadata for at most `MaxGOPPictures` (4096 coded pictures,
including separate fields), plus the fixed I/O buffer. It never buffers GOP
payloads. Exceeding the cap, missing picture coding extensions or slice payloads,
and header-only groups return terminal errors. Returned metadata is owned and can
be retained or modified without changing the iterator.

### Structural cut safety

`Safety` is `CutUnknown`, `CutUnsafe` or `CutSafe`, with a `SafetyReason`.
`CutSafe` means structural independence for supported, conforming syntax. It is
not a full slice-integrity, VBV-conformance or playback guarantee for damaged
media. The parser does not decode or validate macroblock payloads.

| Case | Result |
|---|---|
| No sequence header/extension in the selected range | Unsafe for standalone copying |
| Bare EOF after the last slice | Unknown and incomplete: truncation cannot be excluded |
| Missing or ambiguous field partner | Unknown and incomplete |
| Leading B-pictures before two internal reference frames | Unknown, even if `closed_gop` is set |
| Initial I/P field pair, broken-link flag, unknown extension semantics or ambiguous ordering | Unknown |
| Complete configuration, confirmed boundary, intra-coded first frame (or I/I pair), all possible references internal | Safe under the supported structural model |

An I-picture or closed-GOP flag alone never proves safety. Non-leading B-pictures
are accepted only when their two reference frames are already in the range and
their temporal references lie between those frames. Open-GOP flags are preserved;
a flag alone neither establishes nor disproves actual reference containment.
Known display, quantisation and copyright extensions are retained in the copied
range without claiming to validate their payloads. Other opaque extensions make
classification unknown.

`Complete` requires an explicit next sequence/GOP boundary or a sequence end,
picture coding extensions, slice payloads and complete field pairs. It is separate
from safety: a structurally complete group can still depend on earlier data.
Slice truncation inside otherwise delimited data remains outside validation.

### Copying contract

`CopyGOP(io.Writer, io.ReaderAt, GOP)` re-reads the requested range, validates that
it is exactly one structurally safe GOP and checks the actual following boundary
when necessary. Only `Offset` and `Size` are taken from the caller's descriptor;
changing its safety fields cannot bypass validation. Invalid ranges, overflow,
short input and unsafe/unknown cuts fail before any output is written.

Copying uses `io.NewSectionReader` and bounded `io.Copy`, preserves every selected
byte, and reports bytes written even on write failure. The source must remain
unchanged during validation and copying, and must not overlap the destination.
An I/O failure can leave partial output; the caller owns cleanup. No sequence
headers or sequence-end codes are added, no fields or B-pictures are discarded,
and no raw unvalidated range-copy operation is exported. Non-seekable streams can
be inspected but require the caller to retain/spool their data for later copying.

A copied file may end without a sequence-end code. Reopening it then reports
its final GOP as unknown/incomplete at bare EOF, because the iterator cannot
distinguish a deliberately copied boundary from truncation. The copy operation
establishes that boundary against the original source; it adds no end marker.

MP2 audio and MPEG-TS adapters remain later phases; no transport dependency is
added in phase 2. Real PAL/NTSC HDV and field-picture capture validation remains
outstanding.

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

Phase 2 manual traversal of that sample produced 27 groups with 471 pictures:
one structurally safe group, 25 groups unknown because of leading B-pictures,
and one final group unknown/incomplete at EOF. The first group (offset 0,
79,989 bytes, 18 pictures) was copied and compared byte-for-byte with the source
range using `fc /B`; there were no differences, and the copy's headers were
traversed again. Manual calls also confirmed zero bytes written for a caller
descriptor falsely marked safe, a shortened range, a picture-only range, an
out-of-file range and overflowing offset arithmetic. These checks do not cover
real field-picture captures or establish decoder conformance.

Header syntax follows [ITU-T H.262](https://www.itu.int/rec/T-REC-H.262), clauses
6.2 and 6.3. The phase scope and later work are described in
[the implementation specification](gompeg_codex_specification.md).

Licensed under the [MIT License](LICENSE).
