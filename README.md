# gompeg

Go library for inspecting and copying MPEG-2 video, MPEG-1 Layer II audio,
MPEG transport streams and DV25 AVI. Media bytes are preserved without decoding,
encoding or external executables. Requires Go 1.27; supports `CGO_ENABLED=0`.

```sh
go get github.com/archeopternix/gompeg
```

Import the packages you need:

| Package | Use |
| --- | --- |
| [`mpeg2`](https://pkg.go.dev/github.com/archeopternix/gompeg/mpeg2) | Inspect video headers/GOPs and copy structurally independent GOPs |
| [`mp2`](https://pkg.go.dev/github.com/archeopternix/gompeg/mp2) | Read and copy complete audio frames with exact sample positions |
| [`mpegts`](https://pkg.go.dev/github.com/archeopternix/gompeg/mpegts) | Discover streams, extract PES payloads, preserve whole TS files or mux supplied PES |
| [`dv`](https://pkg.go.dev/github.com/archeopternix/gompeg/dv) | Inspect complete native DV25 frame structure and profiles |
| [`avi`](https://pkg.go.dev/github.com/archeopternix/gompeg/avi) | Read and write DV25 Type-1/Type-2 classic/OpenDML AVI with separate PCM audio |

`mpeg2`, `mp2`, and `dv` use only the standard library; `avi` also imports `dv`.
`mpegts` uses the pinned pure-Go
`github.com/k-danil/go-astits/v3` dependency. Detailed API contracts are in the
package documentation and source comments.

## Read and write DV25 AVI

`avi.NewReader(ctx, src, size)` accepts a stable `io.ReaderAt`. `Next()` returns
owned DV frames or sample-aligned PCM spans. Read through clean EOF and check
`Inspection()` for complete source validation, index status and metadata
diagnostics. Take `Header()` after that pass to include trailing INFO metadata.

For a separate, empty `io.WriteSeeker` destination:

```go
w, err := avi.NewWriter(ctx, dst, avi.WriterConfig{Header: header})
if err != nil {
	return err
}
defer w.Close()

// r is a fresh reader over the unchanged source after successful preflight.
for {
	p, err := r.Next()
	if errors.Is(err, io.EOF) {
		return w.Close()
	}
	if err != nil {
		return err
	}
	if err := w.Write(p); err != nil {
		return err
	}
}
```

Import `github.com/archeopternix/gompeg/avi`, `io`, and `errors` for this snippet.
The default `Auto` mode writes classic AVI and promotes to OpenDML on rollover;
`Classic` and `OpenDML` can be selected explicitly. Successful `Close()` is
required to finalize headers and indexes. It does not close or flush `dst`.

`avi.PCMRange` maps frame selections to consistent sample boundaries after source
inspection. A PCM duration difference of one sample or more is reported as
`pcm_duration`. Up to one video frame is allowed. The final interval retains
the actual PCM endpoint. Select complete DV frames and PCM sample blocks, preserving order;
Type-2 separate audio is additional to the audio already embedded in native DV.
`dv.InspectFrame(data)` checks one complete DV frame without changing its bytes.

Only DV25 DVSD and PCM/extensible PCM are supported. Recognized metadata is
preserved; unknown ancillary chunks produce diagnostics. Copying regenerates
container structure and does not guarantee identical AVI files or playback.
See the package documentation for resource, timing and I/O requirements.

## Inspect and copy video

Supply elementary video (`.m2v`) to `mpeg2.NewGOPReader`. Use
`mpeg2.NewReader(src).NextHeader()` for individual start-code headers instead.
For transport streams (`.m2t`, `.ts`), extract the video PID first as shown below.

```go
package example

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/archeopternix/gompeg/mpeg2"
)

// src must remain unchanged; dst must be a separate destination.
func CopyFirstIndependentGOP(src *os.File, dst io.Writer) (int64, error) {
	info, err := src.Stat()
	if err != nil {
		return 0, err
	}
	r := mpeg2.NewGOPReader(io.NewSectionReader(src, 0, info.Size()))
	for {
		g, err := r.NextGOP()
		if errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("no structurally independent GOP found")
		}
		if err != nil {
			return 0, err
		}
		fmt.Printf("offset=%d bytes=%d pictures=%d safety=%s: %s\n",
			g.Offset, g.Size, len(g.Pictures), g.Safety, g.SafetyReason)
		if g.Safety == mpeg2.CutSafe {
			return mpeg2.CopyGOP(dst, src, g)
		}
	}
}
```

`CopyGOP` verifies the actual source range before writing. Unknown or unsafe cuts
are rejected. An I-picture or closed-GOP flag alone does not establish safety.
`CutSafe` describes supported structural dependencies; slice integrity and decoder
conformance are not verified. A final GOP at bare EOF is incomplete/unknown.

## Inspect and copy audio

Supply frame-aligned elementary MP2 audio (`.mp2`). The reader accepts MPEG-1
Layer II at 32, 44.1 or 48 kHz, with one fixed sample rate per reader. Tags,
containers, junk, other layers/versions and free-format bitrates are rejected.

```go
package example

import (
	"errors"
	"io"

	"github.com/archeopternix/gompeg/mp2"
)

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

`Frame.Offset` is its byte position and `Frame.SampleOffset` counts preceding
samples per channel. Each frame contributes `mp2.SamplesPerFrame` (1152).
Exact start time is the fraction `SampleOffset / SampleRate` seconds; avoid
rounding each frame. At 48 kHz a frame lasts 24 ms. CRC bytes are preserved but
CRC correctness and compressed audio integrity are not verified.

## Discover transport streams

`NewReader` starts discovery on the first `Next` call. Handle `ProgramEvent` to
obtain PIDs and descriptors; `Streams()` is initially empty.

```go
package example

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/archeopternix/gompeg/mpegts"
)

func DescribeTransport(ctx context.Context, src io.Reader) error {
	r, err := mpegts.NewReader(ctx, src)
	if err != nil {
		return err
	}
	defer r.Close()
	for {
		p, err := r.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch p.Kind {
		case mpegts.ProgramEvent:
			fmt.Printf("program=%d PCR=0x%x streams=%+v\n",
				p.Program.Number, p.Program.PCRPID, p.Program.Streams)
		case mpegts.ClockEvent:
			fmt.Printf("PID=0x%x PCR27MHz=%d\n", p.PID, *p.PCR27MHz)
		case mpegts.PESEvent:
			fmt.Printf("PID=0x%x bytes=%d EOF-unbounded=%t\n",
				p.PID, len(p.Data), p.EOFUnbounded)
			if p.PTS90k != nil {
				fmt.Printf("PTS90k=%d\n", *p.PTS90k)
			}
		}
	}
}
```

Timestamps are unwrapped integers: PTS/DTS in 90 kHz ticks and PCR in 27 MHz
ticks. PES payloads may contain fragments of pictures/audio frames. A final
`EOFUnbounded` PES has no following delimiter; media completeness is unverified.
Reader events arrive as reassembly completes and are unsuitable as a direct
writer schedule.

## Extract elementary media for a consumer

After discovering a PID, use a fresh source pass with `NewElementaryReader`.
This joins payloads across PES boundaries for the elementary parsers. For example,
a consumer such as `dvsplit` can count MP2 samples from its selected audio PID:

```go
package example

import (
	"context"
	"errors"
	"io"

	"github.com/archeopternix/gompeg/mp2"
	"github.com/archeopternix/gompeg/mpegts"
)

func AudioSamples(ctx context.Context, src io.Reader, pid uint16) (int64, error) {
	es, err := mpegts.NewElementaryReader(ctx, src, pid)
	if err != nil {
		return 0, err
	}
	defer es.Close()
	r := mp2.NewReader(es)
	var samples int64
	for {
		f, err := r.NextFrame()
		if errors.Is(err, io.EOF) {
			return samples, nil
		}
		if err != nil {
			return samples, err
		}
		samples = f.SampleOffset + mp2.SamplesPerFrame
	}
}
```

Pass the video PID's elementary reader to `mpeg2.NewGOPReader` in a separate
source pass. Elementary offsets count joined payload bytes; transport events
retain their TS spans and timestamps. Consumers own camera metadata
interpretation, scene selection, audio alignment and output scheduling.

## Preserve a whole transport stream

For an unchanged `*os.File` source and a separate destination:

```go
info, err := src.Stat()
if err != nil {
	return err
}
_, err = mpegts.Remux(ctx, dst, src, info.Size())
return err
```

`Remux` validates before writing and preserves the complete 188-byte transport,
including tables, descriptors, timing and private data. It requires a stable
single program with PCR and supported video/audio/private PES streams. It copies
the whole stream; it does not select scenes or establish independent cuts.

For deliberate muxing, use `NewWriter(ctx, dst, WriterConfig{Streams: streams,
PCRPID: pcrPID})`, then `Write(Packet)` or `WriteGOP`, and check `Close()`.
Supply explicit PTS/DTS, PCR, interleaving and pacing. `WriteGOP` copies a verified
independent GOP from a seekable elementary source. See the `mpegts` package
documentation for clock, start/end and descriptor requirements.

## Testing

The local-file reader test suite is planned and is not implemented yet. There
are currently no automated tests. Validate the existing code with:

```powershell
$env:CGO_ENABLED = "0"
go fmt ./...
go build ./...
go vet ./...
```

Once the suite is implemented, place local media in `test/` at the repository
root, including subfolders. The planned coverage includes DV25 AVI, MPEG transport
streams, MPEG-2 elementary video, raw DV and MP2 audio. Files will be read without
modifying them, with a separate result for each file. Reading checks establish
structural behavior, not decoding or playback correctness.

Run the planned suite from the repository root:

```powershell
$env:CGO_ENABLED = "0"
go test -v -count=1 -timeout 30m ./test
```

Use `-count=1` to rerun against the current local files instead of cached results.
Increase `-timeout` for a larger collection. To select a file by its subtest name:

```powershell
go test -v -count=1 -timeout 30m ./test -run 'TestReadLocalFiles/clip'
```

These `./test` commands require the suite to be implemented first.

## Operational limits

- Returned metadata and bytes are owned and remain valid across reads.
- Readers/writers are sequential and not concurrency-safe. Close transport
  readers, elementary readers and writers, including on early exit. They do not
  close caller-owned files or flush caller-provided buffers.
- Errors are terminal. Truncation, unsupported syntax and transport damage are
  reported without silent resynchronization. Copy/write failures may leave
  partial output; check returned errors and byte counts and handle cleanup.
- Processing uses bounded memory and `int64` offsets. Retained results add
  caller-owned memory. Transport buffering is limited per PID, so memory use
  also depends on stream count; exact limits are in the package documentation.
- Transport reading detects 188/192/204-byte packets; whole-stream remux supports
  188-byte packets. Program streams, multiple programs, encryption and
  discontinuity recovery are unsupported.
- Camera-native PAL/NTSC HDV playback and audiovisual synchronization have not
  been verified. Structural validation does not establish arbitrary cut safety.

Licensed under the [MIT License](LICENSE).
