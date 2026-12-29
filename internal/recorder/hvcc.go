package recorder

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/netheril96/tplink-rtc/internal/h265"
)

const (
	hevcNALUHeaderSize = 2
	maxSPSID           = 15
	maxSubLayersMinus1 = 6
	maxChromaFormatIDC = 3
	maxBitDepthMinus8  = 6
	maxExpGolombZeros  = 31
)

// SPSInfo holds the parsed HEVC Sequence Parameter Set fields required to
// construct an ISO/IEC 14496-15 HEVCDecoderConfigurationRecord (hvcC) and
// Matroska video track metadata.
type SPSInfo struct {
	GeneralProfileSpace              uint8
	GeneralTierFlag                  uint8
	GeneralProfileIDC                uint8
	GeneralProfileCompatibilityFlags uint32
	GeneralConstraintIndicatorFlags  [6]byte
	GeneralLevelIDC                  uint8

	MaxSubLayersMinus1    uint8
	TemporalIDNestingFlag uint8

	ChromaFormatIDC         uint8
	SeparateColourPlaneFlag uint8
	BitDepthLumaMinus8      uint8
	BitDepthChromaMinus8    uint8

	CodedWidth  int
	CodedHeight int
	Width       int
	Height      int
}

// RemoveEmulationPrevention preserves the 2-byte HEVC NAL unit header and
// strips 0x00 0x00 0x03 emulation-prevention bytes from the payload (nalu[2:])
// per ITU-T H.265 §7.3.1.
func RemoveEmulationPrevention(nalu []byte) []byte {
	if len(nalu) <= hevcNALUHeaderSize {
		return bytes.Clone(nalu)
	}
	out := make([]byte, 0, len(nalu))
	out = append(out, nalu[0], nalu[1])
	for i := hevcNALUHeaderSize; i < len(nalu); i++ {
		if i+2 < len(nalu) && nalu[i] == 0x00 && nalu[i+1] == 0x00 && nalu[i+2] == 0x03 {
			out = append(out, 0x00, 0x00)
			i += 2
		} else {
			out = append(out, nalu[i])
		}
	}
	return out
}

