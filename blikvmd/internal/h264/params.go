package h264

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Entropy is the entropy coding mode, which also selects the profile.
type Entropy int

// Entropy coding modes.
const (
	// CAVLC streams are Constrained Baseline profile.
	CAVLC Entropy = iota
	// CABAC streams are Main profile.
	CABAC
)

func (e Entropy) String() string {
	if e == CABAC {
		return "cabac"
	}
	return "cavlc"
}

// Profile indicators (Annex A).
const (
	ProfileBaseline = 66
	ProfileMain     = 77
)

// Log2MaxFrameNum is log2(MaxFrameNum) in every stream this package writes.
const Log2MaxFrameNum = 16

// MaxFrameNum is the frame_num modulus.
const MaxFrameNum = 1 << Log2MaxFrameNum

// Params describes a stream: one SPS (id 0) and one PPS (id 0). All
// pictures are frames with one slice, I or P, every picture is a
// reference picture, max_num_ref_frames is 1 and pic_order_cnt_type is 2,
// so output order equals decoding order.
type Params struct {
	// Width and Height are the visible picture size in luma samples.
	// Both must be even.
	Width, Height int
	// FPS is the nominal frame rate written to the VUI timing info.
	// 0 omits the timing info.
	FPS int
	// Entropy selects CAVLC (Constrained Baseline) or CABAC (Main).
	Entropy Entropy
	// Level is level_idc (for example 41 for level 4.1). 0 selects the
	// lowest level that fits the picture size, FPS and BitRate.
	Level int
	// BitRate in bits per second is used only to pick the level.
	BitRate int
	// CABACInitIDC is cabac_init_idc for P slices (0 to 2).
	CABACInitIDC int
	// ChromaQPOffset is chroma_qp_index_offset (-12 to 12).
	ChromaQPOffset int
	// DisableDeblocking sets disable_deblocking_filter_idc to 1.
	DisableDeblocking bool
	// DeblockAlpha and DeblockBeta are slice_alpha_c0_offset_div2 and
	// slice_beta_offset_div2 (-6 to 6).
	DeblockAlpha, DeblockBeta int
}

// MBWidth returns the picture width in macroblocks.
func (p *Params) MBWidth() int { return (p.Width + 15) / 16 }

// MBHeight returns the picture height in macroblocks.
func (p *Params) MBHeight() int { return (p.Height + 15) / 16 }

// MBs returns PicSizeInMbs.
func (p *Params) MBs() int { return p.MBWidth() * p.MBHeight() }

// CodedWidth returns the macroblock-aligned width.
func (p *Params) CodedWidth() int { return p.MBWidth() * 16 }

// CodedHeight returns the macroblock-aligned height.
func (p *Params) CodedHeight() int { return p.MBHeight() * 16 }

// Validate checks the parameters.
func (p *Params) Validate() error {
	switch {
	case p.Width <= 0 || p.Height <= 0 || p.Width%2 != 0 || p.Height%2 != 0:
		return fmt.Errorf("h264: picture size %dx%d must be positive and even", p.Width, p.Height)
	case p.Width > 8192 || p.Height > 8192:
		return fmt.Errorf("h264: picture size %dx%d too large", p.Width, p.Height)
	case p.Entropy != CAVLC && p.Entropy != CABAC:
		return errors.New("h264: bad entropy mode")
	case p.CABACInitIDC < 0 || p.CABACInitIDC > 2:
		return errors.New("h264: cabac_init_idc must be 0 to 2")
	case p.ChromaQPOffset < -12 || p.ChromaQPOffset > 12:
		return errors.New("h264: chroma_qp_index_offset must be -12 to 12")
	case p.DeblockAlpha < -6 || p.DeblockAlpha > 6 || p.DeblockBeta < -6 || p.DeblockBeta > 6:
		return errors.New("h264: deblocking offsets must be -6 to 6")
	case p.FPS < 0 || p.FPS > 240:
		return errors.New("h264: fps must be 0 to 240")
	}
	if p.Level != 0 {
		if _, ok := levelByIdc(p.Level); !ok {
			return fmt.Errorf("h264: unknown level_idc %d", p.Level)
		}
	}
	return nil
}

