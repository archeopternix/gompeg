// Package mp2 inspects and copies compressed MPEG-1 Audio Layer II frames.
// It does not decode audio, encode PCM, or verify compressed payloads or CRCs.
package mp2

import (
	"fmt"
	"io"
)

// SamplesPerFrame is the number of sample instants per channel in an MPEG-1
// Layer II frame. Stereo still advances the sample position by 1152, not 2304.
const SamplesPerFrame = 1152

// ChannelMode is the raw two-bit channel-mode code in the MPEG audio header.
type ChannelMode uint8

const (
	Stereo ChannelMode = iota
	JointStereo
	DualChannel
	Mono
)

func (m ChannelMode) String() string {
	switch m {
	case Stereo:
		return "stereo"
	case JointStereo:
		return "joint stereo"
	case DualChannel:
		return "dual channel"
	case Mono:
		return "mono"
	default:
		return fmt.Sprintf("ChannelMode(%d)", uint8(m))
	}
}

// Header describes a validated MPEG-1 Layer II header with an indexed bitrate.
// FrameSize includes the four-byte header, optional two-byte CRC and padding.
type Header struct {
	Bitrate       int // bits/s for the entire frame, not per channel
	SampleRate    int // sample instants per second per channel
	Channels      int
	FrameSize     int
	ChannelMode   ChannelMode
	ModeExtension uint8 // raw two bits, meaningful only for joint stereo
	Protected     bool  // a CRC follows the header; its correctness is not verified
	Padding       bool
}

// Frame is one complete, owned compressed frame. Offset counts bytes from the
// first byte supplied to the reader; SampleOffset is the number of sample
// instants per channel preceding this frame. Data remains valid across reads and
// may be retained or changed without affecting the reader.
type Frame struct {
	Offset       int64
	SampleOffset int64
	Header       Header
	Data         []byte
}

// Indexed MPEG-1 Layer II frames are at most 144*384000/32000+1 bytes long.
const maxFrameSize = 1729

// Header syntax follows ISO/IEC 11172-3. The bitrate/channel restrictions are
// also tabulated in ITU-R BR.1352-1, Tables 1 and 2.
func parseHeader(data []byte) (Header, error) {
	if len(data) < 4 {
		return Header{}, fmt.Errorf("truncated MPEG audio header: %w", io.ErrUnexpectedEOF)
	}
	if data[0] != 0xff || data[1]&0xe0 != 0xe0 {
		return Header{}, fmt.Errorf("invalid MPEG audio sync (expected 11 one bits)")
	}
	switch (data[1] >> 3) & 3 {
	case 0:
		return Header{}, fmt.Errorf("unsupported MPEG-2.5 audio version (requires MPEG-1)")
	case 1:
		return Header{}, fmt.Errorf("reserved MPEG audio version")
	case 2:
		return Header{}, fmt.Errorf("unsupported MPEG-2 audio version (requires MPEG-1)")
	}
	switch (data[1] >> 1) & 3 {
	case 0:
		return Header{}, fmt.Errorf("reserved MPEG audio layer")
	case 1:
		return Header{}, fmt.Errorf("unsupported MPEG-1 Layer III (requires Layer II)")
	case 3:
		return Header{}, fmt.Errorf("unsupported MPEG-1 Layer I (requires Layer II)")
	}
	bitrateIndex := data[2] >> 4
	if bitrateIndex == 0 {
		return Header{}, fmt.Errorf("unsupported free-format Layer II bitrate")
	}
	if bitrateIndex == 15 {
		return Header{}, fmt.Errorf("forbidden bitrate index 15")
	}
	rateIndex := (data[2] >> 2) & 3
	if rateIndex == 3 {
		return Header{}, fmt.Errorf("reserved sample-rate code")
	}
	if data[3]&3 == 2 {
		return Header{}, fmt.Errorf("reserved emphasis code")
	}
	bitrates := [...]int{0, 32000, 48000, 56000, 64000, 80000, 96000, 112000, 128000, 160000, 192000, 224000, 256000, 320000, 384000}
	rates := [...]int{44100, 48000, 32000}
	h := Header{
		Bitrate:       bitrates[bitrateIndex],
		SampleRate:    rates[rateIndex],
		Channels:      2,
		ChannelMode:   ChannelMode(data[3] >> 6),
		ModeExtension: (data[3] >> 4) & 3,
		Protected:     data[1]&1 == 0,
		Padding:       data[2]&2 != 0,
	}
	if h.ChannelMode == Mono {
		h.Channels = 1
	}
	switch h.Bitrate {
	case 32000, 48000, 56000, 80000:
		if h.Channels != 1 {
			return Header{}, fmt.Errorf("Layer II bitrate %d requires mono", h.Bitrate)
		}
	case 224000, 256000, 320000, 384000:
		if h.Channels == 1 {
			return Header{}, fmt.Errorf("Layer II bitrate %d requires two channels", h.Bitrate)
		}
	}
	h.FrameSize = 144 * h.Bitrate / h.SampleRate
	if h.Padding {
		h.FrameSize++
	}
	minSize := 4
	if h.Protected {
		minSize += 2
	}
	if h.FrameSize < minSize || h.FrameSize > maxFrameSize {
		return Header{}, fmt.Errorf("invalid Layer II frame size %d", h.FrameSize)
	}
	return h, nil
}
