# gompeg — Codex Implementation Specification

**Version:** 1.0  
**Date:** 2026-11-16  
**Target:** Go 1.27, pure Go, reusable module  
**Purpose:** Lossless MPEG-2 video and MPEG-1 Layer II (MP2) audio inspection, reading, writing, and stream manipulation  
**Primary consumer:** `dvsplit` (HDV scene analysis and splitting)

## 1. Decision and scope

Create a **standalone reusable Go library** named `gompeg`, in its own module/repository. This supersedes the previous proposal to keep all HDV code inside `dvsplit`.

The library processes **compressed elementary streams**, not decoded video frames or PCM samples. A writer copies or assembles already-compressed data; it is **not a video or audio encoder**. MPEG-TS is a thin optional integration based on `github.com/k-danil/go-astits/v3` rather than an independently written transport-stream stack.

### Goals

1. Read and inspect MPEG-2 video elementary streams (`.m2v`) incrementally.
2. Read and inspect MPEG-1 Layer II audio elementary streams (`.mp2`) incrementally.
3. Copy complete compressed pictures/GOPs and MP2 frames without changing payload bytes.
4. Find GOP boundaries and identify **verified** independently decodable cut points.
5. Expose exact stream offsets, picture ordering, sample counts and integer/rational timing.
6. Offer MPEG-TS demux/remux utilities for HDV via `go-astits/v3`.
7. Give `dvsplit` a small, stable importable API without embedding HDV camera metadata or CLI logic.
8. Process multi-gigabyte inputs with bounded memory and `int64` offsets.

### Non-goals for v1

- Full MPEG-2 picture decoding, motion compensation or video encoding.
- MP2 audio decoding to PCM or MP2 encoding.
- General-purpose media conversion/transcoding.
- Arbitrary frame-accurate cuts that require decoding/re-encoding.
- HDV recording date/time extraction and camera-specific metadata interpretation (belongs in `dvsplit`).
- MPEG Program Stream (`.mpg` PS) in v1; consider only after concrete demand.
- H.264/H.265, AAC, AC-3, MP3, DVD navigation, subtitles, or editing UIs.
- Broad abstract media interfaces, plugin systems or speculative format support.

**Honest limitation:** An elementary-stream reader/writer does not by itself produce standalone valid cuts from arbitrary GOP positions. The caller must use verified independent access points and, for TS, handle PES/timestamps and audio alignment.

## 2. Constraints and development standards

- Go 1.27; portable Windows/Linux/macOS.
- `CGO_ENABLED=0` must work.
- No external executable, FFmpeg, subprocess, or network service.
- Go standard library for `mpeg2` and `mp2` packages.
- Only external runtime module permitted in v1: `github.com/k-danil/go-astits/v3` for `mpegts`, including its transitive pure-Go dependencies.
- Pin a vetted `go-astits/v3` release in `go.mod` and commit `go.sum` (do not rely on `@latest` in reproducible builds).
- Prefer concrete types and small functions; interfaces only at meaningful I/O boundaries (`io.Reader`, `io.Writer`, `io.ReaderAt`, `io.Seeker`).
- No DI framework, reflection, global mutable state, or needless wrappers around the external library.
- No unrelated refactoring and no automated test cases unless explicitly requested by the repository owner.
- Never silently discard, synthesize, or re-encode source audio/video.
- Every unsupported syntax or unsafe cut must return a clear error.
- Respect `AGENTS.md` if the repository already contains one.

## 3. Package layout

```text
gompeg/
├── go.mod
├── mpeg2/
│   ├── reader.go       # elementary stream iteration
│   ├── headers.go      # sequence, extensions, GOP, picture headers
│   ├── gop.go          # GOP organization and cut safety
│   └── writer.go       # exact-byte copying of complete units
├── mp2/
│   ├── reader.go       # MPEG-1 Layer II frame iteration
│   ├── header.go       # frame header validation and length
│   └── writer.go       # complete-frame copy
├── mpegts/
│   ├── reader.go       # go-astits adapter, stream discovery and PES
│   └── writer.go       # go-astits adapter, PAT/PMT, PES and timestamps
├── README.md
├── LICENSE
└── AGENTS.md
```

