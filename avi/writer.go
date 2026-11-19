// Copyright (c) 2026 Andreas Eisner. Adapted in part from dvsplit; see LICENSE.
package avi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/archeopternix/gompeg/dv"
)

type indexRecord struct {
	stream                 int
	offset, size, duration uint32
}
type streamPatch struct {
	length, largest, super int64
	slots                  uint32
}
type writerSegment struct {
	start, movi, base int64
	counts, durations []uint32
}

// Writer copies validated DV frames and PCM blocks into a seekable AVI. It holds
// only current-segment indexes, never a recording-wide packet map. Output is
// complete only after successful Close; caller-owned I/O is not closed/flushed.
type Writer struct {
	ctx                                            context.Context
	dst                                            io.WriteSeeker
	header                                         Header
	l                                              layout
	mode                                           ContainerMode
	odml, started, closed, confirmed               bool
	profile                                        dv.Profile
	pos, extent, written                           int64
	err                                            error
	records                                        []indexRecord
	segment                                        writerSegment
	segments                                       int
	totals, largest                                []uint32
	patches                                        []streamPatch
	mainFrames, mainLargest, odmlHeader, dmlFrames int64
	firstFrames                                    uint32
}

// ValidateWriterConfig checks the header and container mode accepted by
// NewWriter without requiring a destination or writing output. Packet and
// finalization checks are performed by Writer.
func ValidateWriterConfig(config WriterConfig) error {
	_, err := validateWriterConfig(config)
	return err
}

func validateWriterConfig(config WriterConfig) (layout, error) {
	if config.Mode > OpenDML {
		return layout{}, fmt.Errorf("avi: invalid container mode")
	}
	l, err := validateHeader(config.Header, true)
	if err != nil {
		return layout{}, fmt.Errorf("avi: %w", err)
	}
	return l, nil
}

// NewWriter validates and copies configuration without writing. dst must be
// empty, positioned at zero, support seeking, and not overlap the source. The
// caller owns partial-output cleanup, buffering, syncing and file publication.
func NewWriter(ctx context.Context, dst io.WriteSeeker, config WriterConfig) (*Writer, error) {
	if ctx == nil || dst == nil {
		return nil, fmt.Errorf("avi: context and destination required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l, err := validateWriterConfig(config)
	if err != nil {
		return nil, err
	}
	pos, err := dst.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, fmt.Errorf("avi: inspect output position: %w", err)
	}
	if pos != 0 {
		return nil, fmt.Errorf("avi: destination must be positioned at zero")
	}
	end, endErr := dst.Seek(0, io.SeekEnd)
	pos, restoreErr := dst.Seek(0, io.SeekStart)
	if endErr != nil || restoreErr != nil {
		return nil, fmt.Errorf("avi: verify empty seekable output: %w", errors.Join(endErr, restoreErr))
	}
	if end != 0 || pos != 0 {
		return nil, fmt.Errorf("avi: destination must be empty and seekable to zero")
	}
	n := len(config.Header.Streams)
	w := &Writer{ctx: ctx, dst: dst, header: cloneHeader(config.Header), l: l, mode: config.Mode, odml: config.Mode == OpenDML, totals: make([]uint32, n), largest: make([]uint32, n), patches: make([]streamPatch, n)}
	w.segment.counts = make([]uint32, n)
	w.segment.durations = make([]uint32, n)
	return w, nil
}

func (w *Writer) fail(err error) error {
	if w.err == nil {
		w.err = fmt.Errorf("avi: output offset %d after %d physical bytes: %w", w.pos, w.written, err)
	}
	w.records = nil
	return w.err
}

func (w *Writer) emit(b []byte) error {
	if w.err != nil {
		return w.err
	}
	if err := w.ctx.Err(); err != nil {
		return w.fail(err)
	}
	if int64(len(b)) > math.MaxInt64-w.pos || int64(len(b)) > math.MaxInt64-w.written {
		return w.fail(fmt.Errorf("output position/count overflow"))
	}
	n, err := w.dst.Write(b)
	if n < 0 || n > len(b) {
		return w.fail(fmt.Errorf("invalid output write count %d", n))
	}
	w.written += int64(n)
	w.pos += int64(n)
	w.extent = max(w.extent, w.pos)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return w.fail(err)
	}
	return nil
}

func (w *Writer) seek(pos int64) error {
	if w.err != nil {
		return w.err
	}
	if err := w.ctx.Err(); err != nil {
		return w.fail(err)
	}
	n, err := w.dst.Seek(pos, io.SeekStart)
	if err != nil {
		return w.fail(err)
	}
	if n != pos {
		return w.fail(fmt.Errorf("seek returned position %d, expected %d", n, pos))
	}
	w.pos = pos
	return nil
}

func (w *Writer) patch(offset int64, b []byte) error {
	end := w.pos
	if err := w.seek(offset); err != nil {
		return err
	}
	if err := w.emit(b); err != nil {
		return err
	}
	return w.seek(end)
}

func (w *Writer) patch32(offset int64, n uint32) error {
	var b [4]byte
	le.PutUint32(b[:], n)
	return w.patch(offset, b[:])
}

func (w *Writer) chunk(id FourCC, size int64) error {
	if size < 0 || size > math.MaxUint32 {
		return w.fail(fmt.Errorf("unrepresentable chunk %q size %d", id, size))
	}
	var b [8]byte
	copy(b[:4], id[:])
	le.PutUint32(b[4:], uint32(size))
	return w.emit(b[:])
}

func (w *Writer) data(id FourCC, b []byte) error {
	if err := w.chunk(id, int64(len(b))); err != nil {
		return err
	}
	if err := w.emit(b); err != nil {
		return err
	}
	if len(b)&1 != 0 {
		return w.emit([]byte{0})
	}
	return nil
}

