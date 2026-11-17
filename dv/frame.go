// Copyright (c) 2026 Andreas Eisner. Adapted in part from dvsplit; see LICENSE.
package dv

import (
	"fmt"
	"io"
)

// Rate is an exact number of frames per second.
type Rate struct{ Num, Den int64 }

// Profile describes a supported DV25 system, determined from DIF headers.
type Profile struct {
	System        string
	Width, Height int
	FrameSize     int
	FrameRate     Rate
}

// Info describes one structurally inspected frame. SourceConfirmed means a
// matching VAUX source pack was present, not that compressed contents decoded.
type Info struct {
	Profile         Profile
	SourceConfirmed bool
}

// InspectFrame checks exactly one native DV25 frame without modifying data.
// Every DIF block ID and sequence's DSF flag is checked. Matching VAUX source
// packs confirm DV25; missing packs leave SourceConfirmed false. Recording
// date/time packs, audio status and compressed picture contents remain opaque.
func InspectFrame(data []byte) (Info, error) {
	if len(data) < 4 {
		return Info{}, fmt.Errorf("dv: truncated DIF header: %w", io.ErrUnexpectedEOF)
	}
	p := Profile{"NTSC", 720, 480, 120000, Rate{30000, 1001}}
	if data[3]&0x80 != 0 {
		p = Profile{"PAL", 720, 576, 144000, Rate{25, 1}}
	}
	if len(data) != p.FrameSize {
		if len(data) < p.FrameSize {
			return Info{}, fmt.Errorf("dv: %s frame has %d bytes, needs %d: %w", p.System, len(data), p.FrameSize, io.ErrUnexpectedEOF)
		}
		return Info{}, fmt.Errorf("dv: expected exactly one %s frame of %d bytes, got %d", p.System, p.FrameSize, len(data))
	}
	info := Info{Profile: p}
	for sequence := 0; sequence < len(data)/12000; sequence++ {
		for block := range 150 {
			section, number := 0, 0
			switch {
			case block == 1 || block == 2:
				section, number = 1, block-1
			case block >= 3 && block < 6:
				section, number = 2, block-3
			case block >= 6 && (block-6)%16 == 0:
				section, number = 3, (block-6)/16
			case block >= 6:
				section, number = 4, ((block-6)/16)*15+(block-6)%16-1
			}
			offset := (sequence*150 + block) * 80
			b := data[offset : offset+80]
			if int(b[0]>>5) != section || int(b[1]>>4) != sequence || int(b[2]) != number {
				return Info{}, fmt.Errorf("dv: invalid DIF ID at byte %d (sequence %d, block %d)", offset, sequence, block)
			}
			if section == 0 && (b[3]&0x80 != 0) != (p.System == "PAL") {
				return Info{}, fmt.Errorf("dv: system changes at byte %d", offset)
			}
			if section == 2 {
				for pos := 3; pos+5 <= len(b); pos += 5 {
					if b[pos] == 0x60 {
						if b[pos+3]&0x1f != 0 || (b[pos+3]&0x20 != 0) != (p.System == "PAL") {
							return Info{}, fmt.Errorf("dv: unsupported or contradictory VAUX source at byte %d", offset+pos)
						}
						info.SourceConfirmed = true
					}
				}
			}
		}
	}
	return info, nil
}
