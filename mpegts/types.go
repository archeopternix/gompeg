// Package mpegts inspects and copies compressed MPEG transport streams using
// go-astits/v3. It neither decodes nor encodes media. Readers and writers are
// sequential, are not concurrency-safe, and never close caller-owned I/O.
package mpegts

import (
	"bytes"
	"fmt"
	"math"
)

// Limits are deliberately finite, including on malformed non-seekable inputs.
const (
	MaxPESSize = 16 << 20
	MaxPSISize = 64 << 10
	MaxStreams = 32
)

// Stream describes a PMT entry. Descriptors contains complete tag/length/body
// records, including unknown descriptors, with no surrounding loop length.
type Stream struct {
	PID         uint16
	StreamType  uint8
	Descriptors []byte
}

// Program is an owned snapshot of a single-program PAT/PMT configuration.
type Program struct {
	TransportStreamID uint16
	Number            uint16
	PMTPID            uint16
	PCRPID            uint16
	Descriptors       []byte
	Streams           []Stream
}

// Kind distinguishes the events returned by Reader.Next.
type Kind uint8

const (
	ProgramEvent Kind = iota + 1
	PESEvent
	ClockEvent
)

// Packet is an owned event. PES data is an elementary fragment, not necessarily
// a whole picture, GOP or audio frame. Header contains a serialized PES header
// for inspection; it excludes Data. EOFUnbounded marks an unbounded video PES
// ending at EOF, whose media completeness cannot be established by transport.
//
// Clock events retain every PCR, including adaptation-only packets. Their
// offsets are TS packet starts. PES events arrive in assembly-completion order;
// FirstOffset/LastOffset describe their source span. Per-PID PES order is kept,
// but events of different kinds/PIDs are not a source-order remux schedule.
// PTS90k/DTS90k and PCR27MHz are signed, unwrapped integers. A jump of half a
// clock cycle or more is ambiguous and requires an explicit discontinuity.
type Packet struct {
	Kind                    Kind
	PID                     uint16
	FirstOffset, LastOffset int64
	Program                 *Program
	StreamID                uint8
	Data                    []byte
	Header                  []byte
	PTS90k, DTS90k          *int64
	PCR27MHz                *int64
	EOFUnbounded            bool
}

func cloneProgram(p Program) Program {
	p.Descriptors = bytes.Clone(p.Descriptors)
	p.Streams = append([]Stream(nil), p.Streams...)
	for i := range p.Streams {
		p.Streams[i].Descriptors = bytes.Clone(p.Streams[i].Descriptors)
	}
	return p
}

func sameProgram(a, b Program) bool {
	if a.TransportStreamID != b.TransportStreamID || a.Number != b.Number || a.PMTPID != b.PMTPID || a.PCRPID != b.PCRPID || !bytes.Equal(a.Descriptors, b.Descriptors) || len(a.Streams) != len(b.Streams) {
		return false
	}
	for i, s := range a.Streams {
		t := b.Streams[i]
		if s.PID != t.PID || s.StreamType != t.StreamType || !bytes.Equal(s.Descriptors, t.Descriptors) {
			return false
		}
	}
	return true
}

func supportedType(t uint8) bool { return t == 2 || t == 3 || t == 6 || t >= 0x80 }

const ptsWrap int64 = 1 << 33
const pcrWrap int64 = ptsWrap * 300

// nearest lifts raw to the epoch nearest anchor, allowing reordered PTS values.
func nearest(raw, anchor, wrap int64) (int64, error) {
	d := raw - mod(anchor, wrap)
	if d == wrap/2 || d == -wrap/2 {
		return 0, fmt.Errorf("ambiguous half-cycle timestamp jump")
	}
	if d > wrap/2 {
		d -= wrap
	}
	if d < -wrap/2 {
		d += wrap
	}
	if d > 0 && anchor > math.MaxInt64-d || d < 0 && anchor < math.MinInt64-d {
		return 0, fmt.Errorf("timestamp overflow")
	}
	return anchor + d, nil
}

func mod(v, n int64) int64 {
	v %= n
	if v < 0 {
		v += n
	}
	return v
}
