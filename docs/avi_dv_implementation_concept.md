# AVI and DV implementation concept for gompeg

Status: implemented API and design, 17 November 2026. Manual validation scope is
recorded below; structural support does not imply camera/playback validation.

`gompeg` provides reusable DV25 AVI reading and writing through concrete
`NewReader` / `Next` and `NewWriter` / `Write` / `Close` APIs. Format knowledge
from `dvsplit` is reused with bounded library operations for traversal and
writing, independent of its file-wide packet retention and filesystem export.

This work is confined to `gompeg`. It does not modify `dvsplit`, migrate its
imports, change its CLI, or move its scene detection and file publication logic.
The implemented contracts are documented in `avi/doc.go` and `dv/doc.go`.

## Scope and guarantees

The first implementation supports:

- DV25 DVSD AVI Type-1 (`iavs`) and Type-2 (`vids` plus separate `auds`).
- PAL 720x576 at 25/1 frames per second and NTSC 720x480 at 30000/1001.
- Classic AVI and OpenDML RIFF/AVIX input and output, including files over 4 GiB.
- Complete native DV frames and sample-block-aligned PCM or extensible PCM.
- Stream ordering/configuration and recognized INFO, strn, strd and vprp metadata.
- Sequential media traversal independent of optional indexes, with explicit
  diagnostics for absent, invalid or unverified indexes.

DV payloads include their embedded audio and metadata. Type-2 separate audio is
additional source data and must also be preserved. Neither form is converted
into the other. Headers, indexes, chunk grouping and padding can change in the
output; media payload bytes cannot. Copying PCM requires no audio decoding.

Other AVI codecs, DVHD/DVSL, compressed separate audio, repair, transcoding,
generic media registries and a shared root-package media interface are outside
this implementation. Unsupported media streams or media chunks cause errors.
Unknown optional ancillary chunks are reported as outside the preservation
contract; JUNK and source padding can be omitted. There is no whole-file byte
identity guarantee for rewritten AVI.

Full DIF identifier checks establish supported structure, not the integrity of
compressed picture/audio contents or a decoder/playback guarantee. The MPEG-2
GOP safety classification is not reused for DV.

## Package boundaries

| Package | Responsibility |
| --- | --- |
| `gompeg/dv` | DV25 frame size, system/profile discovery, DIF identifiers and standard VAUX source confirmation |
| `gompeg/avi` | RIFF/AVIX, stream headers, packet iteration, indexes, PCM timing, AVI muxing and finalization |
| Existing `mpeg2`, `mp2`, `mpegts` | Existing functionality and APIs remain independent of the additions |
| Application code | Recording-date interpretation, year windows, metadata precedence, scene selection, naming, output verification and publication |

`dv` uses only the standard library and imports no container package. `avi` uses
the standard library and `gompeg/dv`. Neither package depends on `go-astits`,
FFmpeg, CGO or another executable. No new module dependency is required.

Package layout:

```text
dv/
    doc.go          supported syntax and structural limits
    frame.go        profile discovery and complete-frame validation
avi/
    doc.go          ownership, timing, preservation and lifecycle contracts
    types.go        headers, streams, packets, diagnostics and fixed limits
    riff.go         checked chunk traversal and padding arithmetic
    reader.go       incremental traversal and final inspection
    index.go        bounded legacy/OpenDML index validation
    pcm.go          format validation and exact sample boundaries
    writer.go       packet writing, stream counters and finalization
    writer_index.go segment indexes and reserved superindex slots
```

Keep helpers private unless they serve a concrete caller. No filesystem export
layer, application adapter or placeholder CLI is added to `gompeg`.

## Source reuse

