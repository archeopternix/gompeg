package mpeg2

// Header syntax follows ITU-T H.262, clauses 6.2.2 and 6.2.3; validation uses
// the corresponding semantics in 6.3. Only non-scalable Main/Simple profiles
// are supported. Slices and optional extensions are not decoded here.

func parseSequence(b *bits) Sequence {
	s := Sequence{
		Width:           int(b.read(12)),
		Height:          int(b.read(12)),
		AspectRatioCode: uint8(b.read(4)),
		FrameRateCode:   uint8(b.read(4)),
		BitRate:         int64(b.read(18)) * 400,
	}
	b.marker()
	s.VBVBufferSize = int64(b.read(10)) * 16384
	b.require(!b.flag(), "constrained_parameters_flag must be zero in MPEG-2")
	// Matrices are consumed, not retained or rewritten. Coefficients cannot be 0.
	for range 2 {
		if b.flag() {
			for range 64 {
				b.require(b.read(8) != 0, "zero quantiser matrix coefficient")
			}
		}
	}
	s.BaseFrameRate = baseRate(s.FrameRateCode)
	b.require(s.Width != 0 && s.Height != 0, "zero sequence dimension")
	b.require(s.AspectRatioCode >= 1 && s.AspectRatioCode <= 4, "invalid aspect ratio code")
	b.require(s.BaseFrameRate.Den != 0, "invalid frame rate code")
	return s
}

func parseSequenceExtension(b *bits, s Sequence) Sequence {
	s.ProfileLevel = uint8(b.read(8))
	s.Progressive = b.flag()
	s.ChromaFormat = uint8(b.read(2))
	s.Width |= int(b.read(2)) << 12
	s.Height |= int(b.read(2)) << 12
	s.BitRate += (int64(b.read(12)) << 18) * 400
	b.marker()
	s.VBVBufferSize += (int64(b.read(8)) << 10) * 16384
	s.LowDelay = b.flag()
	s.FrameRateExtensionN = uint8(b.read(2))
	s.FrameRateExtensionD = uint8(b.read(5))
	profile, level := s.ProfileLevel>>4, s.ProfileLevel&15
	b.require(profile == 4 || profile == 5, "unsupported profile (only MPEG-2 Main and Simple profiles are supported)")
	b.require(level == 2 || level == 4 || level == 6 || level == 8 || level == 10, "invalid or unsupported level")
	b.require(profile != 5 || level == 8, "Simple profile requires Main level")
	b.require(s.ChromaFormat == 1, "invalid chroma format for Main/Simple profile (requires 4:2:0)")
	b.require(s.BitRate != 0, "zero sequence bitrate")
	b.require(s.VBVBufferSize != 0, "zero VBV buffer size")
	s.FrameRate = reducedRate(
		s.BaseFrameRate.Num*int64(s.FrameRateExtensionN+1),
		s.BaseFrameRate.Den*int64(s.FrameRateExtensionD+1),
	)
	s.HasExtension = true
	return s
}

func parseGOP(b *bits) GOPHeader {
	g := GOPHeader{
		DropFrame: b.flag(),
		Hours:     uint8(b.read(5)),
		Minutes:   uint8(b.read(6)),
	}
	b.marker()
	g.Seconds = uint8(b.read(6))
	g.Pictures = uint8(b.read(6))
	g.Closed = b.flag()
	g.BrokenLink = b.flag()
	b.require(g.Hours < 24 && g.Minutes < 60 && g.Seconds < 60 && g.Pictures < 60, "invalid GOP timecode")
	return g
}

func parsePicture(b *bits, s Sequence) PictureHeader {
	p := PictureHeader{
		TemporalReference: uint16(b.read(10)),
		Type:              PictureType(b.read(3)),
		VBVDelay:          uint16(b.read(16)),
	}
	b.require(p.Type >= PictureI && p.Type <= PictureB, "invalid or unsupported picture coding type")
	b.require(p.Type != PictureB || (!s.LowDelay && s.ProfileLevel>>4 != 5), "B-picture forbidden by low_delay or Simple profile")
	if p.Type == PictureP || p.Type == PictureB {
		b.require(!b.flag(), "full_pel_forward_vector must be zero in MPEG-2")
		b.require(b.read(3) == 7, "forward_f_code must be 7 in MPEG-2")
	}
	if p.Type == PictureB {
		b.require(!b.flag(), "full_pel_backward_vector must be zero in MPEG-2")
		b.require(b.read(3) == 7, "backward_f_code must be 7 in MPEG-2")
	}
	// Extra picture information has no length field. Read it incrementally;
	// the sticky error terminates this loop even for a truncated/corrupt input.
	for b.flag() {
		b.read(8)
	}
	return p
}

func parsePictureCoding(b *bits, s Sequence) PictureCodingExtension {
	var p PictureCodingExtension
	for i := range p.FCode {
		for j := range p.FCode[i] {
			v := uint8(b.read(4))
			p.FCode[i][j] = v
			b.require((v >= 1 && v <= 9) || v == 15, "invalid or reserved picture f_code")
		}
	}
	p.IntraDCPrecision = uint8(b.read(2))
	p.Structure = PictureStructure(b.read(2))
	p.TopFieldFirst = b.flag()
	p.FramePredFrameDCT = b.flag()
	p.ConcealmentMotionVectors = b.flag()
	p.QScaleType = b.flag()
	p.IntraVLCFormat = b.flag()
	p.AlternateScan = b.flag()
	p.RepeatFirstField = b.flag()
	p.Chroma420Type = b.flag()
	p.ProgressiveFrame = b.flag()
	p.CompositeDisplay = b.flag()
	if p.CompositeDisplay {
		p.VAxis = b.flag()
		p.FieldSequence = uint8(b.read(3))
		p.SubCarrier = b.flag()
		p.BurstAmplitude = uint8(b.read(7))
		p.SubCarrierPhase = uint8(b.read(8))
	}
	b.require(p.Structure >= TopField && p.Structure <= FramePicture, "reserved picture structure")
	if p.Structure != FramePicture {
		b.require(!p.TopFieldFirst && !p.FramePredFrameDCT && !p.RepeatFirstField && !p.ProgressiveFrame, "invalid field-picture flags")
	}
	if s.Progressive {
		b.require(p.Structure == FramePicture && p.ProgressiveFrame && p.FramePredFrameDCT, "invalid picture flags for progressive sequence")
		b.require(p.RepeatFirstField || !p.TopFieldFirst, "top_field_first requires repeat_first_field in progressive sequence")
	}
	b.require(!p.RepeatFirstField || p.ProgressiveFrame, "repeat_first_field requires progressive_frame")
	b.require(p.Chroma420Type == p.ProgressiveFrame, "chroma_420_type must equal progressive_frame for 4:2:0")
	return p
}