// ParseSPS parses an HEVC SPS NAL unit (without Annex-B start code) and returns
// its profile/tier/level, chroma, bit depth, and conformance-cropped display
// dimensions.
func ParseSPS(spsNALU []byte) (SPSInfo, error) {
	if len(spsNALU) < hevcNALUHeaderSize {
		return SPSInfo{}, fmt.Errorf("recorder: sps too short (%d bytes)", len(spsNALU))
	}
	if typ := h265.NALUType(spsNALU); typ != h265.NALUTypeSPS {
		return SPSInfo{}, fmt.Errorf("recorder: unexpected sps NALU type %d (want %d)", typ, h265.NALUTypeSPS)
	}

	unpadded := RemoveEmulationPrevention(spsNALU)
	br := bitReader{data: unpadded[hevcNALUHeaderSize:]}

	// sps_video_parameter_set_id (4 bits)
	if _, err := br.readBits(4); err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: sps_video_parameter_set_id: %w", err)
	}
	maxSubLayers, err := br.readBits(3)
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: sps_max_sub_layers_minus1: %w", err)
	}
	if maxSubLayers > maxSubLayersMinus1 {
		return SPSInfo{}, fmt.Errorf("recorder: sps_max_sub_layers_minus1 out of range: %d", maxSubLayers)
	}
	temporalNested, err := br.readFlag()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: sps_temporal_id_nesting_flag: %w", err)
	}

	info := SPSInfo{
		MaxSubLayersMinus1:    uint8(maxSubLayers),
		TemporalIDNestingFlag: temporalNested,
	}

	// profile_tier_level(1, sps_max_sub_layers_minus1) per H.265 §7.3.3
	if err := parseProfileTierLevel(&br, int(maxSubLayers), &info); err != nil {
		return SPSInfo{}, err
	}

	spsID, err := br.readUE()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: sps_seq_parameter_set_id: %w", err)
	}
	if spsID > maxSPSID {
		return SPSInfo{}, fmt.Errorf("recorder: sps_seq_parameter_set_id out of range: %d", spsID)
	}

	chromaFormatIDC, err := br.readUE()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: chroma_format_idc: %w", err)
	}
	if chromaFormatIDC > maxChromaFormatIDC {
		return SPSInfo{}, fmt.Errorf("recorder: chroma_format_idc out of range: %d", chromaFormatIDC)
	}
	info.ChromaFormatIDC = uint8(chromaFormatIDC)

	if chromaFormatIDC == 3 {
		sepPlane, err := br.readFlag()
		if err != nil {
			return SPSInfo{}, fmt.Errorf("recorder: separate_colour_plane_flag: %w", err)
		}
		info.SeparateColourPlaneFlag = sepPlane
	}

	codedW, err := br.readUE()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: pic_width_in_luma_samples: %w", err)
	}
	codedH, err := br.readUE()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: pic_height_in_luma_samples: %w", err)
	}
	if codedW == 0 || codedW > math.MaxInt32 || codedH == 0 || codedH > math.MaxInt32 {
		return SPSInfo{}, fmt.Errorf("recorder: invalid coded dimensions %dx%d", codedW, codedH)
	}

	width := codedW
	height := codedH

	confWinFlag, err := br.readFlag()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: conformance_window_flag: %w", err)
	}
	if confWinFlag == 1 {
		left, err := br.readUE()
		if err != nil {
			return SPSInfo{}, fmt.Errorf("recorder: conf_win_left_offset: %w", err)
		}
		right, err := br.readUE()
		if err != nil {
			return SPSInfo{}, fmt.Errorf("recorder: conf_win_right_offset: %w", err)
		}
		top, err := br.readUE()
		if err != nil {
			return SPSInfo{}, fmt.Errorf("recorder: conf_win_top_offset: %w", err)
		}
		bottom, err := br.readUE()
		if err != nil {
			return SPSInfo{}, fmt.Errorf("recorder: conf_win_bottom_offset: %w", err)
		}

		subW, subH := chromaSubsampling(info.ChromaFormatIDC, info.SeparateColourPlaneFlag)
		cropX := uint64(subW) * (left + right)
		cropY := uint64(subH) * (top + bottom)
		if cropX >= codedW || cropY >= codedH {
			return SPSInfo{}, fmt.Errorf("recorder: conformance crop (%d,%d) exceeds coded dimensions %dx%d", cropX, cropY, codedW, codedH)
		}
		width = codedW - cropX
		height = codedH - cropY
	}

	bitDepthLuma, err := br.readUE()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: bit_depth_luma_minus8: %w", err)
	}
	if bitDepthLuma > maxBitDepthMinus8 {
		return SPSInfo{}, fmt.Errorf("recorder: bit_depth_luma_minus8 out of range: %d", bitDepthLuma)
	}

	bitDepthChroma, err := br.readUE()
	if err != nil {
		return SPSInfo{}, fmt.Errorf("recorder: bit_depth_chroma_minus8: %w", err)
	}
	if bitDepthChroma > maxBitDepthMinus8 {
		return SPSInfo{}, fmt.Errorf("recorder: bit_depth_chroma_minus8 out of range: %d", bitDepthChroma)
	}

	info.BitDepthLumaMinus8 = uint8(bitDepthLuma)
	info.BitDepthChromaMinus8 = uint8(bitDepthChroma)
	info.CodedWidth = int(codedW)
	info.CodedHeight = int(codedH)
	info.Width = int(width)
	info.Height = int(height)
	return info, nil
}