Keep `mpeg2` and `mp2` independent of both `mpegts` and each other. `mpegts` imports the other packages only where needed. Avoid a root `gompeg` package until it adds real value. Do not add `internal/` just for architectural decoration.

## 4. Public API design principles

- Small discoverable API: `NewReader`, `Next`, `Write`, `Copy` where meaningful.
- Use `io.EOF` for clean end-of-stream; wrap malformed input errors with byte offsets.
- Use `int64` for byte offsets, frame/picture counts and accumulated samples.
- Use explicit integer numerator/denominator for frame-rate or timebase; no floating-point timing decisions.
- Avoid returning pointers into internal buffers whose lifetime is unspecified.
- **Ownership convention:** data returned in `[]byte` is valid until the next `Next` call; use `Clone`/copy to retain it, or implement owned copies by default in v1 for safety. Choose one policy, document it and use it consistently.
- Do not expose `go-astits` types in `mpeg2` or `mp2`. The optional `mpegts` API may expose only the few transport concepts needed by callers.
- Every writer must distinguish *copying compressed input* from *encoding new samples or pictures*.

### Minimal consumer usage goal

```go
video, err := os.Open("clip.m2v")
if err != nil { return err }
defer video.Close()

r := mpeg2.NewReader(video)
for {
    pic, err := r.NextPicture()
    if errors.Is(err, io.EOF) { break }
    if err != nil { return err }
    fmt.Printf("offset=%d type=%s\n", pic.Offset, pic.Type)
}
```

This is an **API target**, not proof that the API or implementation already exists.

## 5. MPEG-2 video package: `mpeg2`

### 5.1 Supported format

MPEG-2 Video elementary streams following ISO/IEC 13818-2, initially targeting HDV Main Profile / Main Level and common HDV interlaced/progressive picture structures.

Parse at least these start codes:

| Start code | Meaning |
| --- | --- |
| `00 00 01 B3` | Sequence header |
| `00 00 01 B5` | Extension header |
| `00 00 01 B8` | GOP header |
| `00 00 01 00` | Picture header |
| `00 00 01 B2` | User data |
| `00 00 01 B7` | Sequence end |
| `00 00 01 01`…`AF` | Slice start codes (do not decode slices) |

Handle start-code prefixes crossing I/O buffer boundaries, headers crossing buffers, stuffing, and end-of-file truncation.

### 5.2 Header parsing

Parse only syntax required for inspection, correct picture organization, and cut safety:

- Horizontal/vertical size, aspect ratio, frame-rate code, bitrate, VBV values.
- Sequence extension for MPEG-2 detection, progressive sequence, chroma format, extended dimensions/bitrate and frame-rate extensions.
- GOP timecode, `closed_gop`, and `broken_link`.
- Picture temporal reference and coding type (I/P/B).
- Picture coding extension: picture structure, field/frame handling, top-field-first, repeat-first-field, progressive-frame, relevant dependency flags.
- Preserve unknown extension/user-data and all slice bytes verbatim.

Do not infer an exact frame rate from the basic sequence header alone when an extension changes it.

### 5.3 API contract

Use the following as a compact baseline; adjust names only when implementation reveals a concrete correctness issue.

```go
package mpeg2

import "io"

type PictureType uint8
const (
    PictureI PictureType = 1
    PictureP PictureType = 2
    PictureB PictureType = 3
)

type Rate struct { Num, Den int64 }

type Sequence struct {
    Width, Height int
    FrameRate     Rate
    Progressive   bool
}

type Picture struct {
    Offset            int64 // compressed elementary stream offset
    Size              int64 // full access-unit byte length
    Type              PictureType
    TemporalReference uint16
    // Additional field/frame flags only if needed for correct cuts.
}

type GOP struct {
    Offset     int64
    Size       int64
    Closed     bool // raw GOP-header flag; NOT itself proof of safe splitting
    SafeStart  bool // true only after dependency/header validation
    Pictures  []Picture
}

type Reader struct { /* private */ }
func NewReader(src io.Reader) *Reader
func (r *Reader) Sequence() (Sequence, bool)
func (r *Reader) NextGOP() (GOP, error)
```

