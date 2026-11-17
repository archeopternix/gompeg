package mpegts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"

	"github.com/k-danil/go-astits/v3/demux"
	"github.com/k-danil/go-astits/v3/descriptor"
	"github.com/k-danil/go-astits/v3/pes"
	"github.com/k-danil/go-astits/v3/psi"
	"github.com/k-danil/go-astits/v3/ts"
)

type clockState struct {
	value int64
	have  bool
}
type pesStart struct {
	offset, anchor int64
	have           bool
}

// Reader iterates a single-program stream. NewReader does not read input;
// Program/Streams become available after a ProgramEvent. Table changes are
// returned as new snapshots. All damage and explicit discontinuities are
// terminal errors; no recovery silently drops bytes. 188/192/204-byte packet
// detection is delegated to go-astits. Close releases a suspended iterator.
type Reader struct {
	ctx         context.Context
	cancel      context.CancelFunc
	dmx         *demux.Demuxer
	next        func() (Packet, error, bool)
	stop        func()
	err         error
	closed      bool
	program     Program
	haveProgram bool
	clock       clockState
	clockPID    uint16
	media       clockState
	decode      map[uint16]clockState
	starts      map[uint16][2]pesStart
	packetSize  int
	offset      int64
	sawPAT      bool
	seenPIDs    map[uint16]bool
}

