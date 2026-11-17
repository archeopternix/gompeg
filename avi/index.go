package avi

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

var errIndexBudget = errors.New("optional index verification resource limit")

type reference struct {
	offset, size int64
	id           FourCC
}
type indexResult struct {
	duration uint64
	err      error
}
type indexVerifier struct {
	r            *Reader
	bytes, reads int64
	cache        map[int64]indexResult
}

func (v *indexVerifier) read(b []byte, off int64) error {
	if int64(len(b)) > MaxIndexReadBytes-v.bytes || v.reads >= MaxIndexReads {
		return errIndexBudget
	}
	v.bytes += int64(len(b))
	v.reads++
	return v.r.read(b, off)
}

func (v *indexVerifier) chunk(pos, end int64) (chunk, error) {
	if pos < 0 || pos > end || end > v.r.size || end-pos < 8 {
		return chunk{}, fmt.Errorf("index chunk outside source")
	}
	var b [8]byte
	if err := v.read(b[:], pos); err != nil {
		return chunk{}, err
	}
	return chunkBounds(b, pos, end)
}

func (r *Reader) inspectIndexes() error {
	if len(r.indexes) == 0 && !r.indexOverflow {
		return nil
	}
	r.inspection.IndexStatus = IndexValid
	v := indexVerifier{r: r, cache: make(map[int64]indexResult)}
	for _, index := range r.indexes {
		_, err := v.check(index)
		if err == nil {
			continue
		}
		var input *sourceError
		if errors.As(err, &input) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if errors.Is(err, errIndexBudget) {
			r.inspection.IndexStatus = IndexUnverified
			r.diagnostic("index_unverified", index.c.header, index.stream, err.Error())
			return nil
		}
		r.inspection.IndexStatus = IndexInvalid
		r.diagnostic("index_invalid", index.c.header, index.stream, err.Error())
	}
	if r.indexOverflow {
		r.inspection.IndexStatus = IndexUnverified
	}
	return nil
}

func (v *indexVerifier) find(offset int64) (indexChunk, error) {
	i := sort.Search(len(v.r.indexes), func(i int) bool { return v.r.indexes[i].c.header >= offset })
	if i == len(v.r.indexes) || v.r.indexes[i].c.header != offset {
		if v.r.indexOverflow {
			return indexChunk{}, errIndexBudget
		}
		return indexChunk{}, fmt.Errorf("target at offset %d is not a traversed index", offset)
	}
	return v.r.indexes[i], nil
}

func (v *indexVerifier) check(index indexChunk) (uint64, error) {
	if result, ok := v.cache[index.c.header]; ok {
		return result.duration, result.err
	}
	var n uint64
	var err error
	if index.c.id == cc("idx1") {
		err = v.legacy(index.c)
	} else {
		n, err = v.openDML(index, false)
	}
	v.cache[index.c.header] = indexResult{n, err}
	return n, err
}

func (v *indexVerifier) match(refs []reference) error {
	if len(refs) == 0 {
		return nil
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].offset < refs[j].offset })
	i := 0
	for _, span := range v.r.movi {
		if i == len(refs) {
			break
		}
		if refs[i].offset >= span.end {
			continue
		}
		if refs[i].offset < span.start {
			return fmt.Errorf("reference at %d lies outside traversed media", refs[i].offset)
		}
		stack := []cursor{{span.start, span.end, "movi", -1}}
		for len(stack) > 0 && i < len(refs) && refs[i].offset < span.end {
			j := len(stack) - 1
			f := stack[j]
			if f.pos == f.end {
				stack = stack[:j]
				continue
			}
			c, err := v.chunk(f.pos, f.end)
			if err != nil {
				return err
			}
			stack[j].pos = c.next
			if refs[i].offset < c.header {
				return fmt.Errorf("reference at %d is inside payload, not a traversed chunk", refs[i].offset)
			}
			for i < len(refs) && refs[i].offset == c.header {
				ref := refs[i]
				if ref.id != c.id || ref.size != c.size {
					return fmt.Errorf("index reference at %d disagrees with chunk ID/size", c.header)
				}
				i++
			}
			if c.id == cc("LIST") {
				if c.size < 4 || len(stack) >= MaxDepth {
					return fmt.Errorf("invalid indexed media list")
				}
				var b [4]byte
				if err := v.read(b[:], c.payload); err != nil {
					return err
				}
				if string(b[:]) != "rec " {
					return fmt.Errorf("unsupported indexed media list")
				}
				stack = append(stack, cursor{c.payload + 4, c.payload + c.size, "rec ", -1})
			}
		}
	}
	if i != len(refs) {
		return fmt.Errorf("reference at %d is not a traversed media chunk", refs[i].offset)
	}
	return nil
}

func (v *indexVerifier) legacy(c chunk) error {
	if c.size == 0 || c.size%16 != 0 {
		return fmt.Errorf("invalid legacy index array")
	}
	bases := []int64{0}
	for _, span := range v.r.movi {
		if span.end <= c.header {
			bases = []int64{0, span.start - 4, span.start}
		}
	}
	var failure error
	for _, base := range bases {
		failure = v.legacyBase(c, base)
		if failure == nil {
			return nil
		}
		var input *sourceError
		if errors.Is(failure, errIndexBudget) || errors.As(failure, &input) || v.r.ctx.Err() != nil {
			return failure
		}
	}
	return failure
}

