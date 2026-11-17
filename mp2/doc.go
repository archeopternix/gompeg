// Package mp2 inspects and copies compressed MPEG-1 Audio Layer II frames.
// It uses only the Go standard library and neither decodes audio nor encodes
// PCM. Compressed payloads and CRC values are preserved without integrity
// verification; header/length checks do not guarantee decodability.
//
// # Input and frame boundaries
//
// NewReader requires frame-aligned elementary audio. Containers, leading or
// trailing tags, junk and damaged frames are not skipped. MPEG-2/2.5 audio,
// Layers I/III, free-format bitrates, reserved header codes and illegal
// bitrate/channel combinations return explicit errors. Free format is defined
// syntax, but is unsupported here. Supported sample rates are 32, 44.1 and 48 kHz.
// The rate must stay fixed within one reader; legal indexed bitrate, channel mode,
// padding and CRC presence may vary between frames.
//
// Each frame's header determines its length, including the four-byte header,
// optional two-byte CRC, ancillary bytes and padding. Before emitting a frame,
// NextFrame checks a four-byte following header at the calculated boundary when
// present. A bad or partial following header prevents emission of the current
// frame. A valid following header with a truncated body fails on the next call;
// already emitted frames remain complete. A complete final frame at clean EOF
// is accepted without a following header. No partial frame is emitted.
//
// # Exact sample accounting
//
// Frame.Offset counts bytes from the first supplied byte. Frame.SampleOffset
// counts preceding sample instants per channel. Each mono or stereo frame adds
// SamplesPerFrame (1152), independent of its bitrate, padding and byte size.
// Byte and accumulated sample offsets use int64 with overflow checks.
//
// Exact frame start and duration in seconds are the rational values
// SampleOffset/SampleRate and SamplesPerFrame/SampleRate. These expressions
// describe fractions, not truncated Go integer division. Total samples after
// the last frame are last.SampleOffset + SamplesPerFrame. Empty input has zero
// samples and no sample rate. At 48 kHz each frame lasts 24 ms; an audio frame
// does not correspond one-to-one to a video frame. Container synchronization
// must use actual timestamps and frame boundaries, without per-frame rounding.
//
// # Copying and ownership
//
// Frame.Data and metadata are owned results, valid after later reads. Select
// whole frames with NextFrame and copy them with WriteFrame. The writer reparses
// the raw header and requires an exact frame length and matching Header metadata
// before writing. Offset and SampleOffset are descriptive and do not authorize
// arbitrary cuts. CRC, ancillary bytes and padding are copied unchanged; no CRC
// is generated and no stream-wide sample rate is enforced by the writer.
//
// Readers use a 4 KiB I/O buffer, one header lookahead and one frame allocation
// of at most 1729 bytes, independent of stream length. Retaining results uses
// additional caller-owned memory. Readers are sequential, are not concurrency-
// safe and do not close their input. Do not modify a frame during writing.
// The caller owns source/destination lifetime, buffering and non-overlap.
//
// Empty input and clean exhaustion return io.EOF. Partial headers, CRCs or frame
// bodies wrap io.ErrUnexpectedEOF. Errors are terminal, include byte offsets and
// preserve source errors. No recovery silently drops bytes. Invalid frames write
// zero bytes; I/O failures can leave a copied prefix and report the partial count.
// Short writes without an error become io.ErrShortWrite. The caller owns output
// cleanup and must check the final result before considering a copy complete.
//
// Header syntax follows ISO/IEC 11172-3. Bitrate/channel restrictions are also
// tabulated in ITU-R BR.1352-1, Tables 1 and 2:
// https://www.itu.int/dms_pubrec/itu-r/rec/br/R-REC-BR.1352-1-200112-S%21%21PDF-E.pdf.
// Sample accounting is described in ITU-R BS.1115-1, Appendix 2:
// https://www.itu.int/dms_pubrec/itu-r/rec/bs/R-REC-BS.1115-1-200504-W%21%21PDF-E.pdf.
package mp2
