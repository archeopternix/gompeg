// Package mpeg2 inspects compressed MPEG-2 video elementary streams and copies
// structurally independent GOP ranges. It uses only the Go standard library
// and neither decodes nor encodes pictures. Transport and program streams must
// be demultiplexed before supplying their elementary video to this package.
//
// # Header inspection
//
// NewReader and Reader.NextHeader report start-code units in coded order.
// Sequence headers/extensions, GOP headers, picture headers and picture coding
// extensions are parsed. A coding extension is a separate event from its picture
// header. Header iteration does not pair fields or calculate display order.
//
// Supported syntax is non-scalable MPEG-2 Main/Simple profile with 4:2:0 chroma,
// including progressive sequences, interlaced frame pictures and field pictures.
// MPEG-1 video, other profiles, scalable extensions and reserved/container start
// codes return errors. Sequence quantiser matrices and picture extra information
// are consumed incrementally without retention. Only extension IDs 1 (sequence)
// and 8 (picture coding) are interpreted; other accepted extensions, user data
// and slices remain opaque source ranges. Header parsing is not full bitstream,
// slice-integrity or VBV-conformance validation.
//
// Sequence.FrameRate is unknown until HasExtension is true. BaseFrameRate is
// the basic header rate; FrameRate applies both extension factors as a reduced
// rational. A sequence header resets configuration and a sequence end clears it.
// BitRate is a signalled bound, not a measured average. GOP timecode is a label,
// not a presentation timestamp; repeated fields can affect display duration.
//
// Offsets are int64 byte positions from the first supplied byte. Header.Size
// includes the start-code prefix, code and bytes through the next prefix or EOF.
// Leading zero stuffing is skipped; stuffing between units belongs to the prior
// unit. A header range is not a complete picture or GOP. Opaque bytes can be read
// from the original io.ReaderAt using these ranges; no payload buffer is returned.
//
// # GOPs and structural cut safety
//
// NewGOPReader owns a separate header iterator. GOP.Pictures remain in coded
// order; DisplayOrder indexes them only when OrderKnown is true. Field pairs must
// be adjacent, opposite in parity, match temporal references and use compatible
// coding types. Display ordering requires a GOP origin and unique contiguous
// temporal references from zero. Gaps, wraps, duplicates and low-delay ordering
// leave it unknown. No frames or timestamps are synthesized.
//
// A GOP range includes leading sequence headers/extensions/user data and a
// terminating sequence end when present. Pictures before the first GOP header
// are returned without a manufactured header. HasSequenceHeader distinguishes
// configuration present in the range from configuration inherited from earlier
// groups. GOPReader.Sequence reports the last returned group's configuration,
// unaffected by lookahead.
//
// CutSafe establishes structural independence for supported, conforming syntax:
// a confirmed boundary, in-range sequence configuration, an intra-coded first
// frame or I/I field pair, known ordering and all possible picture references
// contained in the range. An I-picture or closed_gop bit alone is insufficient.
// The open/closed flag is preserved; reference containment decides safety.
// Leading B-pictures, an initial I/P field pair, broken_link, ambiguous ordering
// and extensions with unknown dependency semantics leave safety unknown. Display,
// quantisation and copyright extensions are preserved without payload validation.
// Missing in-range sequence configuration prevents independent copying.
//
// Complete requires an explicit next sequence/GOP boundary or sequence end,
// coding extensions, nonempty slice units and complete field pairs. It is
// separate from safety: a complete group can still depend on earlier data.
// Bare EOF leaves the final GOP incomplete/unknown because opaque slice
// truncation cannot be excluded. Even CutSafe does not verify corrupt slice
// contents, decoder conformance or playback of arbitrary camera captures.
//
// CopyGOP revalidates the actual source range and boundary before any output;
// caller-supplied safety metadata cannot authorize a cut. It preserves every
// byte and never creates sequence headers/end codes or drops pictures/fields.
// A copy may end at a verified source boundary without a sequence-end code.
// Reopening that copy reports an unknown final boundary at bare EOF, since the
// boundary proof belonged to the original source. Non-seekable inputs can be
// inspected, but copying requires caller-retained or spooled ReaderAt data.
//
// # Ownership, errors and memory
//
// Returned metadata is owned and remains valid after later reads. Readers are
// sequential, are not concurrency-safe and never close their input. Header scans
// use a 32 KiB I/O buffer and fixed metadata, even for large opaque units. GOP
// iteration additionally retains at most MaxGOPPictures metadata entries (fields
// count separately), never compressed GOP payloads. Retained results consume
// additional caller-owned memory.
//
// Empty input returns io.EOF. Parsed-header truncation wraps io.ErrUnexpectedEOF;
// malformed syntax and source errors include offsets and retain their cause.
// Errors are terminal with no resynchronization that silently discards bytes.
// io.EOF from header traversal does not prove final-picture completeness.
// CopyGOP checks bounds/overflow and requires an unchanged source and separate
// destination. I/O failures may leave partial output; its count is exact and the
// caller owns cleanup. Neither source nor destination is closed or flushed.
//
// Syntax and dependency rules follow ITU-T H.262, clauses 6.2, 6.3 and 7.6.2:
// https://www.itu.int/rec/T-REC-H.262.
package mpeg2
