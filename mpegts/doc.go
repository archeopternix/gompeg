// Package mpegts inspects and copies compressed MPEG transport streams using
// the pinned pure-Go go-astits/v3 dependency. It neither decodes nor encodes
// media and invokes no external executable. MPEG-2 video and MP2 elementary
// inspection live in independent packages; this package owns transport only.
//
// # Discovery and elementary data
//
// NewReader does not scan ahead. Streams is empty and Program returns false
// until a current PAT/PMT is read. Next returns owned ProgramEvent, PESEvent and
// ClockEvent values; all slices, descriptors, snapshots and timestamps remain
// valid after later calls. Program and Streams also return owned snapshots.
// PMT updates yield new snapshots; PAT mapping or PCR PID changes require a new
// reader at an explicit boundary. One program and single-section PAT/PMT tables
// are supported. PSI descriptors contain complete tag/length/body records.
//
// A PES payload need not start/end at a picture, GOP or audio-frame boundary.
// Packet.Data preserves elementary and private PES bytes. Packet.Header is a
// normalized serialized PES header, not the original byte sequence: stuffing
// and video-length representation can change. Remux preserves original headers.
// NewElementaryReader joins one declared PID's payloads into an io.ReadCloser
// without inserting EOF at PES boundaries. Pass it to mpeg2.NewGOPReader or
// mp2.NewReader. Use a separate source pass for each PID; other PIDs are still
// inspected for transport errors. Elementary offsets count joined payload bytes,
// while PES events retain transport spans and associated timestamps.
//
// FirstOffset/LastOffset are int64 transport packet positions. PES events arrive
// when reassembly completes, preserving order within a PID. Clock events occur
// as packets are observed, including adaptation-only PCR. A later clock may
// precede completion of an earlier PES. Reader event order is not an output
// schedule and must not be fed directly to Writer as a general remux loop.
//
// # Clocks and errors
//
// PTS90k/DTS90k use signed unwrapped 90 kHz ticks; PCR27MHz uses 27 MHz ticks.
// Media uses a shared program epoch anchored to PCR when available, with per-PID
// fallback. Nearest-epoch unwrapping requires consecutive observations to be less
// than half a 33-bit base cycle apart (about 13.26 hours); larger jumps cannot be
// resolved reliably. Reordered presentation timestamps may go backwards.
// Explicit discontinuities, backward PCR, scrambling, transport errors,
// continuity damage and malformed input are terminal errors. Source causes are
// preserved, with offsets/PIDs where available; no implicit recovery drops data.
//
// A final length-zero video PES is exposed with EOFUnbounded true: EOF supplied
// no following PES delimiter. This alone proves neither completeness nor damage.
// Bounded short PES and partial TS packets are errors. Opaque video slices, audio
// CRCs and private payloads are not integrity-validated. Structural checks do not
// establish decoder/VBV conformance, playback or audiovisual synchronization of
// arbitrary PAL/NTSC camera captures.
//
// # Whole-stream preservation
//
// Remux validates an unchanged ReaderAt source in a bounded first pass, then
// copies the entire 188-byte transport through the dependency's packet
// passthrough. It retains identifiers, tables, program/ES descriptors, PCR
// placement, PES headers, null packets, private PES and adaptation data. It
// neither selects PIDs nor rewrites timestamps. Existing timing and decode
// dependencies are preserved; no independent scene-cut guarantee is established.
//
// Validation requires a stable single program, PCR and supported media types:
// MPEG-2 video (0x02), MPEG-1 audio verified as Layer II (0x03), private PES (0x06)
// and opaque user-private types (0x80 and above). Elementary parsers run across
// PES fragments and reject parsed syntax errors, truncated MP2 frames and
// unpaired video fields. An unbounded final video PES and bare-EOF picture
// uncertainty remain source limitations. Preflight failures write zero bytes;
// copy-pass I/O failures can leave partial output with an exact byte count.
// Source and destination must not overlap; the source must remain unchanged
// through both passes and its extent must equal the supplied size.
//
// The dependency detects 188/192/204-byte input packets. Only 188-byte Remux
// output is enabled; M2TS arrival prefixes and Reed-Solomon parity are neither
// regenerated nor validated. Multiple programs, program streams, private PSI
// sections, encryption and discontinuity recovery are unsupported.
//
// # Deliberate muxing and consumer responsibilities
//
// NewWriter creates program 1, TSID 0 and PMT PID 0x1000 as fixed by the pinned
// mux API. ES descriptors are retained; program descriptors cannot be supplied.
// Use Remux when existing program-level metadata must be preserved. Invalid or
// duplicate PIDs, unsupported stream types, malformed descriptors and oversized
// PMTs fail before writing. Write accepts PES/clock events in a caller-established
// schedule, with explicit stream IDs and PTS/DTS. Continuation PES fragments may
// omit timestamps after the first media PTS.
//
// Supply PCR on the configured PID with PES or adaptation-only clock events,
// nondecreasing and at most 100 ms apart. The caller owns clock placement,
// interleaving and pacing within large PES units; Writer is not a constant-
// bitrate scheduler or decoder-buffer model. PCR is never derived from PTS.
// Integer timestamps are reduced modulo the wire clock only at serialization.
// PES CRC chaining and scrambling are rejected for deliberate muxing.
//
// Media is validated incrementally across PES fragments. A standalone video
// start must prove structural independence and its tail needs a verified boundary,
// normally an existing sequence end. WriteGOP instead revalidates one whole safe
// GOP against its unchanged ReaderAt source via mpeg2.CopyGOP, buffering at most
// MaxPESSize bytes and retaining the source-boundary proof without adding an end
// marker. Later ordinary video writes invalidate that proof. Close must succeed
// before output is complete; errors may occur after earlier bytes were written.
// BytesWritten includes partial writes; short writes become io.ErrShortWrite.
//
// Consumers such as dvsplit own camera metadata interpretation, recording/scene
// selection, filenames, audio-frame alignment and verification of their output
// schedule. This package exposes metadata bytes and conservative structural
// checks; it does not assign a GOP to a camera recording or implement arbitrary
// frame-accurate cuts. Avoid per-frame timestamp rounding when aligning audio.
//
// # Memory and lifetime
//
// PES accumulation is capped at MaxPESSize (16 MiB) per PID and PSI at MaxPSISize
// (64 KiB) per PID, with at most MaxStreams (32) declared streams and 36 observed
// PIDs. The dependency uses bounded buffer-pool classes: aggregate memory can
// approach the per-PID limits multiplied by PID count, plus owned event copies
// and elementary-parser buffers. There is no file-sized buffer or unbounded
// event queue. Retained results consume additional caller-owned memory.
//
// Readers, elementary readers and writers are sequential and not concurrency-
// safe. Close them even when abandoning work early. They never close source or
// destination and writers never flush caller-provided buffering. Context
// cancellation is checked between I/O operations; it cannot interrupt blocked
// caller-owned I/O. Supply deadlines or close that I/O when interruption is needed.
package mpegts