func chunkBytes(n int64) int64 { return 8 + n + (n & 1) }

// Write copies one complete DV frame or sample-aligned PCM packet. Data and
// Duration are validated against configuration before that packet is written.
// Input Offset/Position are descriptive; output positions come from counters.
// Caller-owned Data must not change during the call. Errors are terminal.
func (w *Writer) Write(p Packet) error {
	if w.err != nil {
		return w.err
	}
	if w.closed || w.ctx == nil {
		return fmt.Errorf("avi: writer is closed or uninitialized")
	}
	if err := w.ctx.Err(); err != nil {
		return w.fail(err)
	}
	if p.Stream < 0 || p.Stream >= len(w.totals) || len(p.Data) == 0 || len(p.Data) > MaxPacketSize {
		return w.fail(fmt.Errorf("invalid stream or media packet size"))
	}
	duration := int64(1)
	var info dv.Info
	if p.Stream == w.l.video {
		var err error
		info, err = dv.InspectFrame(p.Data)
		if err != nil {
			return w.fail(err)
		}
		if w.totals[p.Stream] > 0 && info.Profile != w.profile {
			return w.fail(fmt.Errorf("DV profile changes"))
		}
		if err = checkProfile(w.header, w.l.video, info.Profile); err != nil {
			return w.fail(err)
		}
	} else {
		align := int(w.l.pcm[p.Stream].align)
		if len(p.Data)%align != 0 {
			return w.fail(fmt.Errorf("stream %d: PCM packet is not sample-block aligned", p.Stream))
		}
		duration = int64(len(p.Data) / align)
	}
	if p.Duration != duration {
		return w.fail(fmt.Errorf("stream %d: duration %d disagrees with %d media units", p.Stream, p.Duration, duration))
	}
	if duration > math.MaxUint32-int64(w.totals[p.Stream]) {
		return w.fail(fmt.Errorf("stream %d length exceeds AVI capacity", p.Stream))
	}
	if !w.started {
		if err := w.begin(); err != nil {
			return err
		}
	}
	if len(w.records) == MaxIndexEntries || w.projected(p.Stream, int64(len(p.Data))) > MaxSegmentSize {
		if err := w.rollover(); err != nil {
			return err
		}
		if w.projected(p.Stream, int64(len(p.Data))) > MaxSegmentSize {
			return w.fail(fmt.Errorf("packet cannot fit a segment"))
		}
	}
	if err := w.chunk(packetID(p.Stream, w.l.video), int64(len(p.Data))); err != nil {
		return err
	}
	offset := w.pos - w.segment.base
	if offset < 0 || offset > math.MaxUint32 {
		return w.fail(fmt.Errorf("packet offset exceeds index capacity"))
	}
	if err := w.emit(p.Data); err != nil {
		return err
	}
	if len(p.Data)&1 != 0 {
		if err := w.emit([]byte{0}); err != nil {
			return err
		}
	}
	w.records = append(w.records, indexRecord{p.Stream, uint32(offset), uint32(len(p.Data)), uint32(duration)})
	w.segment.counts[p.Stream]++
	w.segment.durations[p.Stream] += uint32(duration)
	w.totals[p.Stream] += uint32(duration)
	w.largest[p.Stream] = max(w.largest[p.Stream], uint32(len(p.Data)))
	if p.Stream == w.l.video {
		w.profile = info.Profile
		w.confirmed = w.confirmed || info.SourceConfirmed
	}
	return nil
}

// BytesWritten includes successful physical header patches and partial writes.
// It can exceed Size, which is the logical file extent.
func (w *Writer) BytesWritten() int64 { return w.written }

// Size returns the logical output extent, including partial output. It does not
// indicate valid finalization; Close must succeed before output is complete.
func (w *Writer) Size() int64 { return w.extent }

// Close finalizes indexes and counts and verifies supported DV/PCM totals.
// It never closes, truncates, syncs or flushes caller-owned output. Failure may
// leave partial output. Repeated calls return the stored final result.
func (w *Writer) Close() error {
	if w.closed {
		return w.err
	}
	w.closed = true
	defer func() { w.records = nil }()
	if w.err != nil {
		return w.err
	}
	if w.ctx == nil {
		return w.fail(fmt.Errorf("writer is uninitialized"))
	}
	if err := w.ctx.Err(); err != nil {
		return w.fail(err)
	}
	if !w.started || !w.confirmed || w.totals[w.l.video] == 0 {
		return w.fail(fmt.Errorf("output lacks complete VAUX-confirmed DV25 frames"))
	}
	video := w.header.Streams[w.l.video]
	for i, n := range w.totals {
		if n == 0 {
			return w.fail(fmt.Errorf("stream %d is empty", i))
		}
		if i != w.l.video {
			if _, err := sampleRounding(int64(w.totals[w.l.video]), int64(n), w.l.pcm[i].rate, video.Rate, video.Scale); err != nil {
				return w.fail(fmt.Errorf("stream %d: %w", i, err))
			}
		}
	}
	if err := w.finishSegment(); err != nil {
		return err
	}
	var largest uint32
	for i, n := range w.totals {
		if err := w.patch32(w.patches[i].length, n); err != nil {
			return err
		}
		if err := w.patch32(w.patches[i].largest, w.largest[i]); err != nil {
			return err
		}
		largest = max(largest, w.largest[i])
	}
	frames := w.totals[w.l.video]
	if w.odml {
		frames = w.firstFrames
	}
	if err := w.patch32(w.mainFrames, frames); err != nil {
		return err
	}
	if err := w.patch32(w.mainLargest, largest); err != nil {
		return err
	}
	if w.odml {
		if err := w.patch32(w.dmlFrames, w.totals[w.l.video]); err != nil {
			return err
		}
	}
	return w.seek(w.extent)
}
