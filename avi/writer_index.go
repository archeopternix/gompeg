package avi

import (
	"bytes"
	"fmt"
)

const superPayload = 24 + 16*MaxSegments

func (w *Writer) begin() error {
	w.started = true
	w.segments = 1
	w.records = make([]indexRecord, 0, MaxIndexEntries)
	w.segment.start = w.pos
	if err := w.chunk(cc("RIFF"), 0); err != nil {
		return err
	}
	if err := w.emit([]byte("AVI ")); err != nil {
		return err
	}
	headerSize := int64(4) + chunkBytes(int64(len(w.header.Main)))
	for _, s := range w.header.Streams {
		n := int64(4) + chunkBytes(int64(len(s.Header))) + chunkBytes(int64(len(s.Format)))
		for _, c := range s.Metadata {
			n += chunkBytes(int64(len(c.Data)))
		}
		if w.mode != Classic {
			n += chunkBytes(superPayload)
		}
		headerSize += chunkBytes(n)
	}
	if w.mode != Classic {
		headerSize += 268
	}
	if err := w.chunk(cc("LIST"), headerSize); err != nil {
		return err
	}
	if err := w.emit([]byte("hdrl")); err != nil {
		return err
	}
	main := bytes.Clone(w.header.Main)
	video := w.header.Streams[w.l.video]
	le.PutUint32(main, uint32((uint64(video.Scale)*1000000+uint64(video.Rate)/2)/uint64(video.Rate)))
	le.PutUint32(main[12:], 0x810|u32(main[12:])&0x100)
	le.PutUint32(main[16:], 0)
	le.PutUint32(main[20:], 0)
	le.PutUint32(main[28:], 0)
	w.mainFrames = w.pos + 8 + 16
	w.mainLargest = w.pos + 8 + 28
	if err := w.data(cc("avih"), main); err != nil {
		return err
	}
	for i, s := range w.header.Streams {
		n := int64(4) + chunkBytes(int64(len(s.Header))) + chunkBytes(int64(len(s.Format)))
		for _, c := range s.Metadata {
			n += chunkBytes(int64(len(c.Data)))
		}
		if w.mode != Classic {
			n += chunkBytes(superPayload)
		}
		if err := w.chunk(cc("LIST"), n); err != nil {
			return err
		}
		if err := w.emit([]byte("strl")); err != nil {
			return err
		}
		h := bytes.Clone(s.Header)
		le.PutUint32(h[32:], 0)
		le.PutUint32(h[36:], 0)
		w.patches[i].length = w.pos + 8 + 32
		w.patches[i].largest = w.pos + 8 + 36
		if err := w.data(cc("strh"), h); err != nil {
			return err
		}
		if err := w.data(cc("strf"), s.Format); err != nil {
			return err
		}
		for _, c := range s.Metadata {
			if err := w.data(c.ID, c.Data); err != nil {
				return err
			}
		}
		if w.mode != Classic {
			w.patches[i].super = w.pos
			if err := w.chunk(cc("JUNK"), superPayload); err != nil {
				return err
			}
			if err := w.zeros(superPayload); err != nil {
				return err
			}
		}
	}
	if w.mode != Classic {
		w.odmlHeader = w.pos
		w.dmlFrames = w.pos + 20
		if err := w.chunk(cc("JUNK"), 260); err != nil {
			return err
		}
		if err := w.zeros(260); err != nil {
			return err
		}
	}
	for _, c := range w.header.Metadata {
		if err := w.data(c.ID, c.Data); err != nil {
			return err
		}
	}
	if w.odml {
		if err := w.activateOpenDML(); err != nil {
			return err
		}
	}
	return w.beginMovi()
}

func (w *Writer) zeros(n int64) error {
	var b [8192]byte
	for n > 0 {
		k := min(n, int64(len(b)))
		if err := w.emit(b[:k]); err != nil {
			return err
		}
		n -= k
	}
	return nil
}

func (w *Writer) activateOpenDML() error {
	w.odml = true
	for i, p := range w.patches {
		var b [32]byte
		copy(b[:4], "indx")
		le.PutUint32(b[4:], superPayload)
		le.PutUint16(b[8:], 4)
		id := packetID(i, w.l.video)
		copy(b[16:20], id[:])
		if err := w.patch(p.super, b[:]); err != nil {
			return err
		}
	}
	var b [20]byte
	copy(b[:4], "LIST")
	le.PutUint32(b[4:], 260)
	copy(b[8:12], "odml")
	copy(b[12:16], "dmlh")
	le.PutUint32(b[16:], 248)
	return w.patch(w.odmlHeader, b[:])
}

