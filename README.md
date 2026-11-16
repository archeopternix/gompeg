# gompeg

A standalone Go library for inspecting and copying compressed MPEG elementary
and transport streams. Requires Go 1.27 and works with `CGO_ENABLED=0`.

The `github.com/archeopternix/gompeg/mpeg2` package provides header inspection,
GOP assembly, conservative cut classification and lossless range copying
(implementation phases 1 and 2). It does not decode or encode video.

The independent `github.com/archeopternix/gompeg/mp2` package reads and copies
MPEG-1 Audio Layer II frames with exact sample positions (phase 3). Compressed
audio is preserved; no audio decoding, PCM encoding or external executable is
involved. Both packages use only the Go standard library.

The optional `github.com/archeopternix/gompeg/mpegts` package adds single-program
TS discovery, PES payloads, exact timestamps and compressed-stream muxing (phase
4). It pins `github.com/k-danil/go-astits/v3` v3.1.3; its only additional runtime
dependency is `golang.org/x/text` v0.41.0. It uses no external executable.

## Inspect an MPEG-2 elementary stream

The following library function traverses a real `.m2v` file. MPEG transport
streams (`.m2t`, `.ts`) can be demultiplexed with `mpegts.NewElementaryReader`.
Program streams (`.mpg`, `.vob`) remain unsupported.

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
| --- | --- |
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

Real PAL/NTSC HDV and field-picture capture validation remains outstanding.

## Inspect and copy MP2 audio

Pass frame-aligned MPEG-1 Layer II elementary audio (`.mp2`) to `mp2.NewReader`.
Containers, leading/trailing tags and junk are not skipped. The source and
destination belong to the caller and must not overlap.

```go
package example

import (
	"errors"
	"fmt"
	"io"

	"github.com/archeopternix/gompeg/mp2"
)

func DescribeAudio(src io.Reader) error {
	r := mp2.NewReader(src)
	for {
		f, err := r.NextFrame()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Printf("offset=%d sample=%d bytes=%d bitrate=%d rate=%d mode=%s crc=%t padding=%t\n",
			f.Offset, f.SampleOffset, f.Header.FrameSize, f.Header.Bitrate,
			f.Header.SampleRate, f.Header.ChannelMode, f.Header.Protected, f.Header.Padding)
	}
}

func CopyAudio(src io.Reader, dst io.Writer) (int64, error) {
	r := mp2.NewReader(src)
	var written int64
	for {
		f, err := r.NextFrame()
		if errors.Is(err, io.EOF) {
			return written, nil
		}
		if err != nil {
			return written, err
		}
		n, err := mp2.WriteFrame(dst, f)
		written += int64(n)
		if err != nil {
			return written, err
		}
	}
}
```

### MP2 reader contract

- `NextFrame()` returns a complete owned `Frame.Data` slice, including the raw
  four-byte header, optional two-byte CRC, audio/ancillary bytes and padding.
  Each result remains valid after subsequent reads and can be retained or changed
  without changing the reader. `Header` metadata is also returned by value.
- `Frame.Offset` is an `int64` byte position from the first byte supplied to the
  reader. `Frame.SampleOffset` counts preceding sample instants per channel.
  Every frame contributes `mp2.SamplesPerFrame` (1152), for mono and stereo alike.
  Byte and accumulated sample positions have overflow checks.
