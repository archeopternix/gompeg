// Package avi reads and writes DV25 AVI Type-1 and Type-2 files using the Go
// standard library and gompeg/dv. It supports classic AVI and OpenDML RIFF/AVIX,
// copies native DV and separate PCM bytes, and neither decodes nor encodes media.
// Other AVI codecs, DVHD/DVSL, compressed separate audio and repair are unsupported.
//
// # Reading and ownership
//
// NewReader accepts a stable io.ReaderAt and explicit source size. It reads the
// initial headers through the first movi list, then Next traverses media in source
// order using int64 offsets. Non-seekable sources are unsupported. All returned
// headers, streams, packet bytes and inspection snapshots are owned and remain
// valid across subsequent calls. Header snapshots can acquire trailing INFO
// metadata as traversal progresses; preflight to EOF before taking a complete
// preservation configuration. Close never closes the source or completes an
// abandoned scan. Instances are sequential and not concurrency-safe.
//
// Packets contain complete 120000-byte NTSC or 144000-byte PAL DV25 frames, or
// PCM spans of at most MaxPacketSize bytes aligned to complete sample blocks.
// Position and Duration use the stream's exact Scale/Rate timebase: one unit per
// DV frame or per PCM sample instant per channel. PCM chunks can span several
// returned packets. Offset points to the first payload byte of that span; a
// packet is not an entire AVI chunk descriptor. AVI times are not TS clock ticks.
//
// DV frames receive complete DIF identifier, system and supported VAUX source
// checks. A first frame can lack source confirmation; at least one matching VAUX
// source pack must appear before clean EOF. Profiles cannot change. Header
// dimensions and frame rate must agree with the observed DV profile. Type-1
// stores native interleaved DV in one iavs stream. Type-2 stores native DV in a
// vids stream plus separate auds streams; embedded DV audio is never removed.
//
// Inspection.Complete becomes true only after successful EOF and final checks.
// Observed counts come from traversal, not optional indexes or declared lengths.
// Main/video declared-count disagreements are diagnostic. Separate PCM sample
// totals must match their declared lengths. A difference of at least one sample
// from video duration produces a pcm_duration diagnostic for that stream.
// Differences over one video frame are fatal. Missing VAUX confirmation,
// malformed boundaries, incomplete frames, unsupported media and contradictory
// formats are terminal errors. Truncation wraps io.ErrUnexpectedEOF and source
// failures retain their cause. Earlier valid packets do not prove a valid tail.
//
// # Indexes and ancillary data
//
// Optional idx1 and supported OpenDML standard/superindexes are checked at EOF.
// References must match real chunks found by RIFF traversal, not header-shaped
// bytes inside payload. Legacy absolute/movi-relative conventions and checked
// zero-sized 7Fxx standard-index markers are recognized. Unsupported field/data
// index layouts and malformed references are advisory diagnostics; media traversal
// remains authoritative. Source I/O errors and cancellation remain fatal.
//
// Inspection.IndexStatus distinguishes absent, valid, invalid and unverified
// indexes. Valid describes supported references/durations, not complete random-
// access coverage or a decoder guarantee. Verification budget or descriptor-cap
// exhaustion yields unverified status, never valid. Inspection.Complete can be
// true with advisory index diagnostics; applications doing output readback should
// separately require the index status and diagnostics they expect.
//
// Accepted complete avih/strh/strf payloads and scoped INFO, strn, strd and vprp
// metadata are retained. Unknown ancillary chunks/lists are skipped with bounded
// ancillary_omitted diagnostics. JUNK and PAD are skipped. Unsupported media
// chunks cause errors. Applications must inspect diagnostics when metadata
// preservation matters. A rewritten AVI preserves configured media and recognized
// metadata; it does not preserve unknown chunks, original grouping, padding,
// header/index bytes or whole-file identity. Ancillary layout can be reordered.
//
// # Writing and timing
//
// ValidateWriterConfig checks the header and container mode without destination
// I/O. Use the reader's final Header snapshot when preflighting a rewrite.
// NewWriter validates and copies WriterConfig before writing. Its io.WriteSeeker
// must be empty and positioned at zero; existing output is never truncated.
// Write validates the complete DV frame or PCM block alignment, configured stream
// and supplied Duration before writing that packet. Offset and Position are
// descriptive; output positions/counts are derived from written media. Do not
// mutate packet bytes during Write. Input and output must not overlap.
//
// Classic writes one bounded RIFF. OpenDML reserves superindex slots and writes
// bounded RIFF/AVIX segments. Auto reserves header space as JUNK and promotes to
// OpenDML if the byte or index-entry limit requires another segment. Finished
// segment indexes are written and their superindex slots patched immediately;
// no recording-wide packet/segment table is retained. The first RIFF must include
// video before rollover. Capacity and 32-bit serialized length overflows fail.
//
// Close finishes indexes, patches sizes/counts and verifies that every stream
// contains media, DV has source confirmation and separate audio durations agree
// to within one video frame. Nonzero stream starts/preroll are unsupported for
// writing. Close must succeed before output is structurally complete; it is
// idempotent and retains terminal errors. Failure can follow earlier output and
// leaves cleanup to the caller. BytesWritten includes physical patches/partial
// writes; Size is the logical extent. Neither is a completion flag. Short writes
// become io.ErrShortWrite and failed seeks/writes preserve their cause.
//
// PCMRange maps selected frame intervals to sample intervals using checked
// integer arithmetic. Source totals must be successfully inspected. Shared
// boundaries follow nominal video timing. Only the final interval absorbs
// any endpoint discrepancy, preserving all samples without resampling.
// This assumes a common start and cannot locate gaps in the recording.
// PCMRange neither proves source identity nor authorizes a cut from
// arbitrary counts supplied by a caller.
//
// # Memory, lifetime and limits
//
// Header/ancillary retention is limited to MaxHeaderBytes, including per-chunk
// bookkeeping charges. There are at most MaxStreams streams, MaxDepth nested
// lists and MaxSegments RIFFs/movi ranges. Readers retain at most MaxIndexChunks
// index descriptors, MaxIndexEntries reference entries per verification batch,
// and MaxDiagnostics diagnostic details; additional diagnostics are counted.
// Auxiliary index reads are capped at MaxIndexReadBytes and MaxIndexReads.
// Writers retain at most MaxIndexEntries records for one segment of at most
// MaxSegmentSize bytes, plus fixed per-stream state and reserved on-disk slots.
//
// On a 64-bit build, the reader's full-cap descriptor/reference arrays together
// hold about 5 MiB before slice growth, index-result map overhead and headers;
// a full writer record buffer holds about 1.5 MiB. Working storage is independent
// of recording length within the fixed caps. Returned snapshots/retained packets
// and Go allocator/GC overhead are additional. Limits are not a process RSS cap.
//
// Readers/writers never close caller I/O; writers never flush or sync it. Context
// cancellation is checked between I/O and bounded processing operations, but
// cannot interrupt blocked caller-owned I/O. Applications provide interruption,
// stable sources, source-alias protection, temporary output, readback hashes and
// publication. Successful Close is not independent readback or playback testing.
// Compressed picture/audio integrity, CRCs and perceptual synchronization are
// outside structural validation. Real capture interoperability is not implied.
//
// Format references: Microsoft's AVI RIFF and DV-in-AVI descriptions,
// https://learn.microsoft.com/en-us/windows/win32/directshow/avi-riff-file-reference
// and https://learn.microsoft.com/en-us/windows/win32/directshow/dv-data-in-the-avi-file-format,
// and OpenDML AVI File Format Extensions 1.02, sections 2, 3 and 5,
// https://www.jmcgowan.com/odmlff2.pdf.
package avi