// ProfileIdc returns profile_idc.
func (p *Params) ProfileIdc() int {
	if p.Entropy == CABAC {
		return ProfileMain
	}
	return ProfileBaseline
}

// Constraints returns the byte with constraint_set0..5 flags and the two
// reserved zero bits. Constrained Baseline sets constraint_set0, 1 and 2
// (A.2.1.1); Main sets none.
func (p *Params) Constraints() byte {
	if p.Entropy == CABAC {
		return 0
	}
	return 0xe0
}

type level struct {
	idc      int
	maxMBPS  int
	maxFS    int
	maxBRkbs int
}

// Table A-1, MaxBR for Baseline and Main in units of 1000 bit/s.
var levels = []level{ //nolint:gochecknoglobals // lookup table from the standard
	{10, 1485, 99, 64},
	{11, 3000, 396, 192},
	{12, 6000, 396, 384},
	{13, 11880, 396, 768},
	{20, 11880, 396, 2000},
	{21, 19800, 792, 4000},
	{22, 20250, 1620, 4000},
	{30, 40500, 1620, 10000},
	{31, 108000, 3600, 14000},
	{32, 216000, 5120, 20000},
	{40, 245760, 8192, 20000},
	{41, 245760, 8192, 50000},
	{42, 522240, 8704, 50000},
	{50, 589824, 22080, 135000},
	{51, 983040, 36864, 240000},
	{52, 2073600, 36864, 240000},
}

func levelByIdc(idc int) (level, bool) {
	for _, l := range levels {
		if l.idc == idc {
			return l, true
		}
	}
	return level{}, false
}

// LevelIdc returns level_idc: Level if set, else the lowest level whose
// frame size, macroblock rate and bit rate fit. Frame width and height must each fit sqrt(8*MaxFS) (A.3.1).
func (p *Params) LevelIdc() int {
	if p.Level != 0 {
		return p.Level
	}
	fps := p.FPS
	if fps == 0 {
		fps = 30
	}
	fs := p.MBs()
	mbps := fs * fps
	br := p.BitRate
	for _, l := range levels {
		if fs > l.maxFS || mbps > l.maxMBPS || br > l.maxBRkbs*1000 {
			continue
		}
		if p.MBWidth()*p.MBWidth() > 8*l.maxFS || p.MBHeight()*p.MBHeight() > 8*l.maxFS {
			continue
		}
		return l.idc
	}
	return 52
}

// Codec returns the RFC 6381 codec string, for example "avc1.4D0029".
func (p *Params) Codec() string {
	return fmt.Sprintf("avc1.%02X%02X%02X", p.ProfileIdc(), p.Constraints(), p.LevelIdc())
}

// ProfileLevelID returns the SDP profile-level-id (RFC 6184) for the
// profile, at level 3.1 as browsers offer it.
func (p *Params) ProfileLevelID() string {
	return fmt.Sprintf("%02x%02x1f", p.ProfileIdc(), p.Constraints())
}

// VUI colour description written by SPS. The capture delivers JPEG, which
// is full-range BT.601 YCbCr of an sRGB picture.
const (
	ColourPrimariesBT709      = 1
	TransferSRGB              = 13
	MatrixBT601               = 6
	VideoFormatUnspecified    = 5
	AspectRatioSquare         = 1
	log2MaxMVLength           = 15
	maxDecFrameBuffering      = 1
	numUnitsInTickPerFrameDiv = 1
)