- A reader accepts 32, 44.1 or 48 kHz, fixed for that stream. A sample-rate change
  is an explicit error. Legal indexed bitrates, channel modes, padding and CRC
  presence may vary per frame. Legal bitrate/channel combinations are checked;
  see [ITU-R BR.1352-1, Tables 1 and 2](https://www.itu.int/dms_pubrec/itu-r/rec/br/R-REC-BR.1352-1-200112-S%21%21PDF-E.pdf).
- Header sync, MPEG version/layer, bitrate, sampling frequency and emphasis
  codes are validated. MPEG-2/2.5, Layers I/III, reserved codes, illegal mode
  combinations and free-format bitrate are rejected explicitly. Free format is
  a defined syntax that this implementation does not support, not a reserved code.
- A four-byte lookahead checks the following header at the calculated boundary
  before the current frame is emitted. Bitrate/mode/padding changes do not move
  that boundary: the current header determines the current frame's length.
  A bad or partial following header prevents emission of that current frame.
  A following valid header with a truncated body is reported on the next call;
  frames already emitted remain complete.
- A complete final frame ending at clean EOF is accepted even without a following
  header. Empty input returns `io.EOF`. A partial header, CRC or frame body wraps
  `io.ErrUnexpectedEOF`. Other failures preserve source errors and include byte
  offsets. Errors are terminal; no resynchronizing recovery silently drops bytes.
- Memory is bounded by a 4 KiB I/O buffer, a header lookahead and one frame
  allocation of at most 1729 bytes, independent of stream length. Retained caller
  frames use additional caller-owned memory. Readers are not concurrency-safe
  and do not close their input.

For an emitted frame, its exact start time is
`Frame.SampleOffset / Frame.Header.SampleRate` seconds, and its duration is
`1152 / Frame.Header.SampleRate` seconds. Treat these as integer rational values,
not integer division or rounded per-frame timestamps. After the last frame,
total samples are `last.SampleOffset + mp2.SamplesPerFrame`; divide by the stream
sample rate for exact total duration. Empty input has zero samples and no sample
rate. Sample positions are not multiplied by the number of channels. At 48 kHz a
frame lasts 24 ms; audio frames do not correspond one-to-one to video frames.

### MP2 copying and limits

`mp2.WriteFrame(io.Writer, Frame)` reparses the raw header and requires its
metadata to match `Frame.Header` and its frame size to match `len(Frame.Data)`
exactly. Partial frames, multiple frames in one slice, unsupported headers and
altered metadata fail before writing. Offset and sample position are descriptive
and do not authorize arbitrary byte-range cuts. Select complete frames with the
reader, then write those frames; no sub-frame slicing or raw range writer is
provided.

Writing preserves every compressed byte, including CRC, ancillary data and
padding. It reports partial write counts and wraps write errors; a short write
without an error becomes `io.ErrShortWrite`. It does not close or manage the
destination, enforce a stream-wide sample rate, generate CRCs or encode audio.
The caller must not change the frame while writing and owns partial-output
cleanup after errors. In the copy example, an error can leave an already copied
prefix; it never means a complete successful copy.

CRC presence and complete frame length are handled, but CRC correctness and
compressed audio payload integrity are not verified. Sync/length/continuity
checks reduce false positives without guaranteeing decodability. Frame parsing
follows ISO/IEC 11172-3; sample accounting is also described in
[ITU-R BS.1115-1, Appendix 2](https://www.itu.int/dms_pubrec/itu-r/rec/bs/R-REC-BS.1115-1-200504-W%21%21PDF-E.pdf).

## Inspect MPEG transport streams

`mpegts.NewReader` does not scan ahead during construction. `Streams()` is empty
and `Program()` returns false until a current PAT/PMT is read. `Next()` returns
owned `ProgramEvent`, `PESEvent` and `ClockEvent` values. Every returned byte
slice, descriptor list, program snapshot and timestamp remains valid across
subsequent calls. Readers must be closed, including when abandoned early.

```go
package example

import (
 "context"
 "fmt"
 "io"

 "github.com/archeopternix/gompeg/mpegts"
)

func DescribeTransport(ctx context.Context, src io.Reader) error {
 r, err := mpegts.NewReader(ctx, src)
 if err != nil { return err }
 defer r.Close()
 for {
  p, err := r.Next()
  if err == io.EOF { return nil }
  if err != nil { return err }
  switch p.Kind {
  case mpegts.ProgramEvent:
   fmt.Printf("program=%d PMT=0x%x PCR=0x%x streams=%+v\n",
    p.Program.Number, p.Program.PMTPID, p.Program.PCRPID, p.Program.Streams)
  case mpegts.ClockEvent:
   fmt.Printf("PCR PID=0x%x offset=%d ticks27MHz=%d\n",
    p.PID, p.FirstOffset, *p.PCR27MHz)
  case mpegts.PESEvent:
   fmt.Printf("PES PID=0x%x streamID=0x%x first=%d last=%d payload=%d EOF-unbounded=%t\n",
    p.PID, p.StreamID, p.FirstOffset, p.LastOffset, len(p.Data), p.EOFUnbounded)
   if p.PTS90k != nil { fmt.Printf("PTS90k=%d\n", *p.PTS90k) }
   if p.DTS90k != nil { fmt.Printf("DTS90k=%d\n", *p.DTS90k) }
  }
 }
}
```

The reader supports one current program and single-section PAT/PMT tables. PMT
changes yield new snapshots; changes to program mapping or PCR PID require
opening a new reader. PSI descriptors are exposed as tag/length/body bytes.
`Packet.Header` is a normalized serialized PES header, not the original header
bytes: optional-header stuffing and video length representation can change.
`Data` preserves every PES elementary-payload byte, including private PES data.

PCR is exposed even on adaptation-only packets. PTS/DTS use a shared program
epoch, anchored to PCR when available, with per-PID fallback. Rollover uses the
nearest epoch and integer ticks; reordered PTS may go backwards. Consecutive
timestamps must be less than half a 33-bit cycle apart (about 13.26 hours), or
the epoch cannot be resolved. Explicit discontinuities, backward PCR, transport
errors, scrambling, continuity damage and malformed input return terminal errors.
There is no implicit resynchronization policy that discards damaged bytes.

`FirstOffset`/`LastOffset` are `int64` TS packet positions. PES events arrive
when reassembly completes, preserving order within each PID. Clock events occur
as packets are observed; a later clock can appear before an earlier PES finishes.
**Do not pass reader events directly to the writer as an output schedule.**
`Remux` below retains the original transport order and clock placement.

A final length-zero video PES is exposed with `EOFUnbounded` true. That flag
means the source ended without a following PES delimiter, not proof of damaged
media. Bounded short PES and partial TS packets are errors. MPEG-2 slice contents
remain opaque, so transport parsing cannot prove the final picture is complete.

The dependency detects 188-, 192- and 204-byte packets. Only 188-byte whole-stream
remux is enabled; M2TS arrival prefixes and RS parity are not regenerated or
validated. Program streams, multiple programs, private sections, encrypted
streams and discontinuity recovery are outside this adapter's current scope.

### Elementary units spanning PES

`mpegts.NewElementaryReader(ctx, src, pid)` implements `io.ReadCloser`, joining
one declared PID's payloads without inserting EOF between PES packets. Pass it
to `mpeg2.NewGOPReader` or `mp2.NewReader` and close it afterwards. Each PID needs
its own source pass. All other transport data is still inspected for errors.
Elementary offsets count joined payload bytes, rather than container offsets;
the PES events retain the corresponding transport spans and timestamps.

### Preserve a whole transport stream

```go
package example

import (
 "context"
 "io"
 "os"

 "github.com/archeopternix/gompeg/mpegts"
)

// src must remain unchanged; dst must be a separate destination.
func RemuxTransport(ctx context.Context, src *os.File, dst io.Writer) (int64, error) {
 info, err := src.Stat()
 if err != nil { return 0, err }
 return mpegts.Remux(ctx, dst, src, info.Size())
}
```

`Remux` makes a bounded validation pass before writing, then uses the dependency's
packet passthrough. The result preserves the complete 188-byte input, including
PAT/PMT identifiers, program/ES descriptors, PCR placement, optional PES headers,
null packets, private PES payloads and private adaptation data. It neither selects
PIDs nor rewrites timestamps. This preserves the source's timing and existing
decode dependencies; it does not establish an independently playable scene cut.

Validation requires a stable single program, PCR and supported media types:
MPEG-2 video (`0x02`), MPEG-1 audio (`0x03`, verified as Layer II), private PES
(`0x06`) and explicitly opaque user-private types (`0x80` and above). It runs the
existing elementary parsers continuously across PES fragments, rejecting parsed
syntax errors, truncated MP2 frames and unpaired video fields. Opaque private
payloads, audio CRC correctness and video slice integrity are not validated.
An unbounded final video PES and bare-EOF picture uncertainty are retained as
source limitations. Known transport/media errors write zero bytes during
preflight; later I/O failures can leave partial output and return the exact count.

### Create a deliberate PES mux

`NewWriter(ctx, dst, WriterConfig{Streams: ..., PCRPID: ...})` creates program 1,
TSID 0 and PMT PID `0x1000`, as fixed by the pinned mux API. It preserves supplied
ES descriptors. There is no program-descriptor setter in that dependency; use
whole-stream `Remux` when existing program-level metadata must be retained.
Reserved/duplicate PIDs, unsupported stream types, oversized PMTs and malformed
descriptor lists are rejected before writing.

`Write(Packet)` accepts PES and clock events in a caller-established output
schedule. Provide explicit stream IDs and PTS/DTS in 90 kHz ticks; continuation
PES fragments may omit timestamps after the first media PTS. Provide PCR in
27 MHz ticks on the configured PCR PID, either with a PES or as an adaptation-only
clock event. PCR must be nondecreasing, with at most 100 ms between supplied
samples. The caller owns interleaving, clock placement and pacing within large
PES units; this adapter is not a constant-bitrate scheduler or decoder/VBV model.
It never derives PCR from a presentation timestamp, rounds per-frame timing,
re-encodes essence, or manufactures video headers. Negative/unwrapped timestamps
are reduced modulo the wire clock only during serialization.

The writer incrementally validates MPEG-2 GOPs and MP2 frames across PES
boundaries. A standalone video start must be structurally safe. `Close()` must
succeed before the output is considered complete; a video tail needs a verified
boundary, normally an existing sequence end. Unsafe/unknown starts and incomplete
tails return errors, potentially after earlier output was written. PES CRC chains
and scrambling are rejected for deliberate muxing. `BytesWritten()` includes
partial writes; short writes become `io.ErrShortWrite`.

For copying a complete independent GOP from a seekable elementary source,
`WriteGOP` reuses `mpeg2.CopyGOP` to verify the actual source boundaries and safety.
This also permits an existing final GOP boundary without adding a sequence end:

```go
package example

import (
 "context"
 "io"

 "github.com/archeopternix/gompeg/mpeg2"
 "github.com/archeopternix/gompeg/mpegts"
)

// The caller supplies the actual timestamps and PCR for its output schedule.
func MuxIndependentGOP(ctx context.Context, dst io.Writer, src io.ReaderAt,
 g mpeg2.GOP, pts90k, dts90k, pcr27MHz int64) error {
 w, err := mpegts.NewWriter(ctx, dst, mpegts.WriterConfig{
  Streams: []mpegts.Stream{{PID: 0x101, StreamType: 0x02}},
  PCRPID: 0x101,
 })
 if err != nil { return err }
 defer w.Close()
 if err = w.WriteGOP(src, g, mpegts.Packet{
  PID: 0x101, StreamID: 0xe0,
  PTS90k: &pts90k, DTS90k: &dts90k, PCR27MHz: &pcr27MHz,
 }); err != nil { return err }
 return w.Close()
}
```

`WriteGOP` retains at most 16 MiB of compressed data, validates against the
unchanged source, and ignores the caller's safety claims. An ordinary later
`Write` invalidates the final-boundary proof. This is a structural copy guarantee
for supported syntax, with the same slice-integrity limits as `mpeg2.CopyGOP`.
It does not implement arbitrary HDV scene selection or audio alignment.

Transport unit accumulation is capped at 16 MiB per PES PID and 64 KiB per PSI
PID, with at most 32 declared streams and 36 distinct observed PIDs per reader.
Buffers use the dependency's bounded pool classes; aggregate memory can therefore
approach these per-PID limits multiplied by the PID count. Elementary validation
retains bounded parser buffers and GOP metadata. There is no file-sized buffer
or unbounded event queue. Retaining returned data adds caller-owned memory.

Readers, elementary readers and writers must be closed. They do not close input
or output, and writers do not flush caller-provided buffering. Context cancellation
is checked between reads/writes; it cannot interrupt a blocked caller-owned I/O
operation. Callers must provide deadlines or close their own blocked I/O.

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

Phase 3 manual acceptance used the public
[`audiotest.mp2` sample](https://samples.ffmpeg.org/archive/audio/mp2/mp3++mp2++audiotest.mp2).
The downloaded 524,288-byte file ends in a truncated frame; traversal reported
`io.ErrUnexpectedEOF` for that frame at offset 524,160 rather than clean EOF.
For the successful copy run, its first 910 complete frames were explicitly
selected into a 524,160-byte elementary-stream file. That selection is 192 kbit/s,
48 kHz stereo, with 1,048,320 samples per channel (duration 1048320/48000 seconds).
The README copy function reproduced the selection byte-for-byte (`fc /B`: no
differences). The original downloaded sample was not changed, and samples are
not included in the module.

Manual writer calls also confirmed zero bytes written for truncated frame data,
extra bytes, inconsistent metadata, Layer III, MPEG-2 and free-format headers.
Container/mid-frame input was rejected at offset zero. These runs did not verify
real CRC-protected frames, padding/bitrate/channel changes, all legal sample rates
or decoder conformance; those remain validation gaps, not verified coverage.

Header syntax follows [ITU-T H.262](https://www.itu.int/rec/T-REC-H.262), clauses
6.2 and 6.3. The phase scope and later work are described in
[the implementation specification](gompeg_codex_specification.md).

Phase 4 manual acceptance muxed ten existing 48 kHz MP2 frames into twenty PES
fragments (splitting each frame at byte 200), plus ten private PES units and twenty
PCR samples, including adaptation-only PCR. Extraction returned ten frames and
5,760 unchanged audio bytes; PTS crossed `2^33` and remained continuous in the
reader. ES descriptors and private payload hashes were retained. Whole-stream
remux reproduced all 13,536 transport bytes with identical SHA-256 hashes.
Manual calls also confirmed continuity-gap rejection before output, an
unexpected-EOF error for a partial TS packet, early-close/cancellation cleanup,
and `io.ErrShortWrite` with the exact 13-byte partial-output count. Wrapping the
same TS packets in 192/204-byte periods retained the extracted payload hashes;
this checks detection, not real M2TS arrival timing or Reed-Solomon parity.

The previously verified first GOP of `detect.m2v` (79,989 bytes, 18 pictures) was
also muxed with `WriteGOP`, with PTS/DTS and PCR, then demuxed with the original
payload hash. Whole-stream remux retained the resulting 82,156 bytes. No sequence
end was synthesized; the demuxer honestly flags its final unbounded PES at EOF.
These are manual invocations using existing compressed samples, not automated
test cases or camera-native HDV validation. Phase 4's representative camera-native
`.m2t` acceptance run remains outstanding. Broader PAL/NTSC audio synchronization,
camera metadata semantics and multi-gigabyte validation remain phase 5 work.

Licensed under the [MIT License](LICENSE).