func parseProfileTierLevel(br *bitReader, maxSubLayers int, info *SPSInfo) error {
	space, err := br.readBits(2)
	if err != nil {
		return fmt.Errorf("recorder: general_profile_space: %w", err)
	}
	tier, err := br.readFlag()
	if err != nil {
		return fmt.Errorf("recorder: general_tier_flag: %w", err)
	}
	profileIDC, err := br.readBits(5)
	if err != nil {
		return fmt.Errorf("recorder: general_profile_idc: %w", err)
	}
	compat, err := br.readBits(32)
	if err != nil {
		return fmt.Errorf("recorder: general_profile_compatibility_flags: %w", err)
	}
	var constraints [6]byte
	for i := range constraints {
		b, err := br.readBits(8)
		if err != nil {
			return fmt.Errorf("recorder: general_constraint_indicator_flags[%d]: %w", i, err)
		}
		constraints[i] = byte(b)
	}
	levelIDC, err := br.readBits(8)
	if err != nil {
		return fmt.Errorf("recorder: general_level_idc: %w", err)
	}

	info.GeneralProfileSpace = uint8(space)
	info.GeneralTierFlag = tier
	info.GeneralProfileIDC = uint8(profileIDC)
	info.GeneralProfileCompatibilityFlags = uint32(compat)
	info.GeneralConstraintIndicatorFlags = constraints
	info.GeneralLevelIDC = uint8(levelIDC)

	var subProfilePresent [maxSubLayersMinus1]uint8
	var subLevelPresent [maxSubLayersMinus1]uint8
	for i := range maxSubLayers {
		p, err := br.readFlag()
		if err != nil {
			return fmt.Errorf("recorder: sub_layer_profile_present_flag[%d]: %w", i, err)
		}
		l, err := br.readFlag()
		if err != nil {
			return fmt.Errorf("recorder: sub_layer_level_present_flag[%d]: %w", i, err)
		}
		subProfilePresent[i] = p
		subLevelPresent[i] = l
	}
	if maxSubLayers > 0 {
		for i := maxSubLayers; i < 8; i++ {
			if err := br.skipBits(2); err != nil {
				return fmt.Errorf("recorder: sub_layer reserved_zero_2bits[%d]: %w", i, err)
			}
		}
	}
	for i := range maxSubLayers {
		if subProfilePresent[i] == 1 {
			if err := br.skipBits(88); err != nil {
				return fmt.Errorf("recorder: sub_layer_profile[%d]: %w", i, err)
			}
		}
		if subLevelPresent[i] == 1 {
			if err := br.skipBits(8); err != nil {
				return fmt.Errorf("recorder: sub_layer_level_idc[%d]: %w", i, err)
			}
		}
	}
	return nil
}

func chromaSubsampling(chromaFormatIDC, separateColourPlaneFlag uint8) (subWidthC, subHeightC uint8) {
	if separateColourPlaneFlag == 1 {
		return 1, 1
	}
	switch chromaFormatIDC {
	case 1: // 4:2:0
		return 2, 2
	case 2: // 4:2:2
		return 2, 1
	default: // 0 (monochrome) or 3 (4:4:4)
		return 1, 1
	}
}

// BuildHVCC constructs an ISO/IEC 14496-15 §8.3.3.1.2 HEVCDecoderConfigurationRecord
// (hvcC) from validated HEVC parameter sets along with the parsed SPS metadata.
func BuildHVCC(ps h265.ParameterSets) ([]byte, SPSInfo, error) {
	if !ps.Valid() {
		return nil, SPSInfo{}, errors.New("recorder: incomplete or invalid HEVC parameter sets")
	}
	if len(ps.VPS) > math.MaxUint16 {
		return nil, SPSInfo{}, fmt.Errorf("recorder: VPS length %d exceeds 65535", len(ps.VPS))
	}
	if len(ps.SPS) > math.MaxUint16 {
		return nil, SPSInfo{}, fmt.Errorf("recorder: SPS length %d exceeds 65535", len(ps.SPS))
	}
	if len(ps.PPS) > math.MaxUint16 {
		return nil, SPSInfo{}, fmt.Errorf("recorder: PPS length %d exceeds 65535", len(ps.PPS))
	}

	sps, err := ParseSPS(ps.SPS)
	if err != nil {
		return nil, SPSInfo{}, err
	}

	totalLen := 23 + (5 + len(ps.VPS)) + (5 + len(ps.SPS)) + (5 + len(ps.PPS))
	buf := make([]byte, 0, totalLen)

	// 23-byte fixed HEVCDecoderConfigurationRecord header.
	buf = append(buf,
		1, // configurationVersion = 1
		((sps.GeneralProfileSpace&0x03)<<6)|((sps.GeneralTierFlag&0x01)<<5)|(sps.GeneralProfileIDC&0x1F),
	)
	buf = binary.BigEndian.AppendUint32(buf, sps.GeneralProfileCompatibilityFlags)
	buf = append(buf, sps.GeneralConstraintIndicatorFlags[:]...)
	buf = append(buf,
		sps.GeneralLevelIDC,
		0xF0, 0x00, // reserved(4='1111') | min_spatial_segmentation_idc(12=0)
		0xFC,                                    // reserved(6='111111') | parallelismType(2=0)
		0xFC|(sps.ChromaFormatIDC&0x03),         // reserved(6) | chromaFormat(2)
		0xF8|(sps.BitDepthLumaMinus8&0x07),      // reserved(5) | bitDepthLumaMinus8(3)
		0xF8|(sps.BitDepthChromaMinus8&0x07),    // reserved(5) | bitDepthChromaMinus8(3)
		0x00, 0x00,                              // avgFrameRate = 0
		(((sps.MaxSubLayersMinus1+1)&0x07)<<3)|((sps.TemporalIDNestingFlag&0x01)<<2)|0x03, // constantFrameRate=0, numTemporalLayers, temporalIdNested, lengthSizeMinusOne=3
		3, // numOfArrays = 3 (VPS, SPS, PPS)
	)

	// Parameter set arrays with array_completeness=1.
	type psArray struct {
		naluType uint8
		data     []byte
	}
	for _, arr := range []psArray{
		{h265.NALUTypeVPS, ps.VPS},
		{h265.NALUTypeSPS, ps.SPS},
		{h265.NALUTypePPS, ps.PPS},
	} {
		buf = append(buf, 0x80|(arr.naluType&0x3F))
		buf = binary.BigEndian.AppendUint16(buf, 1) // numNalus = 1
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(arr.data)))
		buf = append(buf, arr.data...)
	}

	return buf, sps, nil
}