func (w *Writer) beginMovi() error {
	w.segment.movi = w.pos
	if err := w.chunk(cc("LIST"), 0); err != nil {
		return err
	}
	if err := w.emit([]byte("movi")); err != nil {
		return err
	}
	w.segment.base = w.pos
	clear(w.segment.counts)
	clear(w.segment.durations)
	w.records = w.records[:0]
	return nil
}

func (w *Writer) projected(stream int, bytes int64) int64 {
	n := int64(len(w.records)) + 1
	size := w.pos - w.segment.start + chunkBytes(bytes)
	if w.mode != Classic {
		size += 8 * n
		for i, count := range w.segment.counts {
			if count != 0 || i == stream {
				size += 32
			}
		}
	}
	if w.segments == 1 {
		size += 8 + 16*n
	}
	return size
}

func (w *Writer) rollover() error {
	if w.mode == Classic {
		return w.fail(fmt.Errorf("classic AVI segment byte/index limit exceeded"))
	}
	if w.segments >= MaxSegments {
		return w.fail(fmt.Errorf("OpenDML superindex capacity of %d segments exceeded", MaxSegments))
	}
	if w.segments == 1 && w.segment.counts[w.l.video] == 0 {
		return w.fail(fmt.Errorf("first RIFF must contain a DV frame before rollover"))
	}
	if !w.odml {
		if err := w.activateOpenDML(); err != nil {
			return err
		}
	}
	if err := w.finishSegment(); err != nil {
		return err
	}
	w.segments++
	w.segment.start = w.pos
	if err := w.chunk(cc("RIFF"), 0); err != nil {
		return err
	}
	if err := w.emit([]byte("AVIX")); err != nil {
		return err
	}
	return w.beginMovi()
}

func (w *Writer) finishSegment() error {
	if w.odml {
		for i, count := range w.segment.counts {
			if count == 0 {
				continue
			}
			start := w.pos
			if err := w.chunk(cc(fmt.Sprintf("ix%02d", i)), 24+8*int64(count)); err != nil {
				return err
			}
			var h [24]byte
			le.PutUint16(h[:], 2)
			h[3] = 1
			le.PutUint32(h[4:], count)
			id := packetID(i, w.l.video)
			copy(h[8:12], id[:])
			le.PutUint64(h[12:], uint64(w.segment.base))
			if err := w.emit(h[:]); err != nil {
				return err
			}
			for _, record := range w.records {
				if record.stream == i {
					var b [8]byte
					le.PutUint32(b[:], record.offset)
					le.PutUint32(b[4:], record.size)
					if err := w.emit(b[:]); err != nil {
						return err
					}
				}
			}
			p := &w.patches[i]
			if p.slots >= MaxSegments {
				return w.fail(fmt.Errorf("superindex capacity exceeded"))
			}
			var entry [16]byte
			le.PutUint64(entry[:], uint64(start))
			le.PutUint32(entry[8:], uint32(w.pos-start))
			le.PutUint32(entry[12:], w.segment.durations[i])
			if err := w.patch(p.super+32+int64(p.slots)*16, entry[:]); err != nil {
				return err
			}
			p.slots++
			if err := w.patch32(p.super+12, p.slots); err != nil {
				return err
			}
		}
	}
	if err := w.patch32(w.segment.movi+4, uint32(w.pos-w.segment.movi-8)); err != nil {
		return err
	}
	if w.segments == 1 {
		w.firstFrames = w.segment.durations[w.l.video]
		if err := w.chunk(cc("idx1"), 16*int64(len(w.records))); err != nil {
			return err
		}
		for _, record := range w.records {
			var b [16]byte
			id := packetID(record.stream, w.l.video)
			copy(b[:4], id[:])
			if record.stream == w.l.video {
				le.PutUint32(b[4:], 0x10)
			}
			le.PutUint32(b[8:], record.offset-4)
			le.PutUint32(b[12:], record.size)
			if err := w.emit(b[:]); err != nil {
				return err
			}
		}
	}
	if w.pos-w.segment.start > MaxSegmentSize {
		return w.fail(fmt.Errorf("segment size exceeded projection"))
	}
	return w.patch32(w.segment.start+4, uint32(w.pos-w.segment.start-8))
}