// SPS returns the sequence parameter set RBSP (7.3.2.1.1).
func (p *Params) SPS() []byte {
	var w BitWriter
	w.Byte(byte(p.ProfileIdc())) //nolint:gosec // profile_idc is 66 or 77
	w.Byte(p.Constraints())
	w.Byte(byte(p.LevelIdc())) //nolint:gosec // Validate keeps level_idc to Table A-1
	w.UE(0)
	w.UE(Log2MaxFrameNum - 4)
	w.UE(2)
	w.UE(1)
	w.Flag(false)
	w.UE(uint32(p.MBWidth() - 1))  //nolint:gosec // Validate keeps Width in [2,8192]
	w.UE(uint32(p.MBHeight() - 1)) //nolint:gosec // Validate keeps Height in [2,8192]
	w.Flag(true)
	w.Flag(true)
	cropR := (p.CodedWidth() - p.Width) / 2
	cropB := (p.CodedHeight() - p.Height) / 2
	crop := cropR != 0 || cropB != 0
	w.Flag(crop)
	if crop {
		w.UE(0)
		w.UE(uint32(cropR)) //nolint:gosec // cropR is in [0,7]
		w.UE(0)
		w.UE(uint32(cropB)) //nolint:gosec // cropB is in [0,7]
	}
	w.Flag(true)
	p.writeVUI(&w)
	w.Trailing()
	return w.Bytes()
}

// writeVUI writes vui_parameters() (E.1.1). bitstream_restriction with
// max_num_reorder_frames 0 and max_dec_frame_buffering 1 lets decoders
// output each picture as soon as it is decoded.
func (p *Params) writeVUI(w *BitWriter) {
	w.Flag(true)
	w.Byte(AspectRatioSquare)
	w.Flag(false)
	w.Flag(true)
	w.Bits(VideoFormatUnspecified, 3)
	w.Flag(true)
	w.Flag(true)
	w.Byte(ColourPrimariesBT709)
	w.Byte(TransferSRGB)
	w.Byte(MatrixBT601)
	w.Flag(false)
	w.Flag(p.FPS > 0)
	if p.FPS > 0 {
		w.Bits(numUnitsInTickPerFrameDiv, 32)
		w.Bits(uint64(2*p.FPS), 32)
		w.Flag(false)
	}
	w.Flag(false)
	w.Flag(false)
	w.Flag(false)
	w.Flag(true)
	w.Flag(true)
	w.UE(0)
	w.UE(0)
	w.UE(log2MaxMVLength)
	w.UE(log2MaxMVLength)
	w.UE(0)
	w.UE(maxDecFrameBuffering)
}

// PPS returns the picture parameter set RBSP (7.3.2.2). pic_init_qp is
// 26, so slice_qp_delta is QP - 26.
func (p *Params) PPS() []byte {
	var w BitWriter
	w.UE(0)
	w.UE(0)
	w.Flag(p.Entropy == CABAC)
	w.Flag(false)
	w.UE(0)
	w.UE(0)
	w.UE(0)
	w.Flag(false)
	w.Bits(0, 2)
	w.SE(0)
	w.SE(0)
	w.SE(int32(p.ChromaQPOffset)) //nolint:gosec // Validate keeps it in [-12,12]
	w.Flag(true)
	w.Flag(false)
	w.Flag(false)
	w.Trailing()
	return w.Bytes()
}

// SPSNAL returns the SPS NAL unit without start code.
func (p *Params) SPSNAL() []byte { return NAL(3, NALSPS, p.SPS()) }

// PPSNAL returns the PPS NAL unit without start code.
func (p *Params) PPSNAL() []byte { return NAL(3, NALPPS, p.PPS()) }

// AVCC returns an AVCDecoderConfigurationRecord (ISO/IEC 14496-15
// 5.3.3.1) with 4-byte NAL lengths, as WebCodecs takes for "avc" format.
func AVCC(sps, pps []byte) []byte {
	b := []byte{1, sps[1], sps[2], sps[3], 0xfc | 3, 0xe0 | 1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps))) //nolint:gosec // parameter sets are far below 64 KiB
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps))) //nolint:gosec // parameter sets are far below 64 KiB
	return append(b, pps...)
}
