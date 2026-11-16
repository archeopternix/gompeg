package mpegts

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/k-danil/go-astits/v3/demux"
	"github.com/k-danil/go-astits/v3/mux"
	"github.com/k-danil/go-astits/v3/ts"
)

// Remux validates and copies a whole 188-byte transport stream using the
// dependency's packet passthrough. It preserves all source packets, PAT/PMT,
// descriptors, PCR placement, PES headers and private data, including adaptation
// data outside PES starts. No packet selection, timestamp rewriting, arbitrary
// cuts or independent-decodability guarantee is provided by this function.
//
// A first pass validates transport and supported ES structure before any output.
// MPEG-2 slice integrity and a final unbounded video PES at EOF cannot be proven;
// whole-stream copying preserves these source limitations. Deliberate standalone
// output uses Writer, with stricter video-start/end requirements.
//
// src must contain exactly size bytes and remain unchanged through both passes;
// dst must not overlap src. Source/destination ownership stays with the caller.
// Errors during the copy pass can leave partial output; the count is exact.
func Remux(ctx context.Context, dst io.Writer, src io.ReaderAt, size int64) (int64, error) {
	if ctx == nil || dst == nil || src == nil {
		return 0, fmt.Errorf("mpegts: context, source and destination are required")
	}
	if size <= 0 || size%188 != 0 {
		return 0, fmt.Errorf("mpegts: whole-stream remux requires a positive multiple of 188 bytes")
	}
	r, err := NewReader(ctx, io.NewSectionReader(src, 0, size))
	if err != nil {
		return 0, err
	}
	defer r.Close()
	validators := make(map[uint16]*validator)
	defer func() {
		for _, v := range validators {
			v.close()
		}
	}()
	var program Program
	haveProgram, havePCR := false, false
	for {
		p, e := r.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return 0, e
		}
		if r.packetSize != 188 {
			return 0, fmt.Errorf("mpegts: only 188-byte transport remux has been enabled")
		}
		switch p.Kind {
		case ProgramEvent:
			if haveProgram && !sameProgram(program, *p.Program) {
				return 0, fmt.Errorf("mpegts: program changed during whole-stream validation")
			}
			if !haveProgram {
				program, haveProgram = *p.Program, true
				for _, s := range program.Streams {
					if !supportedType(s.StreamType) {
						return 0, fmt.Errorf("mpegts: unsupported stream type 0x%x on PID 0x%x", s.StreamType, s.PID)
					}
					if s.StreamType == 2 || s.StreamType == 3 {
						validators[s.PID] = newValidator(s.StreamType, false)
					}
				}
			}
		case ClockEvent:
			havePCR = true
		case PESEvent:
			if v := validators[p.PID]; v != nil {
				if e = v.feed(p.Data); e != nil {
					return 0, fmt.Errorf("mpegts: PID 0x%x, PES at offset %d: %w", p.PID, p.FirstOffset, e)
				}
			}
		}
	}
	if !haveProgram || !havePCR {
		return 0, fmt.Errorf("mpegts: a complete program and PCR are required")
	}
	for pid, v := range validators {
		if err = v.finish(); err != nil {
			return 0, fmt.Errorf("mpegts: PID 0x%x at EOF: %w", pid, err)
		}
	}
	// SectionReader returns EOF even if its underlying file is shorter than its
	// declared section: explicitly verify the final requested source byte.
	var last [1]byte
	if n, e := src.ReadAt(last[:], size-1); n != 1 || e != nil && e != io.EOF {
		if e == nil || e == io.EOF {
			e = io.ErrUnexpectedEOF
		}
		return 0, fmt.Errorf("mpegts: source shorter than declared size: %w", e)
	}
	if n, e := src.ReadAt(last[:], size); n != 0 || e != io.EOF {
		if n != 0 {
			return 0, fmt.Errorf("mpegts: input extends beyond declared whole-stream size")
		}
		if e == nil {
			e = io.ErrNoProgress
		}
		return 0, fmt.Errorf("mpegts: checking source extent: %w", e)
	}
	wire := &wireWriter{ctx: ctx, dst: dst, cc: make(map[uint16]uint8)}
	d := demux.New(ctx, io.NewSectionReader(src, 0, size), demux.WithPacketSize(188), demux.WithRecoverableErrors())
	defer d.Close()
	m := mux.New(ctx, wire)
	p := ts.NewPacket()
	defer p.Close()
	for {
		if err = d.NextPacketTo(p); err != nil {
			if errors.Is(err, ts.ErrNoMorePackets) {
				if wire.total != size {
					return wire.total, fmt.Errorf("mpegts: copy ended early: %w", io.ErrUnexpectedEOF)
				}
				return wire.total, nil
			}
			return wire.total, fmt.Errorf("mpegts: copying near offset %d: %w", wire.total, err)
		}
		if _, err = m.WritePacket(p); err != nil {
			return wire.total, fmt.Errorf("mpegts: after %d output bytes: %w", wire.total, err)
		}
	}
}