`NextGOP` must also handle a leading sequence header and streams with pictures before the first GOP header. If streaming access to pictures is needed independently, add `NextPicture` only when it can coexist cleanly with GOP iteration; do not add incompatible iteration modes to one reader.

**API design refinement required during Phase 1:** For output, a GOP descriptor with offsets is not enough to copy data from a non-seekable input. Support one of these simple paths without inventing a complex abstraction:

- Preferred for files: accept `io.ReaderAt` and expose `CopyRange(dst io.Writer, src io.ReaderAt, offset, length int64)` (or GOP `CopyTo`) with explicit bounds.
- For non-seekable streams: expose a bounded owned byte buffer per complete GOP, with a documented maximum size.

Choose and document the simpler implementation; never force the entire source file into memory.

### 5.4 Cut-safety contract

`SafeStart` is true only when a new output can decode independently starting there, with necessary sequence headers/extensions and no unresolved references to earlier GOPs. An I-picture or `closed_gop` bit alone is insufficient.

- Correctly distinguish coded order from display order; B-pictures can be reordered.
- Handle open GOPs conservatively.
- Account for interlaced field pictures and paired fields.
- Preserve required sequence/GOP headers and user data.
- If safety cannot be proven from supported syntax, return **unknown/unsafe**, not `true`.
- Do not modify or manufacture MPEG-2 headers merely to declare a cut safe.

A three-state result (`safe`, `unsafe`, `unknown`) is preferable if the initial implementation cannot prove all cases. Avoid presenting a simplistic boolean as an authoritative decoder guarantee.

### 5.5 Writer contract

- Write complete, previously validated elementary-stream byte ranges to `io.Writer`.
- Provide a `CopyRange`/`CopyGOP` helper; use `io.NewSectionReader` and `io.Copy` where possible.
- Byte-for-byte preserve compressed MPEG-2 essence.
- No reconstruction of motion vectors, quantization data or pictures.
- Never split inside a picture, slice or extension header.
- Return errors for incomplete units or unsafe requested cuts.

**Scope clarity:** An elementary-stream writer is a copier/remux helper, not an MPEG-2 encoder.

## 6. MP2 package: `mp2`

### 6.1 Supported format

MPEG-1 Audio Layer II compressed frames, especially HDV 48 kHz stereo. Support legal MPEG-1 Layer II bitrates, sample rates, mono/stereo channel modes, bitrate/padding changes and optional CRC protection. Explicitly reject Layer I/III and unsupported MPEG versions in v1.

MP2 frame parsing must:

- Find valid 11-bit sync candidates and validate header fields.
- Reject reserved bitrates, sample-rate codes and invalid combinations.
- Validate frame length and next-frame continuity to reduce false positives.
- Parse bitrate, sample rate, channel mode, protection bit and padding.
- Compute exact bytes per frame using MPEG-1 Layer II rules.
- Use **1152 audio samples per MPEG-1 Layer II frame**.
- Preserve optional CRC and all compressed audio bytes unchanged.
- Handle headers that cross buffer boundaries and trailing truncated frames.

### 6.2 API contract

```go
package mp2

import "io"

type Header struct {
    Bitrate    int // bits/s
    SampleRate int // Hz
    Channels   int
    FrameSize  int // bytes including header and optional CRC
    Protected  bool
    Padding    bool
}

type Frame struct {
    Offset int64
    Header Header
    Data   []byte // complete compressed frame; ownership documented
}

type Reader struct { /* private */ }
func NewReader(src io.Reader) *Reader
func (r *Reader) NextFrame() (Frame, error)
func WriteFrame(dst io.Writer, frame Frame) (int, error)
```

Use `io.EOF` only when the stream ends cleanly. Distinguish bad sync, unsupported layer/version and truncated frame errors. For very large inputs, process one frame at a time.

### 6.3 Audio timing

The reader exposes or permits deterministic derivation of:

- `SamplesPerFrame = 1152`.
- Cumulative audio sample position (`int64`).
- Exact duration as `sampleCount/sampleRate`.
- Frame-aligned selection for lossless copy.

Do not assume an MP2 frame equals a video frame. At 48 kHz, a 1152-sample MP2 frame lasts 24 ms. Synchronization in MPEG-TS must use timestamps and actual frame boundaries.

