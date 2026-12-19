// Copyright (c) 2026 Andreas Eisner. Adapted in part from dvsplit; see LICENSE.
package avi

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"math/bits"
	"strings"

	"github.com/archeopternix/gompeg/dv"
)

type pcmFormat struct{ rate, align uint32 }

type layout struct {
	video  int
	dvType int
	pcm    []pcmFormat
}

func parsePCM(s Stream) (pcmFormat, error) {
	b := s.Format
	if len(b) < 16 {
		return pcmFormat{}, fmt.Errorf("truncated PCM format: %w", io.ErrUnexpectedEOF)
	}
	tag := le.Uint16(b)
	if tag != 1 && tag != 0xfffe {
		return pcmFormat{}, fmt.Errorf("unsupported separate audio format 0x%x; PCM required", tag)
	}
	if len(b) != 16 && (len(b) < 18 || int(le.Uint16(b[16:]))+18 > len(b)) {
		return pcmFormat{}, fmt.Errorf("truncated audio format extension: %w", io.ErrUnexpectedEOF)
	}
	channels, rate, byteRate := uint32(le.Uint16(b[2:])), u32(b[4:]), u32(b[8:])
	align, width := uint32(le.Uint16(b[12:])), uint32(le.Uint16(b[14:]))
	if channels == 0 || rate == 0 || width == 0 || width%8 != 0 || align == 0 || align != channels*(width/8) || uint64(byteRate) != uint64(rate)*uint64(align) {
		return pcmFormat{}, fmt.Errorf("inconsistent PCM dimensions or byte rate")
	}
	if tag == 0xfffe {
		guid := []byte{1, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
		if len(b) < 40 || le.Uint16(b[16:]) < 22 {
			return pcmFormat{}, fmt.Errorf("truncated extensible PCM format: %w", io.ErrUnexpectedEOF)
		}
		valid, mask := uint32(le.Uint16(b[18:])), u32(b[20:])
		if !bytes.Equal(b[24:40], guid) || valid == 0 || valid > width || mask != 0 && (uint32(bits.OnesCount32(mask)) != channels || mask & ^uint32(0x3ffff) != 0) {
			return pcmFormat{}, fmt.Errorf("unsupported extensible PCM subtype, precision or channel mask")
		}
	}
	if uint64(s.Rate) != uint64(s.Scale)*uint64(rate) || u32(s.Header[44:]) != align {
		return pcmFormat{}, fmt.Errorf("PCM stream timebase/sample size disagrees with format")
	}
	return pcmFormat{rate, align}, nil
}

func validateHeader(h Header, writing bool) (layout, error) {
	l := layout{video: -1}
	if len(h.Main) < 56 || len(h.Main) > MaxHeaderBytes-32 || len(h.Streams) == 0 || len(h.Streams) > MaxStreams || u32(h.Main[24:]) != uint32(len(h.Streams)) {
		return l, fmt.Errorf("invalid main header or stream count")
	}
	l.pcm = make([]pcmFormat, len(h.Streams))
	budget := int64(len(h.Main)) + 32
	metadata := func(m []MetadataChunk, file bool) error {
		for _, c := range m {
			if int64(len(c.Data)) > MaxHeaderBytes-budget-32 {
				return fmt.Errorf("header/metadata exceeds %d bytes", MaxHeaderBytes)
			}
			budget += int64(len(c.Data)) + 32
			if file {
				if c.ID != cc("LIST") || len(c.Data) < 4 || string(c.Data[:4]) != "INFO" {
					return fmt.Errorf("unsupported file metadata %q", c.ID)
				}
				for p := int64(4); p < int64(len(c.Data)); {
					if int64(len(c.Data))-p < 8 {
						return fmt.Errorf("truncated INFO chunk")
					}
					n := int64(u32(c.Data[p+4:]))
					next := p + 8 + n + (n & 1)
					if next > int64(len(c.Data)) {
						return fmt.Errorf("INFO chunk exceeds list")
					}
					p = next
				}
			} else if c.ID != cc("strn") && c.ID != cc("strd") && c.ID != cc("vprp") {
				return fmt.Errorf("unsupported stream metadata %q", c.ID)
			}
		}
		return nil
	}
	if err := metadata(h.Metadata, true); err != nil {
		return l, err
	}
	if writing && u32(h.Main[20:]) != 0 {
		return l, fmt.Errorf("AVI preroll is unsupported for writing")
	}
	for i, s := range h.Streams {
		if int64(len(s.Header)) > MaxHeaderBytes-budget || int64(len(s.Format)) > MaxHeaderBytes-budget-int64(len(s.Header))-64 {
			return l, fmt.Errorf("header/metadata exceeds %d bytes", MaxHeaderBytes)
		}
		budget += int64(len(s.Header)) + int64(len(s.Format)) + 64
		if len(s.Header) < 56 || s.Scale == 0 || s.Rate == 0 || s.Kind != FourCC(s.Header[:4]) || s.Handler != FourCC(s.Header[4:8]) || s.Scale != u32(s.Header[20:]) || s.Rate != u32(s.Header[24:]) {
			return l, fmt.Errorf("stream %d: invalid or inconsistent strh metadata", i)
		}
		if writing && (u32(s.Header[16:]) != 0 || u32(s.Header[28:]) != 0) {
			return l, fmt.Errorf("stream %d: nonzero start/preroll unsupported for writing", i)
		}
		if err := metadata(s.Metadata, false); err != nil {
			return l, err
		}
		switch s.Kind.String() {
		case "vids", "iavs":
			if l.video >= 0 || !strings.EqualFold(s.Handler.String(), "dvsd") {
				return l, fmt.Errorf("stream %d: exactly one DVSD stream required", i)
			}
			if s.Kind == cc("vids") {
				if len(s.Format) < 40 {
					return l, fmt.Errorf("stream %d: truncated bitmap format: %w", i, io.ErrUnexpectedEOF)
				}
				if u32(s.Format) < 40 || uint64(u32(s.Format)) > uint64(len(s.Format)) || !strings.EqualFold(string(s.Format[16:20]), "dvsd") {
					return l, fmt.Errorf("stream %d: invalid DV bitmap format", i)
				}
			} else if len(s.Format) < 32 {
				return l, fmt.Errorf("stream %d: truncated DVINFO: %w", i, io.ErrUnexpectedEOF)
			}
			if u32(s.Header[44:]) != 0 {
				return l, fmt.Errorf("stream %d: fixed DV sample size unsupported", i)
			}
			l.video = i
		case "auds":
			p, err := parsePCM(s)
			if err != nil {
				return l, fmt.Errorf("stream %d: %w", i, err)
			}
			l.pcm[i] = p
		default:
			return l, fmt.Errorf("unsupported stream kind %q", s.Kind)
		}
	}
	if l.video < 0 {
		return l, fmt.Errorf("missing DV stream")
	}
	l.dvType = 2
	if h.Streams[l.video].Kind == cc("iavs") {
		l.dvType = 1
	}
	if l.dvType == 1 && len(h.Streams) != 1 || l.dvType == 2 && len(h.Streams) == 1 {
		return l, fmt.Errorf("unsupported Type-%d stream layout", l.dvType)
	}
	p := dv.Profile{System: "PAL", Width: 720, Height: 576, FrameSize: 144000, FrameRate: dv.Rate{Num: 25, Den: 1}}
	if u32(h.Main[36:]) == 480 {
		p = dv.Profile{System: "NTSC", Width: 720, Height: 480, FrameSize: 120000, FrameRate: dv.Rate{Num: 30000, Den: 1001}}
	}
	if err := checkProfile(h, l.video, p); err != nil {
		return l, err
	}
	return l, nil
}

func checkProfile(h Header, video int, p dv.Profile) error {
	s := h.Streams[video]
	if uint64(s.Rate)*uint64(p.FrameRate.Den) != uint64(p.FrameRate.Num)*uint64(s.Scale) || u32(h.Main[32:]) != uint32(p.Width) || u32(h.Main[36:]) != uint32(p.Height) {
		return fmt.Errorf("AVI dimensions/timebase disagree with %s DV25", p.System)
	}
	if s.Kind == cc("vids") && (u32(s.Format[4:]) != uint32(p.Width) || u32(s.Format[8:]) != uint32(p.Height)) {
		return fmt.Errorf("bitmap dimensions disagree with DV25")
	}
	return nil
}

func sampleBoundary(frame int64, sampleRate, videoRate, videoScale uint32, rounding int) (int64, error) {
	if frame < 0 || sampleRate == 0 || videoRate == 0 || videoScale == 0 {
		return 0, fmt.Errorf("invalid sample timing")
	}
	hi, lo := bits.Mul64(uint64(frame), uint64(videoScale))
	upper, middle := bits.Mul64(hi, uint64(sampleRate))
	lowerHigh, lower := bits.Mul64(lo, uint64(sampleRate))
	hi, carry := bits.Add64(middle, lowerHigh, 0)
	if upper != 0 || carry != 0 || hi >= uint64(videoRate) {
		return 0, fmt.Errorf("sample boundary overflow")
	}
	q, rem := bits.Div64(hi, lower, uint64(videoRate))
	if rounding == 0 && rem*2 >= uint64(videoRate) || rounding > 0 && rem != 0 {
		if q == math.MaxUint64 {
			return 0, fmt.Errorf("sample boundary overflow")
		}
		q++
	}
	if q > math.MaxInt64 {
		return 0, fmt.Errorf("sample boundary exceeds int64")
	}
	return int64(q), nil
}

// pcmTiming returns the rounding direction for shared cuts and the signed
// endpoint discrepancy in samples beyond ordinary sub-sample rounding.
func pcmTiming(frames, samples int64, rate, videoRate, videoScale uint32) (int, int64, error) {
	if frames <= 0 || samples <= 0 {
		return 0, 0, fmt.Errorf("empty video/audio interval")
	}
	nearest, err := sampleBoundary(frames, rate, videoRate, videoScale, 0)
	if err != nil || samples == nearest {
		return 0, 0, err
	}
	// Round interior cuts toward the observed endpoint so rounding cannot
	// increase the last clip's discrepancy beyond one video frame.
	direction := 1
	if samples < nearest {
		direction = -1
	}
	n, err := sampleBoundary(frames, rate, videoRate, videoScale, direction)
	if err != nil || samples == n {
		return direction, 0, err
	}
	if direction > 0 && frames == math.MaxInt64 {
		return 0, 0, fmt.Errorf("frame boundary overflow")
	}
	// Round the one-frame limit inward to enforce it even at NTSC rates.
	limit, err := sampleBoundary(frames+int64(direction), rate, videoRate, videoScale, -direction)
	if err != nil {
		return 0, 0, err
	}
	if direction < 0 && samples < limit || direction > 0 && samples > limit {
		return 0, 0, fmt.Errorf("audio/video duration differs by more than one video frame")
	}
	return direction, samples - nearest, nil
}

// PCMRange returns [startSample,endSample) for a frame selection. Source totals
// must come from successful inspection. Adjacent intervals share rounded cuts.
// The last interval ends at the observed sample count. This helper does not validate media.
func PCMRange(startFrame, endFrame, sourceFrames, sourceSamples int64, sampleRate, videoRate, videoScale uint32) (startSample, endSample int64, err error) {
	if startFrame < 0 || endFrame <= startFrame || endFrame > sourceFrames {
		return 0, 0, fmt.Errorf("avi: invalid frame interval")
	}
	rounding, _, err := pcmTiming(sourceFrames, sourceSamples, sampleRate, videoRate, videoScale)
	if err != nil {
		return 0, 0, fmt.Errorf("avi: %w", err)
	}
	startSample, err = sampleBoundary(startFrame, sampleRate, videoRate, videoScale, rounding)
	endSample = sourceSamples
	if err == nil && endFrame != sourceFrames {
		endSample, err = sampleBoundary(endFrame, sampleRate, videoRate, videoScale, rounding)
	}
	if err != nil {
		return 0, 0, fmt.Errorf("avi: %w", err)
	}
	if endSample <= startSample || endSample > sourceSamples {
		return 0, 0, fmt.Errorf("avi: empty or out-of-range PCM interval")
	}
	return startSample, endSample, nil
}
