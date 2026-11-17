package mpegts

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"

	"github.com/archeopternix/gompeg/mpeg2"

	"github.com/k-danil/go-astits/v3/descriptor"
	"github.com/k-danil/go-astits/v3/mux"
	"github.com/k-danil/go-astits/v3/pes"
	"github.com/k-danil/go-astits/v3/psi"
	"github.com/k-danil/go-astits/v3/ts"
)

// WriterConfig describes a deliberate single-program PES mux. go-astits v3.1.3
// generates program 1, TSID 0 and PMT PID 0x1000. It supports ES descriptors but
// no program-descriptor setter; use Remux to retain an existing whole program.
type WriterConfig struct {
	Streams []Stream
	PCRPID  uint16
}

// Writer packetizes complete PES payload fragments into 188-byte TS. Supply
// clocks and PES in an intentional output schedule, not Reader event order.
// PCR values must be provided, never inferred from PTS. Every configured media
// stream is validated incrementally across PES boundaries. The video start
// must prove structural independence and its end needs an existing sequence
// end or WriteGOP's source-boundary proof. Any failure can leave partial output;
// success requires a successful Close.
// It is a compressed-data muxer, not an encoder or arbitrary-cut API.
type Writer struct {
	ctx        context.Context
	mux        *mux.Muxer
	wire       *wireWriter
	streams    map[uint16]Stream
	validators map[uint16]*validator
	seenPTS    map[uint16]bool
	pcrPID     uint16
	clock      clockState
	err        error
	closed     bool
}