## 7. MPEG-TS integration package: `mpegts`

### 7.1 Dependency decision

Use **`github.com/k-danil/go-astits/v3`**, not a custom transport-stream parser/muxer. The documented v3 module includes `ts`, `pes`, `psi`, `demux`, `mux`, and `tsio`. The library is pure Go and supports TS packet parsing, PES/PSI handling and TS writing. The v3 API is not interchangeable with the upstream `asticode/go-astits` API.

Check the pinned version's actual symbols before coding. The v3 release documented on 2026-11-16 is `v3.1.3` on pkg.go.dev; newer tags should be evaluated, not adopted automatically.

### 7.2 Reader responsibilities

- Read MPEG-TS and discover PAT/PMT, video, audio and private-data PIDs.
- Support valid 188-byte TS; use library autodetection for 192/204-byte packets, but do not promise round-trip support for them until validated.
- Obtain PES payloads, PCR and PTS/DTS as available.
- Preserve stream IDs, PIDs, descriptors and private-stream payloads needed for later remux.
- Expose elementary payload data and associated timestamps to `mpeg2`, `mp2` and consumers.
- Handle PTS/DTS wraparound and continuity/discontinuity indicators.
- Correctly manage `go-astits` demux data ownership and `Close()` discipline.
- Do not assume every PES starts at a picture boundary or contains exactly one picture/audio frame; elementary units can cross PES boundaries.

### 7.3 Writer responsibilities

- Use `go-astits/v3/mux` to create valid PAT/PMT, packetize PES and write transport packets.
- Preserve MPEG-2 video and MP2 audio compressed data without transcoding.
- Preserve selected private PIDs/metadata needed for HDV when possible.
- Select an appropriate PCR PID and emit valid PCR/PTS/DTS timing.
- Ensure TS continuity counters and stream descriptors remain coherent.
- Do not lose audio/video sync by rounding per frame: accumulate timestamps rationally or in integer ticks.
- Reject PES and cuts that would leave incomplete frames or unknown cross-boundary dependencies.

`mux.New(ctx, writer)`, `AddElementaryStream`, `SetPCRPID`, `WriteTables`, `WriteData`, and `WritePacket` are documented in the v3 package. Prefer `WriteData` for deliberate PES remuxing and use raw packet passthrough only when consistent with the output's PAT/PMT, continuity and timing requirements.

### 7.4 Public adapter API

Keep the public API small and transport-focused. A suggested contract:

```go
package mpegts

import (
    "context"
    "io"
)

type Stream struct {
    PID        uint16
    StreamType uint8
}

type Packet struct {
    PID     uint16
    Data    []byte // reassembled PES elementary payload
    PTS90k  *int64
    DTS90k  *int64
    // Timestamp values may require an epoch/unwrapped representation.
}

type Reader struct { /* private */ }
func NewReader(ctx context.Context, src io.Reader) (*Reader, error)
func (r *Reader) Streams() []Stream
func (r *Reader) Next() (Packet, error)
func (r *Reader) Close() error
```

For writing, prefer one `NewWriter(ctx, io.Writer, streamConfig)` constructor and `Write(Packet)` / `Close()` methods rather than exposing a large configuration framework. The final API must express PCR selection, elementary stream types and PSI descriptors where the format needs them. Do not claim the sketch alone is enough to remux arbitrary HDV files.

**Ownership and ordering:** Document when `Streams()` becomes populated (PAT/PMT may appear after reading begins); ensure the API does not assume metadata is available before any TS packets are scanned. Document borrowed vs owned packet buffers, and preserve correct media order when remuxing.

## 8. Integration contract for `dvsplit`

`gompeg` is **format infrastructure only**. `dvsplit` owns camera semantics and user-facing behavior.

| Responsibility | `gompeg` | `dvsplit` |
| --- | ---: | ---: |
| MPEG-2 sequence/picture/GOP parsing | Yes | No |
| GOP cut safety | Yes | Consume result |
| MP2 frame parsing and sample counts | Yes | Consume result |
| MPEG-TS demux/PES/timestamp handling | Yes | No |
| MPEG-TS remux/stream copy | Yes | Drive selections |
| HDV private recording date/time parser | No | Yes |
| Detect camera recording boundaries | No | Yes |
| Choose scene names/output paths | No | Yes |
| CLI / MCP | No | Yes |
| DVSD AVI support | No | Existing code |

