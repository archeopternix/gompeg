// Package mpeg2 inspects compressed MPEG-2 video elementary streams and copies
// structurally independent GOP ranges. It does not decode or encode video.
package mpeg2

import "fmt"

// StartCode is the byte following a 00 00 01 prefix.
type StartCode uint8

const (
	CodePicture     StartCode = 0x00
	CodeUserData    StartCode = 0xb2
	CodeSequence    StartCode = 0xb3
	CodeExtension   StartCode = 0xb5
	CodeSequenceEnd StartCode = 0xb7
	CodeGOP         StartCode = 0xb8
)

// IsSlice reports whether the code identifies a slice (0x01 through 0xaf).
func (c StartCode) IsSlice() bool { return c >= 0x01 && c <= 0xaf }

// PictureType describes the coding type, not the display order or cut safety.
type PictureType uint8

const (
	PictureI PictureType = 1
	PictureP PictureType = 2
	PictureB PictureType = 3
)

func (t PictureType) String() string {
	switch t {
	case PictureI:
		return "I"
	case PictureP:
		return "P"
	case PictureB:
		return "B"
	default:
		return fmt.Sprintf("PictureType(%d)", uint8(t))
	}
}

// Rate is an exact rational number of frames per second. Den == 0 means unknown.
type Rate struct{ Num, Den int64 }

// Sequence is a snapshot of the current sequence configuration. Values from the
// basic header are incomplete until HasExtension is true. In particular,
// FrameRate remains unknown until the sequence extension has been read.
type Sequence struct {
	Width, Height       int
	AspectRatioCode     uint8 // 1: square samples; 2: 4:3; 3: 16:9; 4: 2.21:1 display
	FrameRateCode       uint8
	BaseFrameRate       Rate
	FrameRate           Rate
	BitRate             int64 // signalled bound in bits/s, not measured average bitrate
	VBVBufferSize       int64 // bits
	HasExtension        bool
	ProfileLevel        uint8 // raw profile_and_level_indication
	Progressive         bool
	ChromaFormat        uint8 // 1: 4:2:0; zero until the extension is read
	LowDelay            bool
	FrameRateExtensionN uint8
	FrameRateExtensionD uint8
}

// GOPHeader contains raw GOP metadata. Closed alone does not prove that a GOP
// can be decoded independently. Timecode is a label, not a media timestamp.
type GOPHeader struct {
	DropFrame               bool
	Hours, Minutes, Seconds uint8
	Pictures                uint8
	Closed, BrokenLink      bool
}

// PictureHeader describes one coded picture header. An interlaced field picture
// is not a complete frame. Its coding extension is a separate header event.
type PictureHeader struct {
	Type              PictureType
	TemporalReference uint16
	VBVDelay          uint16 // 90 kHz ticks; 0xffff has special VBV semantics
}

// PictureStructure identifies a field picture or frame picture.
type PictureStructure uint8

const (
	TopField     PictureStructure = 1
	BottomField  PictureStructure = 2
	FramePicture PictureStructure = 3
)

// PictureCodingExtension contains the flags following a picture header.
// FCode indexes forward/backward direction, then horizontal/vertical component.
type PictureCodingExtension struct {
	FCode                    [2][2]uint8
	IntraDCPrecision         uint8 // raw code; precision in bits is 8 + this value
	Structure                PictureStructure
	TopFieldFirst            bool
	FramePredFrameDCT        bool
	ConcealmentMotionVectors bool
	QScaleType               bool
	IntraVLCFormat           bool
	AlternateScan            bool
	RepeatFirstField         bool
	Chroma420Type            bool
	ProgressiveFrame         bool
	CompositeDisplay         bool
	VAxis                    bool
	FieldSequence            uint8
	SubCarrier               bool
	BurstAmplitude           uint8
	SubCarrierPhase          uint8
}

// Header identifies a start-code unit in coded stream order. Offset includes
// the three-byte prefix; Size runs to the next prefix or EOF, including stuffing.
// Size is not a complete picture/GOP size or proof that an opaque payload is valid.
// Metadata pointers are owned snapshots and remain valid after subsequent reads.
// Only the metadata appropriate to Code and ExtensionID is non-nil.
type Header struct {
	Offset        int64
	Size          int64
	Code          StartCode
	ExtensionID   uint8     // only meaningful for CodeExtension; 1: sequence, 8: picture coding
	Sequence      *Sequence // populated for CodeSequence and extension ID 1
	GOP           *GOPHeader
	Picture       *PictureHeader
	PictureCoding *PictureCodingExtension
}

func baseRate(code uint8) Rate {
	switch code {
	case 1:
		return Rate{24000, 1001}
	case 2:
		return Rate{24, 1}
	case 3:
		return Rate{25, 1}
	case 4:
		return Rate{30000, 1001}
	case 5:
		return Rate{30, 1}
	case 6:
		return Rate{50, 1}
	case 7:
		return Rate{60000, 1001}
	case 8:
		return Rate{60, 1}
	default:
		return Rate{}
	}
}

func reducedRate(num, den int64) Rate {
	a, b := num, den
	for b != 0 {
		a, b = b, a%b
	}
	return Rate{num / a, den / a}
}