// NewReader constructs a transport iterator without reading src. Close the
// reader even after early termination; src remains owned by the caller.
func NewReader(ctx context.Context, src io.Reader) (*Reader, error) {
	if ctx == nil || src == nil {
		return nil, fmt.Errorf("mpegts: context and source are required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &Reader{ctx: ctx, cancel: cancel, decode: make(map[uint16]clockState), starts: make(map[uint16][2]pesStart), seenPIDs: make(map[uint16]bool)}
	r.next, r.stop = iter.Pull2(func(yield func(Packet, error) bool) {
		defer cancel()
		// Pull2 suspends even inside the hook: PCR events need neither an
		// unbounded queue nor a producer goroutine while a PES is assembled.
		var hookErr error
		alive := true
		r.dmx = demux.New(ctx, src, demux.WithRecoverableErrors(), demux.WithMaxUnitSize(MaxPESSize, MaxPSISize), demux.WithPacketHook(func(p *ts.Packet) {
			if !alive || hookErr != nil {
				return
			}
			var event *Packet
			event, hookErr = r.observe(p)
			if hookErr != nil {
				cancel()
				return
			}
			if event != nil && !yield(*event, nil) {
				alive = false
				cancel()
			}
		}))
		defer r.dmx.Close()
		for alive {
			ev, err := r.dmx.Next()
			if !alive {
				return
			}
			if hookErr != nil {
				yield(Packet{}, hookErr)
				return
			}
			if err != nil {
				if errors.Is(err, ts.ErrShortPacket) {
					err = errors.Join(err, io.ErrUnexpectedEOF)
				}
				if errors.Is(err, ts.ErrNoMorePackets) {
					if !r.haveProgram && r.packetSize != 0 {
						yield(Packet{}, fmt.Errorf("mpegts: EOF before a complete PAT/PMT: %w", io.ErrUnexpectedEOF))
					}
					return
				}
				yield(Packet{}, fmt.Errorf("mpegts: near transport offset %d: %w", r.offset, err))
				return
			}
			var p Packet
			switch ev {
			case demux.EventPAT:
				err = r.readPAT()
			case demux.EventPMT:
				p, err = r.readPMT()
			case demux.EventPES:
				unit := r.dmx.PES()
				p, err = r.readPES(unit)
				unit.Close()
			default:
				err = fmt.Errorf("mpegts: unsupported PSI event %d near offset %d", ev, r.offset)
			}
			if err != nil {
				yield(Packet{}, err)
				return
			}
			if p.Kind != 0 && !yield(p, nil) {
				return
			}
		}
	})
	return r, nil
}

// Program returns an owned current snapshot. Lookahead may discover tables
// before an earlier PES completes, so consumers must handle ProgramEvent.
func (r *Reader) Program() (Program, bool) { return cloneProgram(r.program), r.haveProgram }

// Streams returns an owned stream list, empty before discovery. Use ProgramEvent
// snapshots when associating metadata with individual PES events.
func (r *Reader) Streams() []Stream { return cloneProgram(r.program).Streams }

// Next returns an owned program, PES or clock event in observation/completion
// order. This order is not a writer schedule. Exhaustion returns io.EOF;
// malformed input and source errors are terminal and retain their cause.
func (r *Reader) Next() (Packet, error) {
	if r.err != nil {
		return Packet{}, r.err
	}
	if r.closed || r.next == nil {
		return Packet{}, fmt.Errorf("mpegts: reader is closed or uninitialized")
	}
	if err := r.ctx.Err(); err != nil {
		r.err = err
		r.stop()
		return Packet{}, err
	}
	p, err, ok := r.next()
	if !ok {
		err = io.EOF
	}
	if err != nil {
		r.err = err
		r.stop()
		return Packet{}, err
	}
	return p, nil
}

// Close releases suspended parsing and dependency buffers without closing src.
// Repeated calls are harmless.
func (r *Reader) Close() error {
	if !r.closed {
		r.closed = true
		if r.cancel != nil {
			r.cancel()
		}
		if r.stop != nil {
			r.stop()
		}
	}
	return nil
}

func (r *Reader) observe(p *ts.Packet) (*Packet, error) {
	if p.Offset < 0 || p.Offset > math.MaxInt64-int64(len(p.Raw())) {
		return nil, fmt.Errorf("mpegts: transport offset overflow")
	}
	r.offset = p.Offset
	if r.packetSize == 0 {
		r.packetSize = len(p.Raw())
	}
	pid := p.Header.PID
	if !r.seenPIDs[pid] {
		if len(r.seenPIDs) >= MaxStreams+4 {
			return nil, fmt.Errorf("mpegts: more than %d active PIDs at offset %d", MaxStreams+4, p.Offset)
		}
		r.seenPIDs[pid] = true
	}
	if p.Header.TransportErrorIndicator || p.Header.TransportScramblingControl != 0 {
		return nil, fmt.Errorf("mpegts: transport error or scrambling on PID 0x%x at offset %d", pid, p.Offset)
	}
	var out *Packet
	if p.Header.HasAdaptationField {
		af := &p.AdaptationField
		if af.DiscontinuityIndicator {
			return nil, fmt.Errorf("mpegts: explicit discontinuity on PID 0x%x at offset %d; a new timeline is required", pid, p.Offset)
		}
		if af.HasPCR {
			v := int64(af.PCR)
			if v < 0 || v >= pcrWrap {
				return nil, fmt.Errorf("mpegts: invalid PCR on PID 0x%x at offset %d", pid, p.Offset)
			}
			if r.haveProgram && pid != r.program.PCRPID {
				return nil, fmt.Errorf("mpegts: PCR outside configured PCR PID at offset %d", p.Offset)
			}
			if r.clock.have && pid != r.clockPID {
				return nil, fmt.Errorf("mpegts: multiple PCR PIDs are unsupported (PID 0x%x at offset %d)", pid, p.Offset)
			}
			anchor := r.clock
			if !anchor.have && r.media.have {
				if r.media.value > math.MaxInt64/300 || r.media.value < math.MinInt64/300 {
					return nil, fmt.Errorf("mpegts: PCR epoch overflow")
				}
				anchor = clockState{r.media.value * 300, true}
			}
			if anchor.have {
				var err error
				v, err = nearest(v, anchor.value, pcrWrap)
				if err != nil {
					return nil, err
				}
				if r.clock.have && v < r.clock.value {
					return nil, fmt.Errorf("mpegts: PCR moves backwards on PID 0x%x at offset %d", pid, p.Offset)
				}
			}
			r.clock = clockState{v, true}
			r.clockPID = pid
			r.media = clockState{v / 300, true}
			out = &Packet{Kind: ClockEvent, PID: pid, FirstOffset: p.Offset, LastOffset: p.Offset, PCR27MHz: &v}
		}
	}
	if p.Header.HasPayload && p.Header.PayloadUnitStartIndicator && r.isStream(pid) {
		a := r.starts[pid]
		a[0], a[1] = a[1], pesStart{p.Offset, r.clock.value / 300, r.clock.have}
		r.starts[pid] = a
	}
	return out, nil
}

func (r *Reader) isStream(pid uint16) bool {
	for _, s := range r.program.Streams {
		if s.PID == pid {
			return true
		}
	}
	return false
}

func (r *Reader) readPAT() error {
	_, sec := r.dmx.Section()
	if sec.Syntax == nil || !sec.Syntax.Header.CurrentNextIndicator {
		return nil
	}
	if sec.Syntax.Header.SectionNumber != 0 || sec.Syntax.Header.LastSectionNumber != 0 {
		return fmt.Errorf("mpegts: multi-section PAT is unsupported")
	}
	pat := sec.Syntax.Data.(*psi.PAT)
	var program psi.PATProgram
	n := 0
	for _, p := range pat.Programs {
		if p.ProgramNumber != 0 {
			program = p
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("mpegts: need exactly one program, found %d", n)
	}
	if r.sawPAT && (r.program.Number != program.ProgramNumber || r.program.PMTPID != program.ProgramMapID || r.program.TransportStreamID != pat.TransportStreamID) {
		return fmt.Errorf("mpegts: PAT program mapping changed; reopen on an explicit boundary")
	}
	r.program.Number, r.program.PMTPID, r.program.TransportStreamID = program.ProgramNumber, program.ProgramMapID, pat.TransportStreamID
	r.sawPAT = true
	return nil
}

func (r *Reader) readPMT() (Packet, error) {
	pid, sec := r.dmx.Section()
	if sec.Syntax == nil || !sec.Syntax.Header.CurrentNextIndicator {
		return Packet{}, nil
	}
	if !r.sawPAT || pid != r.program.PMTPID {
		return Packet{}, fmt.Errorf("mpegts: PMT before its PAT or on unexpected PID 0x%x", pid)
	}
	if sec.Syntax.Header.SectionNumber != 0 || sec.Syntax.Header.LastSectionNumber != 0 {
		return Packet{}, fmt.Errorf("mpegts: multi-section PMT is unsupported")
	}
	t := sec.Syntax.Data.(*psi.PMT)
	if t.ProgramNumber != r.program.Number || len(t.ElementaryStreams) == 0 || len(t.ElementaryStreams) > MaxStreams {
		return Packet{}, fmt.Errorf("mpegts: invalid program/stream count in PMT")
	}
	p := r.program
	p.PCRPID, p.Descriptors = t.PCRPID, descriptor.Append(nil, t.ProgramDescriptors)
	if r.clock.have && r.clockPID != p.PCRPID {
		return Packet{}, fmt.Errorf("mpegts: observed PCR PID disagrees with PMT")
	}
	p.Streams = make([]Stream, 0, len(t.ElementaryStreams))
	seen := make(map[uint16]bool)
	for _, s := range t.ElementaryStreams {
		if s.ElementaryPID < 0x20 || s.ElementaryPID >= ts.PIDNull || s.ElementaryPID == pid || seen[s.ElementaryPID] {
			return Packet{}, fmt.Errorf("mpegts: invalid/duplicate elementary PID 0x%x", s.ElementaryPID)
		}
		seen[s.ElementaryPID] = true
		p.Streams = append(p.Streams, Stream{s.ElementaryPID, uint8(s.StreamType), descriptor.Append(nil, s.ElementaryStreamDescriptors)})
	}
	if r.haveProgram && p.PCRPID != r.program.PCRPID {
		return Packet{}, fmt.Errorf("mpegts: PCR PID changed; a new timeline is required")
	}
	r.program, r.haveProgram = p, true
	span := r.dmx.SectionSpan()
	p = cloneProgram(p)
	return Packet{Kind: ProgramEvent, PID: pid, FirstOffset: span.FirstPacketOffset, LastOffset: span.LastPacketOffset, Program: &p}, nil
}

func (r *Reader) readPES(u *demux.PES) (Packet, error) {
	if !r.haveProgram || !r.isStream(u.PID) {
		return Packet{}, fmt.Errorf("mpegts: PES on undeclared PID 0x%x at offset %d", u.PID, u.FirstPacketOffset)
	}
	if u.Truncated && u.Data.Header.PacketLength != 0 {
		return Packet{}, fmt.Errorf("mpegts: truncated PES on PID 0x%x at offset %d: %w", u.PID, u.FirstPacketOffset, io.ErrUnexpectedEOF)
	}
	p := Packet{Kind: PESEvent, PID: u.PID, StreamID: uint8(u.Data.Header.StreamID), FirstOffset: u.FirstPacketOffset, LastOffset: u.LastPacketOffset, Data: bytes.Clone(u.Data.Data), EOFUnbounded: u.Truncated}
	var buf [264]byte
	n, err := u.Data.Header.PutHeader(buf[:], len(p.Data))
	if err != nil {
		return Packet{}, fmt.Errorf("mpegts: PES header on PID 0x%x at offset %d: %w", u.PID, u.FirstPacketOffset, err)
	}
	p.Header = bytes.Clone(buf[:n])
	h := u.Data.Header.OptionalHeader
	if h == nil {
		return p, nil
	}
	if h.ScramblingControl != 0 {
		return Packet{}, fmt.Errorf("mpegts: scrambled PES on PID 0x%x", u.PID)
	}
	if h.PTSDTSIndicator == pes.PTSDTSIndicatorIsForbidden {
		return Packet{}, fmt.Errorf("mpegts: forbidden PTS/DTS flags on PID 0x%x at offset %d", u.PID, u.FirstPacketOffset)
	}
	anchor := r.decode[u.PID]
	for _, s := range r.starts[u.PID] {
		if s.offset == u.FirstPacketOffset && s.have {
			anchor = clockState{s.anchor, true}
		}
	}
	if !anchor.have {
		anchor = r.media
	}
	if h.PTSDTSIndicator != pes.PTSDTSIndicatorNoPTSOrDTS {
		v := int64(h.PTS) / 300
		if h.PTSDTSIndicator == pes.PTSDTSIndicatorBothPresent {
			v = int64(h.DTS) / 300
		}
		if anchor.have {
			v, err = nearest(v, anchor.value, ptsWrap)
			if err != nil {
				return Packet{}, err
			}
		}
		r.decode[u.PID] = clockState{v, true}
		if !r.media.have {
			r.media = clockState{v, true}
		}
		if h.PTSDTSIndicator == pes.PTSDTSIndicatorBothPresent {
			p.DTS90k = &v
			pts, e := nearest(int64(h.PTS)/300, v, ptsWrap)
			if e != nil {
				return Packet{}, e
			}
			p.PTS90k = &pts
		} else {
			p.PTS90k = &v
		}
	}
	return p, nil
}

// ElementaryReader joins one PID's PES payloads without inventing EOF at PES
// boundaries. Pass it to mpeg2.NewGOPReader or mp2.NewReader. Other events/PIDs
// are inspected and discarded, so use a separate source pass for each PID.
type ElementaryReader struct {
	transport *Reader
	pid       uint16
	data      []byte
	done      bool
	err       error
}

// NewElementaryReader constructs a payload reader for one PID, validated against
// the discovered PMT. It does not read ahead or close src. Offsets observed by
// an elementary parser count joined payload bytes rather than transport bytes.
func NewElementaryReader(ctx context.Context, src io.Reader, pid uint16) (*ElementaryReader, error) {
	if pid < 0x20 || pid >= ts.PIDNull {
		return nil, fmt.Errorf("mpegts: invalid elementary PID 0x%x", pid)
	}
	r, err := NewReader(ctx, src)
	if err != nil {
		return nil, err
	}
	return &ElementaryReader{transport: r, pid: pid}, nil
}

// Read joins selected PES payloads, inspecting other transport data for errors.
// No boundary EOF is inserted between PES units. Errors are terminal.
func (r *ElementaryReader) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if r.err != nil {
		return 0, r.err
	}
	if r.transport == nil {
		return 0, fmt.Errorf("mpegts: elementary reader is uninitialized")
	}
	for len(r.data) == 0 {
		if r.done {
			return 0, io.EOF
		}
		p, err := r.transport.Next()
		if err != nil {
			r.err = err
			if err == io.EOF {
				r.done = true
			}
			return 0, err
		}
		if p.Kind == ProgramEvent && !r.transport.isStream(r.pid) {
			r.err = fmt.Errorf("mpegts: PID 0x%x absent from PMT", r.pid)
			r.transport.Close()
			return 0, r.err
		}
		if p.Kind == PESEvent && p.PID == r.pid {
			r.data = p.Data
		}
	}
	n := copy(dst, r.data)
	r.data = r.data[n:]
	return n, nil
}

// Close discards pending payload and closes the transport iterator, leaving src
// open. Subsequent reads return EOF unless an earlier error is stored.
func (r *ElementaryReader) Close() error {
	r.done = true
	r.data = nil
	if r.transport == nil {
		return nil
	}
	return r.transport.Close()
}