Expected consumer flow:

1. `dvsplit` opens an HDV `.m2t` file with `mpegts`.
2. `dvsplit` discovers MPEG-2 video, MP2 audio and HDV private-data streams.
3. `gompeg/mpeg2` locates sequence/GOP/picture structures and possible independent cut points.
4. `gompeg/mp2` identifies exact audio-frame boundaries and sample counts.
5. `dvsplit` parses camera-specific recording metadata and selects requested scene boundaries.
6. `dvsplit` aligns requested boundaries to verified safe GOP boundaries and audio frames, reporting any adjustment.
7. `gompeg/mpegts` remuxes complete compressed units, preserving streams/timing/metadata.
8. `dvsplit` validates outputs and creates scene-specific filenames.

**Important:** `gompeg` must not silently decide which camera recording a GOP belongs to. This is application logic.

## 9. Error handling and safety

Provide meaningful errors for:

- Unsupported MPEG version, layer, profile or elementary stream type.
- Invalid/reserved header values.
- Malformed or truncated picture, GOP, MP2 frame or PES packet.
- Missing required sequence configuration.
- Invalid TS PSI, continuity gaps or missing timestamps when needed for remux.
- Unsafe/unknown independent cut.
- Requested split in the middle of an MP2 frame.
- Source-offset arithmetic overflow or reading beyond EOF.
- Context cancellation or write failures.

Use wrapped errors and include stream offsets/PIDs where available. Do not panic on malformed media. Bound allocations based on validated lengths and defend against corrupted headers.

Readers should continue after a recoverable TS error only under an explicit policy. Never conceal data loss as a clean output.

## 10. Performance and memory

- Stream files larger than 4 GB without reading them into memory.
- Keep memory proportional to a bounded GOP/PES buffer, not file length.
- Minimize allocations on scan-only paths.
- Use `io.ReaderAt` plus section copying for seekable elementary streams when appropriate.
- Avoid unnecessary concurrent pipelines; a sequential implementation is adequate initially.
- Report positions and durations using deterministic integer/rational math.
- Reader and writer instances need not be concurrency-safe; document this.

## 11. Implementation phases for Codex

Each phase must compile independently and have a demonstrable manual usage example. Do not introduce features from later phases prematurely.

### Phase 1 — Module and MPEG-2 headers

- Create `gompeg` module, README, MIT LICENSE, lean AGENTS.md.
- Implement MPEG-2 start-code scanning and sequence/picture/GOP header parsing.
- Cover sequence extension and picture coding extension needed for HDV.
- Surface stream offsets and elementary metadata.
- Provide a minimal library example in README (not a separate executable).

**Acceptance:** A real `.m2v` can be traversed and headers described, without decoding video.

### Phase 2 — MPEG-2 GOP iteration and safety

- Assemble pictures into GOPs, including interlaced field pairing.
- Distinguish coded order and display order.
- Recognize open/closed GOPs and necessary sequence headers.
- Expose conservative safe/unsafe/unknown cut classification.
- Implement lossless copying of complete validated ranges.

**Acceptance:** The library never claims a GOP boundary safe solely because it sees an I-picture.

### Phase 3 — MP2 reader/writer

- Parse MPEG-1 Layer II frame headers and sizes.
- Detect valid frame sequences and handle CRC presence.
- Track exact sample positions and durations.
- Implement complete compressed-frame copy.

**Acceptance:** An `.mp2` file can be iterated and copied frame-for-frame without content modification.

### Phase 4 — MPEG-TS adapter (`go-astits/v3`)

- Add and pin `go-astits/v3` dependency.
- Implement PAT/PMT/PES-based stream discovery/iteration.
- Expose PIDs, stream types, timestamps and elementary payloads.
- Handle transport-stream timestamp rollover and multi-PES access units.
- Implement muxing of MPEG-2 video, MP2 audio and relevant private streams.

**Acceptance:** A representative HDV `.m2t` can be inspected and remuxed losslessly with coherent timing and without CGO/FFmpeg.

### Phase 5 — HDV-focused validation and documentation