// NewWriter validates a single-program configuration without writing output.
// Supply an intentional PES/clock schedule and check Close for tail validation.
// The caller owns dst, including flushing and partial-output cleanup.
func NewWriter(ctx context.Context, dst io.Writer, config WriterConfig) (*Writer, error) {
	if ctx == nil || dst == nil {
		return nil, fmt.Errorf("mpegts: context and destination are required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(config.Streams) == 0 || len(config.Streams) > MaxStreams {
		return nil, fmt.Errorf("mpegts: need 1..%d streams", MaxStreams)
	}
	w := &Writer{ctx: ctx, streams: make(map[uint16]Stream), validators: make(map[uint16]*validator), seenPTS: make(map[uint16]bool), pcrPID: config.PCRPID, wire: &wireWriter{ctx: ctx, dst: dst, cc: make(map[uint16]uint8)}}
	w.mux = mux.New(ctx, w.wire)
	sectionSize := 13 // PMT fixed body, syntax header and CRC (section_length).
	for _, s := range config.Streams {
		if s.PID < 0x20 || s.PID >= ts.PIDNull || s.PID == 0x1000 {
			return nil, fmt.Errorf("mpegts: reserved elementary PID 0x%x", s.PID)
		}
		if _, ok := w.streams[s.PID]; ok {
			return nil, fmt.Errorf("mpegts: duplicate PID 0x%x", s.PID)
		}
		if !supportedType(s.StreamType) {
			return nil, fmt.Errorf("mpegts: unsupported stream type 0x%x on PID 0x%x", s.StreamType, s.PID)
		}
		ds, err := rawDescriptors(s.Descriptors)
		if err != nil {
			return nil, fmt.Errorf("mpegts: PID 0x%x: %w", s.PID, err)
		}
		sectionSize += 5 + len(s.Descriptors)
		if sectionSize > 1021 {
			return nil, fmt.Errorf("mpegts: PMT exceeds the supported single-section size")
		}
		if err = w.mux.AddElementaryStream(psi.ElementaryStream{ElementaryPID: s.PID, StreamType: psi.StreamType(s.StreamType), ElementaryStreamDescriptors: ds}); err != nil {
			return nil, err
		}
		s.Descriptors = bytes.Clone(s.Descriptors)
		w.streams[s.PID] = s
	}
	if _, ok := w.streams[w.pcrPID]; !ok {
		return nil, fmt.Errorf("mpegts: PCR PID must be a configured elementary PID")
	}
	w.mux.SetPCRPID(w.pcrPID)
	// Allocate suspended parsers only after all configuration is checked.
	for pid, s := range w.streams {
		if s.StreamType == 2 || s.StreamType == 3 {
			w.validators[pid] = newValidator(s.StreamType, true)
		}
	}
	return w, nil
}

func rawDescriptors(raw []byte) ([]descriptor.Descriptor, error) {
	if len(raw) > 4095 {
		return nil, fmt.Errorf("descriptor loop exceeds 4095 bytes")
	}
	var ds []descriptor.Descriptor
	for len(raw) > 0 {
		if len(raw) < 2 || int(raw[1])+2 > len(raw) {
			return nil, fmt.Errorf("truncated descriptor: %w", io.ErrUnexpectedEOF)
		}
		n := int(raw[1])
		ds = append(ds, &descriptor.Unknown{Header: descriptor.Header{Tag: descriptor.Tag(raw[0]), Length: raw[1]}, Content: bytes.Clone(raw[2 : 2+n])})
		raw = raw[2+n:]
	}
	return ds, nil
}

// Write accepts PESEvent or ClockEvent. Optional Packet.Header retains PES
// flags/extensions; timestamps come from PTS90k/DTS90k and wrap only on the wire.
// A clock can also accompany a PES on PCRPID. Table events are rejected: the
// constructor's configuration determines the output tables. BytesWritten is
// authoritative even when the underlying muxer's error count is incomplete.
func (w *Writer) Write(p Packet) error {
	if w.err != nil {
		return w.err
	}
	if w.closed || w.mux == nil {
		return fmt.Errorf("mpegts: writer is closed or uninitialized")
	}
	if err := w.ctx.Err(); err != nil {
		return w.fail(err)
	}
	if _, ok := w.streams[p.PID]; !ok {
		return w.fail(fmt.Errorf("undeclared PID 0x%x", p.PID))
	}
	if p.Kind == ClockEvent {
		if p.PCR27MHz == nil || len(p.Data) != 0 {
			return w.fail(fmt.Errorf("invalid clock event"))
		}
		if err := w.checkClock(p.PID, *p.PCR27MHz); err != nil {
			return w.fail(err)
		}
		// An adaptation-only packet repeats the last payload counter.
		packet := ts.Packet{Header: ts.PacketHeader{PID: p.PID, HasAdaptationField: true, ContinuityCounter: w.wire.cc[p.PID]}, AdaptationField: ts.PacketAdaptationField{HasPCR: true, PCR: ts.ClockReference(mod(*p.PCR27MHz, pcrWrap)), StuffingLength: 176}}
		if !w.clock.have {
			if _, err := w.mux.WriteTables(); err != nil {
				return w.fail(err)
			}
		}
		if _, err := w.mux.WritePacket(&packet); err != nil {
			return w.fail(err)
		}
		w.clock = clockState{*p.PCR27MHz, true}
		return nil
	}
	if p.Kind != PESEvent || len(p.Data) == 0 || len(p.Data) > MaxPESSize || p.EOFUnbounded {
		return w.fail(fmt.Errorf("need a complete, nonempty PES of at most %d bytes", MaxPESSize))
	}
	var af *ts.PacketAdaptationField
	if p.PCR27MHz != nil {
		if err := w.checkClock(p.PID, *p.PCR27MHz); err != nil {
			return w.fail(err)
		}
		af = &ts.PacketAdaptationField{HasPCR: true, PCR: ts.ClockReference(mod(*p.PCR27MHz, pcrWrap))}
	} else if !w.clock.have {
		return w.fail(fmt.Errorf("an explicit PCR is required before media"))
	}
	data, err := makePES(p)
	if err != nil {
		return w.fail(err)
	}
	s := w.streams[p.PID]
	if s.StreamType == 2 && (p.StreamID < 0xe0 || p.StreamID > 0xef) || s.StreamType == 3 && (p.StreamID < 0xc0 || p.StreamID > 0xdf) {
		return w.fail(fmt.Errorf("stream ID 0x%x disagrees with stream type 0x%x", p.StreamID, s.StreamType))
	}
	if (s.StreamType == 2 || s.StreamType == 3) && p.PTS90k == nil && !w.seenPTS[p.PID] {
		return w.fail(fmt.Errorf("first media PES needs a PTS; timestamps are not synthesized"))
	}
	if v := w.validators[p.PID]; v != nil {
		if err = v.feed(p.Data); err != nil {
			return w.fail(fmt.Errorf("PID 0x%x: %w", p.PID, err))
		}
	}
	if _, err = w.mux.WriteData(&mux.Data{PID: p.PID, PES: &data, AdaptationField: af}); err != nil {
		return w.fail(err)
	}
	if p.PCR27MHz != nil {
		w.clock = clockState{*p.PCR27MHz, true}
	}
	if p.PTS90k != nil {
		w.seenPTS[p.PID] = true
	}
	return nil
}

// WriteGOP revalidates one independently copyable GOP against an unchanged
// ReaderAt source using mpeg2.CopyGOP, then muxes its exact bytes as one PES.
// p supplies PID, stream ID, timestamps and optional PCR; its Data must be empty.
// This establishes a real source boundary even when the GOP contains no sequence
// end. An ordinary subsequent video Write on the same PID invalidates that
// final-boundary proof; audio and clock events do not.
// It buffers at most MaxPESSize compressed bytes, never the whole source file.
func (w *Writer) WriteGOP(src io.ReaderAt, g mpeg2.GOP, p Packet) error {
	if w.err != nil {
		return w.err
	}
	if w.closed || w.mux == nil {
		return fmt.Errorf("mpegts: writer is closed or uninitialized")
	}
	if err := w.ctx.Err(); err != nil {
		return w.fail(err)
	}
	s, ok := w.streams[p.PID]
	if !ok || s.StreamType != 2 || len(p.Data) != 0 || len(p.Header) != 0 || g.Size <= 0 || g.Size > MaxPESSize {
		return w.fail(fmt.Errorf("WriteGOP requires a video PID, empty Data/Header and a GOP of at most %d bytes", MaxPESSize))
	}
	var buf bytes.Buffer
	buf.Grow(int(g.Size))
	// Hide Buffer.ReadFrom so io.Copy cannot grow another buffer class just
	// to probe EOF after filling the known exact range.
	if _, err := mpeg2.CopyGOP(struct{ io.Writer }{&buf}, src, g); err != nil {
		return w.fail(err)
	}
	v := w.validators[p.PID]
	if v.feeds == 0 {
		v.firstSize = int64(buf.Len())
	}
	p.Kind, p.Data = PESEvent, buf.Bytes()
	p.EOFUnbounded = false
	if err := w.Write(p); err != nil {
		return err
	}
	v.endVerified = true
	return nil
}

func (w *Writer) checkClock(pid uint16, v int64) error {
	if pid != w.pcrPID {
		return fmt.Errorf("PCR must be on PID 0x%x", w.pcrPID)
	}
	if w.clock.have && (v < w.clock.value || v-w.clock.value < 0 || v-w.clock.value > 2700000) {
		return fmt.Errorf("PCR must advance by at most 100 ms without discontinuity")
	}
	return nil
}

func makePES(p Packet) (pes.Data, error) {
	d := pes.Data{Data: p.Data, Header: pes.Header{StreamID: pes.StreamID(p.StreamID)}}
	if p.StreamID == 0 {
		return d, fmt.Errorf("explicit PES stream ID is required")
	}
	if len(p.Header) > 0 {
		if len(p.Header) > 264 {
			return d, fmt.Errorf("PES header exceeds 264 bytes")
		}
		// Parse the bounded original header with its payload using the pinned
		// parser, rather than maintaining a second PES parser here.
		raw := append(bytes.Clone(p.Header), p.Data...)
		if err := d.Parse(raw); err != nil {
			return d, err
		}
		if len(d.Data) != len(p.Data) || !bytes.Equal(d.Data, p.Data) || uint8(d.Header.StreamID) != p.StreamID {
			return d, fmt.Errorf("PES header disagrees with supplied payload or stream ID")
		}
		d.Data = p.Data
	}
	if d.Header.OptionalHeader == nil && p.StreamID != 0xbf {
		// Deliberate creation supports audio/video and private_stream_1/2.
		if p.StreamID < 0xc0 || p.StreamID > 0xef {
			if p.StreamID != 0xbd {
				return d, fmt.Errorf("unsupported PES stream ID 0x%x", p.StreamID)
			}
		}
		d.Header.OptionalHeader = &pes.OptionalHeader{}
	}
	if h := d.Header.OptionalHeader; h != nil {
		if h.PTSDTSIndicator == pes.PTSDTSIndicatorIsForbidden {
			return d, fmt.Errorf("forbidden PES PTS/DTS flags")
		}
		if h.HasCRC || h.ScramblingControl != 0 {
			return d, fmt.Errorf("PES CRC chaining and scrambling are unsupported for deliberate muxing")
		}
		h.PTSDTSIndicator = pes.PTSDTSIndicatorNoPTSOrDTS
		if p.PTS90k != nil {
			h.PTSDTSIndicator = pes.PTSDTSIndicatorOnlyPTS
			h.PTS = ts.NewClockReference(uint64(mod(*p.PTS90k, ptsWrap)), 0)
		}
		if p.DTS90k != nil {
			if p.PTS90k == nil {
				return d, fmt.Errorf("DTS requires PTS")
			}
			h.PTSDTSIndicator = pes.PTSDTSIndicatorBothPresent
			h.DTS = ts.NewClockReference(uint64(mod(*p.DTS90k, ptsWrap)), 0)
		}
	} else if p.PTS90k != nil || p.DTS90k != nil {
		return d, fmt.Errorf("this private stream ID has no PES timestamps")
	}
	var scratch [264]byte
	if _, err := d.Header.PutHeader(scratch[:], len(p.Data)); err != nil {
		return d, err
	}
	return d, nil
}

func (w *Writer) fail(err error) error {
	w.err = fmt.Errorf("mpegts: after %d output bytes: %w", w.BytesWritten(), err)
	w.release()
	return w.err
}
func (w *Writer) release() {
	for _, v := range w.validators {
		v.close()
	}
	w.validators = nil
}

// BytesWritten includes partial writes, even on failure.
func (w *Writer) BytesWritten() int64 {
	if w.wire == nil {
		return 0
	}
	return w.wire.total
}

// Close finishes ES validation. It never repairs an incomplete final unit,
// manufactures sequence ends or closes/flushes the caller's destination.
func (w *Writer) Close() error {
	if w.closed {
		return w.err
	}
	w.closed = true
	defer w.release()
	if w.err != nil {
		return w.err
	}
	if w.ctx == nil {
		return fmt.Errorf("mpegts: writer is uninitialized")
	}
	if err := w.ctx.Err(); err != nil {
		return w.fail(err)
	}
	if !w.clock.have {
		return w.fail(fmt.Errorf("no PCR was written"))
	}
	for pid, v := range w.validators {
		if err := v.finish(); err != nil {
			return w.fail(fmt.Errorf("PID 0x%x at close: %w", pid, err))
		}
	}
	return nil
}

// wireWriter supplies checks omitted by the dependency's write-count paths and
// tracks payload counters for adaptation-only PCR packets using its TS parser.
type wireWriter struct {
	ctx    context.Context
	dst    io.Writer
	total  int64
	pos    int
	header [4]byte
	cc     map[uint16]uint8
}

func (w *wireWriter) Write(data []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.total > math.MaxInt64-int64(len(data)) {
		return 0, fmt.Errorf("output offset overflow")
	}
	n, err := w.dst.Write(data)
	if n < 0 || n > len(data) {
		return 0, fmt.Errorf("invalid destination write count %d", n)
	}
	w.total += int64(n)
	for tail := data[:n]; len(tail) > 0; {
		if w.pos < 4 {
			k := copy(w.header[w.pos:], tail)
			w.pos += k
			tail = tail[k:]
			if w.pos < 4 {
				break
			}
			var h ts.PacketHeader
			if _, e := h.Parse(w.header[:]); e != nil {
				return n, e
			}
			if h.HasPayload {
				w.cc[h.PID] = h.ContinuityCounter
			}
		}
		k := min(188-w.pos, len(tail))
		w.pos += k
		tail = tail[k:]
		if w.pos == 188 {
			w.pos = 0
		}
	}
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return n, err
}
