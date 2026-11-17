package avi

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/archeopternix/gompeg/dv"
)

// Fixed limits bound library-owned storage, including on malformed sources.
const (
	MaxStreams        = 32
	MaxDepth          = 32
	MaxPacketSize     = 1 << 20
	MaxHeaderBytes    = 4 << 20
	MaxSegments       = 1024
	MaxIndexChunks    = 65536
	MaxIndexEntries   = 65536
	MaxSegmentSize    = 1 << 30
	MaxDiagnostics    = 256
	MaxIndexReadBytes = 1 << 30
	MaxIndexReads     = 1 << 24
)

// FourCC is a four-byte RIFF identifier. Spaces are significant.
type FourCC [4]byte

func (c FourCC) String() string { return string(c[:]) }

func cc(s string) FourCC { return FourCC([]byte(s)) }

// MetadataChunk retains an accepted ancillary payload, without outer padding.
// LIST metadata includes its four-byte INFO list type in Data.
type MetadataChunk struct {
	ID   FourCC
	Data []byte
}

// Stream is an owned header snapshot. Parsed fields must agree with the complete
// strh payload in Header. Scale/Rate is seconds per frame or PCM sample block.
type Stream struct {
	Kind, Handler  FourCC
	Scale, Rate    uint32
	Header, Format []byte
	Metadata       []MetadataChunk
}

// Header is an owned configuration snapshot. Input lengths in Main and stream
// headers are descriptive; the writer regenerates output lengths and indexes.
type Header struct {
	Main     []byte
	Streams  []Stream
	Metadata []MetadataChunk
}

// Packet contains owned media bytes, valid across subsequent reads. DV packets
// contain complete frames; PCM packets are capped, sample-aligned spans. Offset
// points to source payload, while Position and Duration use the stream timebase.
// Writers derive output positions and do not trust Offset or Position as proof.
type Packet struct {
	Stream   int
	Offset   int64
	Position int64
	Duration int64
	Data     []byte
}

// Diagnostic describes an advisory problem, including ignored optional indexes.
// Stream is -1 when the diagnostic is not stream-specific.
type Diagnostic struct {
	Code    string
	Offset  int64
	Stream  int
	Message string
}

// IndexStatus summarizes all observed optional indexes, not random-access safety.
type IndexStatus uint8

const (
	IndexAbsent IndexStatus = iota
	IndexValid
	IndexInvalid
	IndexUnverified
)

func (s IndexStatus) String() string {
	switch s {
	case IndexAbsent:
		return "absent"
	case IndexValid:
		return "valid"
	case IndexInvalid:
		return "invalid"
	case IndexUnverified:
		return "unverified"
	default:
		return fmt.Sprintf("IndexStatus(%d)", s)
	}
}

// Inspection is an owned snapshot. Complete becomes true only after successful
// EOF and source-wide checks. Samples is indexed by stream, with zero for video.
// Frame counts are observed; declared counts can differ and produce diagnostics.
type Inspection struct {
	Complete              bool
	Frames                int64
	Samples               []int64
	Profile               dv.Profile
	DVType                int
	DVConfirmed           bool
	OpenDML               bool
	IndexStatus           IndexStatus
	Diagnostics           []Diagnostic
	SuppressedDiagnostics int64
}

// ContainerMode selects output layout; Auto promotes to OpenDML on rollover.
type ContainerMode uint8

const (
	Auto ContainerMode = iota
	Classic
	OpenDML
)

// WriterConfig describes one DV25 AVI with optional separate PCM streams.
// Configuration is validated and copied before output is written.
type WriterConfig struct {
	Header Header
	Mode   ContainerMode
}

var le = binary.LittleEndian

func u32(b []byte) uint32 { return le.Uint32(b) }

func cloneMetadata(m []MetadataChunk) []MetadataChunk {
	out := append([]MetadataChunk(nil), m...)
	for i := range out {
		out[i].Data = bytes.Clone(out[i].Data)
	}
	return out
}

func cloneHeader(h Header) Header {
	h.Main = bytes.Clone(h.Main)
	h.Metadata = cloneMetadata(h.Metadata)
	h.Streams = cloneStreams(h.Streams)
	return h
}

func cloneStreams(streams []Stream) []Stream {
	streams = append([]Stream(nil), streams...)
	for i := range streams {
		s := &streams[i]
		s.Header, s.Format, s.Metadata = bytes.Clone(s.Header), bytes.Clone(s.Format), cloneMetadata(s.Metadata)
	}
	return streams
}

func packetID(stream, video int) FourCC {
	if stream == video {
		return cc(fmt.Sprintf("%02ddc", stream))
	}
	return cc(fmt.Sprintf("%02dwb", stream))
}

func streamID(id FourCC) (int, string, bool) {
	if id[0] < '0' || id[0] > '9' || id[1] < '0' || id[1] > '9' {
		return 0, "", false
	}
	return int(id[0]-'0')*10 + int(id[1]-'0'), string(id[2:]), true
}