- Verify with actual PAL and NTSC HDV captures where available.
- Verify audio synchronization and safe GOP cut behavior.
- Verify retention of private-data packets needed for camera metadata.
- Confirm large-file bounded-memory behavior.
- Document limitations, failure modes and the `dvsplit` integration example.

**Acceptance:** Users can import `gompeg` into `dvsplit` without introducing any external executable or MPEG-2/MP2 decoder dependency.

## 12. Manual acceptance matrix (not an instruction to create tests)

| Input/case | Required result |
| --- | --- |
| Valid HDV MPEG-2 video ES | Parses sequence/pictures/GOPs |
| Progressive MPEG-2 sequence | Correct picture/frame reporting |
| Interlaced field pictures | Correct field pairing and conservative cuts |
| Open GOP | Does not claim independent cut without proof |
| Closed GOP with headers | Safe cut only if all requirements satisfied |
| Truncated picture header | Clear error and offset |
| Valid 48 kHz MP2 stereo | Correct header and 1152 samples/frame |
| MP2 bitrate or padding changes | Correct frame sizes and positions |
| MPEG-1 Layer III or unsupported version | Explicit unsupported error |
| Truncated MP2 frame | Error; no partial emitted frame |
| HDV TS with video/audio/private PID | Correct stream discovery and retention |
| PTS/DTS rollover | Correct timeline unwrapping |
| TS continuity discontinuity | Reported, not silently ignored |
| GOP-aligned TS remux | Independently playable output after validation |
| Audio frame alignment | Correct duration and sync |
| >4 GB source | Bounded memory and `int64` offsets |
| Windows with CGO disabled | Builds and runs |

### Validation rule

Run:

```powershell
$env:CGO_ENABLED = "0"
go fmt ./...
go build ./...
go vet ./...
```

Do **not** generate `*_test.go` automatically. If test implementation is explicitly authorized later, prefer small reference vectors and a limited set of representative real HDV files, with expected stream hashes and timestamps.

## 13. Definition of done

1. Separate importable `gompeg` module exists.
2. `mpeg2` provides streaming compressed bitstream header/GOP analysis.
3. `mp2` provides streaming compressed Layer II audio frame parsing and copying.
4. `mpegts` uses pinned `go-astits/v3` for TS transport work.
5. API is documented, small and practical for `dvsplit`.
6. No CGO, no FFmpeg, no external executable.
7. No audio/video decoding or encoding; compressed media is preserved.
8. GOP cut safety is conservative and uncertainty is explicit.
9. Timebases and sample counts are exact.
10. Large streams are handled with bounded memory.
11. Errors never silently produce misleading complete outputs.
12. `go build ./...` and `go vet ./...` succeed.
13. Verified features and known limitations are distinguished clearly in README.

## 14. Final instructions for Codex

Implement this project **one phase at a time**. Before writing code, check the current repository and the exact pinned `go-astits/v3` API. Avoid scaffolding code for future features, avoid introducing unrelated dependencies, and minimize exported API surface. Use existing library functionality for MPEG-TS rather than duplicating packet parsing or muxing.

Keep `mpeg2`/`mp2` elementary-stream packages independent from transport containers. Treat every compressed byte as archival material that must remain unchanged unless the caller explicitly requests a supported operation. If an independently decodable split cannot be guaranteed, report the limitation and refuse the operation rather than silently making a destructive cut.

Implement only functions with concrete immediate uses in the stated phases. Do not start building codecs, generic media registries or pluggable pipelines.

## 15. References

- `go-astits/v3` overview: <https://pkg.go.dev/github.com/k-danil/go-astits/v3>
- `go-astits/v3/mux` API: <https://pkg.go.dev/github.com/k-danil/go-astits/v3/mux>
- `go-astits/v3/demux` API: <https://pkg.go.dev/github.com/k-danil/go-astits/v3/demux>
- MPEG-2 Video: ISO/IEC 13818-2 / ITU-T H.262 (normative syntax reference)
- MPEG-1 Audio: ISO/IEC 11172-3 (Layer II frame syntax reference)

Use published standards or authoritative references for bit-accurate implementations. This specification is an implementation plan, not a substitute for normative bitstream syntax documentation.