// PackHVCCSample converts raw HEVC NAL units into an ISO/IEC 14496-15 §8.4.1
// hvc1 sample by omitting parameter-set NALUs (VPS=32, SPS=33, PPS=34) and
// prefixing each remaining NALU with its 4-byte big-endian byte length.
func PackHVCCSample(nalus [][]byte) []byte {
	total := 0
	for _, nalu := range nalus {
		if len(nalu) == 0 || isParameterSetNALU(nalu) {
			continue
		}
		total += 4 + len(nalu)
	}
	if total == 0 {
		return nil
	}

	out := make([]byte, 0, total)
	for _, nalu := range nalus {
		if len(nalu) == 0 || isParameterSetNALU(nalu) {
			continue
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(nalu)))
		out = append(out, nalu...)
	}
	return out
}

func isParameterSetNALU(nalu []byte) bool {
	switch h265.NALUType(nalu) {
	case h265.NALUTypeVPS, h265.NALUTypeSPS, h265.NALUTypePPS:
		return true
	default:
		return false
	}
}

type bitReader struct {
	data   []byte
	bitPos int
}

func (r *bitReader) remaining() int {
	return len(r.data)*8 - r.bitPos
}

func (r *bitReader) readFlag() (uint8, error) {
	v, err := r.readBits(1)
	if err != nil {
		return 0, err
	}
	return uint8(v), nil
}

func (r *bitReader) readBits(n int) (uint64, error) {
	if n < 0 || n > 64 {
		return 0, fmt.Errorf("invalid bit count %d", n)
	}
	if n > r.remaining() {
		return 0, errors.New("unexpected end of bitstream")
	}
	var val uint64
	for range n {
		byteIdx := r.bitPos >> 3
		bitIdx := 7 - (r.bitPos & 7)
		val = (val << 1) | uint64((r.data[byteIdx]>>bitIdx)&1)
		r.bitPos++
	}
	return val, nil
}

func (r *bitReader) skipBits(n int) error {
	if n < 0 {
		return fmt.Errorf("invalid skip bit count %d", n)
	}
	if n > r.remaining() {
		return errors.New("unexpected end of bitstream")
	}
	r.bitPos += n
	return nil
}

func (r *bitReader) readUE() (uint64, error) {
	leadingZeros := 0
	for {
		bit, err := r.readFlag()
		if err != nil {
			return 0, err
		}
		if bit == 1 {
			break
		}
		leadingZeros++
		if leadingZeros > maxExpGolombZeros {
			return 0, errors.New("exp-golomb value overflow")
		}
	}
	if leadingZeros == 0 {
		return 0, nil
	}
	suffix, err := r.readBits(leadingZeros)
	if err != nil {
		return 0, err
	}
	return ((uint64(1) << leadingZeros) - 1) + suffix, nil
}