func (v *indexVerifier) legacyBase(c chunk, base int64) error {
	refs := make([]reference, 0, min(c.size/16, int64(MaxIndexEntries)))
	for pos := int64(0); pos < c.size; {
		refs = refs[:0]
		end := min(c.size, pos+16*MaxIndexEntries)
		for ; pos < end; pos += 16 {
			var b [16]byte
			if err := v.read(b[:], c.payload+pos); err != nil {
				return err
			}
			id, flags, size := FourCC(b[:4]), u32(b[4:]), int64(u32(b[12:]))
			rel := int64(u32(b[8:]))
			if base > v.r.size || rel > v.r.size-base {
				return fmt.Errorf("legacy reference outside source")
			}
			off := base + rel
			if id == cc("7Fxx") && flags == 0 && size == 0 {
				index, err := v.find(off)
				if err != nil {
					return err
				}
				if index.c.id[0] != 'i' || index.c.id[1] != 'x' {
					return fmt.Errorf("7Fxx target is not a standard index")
				}
				if _, err = v.openDML(index, true); err != nil {
					return err
				}
				continue
			}
			if flags&1 != 0 {
				id = cc("LIST")
			} else if _, suffix, ok := streamID(id); !ok || suffix != "dc" && suffix != "db" && suffix != "wb" {
				return fmt.Errorf("unsupported legacy reference ID %q", id)
			}
			refs = append(refs, reference{off, size, id})
		}
		if err := v.match(refs); err != nil {
			return err
		}
	}
	return nil
}

func (v *indexVerifier) openDML(index indexChunk, standardOnly bool) (uint64, error) {
	c := index.c
	if c.size < 24 {
		return 0, fmt.Errorf("truncated OpenDML index header")
	}
	var b [24]byte
	if err := v.read(b[:], c.payload); err != nil {
		return 0, err
	}
	stride, count := int64(le.Uint16(b[:]))*4, int64(u32(b[4:]))
	id := FourCC(b[8:12])
	stream, suffix, ok := streamID(id)
	if !ok || stream >= len(v.r.header.Streams) || suffix != "dc" && suffix != "db" && suffix != "wb" || index.stream >= 0 && stream != index.stream {
		return 0, fmt.Errorf("invalid OpenDML stream ID")
	}
	if stream == v.r.l.video && suffix == "wb" || stream != v.r.l.video && suffix != "wb" {
		return 0, fmt.Errorf("index stream kind disagrees with chunk ID")
	}
	if c.id != cc("indx") && c.id != cc(fmt.Sprintf("ix%02d", stream)) {
		return 0, fmt.Errorf("index name disagrees with stream ID")
	}
	if b[2] != 0 || b[3] > 1 || b[3] == 0 && stride != 16 || b[3] == 1 && stride != 8 || standardOnly && b[3] != 1 {
		return 0, fmt.Errorf("unsupported OpenDML index type/subtype/stride")
	}
	if count == 0 || count > (c.size-24)/stride {
		return 0, fmt.Errorf("invalid OpenDML entries-in-use count")
	}
	if u32(b[20:]) != 0 || b[3] == 0 && (u32(b[12:]) != 0 || u32(b[16:]) != 0) {
		return 0, fmt.Errorf("nonzero reserved OpenDML fields")
	}
	if b[3] == 1 {
		if result, ok := v.cache[c.header]; ok {
			return result.duration, result.err
		}
		n, err := v.standard(c, id, stream, le.Uint64(b[12:]), count)
		v.cache[c.header] = indexResult{n, err}
		return n, err
	}
	var duration uint64
	for i := int64(0); i < count; i++ {
		var entry [16]byte
		if err := v.read(entry[:], c.payload+24+i*16); err != nil {
			return 0, err
		}
		off := le.Uint64(entry[:])
		if off > uint64(v.r.size) {
			return 0, fmt.Errorf("superindex offset outside source")
		}
		target, err := v.find(int64(off))
		if err != nil {
			return 0, err
		}
		if target.c.id != cc(fmt.Sprintf("ix%02d", stream)) || int64(u32(entry[8:])) != target.c.size+8 {
			return 0, fmt.Errorf("superindex target name/size mismatch")
		}
		// Check expected stream and require a standard target, never recurse into
		// a superindex or an index-shaped sequence inside compressed payload.
		target.stream = stream
		n, err := v.openDML(target, true)
		if err != nil {
			return 0, err
		}
		if n != uint64(u32(entry[12:])) {
			return 0, fmt.Errorf("superindex duration differs from standard index")
		}
		duration += n
	}
	return duration, nil
}

func (v *indexVerifier) standard(c chunk, id FourCC, stream int, base uint64, count int64) (uint64, error) {
	if base > uint64(v.r.size) {
		return 0, fmt.Errorf("standard index base outside source")
	}
	refs := make([]reference, 0, min(count, int64(MaxIndexEntries)))
	var duration uint64
	for i := int64(0); i < count; {
		refs = refs[:0]
		end := min(count, i+MaxIndexEntries)
		for ; i < end; i++ {
			var b [8]byte
			if err := v.read(b[:], c.payload+24+i*8); err != nil {
				return 0, err
			}
			rel, size := uint64(u32(b[:])), int64(u32(b[4:])&0x7fffffff)
			if rel > uint64(v.r.size)-base || base+rel < 8 {
				return 0, fmt.Errorf("standard index reference outside source")
			}
			refs = append(refs, reference{int64(base+rel) - 8, size, id})
			units := int64(1)
			if stream != v.r.l.video {
				align := int64(v.r.l.pcm[stream].align)
				if size%align != 0 {
					return 0, fmt.Errorf("unaligned indexed audio")
				}
				units = size / align
			}
			duration += uint64(units)
		}
		if err := v.match(refs); err != nil {
			return 0, err
		}
	}
	return duration, nil
}