The reviewed baseline is `dvsplit` commit
[`d386efe6d7c4ae8137868ac458055844e9c6e68b`](https://github.com/archeopternix/dvsplit/tree/d386efe6d7c4ae8137868ac458055844e9c6e68b).
Preserve applicable attribution when reusing code.

| Existing code | Treatment in gompeg |
| --- | --- |
| `avi.go`: chunk bounds, padding, stream checks and index layouts | Adapt into an incremental reader with bounded retained descriptors |
| `dv.go`: DV header/profile, DIF IDs and VAUX source validation | Extract structural parts into `dv`; leave recording metadata interpretation in the application |
| `aviwrite.go`: PCM validation, boundary rounding and RIFF/index serialization | Reuse arithmetic and format rules in the new writer |
| `packetRefs`, `OutputPlan.packets`, `packetOffsets` and complete segment arrays | Replace with bounded traversal, one-segment index state and scalar counters |
| `Open`, path-based `Summary`, `CheckDestination`, `Export` and publication | Keep outside the library |
| Recording metadata diagnostics, date/time formatting and scene detection | Keep outside this extraction |

The existing source callback can run before whole-source validation finishes.
The new iterator makes that distinction explicit: emitted packets have local
structural validation, while source-wide confirmation requires successful EOF.

## Public API

### DV structure

```go
package dv

type Rate struct { Num, Den int64 }

type Profile struct {
    System        string
    Width, Height int
    FrameSize     int
    FrameRate     Rate
}

type Info struct {
    Profile         Profile
    SourceConfirmed bool
}

func InspectFrame(data []byte) (Info, error)
```

`InspectFrame` requires exactly one 120000-byte NTSC or 144000-byte PAL frame.
It checks every DIF block identifier, sequence/system consistency and the
supported VAUX source fields. A missing source pack leaves `SourceConfirmed`
false; a present contradictory or unsupported source pack returns an error.
This preserves the ability to discover a supported source profile after the
first frame. Returned values contain no borrowed buffers.

Recording date/time packs remain unchanged in the supplied frame. No year-window
or timezone policy is needed for structural validation. A raw-DV reader/writer
can be considered separately when a caller needs one; AVI needs only this helper.

### AVI headers and packets

```go
package avi

type FourCC [4]byte

type MetadataChunk struct {
    ID   FourCC
    Data []byte
}

type Stream struct {
    Kind, Handler  FourCC
    Scale, Rate    uint32
    Header, Format []byte
    Metadata       []MetadataChunk
}

type Header struct {
    Main     []byte
    Streams  []Stream
    Metadata []MetadataChunk
}

type Packet struct {
    Stream   int
    Offset   int64
    Position int64
    Duration int64
    Data     []byte
}
```

`Header` preserves complete accepted main/stream header and format payloads,
including supported trailing data. Parsed fields must agree with those payloads.
Header lengths/counts describe the input and are regenerated for output. INFO
metadata includes its list type in `Data`; outer chunk headers and padding are
handled by the muxer. Each metadata chunk stays in its documented header scope.

`Packet.Offset` identifies its first source payload byte, excluding the AVI
chunk header. `Position` and `Duration` use the stream's exact timebase
`Scale/Rate` seconds. One DV packet contains one complete frame and has duration
one. PCM packets contain complete sample blocks; one block advances one sample
instant per channel. Large PCM chunks are returned in bounded, block-aligned
spans in source order, with contiguous offsets and positions.

Rewriting can therefore change audio chunk boundaries while preserving the
concatenated audio bytes and sample counts. Packet order across streams follows
source media traversal. AVI timing is not converted to MPEG-TS 90 kHz ticks.

### AVI reader

```go
func NewReader(ctx context.Context, src io.ReaderAt, size int64) (*Reader, error)
func (r *Reader) Header() Header
func (r *Reader) Streams() []Stream
func (r *Reader) Next() (Packet, error)
func (r *Reader) Inspection() Inspection
func (r *Reader) Close() error
```

The constructor validates arguments and reads bounded initial headers through
the first media list. It does not traverse the entire recording. Header and
stream snapshots are available after construction. `ReaderAt` and an explicit
size support checked random-access index verification without requiring a path
or taking ownership of a file handle. Non-seekable AVI input is deferred.

`Next` validates each emitted DV frame or PCM span and returns owned bytes.
Header, stream and inspection snapshots are also owned and survive later calls.
Complete frames with a consistent DSF/size-derived profile may precede VAUX
confirmation. Subsequent profile changes fail; at least one matching source pack
must be observed before successful EOF confirms a supported DV25 recording.

`Inspection` reports observed frame/sample totals, DV source confirmation,
index status and bounded diagnostics. Its `Complete` field becomes true only
after `Next` reaches clean EOF and source-wide validation finishes. Declared
lengths are not treated as observed totals. Earlier packets remain valid results
if later input fails, but do not establish a complete valid recording.

Missing or malformed optional indexes produce diagnostics and sequential media
traversal remains authoritative. Broken RIFF bounds, truncated media, unsupported
formats, profile contradictions and inconsistent PCM structure are terminal
errors with offsets/stream identifiers. Preserve source error causes and wrap
truncation with `io.ErrUnexpectedEOF`. Do not silently resynchronize.

### AVI writer

```go
type ContainerMode uint8
const (
    Auto ContainerMode = iota
    Classic
    OpenDML
)

type WriterConfig struct {
    Header Header
    Mode   ContainerMode
}

func NewWriter(ctx context.Context, dst io.WriteSeeker, config WriterConfig) (*Writer, error)
func (w *Writer) Write(packet Packet) error
func (w *Writer) BytesWritten() int64
func (w *Writer) Size() int64
func (w *Writer) Close() error
```

Require an empty destination positioned at zero; verify that condition through
seeking before writing. The library never truncates an existing destination.
Validate and copy configuration at construction. The first `Write` begins the
output. Source offsets and positions are descriptive; output positions are
derived from written media. Supplied duration must match the frame/sample count
derived from `Data`. Validate the configured stream, DV structure and PCM block
alignment before writing that packet.

`Close` finishes the last segment, indexes, lengths and source-profile/timing
checks. Successful `Close` is required for a structurally complete output. It is
idempotent, retains a terminal error and never reports a failed output as complete.
An invalid later packet or a finalization failure can follow already-written
bytes. Short writes become `io.ErrShortWrite`; errors retain their cause and
logical output offset.

`BytesWritten` counts successful physical writes, including partial writes and
header patches. `Size` reports the logical output extent, which can be smaller
than that count. Neither metric establishes completion before successful `Close`.

The seekable destination is an intentional AVI-specific requirement within the
existing reader/writer pattern. Supporting plain `io.Writer` would need separate
precomputed layout or caller-managed spooling and is deferred.

## Bounded traversal and indexes

Use `int64` positions and checked arithmetic before reads, seeks, allocation or
narrowing to RIFF's 32-bit fields. Fixed internal limits provide the initial
resource policy; avoid an open-ended limits configuration API.

| Resource | Initial limit and overflow behavior |
| --- | --- |
| Streams | 32; reject larger configurations |
| LIST nesting | 32; reject deeper structure |
| Media packet allocation | 1 MiB; split PCM at block boundaries and require whole DV frames |
| Retained header/ancillary payloads | 4 MiB aggregate; reject excess before allocation |
| RIFF/AVIX segments and retained movi ranges | 1024 each; reject excess |
| Retained index-chunk descriptors | 65536; report optional index validation as incomplete on excess |
| Index-entry processing batch | 65536 entries; read larger accepted indexes in batches |
| Writer index records | 65536 per segment; finish the segment before exceeding the cap |
| Writer RIFF segment size | At most 1 GiB, including headers, padding and indexes |
| Diagnostic details | 256; retain a checked suppressed-diagnostic count thereafter |

Cap auxiliary index verification at 1 GiB of additional reads and 2^24 read
operations per reader. Charge repeated verification traversals against both
budgets. Exhaustion marks the affected optional index unverified with a resource
diagnostic; it must not be reported usable. Media traversal continues under its
own structural limits. Invalid media is never downgraded to an index warning.

The reader retains capped header data, segment/index descriptors, counters and
one owned packet. It never retains one entry per media packet. Caller-retained
packets consume additional caller-owned memory. Document the resulting aggregate
bound, including descriptor and batch storage, once concrete types are implemented.

Check legacy absolute/movi-relative offsets, supported OpenDML standard and
superindexes, stream IDs, sizes and sample durations. Preserve checked handling
of the reviewed zero-sized `7Fxx` index marker. A reference must identify a real
traversed chunk; matching header-shaped bytes inside payload data is insufficient.
Validate references in bounded batches against lightweight RIFF re-traversal,
without retaining all packet offsets. Reject unsupported index nesting/layouts
as optional-index diagnostics. Never follow arbitrary recursive index chains.

Index validation can require extra source passes. That cost is explicit and
bounded by its verification budgets. Source media counts and order come from
the primary traversal regardless of index availability.

## Writer layout and finalization

Keep only current-segment index records and per-stream counters in memory.
Finish a segment when the next packet plus required indexes/padding would exceed
the byte or entry limit. A packet too large to fit a legal segment fails before
that packet is written. Every size calculation includes reserved header space.

In OpenDML mode, reserve a fixed number of superindex slots for each stream in
the first RIFF header. On segment completion:

1. Write each stream's standard index from the bounded current-segment records.
2. Write the supported legacy index for the first RIFF.
3. Patch RIFF/movi sizes and the corresponding superindex slots through seeking.
4. Discard current-segment records and continue with the next AVIX segment.

Retain slot counts and header offsets, not an array describing every completed
segment. Unused reserved slots are zeroed and excluded from entries-in-use counts.
Reject capacity exhaustion and every unrepresentable stream length/duration.
File offsets remain `int64` even when serialized fields are 32-bit.

`Classic` allows one segment and fails when its bounds would be exceeded.
`OpenDML` writes its reserved structures from the start. `Auto` reserves space
as valid JUNK chunks, finishes as classic AVI when one segment suffices, and
activates the reserved OpenDML structures before opening a second segment.
Promotion changes header fields in place and never shifts already-written media.
The index-entry cap can cause promotion before the byte-size cap is reached.
Reserved layouts and patch locations follow OpenDML 1.02. Both retained-classic
and promoted-OpenDML outputs require readback during acceptance.

Final `Close` patches stream lengths, main frame counts and OpenDML totals,
then restores the destination position to its logical end. Count/size verification
uses written scalar totals and index records before they are discarded. Any
failed seek or patch leaves the writer terminal; no repair or successful close
is implied. Flushing and syncing caller-owned output remain caller responsibilities.

## PCM timing and frame-aligned selection

Reuse the reviewed PCM/extensible-PCM checks: channels, sample rate, block align,
sample width, byte rate, subtype GUID and channel mask must be consistent. Reject
nonzero stream start/preroll for writing. Payload blocks, declared sample totals
and supported timebases must agree for a fully inspected source.

The `avi.PCMRange` helper accepts these inputs: selected start/end
frames, source frame/sample totals, sample rate and video rate/scale. It returns
an exclusive sample interval after validating all arguments. Use checked integer
arithmetic, including `math/bits` where intermediate products exceed 64 bits.

```go
func PCMRange(startFrame, endFrame, sourceFrames, sourceSamples int64,
    sampleRate, videoRate, videoScale uint32) (startSample, endSample int64, err error)
```

The supplied totals must come from successful source inspection. The helper
validates timing arithmetic; it does not establish source identity or media
integrity from caller-supplied counts.

For frame boundary `f`, the exact sample position is
`f * videoScale * sampleRate / videoRate`. Select one rounding rule for the whole
source: nearest with ties upward, otherwise floor or ceiling if that alone
preserves the validated source endpoint. Reject totals whose duration differs by
at least one sample. Use the same rule for every adjacent interval, preserving
both endpoints without lost or duplicated samples.

At writer close, every configured stream must contain media. Each separate audio
duration must differ from video by strictly less than one audio sample. Validate
that condition independently for every audio stream. This is arithmetic and
structural consistency; it does not verify perceptual synchronization or embedded
DV audio contents.

A caller requiring whole-source preflight reads to successful EOF first, derives
the selected frame/sample intervals, and makes another source pass to feed the
writer. Feed complete DV frames and precisely selected PCM spans in source order.
No global packet table or all-scenes planner is introduced. On-disk indexing,
exact preflight output-size planning and application migration can be designed
later if needed; the first API exposes the writer's actual logical extent.

## Ownership and application responsibilities

Readers and writers are sequential and not concurrency-safe. `Close` releases
internal state but never closes source or destination. A reader close does not
complete abandoned validation; a writer close finalizes output. Context
cancellation is checked at I/O and bounded processing boundaries and cannot
interrupt blocked caller-owned I/O. Callers provide deadlines or interruption.

The source must remain unchanged throughout inspection and copying. Input and
output must not overlap. Path aliases, destination conflicts, temporary files,
replacement policy, flushing/syncing, readback hashes, publication and cleanup
belong to the caller. In particular, successful writer finalization does not
mean that an output has passed an application's independent readback verification.

Keep all existing `dvsplit` code and its current guarantees intact during this
work. Its eventual adapter, scene metadata and CLI integration require a separate
request. Do not add a dependency from `gompeg` back to `dvsplit`.

## Implementation sequence

1. Implement `dv.InspectFrame` and document exactly which DIF/profile fields are
   checked. Establish PAL/NTSC frame handling and late VAUX confirmation.
2. Implement the AVI reader, bounded RIFF traversal, PCM parsing and final
   inspection. Add bounded index verification and retain explicit diagnostic
   distinctions between invalid indexes and damaged media.
3. Implement the classic writer with packet validation, bounded index records,
   finalization, exact write accounting and terminal-error behavior.
4. Add OpenDML rollover, reserved superindex patching and `Auto` promotion. Add
   `PCMRange` and validate multi-stream duration constraints without packet tables.
5. Complete manual acceptance and document supported usage and limitations in
   package comments. Add README usage only for features actually implemented.

Complete each item before expanding the next. This concept does not authorize
creating unit or integration tests. Do not add `*_test.go` files, automated
acceptance suites, fixture generators or test dependencies without an explicit
request. Manual acceptance uses disposable inspection/copy invocations and
available source media, with source files kept unchanged.

## Acceptance and validation

| Manual case | Required evidence |
| --- | --- |
| PAL and NTSC DV25, Type-1 and Type-2 | Correct profiles, frame counts and unchanged DV payload hashes |
| First frame without VAUX source pack | Per-frame structure remains inspectable; final confirmation requires a later valid source pack |
| PCM/extensible PCM, including multiple separate audio streams | Correct independent sample counts, supported format checks and unchanged audio payload hashes |
| Adjacent frame intervals | Every DV frame and selected audio sample appears exactly once across the intervals |
| Missing/corrupt optional indexes | Sequential media results retained, with accurate index diagnostics |
| Index-shaped bytes inside media | Never accepted as a traversed referenced chunk |
| Resource-limit input | Bounded allocation; explicit error or optional-index unverified status as specified |
| Classic output and Auto promotion | Correct padding, counts, sizes and indexes after readback |
| Source/output beyond 4 GiB | Correct `int64` positions and bounded library memory as logical length grows |
| Short writes, failed seeks, cancellation and truncated media | Terminal cause-preserving errors; incomplete output never reported complete |

Record which cases used real camera captures and which used repeated/virtual
streams. Previous `dvsplit` validation is background evidence, not validation of
the extracted implementation. Playback, raw DV payload integrity and real-camera
interoperability must not be claimed from structural checks or hashes alone.

For every implementation increment, run:

```powershell
$env:CGO_ENABLED = "0"
go fmt ./...
go build ./...
go vet ./...
```

Completion requires owned-buffer contracts, bounded metadata/index handling,
honest EOF/Close semantics, preserved DV/PCM bytes, usable classic/OpenDML
outputs and documented limitations. The implementation does not change `dvsplit`.

### Recorded manual validation

- A local PAL Type-1 recording with 68 frames was traversed and rewritten as
  classic AVI and explicit OpenDML. Readback reported valid indexes and identical
  SHA-256 hashes for the concatenated DV bytes.
- The public [Type-2 sample](https://samples.ffmpeg.org/V-codecs/DVSD/type2.avi)
  supplied one PAL DV frame and 1920 PCM samples. Its legacy index was diagnosed
  as invalid while media traversal completed. Rewriting preserved both payload
  hashes and produced valid indexes.
- Forty repetitions of those complete Type-2 source units were copied with PCM
  divided into sample blocks. Auto promoted on the 65536-entry limit. Readback
  retained 40 DV frames, 76800 audio samples and both expected payload hashes.
- Splitting that recording into adjacent intervals of 17 and 23 frames selected
  PCM ranges [0,32640) and [32640,76800). Both outputs passed readback; concatenated
  DV and PCM payload hashes matched the original 40-frame source.
- Repeated Type-1 source frames produced a 4309095148-byte Auto output. Readback
  retained 29920 frames, valid indexes and the expected DV hash, including source
  payload offsets beyond 4 GiB. Sampled reader heap-in-use peaked below 5 MiB.
  This is repeated-source large-file validation, not a large camera capture.
- An available NTSC Type-2 sample exposed 283 structurally inspected frames but
  failed final sample-duration consistency. Other downloaded source prefixes
  were rejected for truncated RIFF bounds. Original samples were not repaired.

- Caller-side short writes, failed finalization seeks and cancellation retained
  their causes and terminal Close errors. The short destination reported exactly
  45 physical/logical bytes, matching its actual extent.

Real-world NTSC output/playback, extensible PCM, multiple separate audio streams
and a capture with initially missing VAUX source packs remain validation gaps.
Readback and hashes do not validate decoding, payload contents or perceptual
synchronization. These were manual invocations using existing compressed media;
no unit/integration tests or media fixtures are included in the module.

## References

- [Reviewed AVI reader](https://github.com/archeopternix/dvsplit/blob/d386efe6d7c4ae8137868ac458055844e9c6e68b/internal/media/avi.go)
- [Reviewed AVI writer and PCM timing](https://github.com/archeopternix/dvsplit/blob/d386efe6d7c4ae8137868ac458055844e9c6e68b/internal/media/aviwrite.go)
- [Reviewed DV structure and metadata handling](https://github.com/archeopternix/dvsplit/blob/d386efe6d7c4ae8137868ac458055844e9c6e68b/internal/media/dv.go)
- [Microsoft AVI RIFF file reference](https://learn.microsoft.com/en-us/windows/win32/directshow/avi-riff-file-reference)
- [Microsoft DV data in AVI](https://learn.microsoft.com/en-us/windows/win32/directshow/dv-data-in-the-avi-file-format)
- [OpenDML AVI File Format Extensions 1.02](https://www.jmcgowan.com/odmlff2.pdf),
  sections 2, 3 and 5, for index and RIFF/AVIX layouts.
