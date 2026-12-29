package recorder

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"testing"

	"github.com/netheril96/tplink-rtc/internal/h265"
)

const (
	// Real TP-Link 2880x1620 HEVC sprop-* values captured from camera SDP
	// (with leading 4-byte Annex-B 00 00 00 01 prefixes).
	tpLinkSpropVPS = "AAAAAUABDAH//wFgAAADAAADAAADAAADAJasCQ=="
	tpLinkSpropSPS = "AAAAAUIBAQFgAAADAAADAAADAAADAJagAWggBln3ja5JMmuWMAgAAAMACAAAAwCgQA=="
	tpLinkSpropPPS = "AAAAAUQB4HawJkA="
)

func tpLinkParameterSets(t *testing.T) h265.ParameterSets {
	t.Helper()
	decode := func(b64 string) []byte {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("decode base64: %v", err)
		}
		return bytes.Clone(h265.StripAnnexBStartCode(raw))
	}
	ps := h265.ParameterSets{
		VPS: decode(tpLinkSpropVPS),
		SPS: decode(tpLinkSpropSPS),
		PPS: decode(tpLinkSpropPPS),
	}
	if !ps.Valid() {
		t.Fatalf("tpLinkParameterSets invalid: types=%d,%d,%d", h265.NALUType(ps.VPS), h265.NALUType(ps.SPS), h265.NALUType(ps.PPS))
	}
	return ps
}

type bitWriter struct {
	buf    []byte
	cur    byte
	bitCnt uint8
}

func (w *bitWriter) writeBits(val uint64, n int) {
	for i := n - 1; i >= 0; i-- {
		bit := byte((val >> i) & 1)
		w.cur = (w.cur << 1) | bit
		w.bitCnt++
		if w.bitCnt == 8 {
			w.buf = append(w.buf, w.cur)
			w.cur = 0
			w.bitCnt = 0
		}
	}
}

func (w *bitWriter) writeUE(val uint64) {
	v := val + 1
	bitsLen := 0
	for tmp := v; tmp > 0; tmp >>= 1 {
		bitsLen++
	}
	leadingZeros := bitsLen - 1
	w.writeBits(0, leadingZeros)
	w.writeBits(v, bitsLen)
}

func (w *bitWriter) bytes() []byte {
	out := bytes.Clone(w.buf)
	if w.bitCnt > 0 {
		out = append(out, w.cur<<(8-w.bitCnt))
	}
	return out
}

type syntheticSPSOpts struct {
	maxSubLayersMinus1 uint64
	temporalNested     uint64
	subLayerProfile    []bool
	subLayerLevel      []bool
	profileSpace       uint64
	tierFlag           uint64
	profileIDC         uint64
	compatFlags        uint32
	constraints        [6]byte
	levelIDC           uint64
	spsID              uint64
	chromaFormatIDC    uint64
	separatePlaneFlag  uint64
	codedW             uint64
	codedH             uint64
	confWinFlag        uint64
	cropLeft           uint64
	cropRight          uint64
	cropTop            uint64
	cropBottom         uint64
	bitDepthLuma       uint64
	bitDepthChroma     uint64
}

func buildSyntheticSPS(o syntheticSPSOpts) []byte {
	var bw bitWriter
	bw.writeBits(0, 4) // sps_video_parameter_set_id
	bw.writeBits(o.maxSubLayersMinus1, 3)
	bw.writeBits(o.temporalNested, 1)

	// profile_tier_level(1, maxSubLayersMinus1)
	bw.writeBits(o.profileSpace, 2)
	bw.writeBits(o.tierFlag, 1)
	bw.writeBits(o.profileIDC, 5)
	bw.writeBits(uint64(o.compatFlags), 32)
	for _, b := range o.constraints {
		bw.writeBits(uint64(b), 8)
	}
	bw.writeBits(o.levelIDC, 8)

	for i := 0; i < int(o.maxSubLayersMinus1); i++ {
		if i < len(o.subLayerProfile) && o.subLayerProfile[i] {
			bw.writeBits(1, 1)
		} else {
			bw.writeBits(0, 1)
		}
		if i < len(o.subLayerLevel) && o.subLayerLevel[i] {
			bw.writeBits(1, 1)
		} else {
			bw.writeBits(0, 1)
		}
	}
	if o.maxSubLayersMinus1 > 0 {
		for i := int(o.maxSubLayersMinus1); i < 8; i++ {
			bw.writeBits(0, 2)
		}
	}
	for i := 0; i < int(o.maxSubLayersMinus1); i++ {
		if i < len(o.subLayerProfile) && o.subLayerProfile[i] {
			// 88 bits = 11 bytes
			for range 11 {
				bw.writeBits(0xAA, 8)
			}
		}
		if i < len(o.subLayerLevel) && o.subLayerLevel[i] {
			bw.writeBits(120, 8)
		}
	}

	bw.writeUE(o.spsID)
	bw.writeUE(o.chromaFormatIDC)
	if o.chromaFormatIDC == 3 {
		bw.writeBits(o.separatePlaneFlag, 1)
	}
	bw.writeUE(o.codedW)
	bw.writeUE(o.codedH)
	bw.writeBits(o.confWinFlag, 1)
	if o.confWinFlag == 1 {
		bw.writeUE(o.cropLeft)
		bw.writeUE(o.cropRight)
		bw.writeUE(o.cropTop)
		bw.writeUE(o.cropBottom)
	}
	bw.writeUE(o.bitDepthLuma)
	bw.writeUE(o.bitDepthChroma)

	// Prepend 2-byte HEVC SPS header (type 33 << 1 = 0x42, tid = 1).
	nalu := []byte{h265.NALUTypeSPS << 1, 0x01}
	return append(nalu, bw.bytes()...)
}

func TestRemoveEmulationPrevention(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   []byte
		want []byte
	}{
		{"empty", nil, nil},
		{"one byte", []byte{0x42}, []byte{0x42}},
		{"header only", []byte{0x42, 0x01}, []byte{0x42, 0x01}},
		{"header untouched even if zeros", []byte{0x00, 0x00, 0x03, 0x01}, []byte{0x00, 0x00, 0x03, 0x01}},
		{"no epb", []byte{0x42, 0x01, 0x01, 0x02, 0x03}, []byte{0x42, 0x01, 0x01, 0x02, 0x03}},
		{"single epb", []byte{0x42, 0x01, 0x00, 0x00, 0x03, 0x01}, []byte{0x42, 0x01, 0x00, 0x00, 0x01}},
		{"consecutive epb", []byte{0x42, 0x01, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x96}, []byte{0x42, 0x01, 0x00, 0x00, 0x00, 0x00, 0x96}},
		{"triple zero then 03", []byte{0x42, 0x01, 0x00, 0x00, 0x00, 0x03, 0x01}, []byte{0x42, 0x01, 0x00, 0x00, 0x00, 0x01}},
		{"trailing epb", []byte{0x42, 0x01, 0x00, 0x00, 0x03}, []byte{0x42, 0x01, 0x00, 0x00}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			orig := bytes.Clone(tc.in)
			got := RemoveEmulationPrevention(tc.in)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("RemoveEmulationPrevention(%x) = %x, want %x", tc.in, got, tc.want)
			}
			if !bytes.Equal(tc.in, orig) {
				t.Fatalf("input slice was mutated")
			}
		})
	}
}

func TestParseSPSAndBuildHVCCRealTPLink(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)
	hvcc, sps, err := BuildHVCC(ps)
	if err != nil {
		t.Fatalf("BuildHVCC failed: %v", err)
	}

	if sps.Width != 2880 || sps.Height != 1620 {
		t.Fatalf("dimensions = %dx%d, want 2880x1620", sps.Width, sps.Height)
	}
	if sps.CodedWidth != 2880 || sps.CodedHeight != 1624 {
		t.Fatalf("coded dimensions = %dx%d, want 2880x1624", sps.CodedWidth, sps.CodedHeight)
	}
	if sps.GeneralProfileSpace != 0 || sps.GeneralTierFlag != 0 || sps.GeneralProfileIDC != 1 {
		t.Fatalf("profile = (space=%d tier=%d idc=%d), want (0,0,1)", sps.GeneralProfileSpace, sps.GeneralTierFlag, sps.GeneralProfileIDC)
	}
	if sps.GeneralLevelIDC != 150 {
		t.Fatalf("GeneralLevelIDC = %d, want 150", sps.GeneralLevelIDC)
	}
	if sps.MaxSubLayersMinus1 != 0 || sps.TemporalIDNestingFlag != 1 {
		t.Fatalf("subLayers=%d nested=%d, want 0, 1", sps.MaxSubLayersMinus1, sps.TemporalIDNestingFlag)
	}
	if sps.ChromaFormatIDC != 1 || sps.BitDepthLumaMinus8 != 0 || sps.BitDepthChromaMinus8 != 0 {
		t.Fatalf("chroma=%d bitDepth=(%d,%d), want 1,(0,0)", sps.ChromaFormatIDC, sps.BitDepthLumaMinus8, sps.BitDepthChromaMinus8)
	}

	// Verify ISO 14496-15 §8.3.3.1.2 layout.
	wantLen := 23 + (5 + len(ps.VPS)) + (5 + len(ps.SPS)) + (5 + len(ps.PPS))
	if len(hvcc) != wantLen {
		t.Fatalf("len(hvcc) = %d, want %d", len(hvcc), wantLen)
	}
	if hvcc[0] != 1 {
		t.Fatalf("configurationVersion = %d, want 1", hvcc[0])
	}
	if hvcc[1] != 0x01 {
		t.Fatalf("profile byte = 0x%02x, want 0x01", hvcc[1])
	}
	if hvcc[12] != 150 {
		t.Fatalf("general_level_idc = %d, want 150", hvcc[12])
	}
	if hvcc[16] != 0xFD {
		t.Fatalf("chromaFormat byte = 0x%02x, want 0xFD", hvcc[16])
	}
	// byte 21: constantFrameRate=0, numTemporalLayers=1 (001<<3=0x08), temporalIdNested=1 (1<<2=0x04), lengthSizeMinusOne=3 (0x03) -> 0x0F.
	if hvcc[21] != 0x0F {
		t.Fatalf("byte 21 = 0x%02x, want 0x0F", hvcc[21])
	}
	if hvcc[22] != 3 {
		t.Fatalf("numOfArrays = %d, want 3", hvcc[22])
	}

	// Walk all 3 arrays and verify exact NALU types and raw bytes.
	off := 23
	wantArrays := []struct {
		naluType uint8
		data     []byte
	}{
		{h265.NALUTypeVPS, ps.VPS},
		{h265.NALUTypeSPS, ps.SPS},
		{h265.NALUTypePPS, ps.PPS},
	}
	for _, arr := range wantArrays {
		if hvcc[off] != (0x80 | arr.naluType) {
			t.Fatalf("array header = 0x%02x, want 0x%02x", hvcc[off], 0x80|arr.naluType)
		}
		if numNalus := binary.BigEndian.Uint16(hvcc[off+1 : off+3]); numNalus != 1 {
			t.Fatalf("numNalus = %d, want 1", numNalus)
		}
		naluLen := int(binary.BigEndian.Uint16(hvcc[off+3 : off+5]))
		if naluLen != len(arr.data) {
			t.Fatalf("naluLen = %d, want %d", naluLen, len(arr.data))
		}
		if !bytes.Equal(hvcc[off+5:off+5+naluLen], arr.data) {
			t.Fatalf("array NALU type %d payload mismatch", arr.naluType)
		}
		off += 5 + naluLen
	}
}

func TestParseSPSSyntheticVariants(t *testing.T) {
	t.Parallel()

	t.Run("4:4:4 separate_colour_plane_flag uses SubWidthC=1 SubHeightC=1", func(t *testing.T) {
		t.Parallel()
		spsNALU := buildSyntheticSPS(syntheticSPSOpts{
			maxSubLayersMinus1: 0,
			temporalNested:     1,
			profileIDC:         4,
			levelIDC:           120,
			chromaFormatIDC:    3,
			separatePlaneFlag:  1,
			codedW:             1920,
			codedH:             1088,
			confWinFlag:        1,
			cropLeft:           2,
			cropRight:          4,
			cropTop:            1,
			cropBottom:         7,
			bitDepthLuma:       2,
			bitDepthChroma:     2,
		})
		info, err := ParseSPS(spsNALU)
		if err != nil {
			t.Fatalf("ParseSPS failed: %v", err)
		}
		// With separate_colour_plane_flag=1: SubWidthC=1, SubHeightC=1.
		if info.Width != 1914 || info.Height != 1080 {
			t.Fatalf("dimensions = %dx%d, want 1914x1080", info.Width, info.Height)
		}
		if info.SeparateColourPlaneFlag != 1 || info.BitDepthLumaMinus8 != 2 || info.BitDepthChromaMinus8 != 2 {
			t.Fatalf("unexpected fields: %+v", info)
		}
	})

	t.Run("4:2:2 conformance crop uses SubWidthC=2 SubHeightC=1", func(t *testing.T) {
		t.Parallel()
		spsNALU := buildSyntheticSPS(syntheticSPSOpts{
			profileIDC:      1,
			levelIDC:        93,
			chromaFormatIDC: 2,
			codedW:          1280,
			codedH:          720,
			confWinFlag:     1,
			cropLeft:        2,
			cropRight:       3,
			cropTop:         4,
			cropBottom:      6,
		})
		info, err := ParseSPS(spsNALU)
		if err != nil {
			t.Fatalf("ParseSPS failed: %v", err)
		}
		if info.Width != 1270 || info.Height != 710 {
			t.Fatalf("dimensions = %dx%d, want 1270x710", info.Width, info.Height)
		}
	})

	t.Run("sub-layers skip and hvcC numTemporalLayers/temporalIdNested", func(t *testing.T) {
		t.Parallel()
		spsNALU := buildSyntheticSPS(syntheticSPSOpts{
			maxSubLayersMinus1: 2,
			temporalNested:     0,
			subLayerProfile:    []bool{true, false},
			subLayerLevel:      []bool{true, true},
			profileSpace:       1,
			tierFlag:           1,
			profileIDC:         2,
			compatFlags:        0x20000000,
			constraints:        [6]byte{0x90, 0x00, 0x00, 0x00, 0x00, 0x00},
			levelIDC:           153,
			chromaFormatIDC:    1,
			codedW:             640,
			codedH:             360,
			bitDepthLuma:       2,
			bitDepthChroma:     2,
		})
		ps := tpLinkParameterSets(t)
		ps.SPS = spsNALU

		hvcc, info, err := BuildHVCC(ps)
		if err != nil {
			t.Fatalf("BuildHVCC failed: %v", err)
		}
		if info.Width != 640 || info.Height != 360 {
			t.Fatalf("dimensions = %dx%d, want 640x360", info.Width, info.Height)
		}
		// byte 1: (1<<6) | (1<<5) | 2 = 0x62
		if hvcc[1] != 0x62 {
			t.Fatalf("hvcc[1] = 0x%02x, want 0x62", hvcc[1])
		}
		// byte 21: numTemporalLayers = 3 (011<<3 = 0x18), temporalIdNested = 0, lengthSizeMinusOne = 3 -> 0x1B
		if hvcc[21] != 0x1B {
			t.Fatalf("hvcc[21] = 0x%02x, want 0x1B", hvcc[21])
		}
	})
}

func TestParseSPSAndBuildHVCCAdversarial(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)

	// Truncating the real SPS at every length up to the minimum parsed fields must fail cleanly.
	t.Run("truncated real SPS prefixes fail fast", func(t *testing.T) {
		t.Parallel()
		for n := 0; n < 24; n++ {
			if _, err := ParseSPS(ps.SPS[:n]); err == nil {
				t.Fatalf("ParseSPS(ps.SPS[:%d]) succeeded, want error", n)
			}
		}
	})

	malformedCases := []struct {
		name string
		nalu []byte
	}{
		{"nil", nil},
		{"1 byte", []byte{0x42}},
		{"wrong NALU type VPS", ps.VPS},
		{"wrong NALU type PPS", ps.PPS},
		{"all-zero RBSP exp-golomb overflow", append([]byte{h265.NALUTypeSPS << 1, 0x01}, make([]byte, 32)...)},
		{"max_sub_layers_minus1 == 7", buildSyntheticSPS(syntheticSPSOpts{maxSubLayersMinus1: 7, chromaFormatIDC: 1, codedW: 64, codedH: 64})},
		{"sps_id == 16", buildSyntheticSPS(syntheticSPSOpts{spsID: 16, chromaFormatIDC: 1, codedW: 64, codedH: 64})},
		{"chroma_format_idc == 4", buildSyntheticSPS(syntheticSPSOpts{chromaFormatIDC: 4, codedW: 64, codedH: 64})},
		{"zero width", buildSyntheticSPS(syntheticSPSOpts{chromaFormatIDC: 1, codedW: 0, codedH: 64})},
		{"zero height", buildSyntheticSPS(syntheticSPSOpts{chromaFormatIDC: 1, codedW: 64, codedH: 0})},
		{"crop equals coded width", buildSyntheticSPS(syntheticSPSOpts{chromaFormatIDC: 1, codedW: 64, codedH: 64, confWinFlag: 1, cropLeft: 16, cropRight: 16})},
		{"crop exceeds coded height", buildSyntheticSPS(syntheticSPSOpts{chromaFormatIDC: 1, codedW: 64, codedH: 64, confWinFlag: 1, cropBottom: 40})},
		{"bit_depth_luma_minus8 == 7", buildSyntheticSPS(syntheticSPSOpts{chromaFormatIDC: 1, codedW: 64, codedH: 64, bitDepthLuma: 7})},
		{"bit_depth_chroma_minus8 == 7", buildSyntheticSPS(syntheticSPSOpts{chromaFormatIDC: 1, codedW: 64, codedH: 64, bitDepthChroma: 7})},
	}

	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseSPS(tc.nalu); err == nil {
				t.Fatalf("ParseSPS(%s) succeeded, want error", tc.name)
			}
		})
	}

	t.Run("BuildHVCC rejects incomplete parameter sets", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []h265.ParameterSets{
			{},
			{VPS: ps.VPS, SPS: ps.SPS},
			{VPS: ps.VPS, PPS: ps.PPS},
			{SPS: ps.SPS, PPS: ps.PPS},
		} {
			if _, _, err := BuildHVCC(bad); err == nil {
				t.Fatalf("BuildHVCC succeeded on incomplete parameter sets")
			}
		}
	})

	t.Run("BuildHVCC rejects NALU exceeding 65535 bytes", func(t *testing.T) {
		t.Parallel()
		oversize := func(base []byte) []byte {
			out := make([]byte, 65536)
			copy(out, base)
			return out
		}
		for _, tc := range []struct {
			name string
			mod  func(h265.ParameterSets) h265.ParameterSets
		}{
			{"oversize VPS", func(p h265.ParameterSets) h265.ParameterSets { p.VPS = oversize(p.VPS); return p }},
			{"oversize SPS", func(p h265.ParameterSets) h265.ParameterSets { p.SPS = oversize(p.SPS); return p }},
			{"oversize PPS", func(p h265.ParameterSets) h265.ParameterSets { p.PPS = oversize(p.PPS); return p }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if _, _, err := BuildHVCC(tc.mod(ps.Clone())); err == nil {
					t.Fatalf("BuildHVCC(%s) succeeded, want error", tc.name)
				}
			})
		}
	})
}

func TestPackHVCCSample(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)
	sei := []byte{h265.NALUTypePrefixSEI << 1, 0x01, 0xAA, 0xBB}
	idr := []byte{h265.NALUTypeIDR_W_RADL << 1, 0x01, 0x11, 0x22, 0x33}
	suffix := []byte{h265.NALUTypeSuffixSEI << 1, 0x01, 0xCC}

	if got := PackHVCCSample(nil); got != nil {
		t.Fatalf("PackHVCCSample(nil) = %x, want nil", got)
	}
	if got := PackHVCCSample([][]byte{ps.VPS, ps.SPS, ps.PPS, nil}); got != nil {
		t.Fatalf("PackHVCCSample(only PS) = %x, want nil", got)
	}

	got := PackHVCCSample([][]byte{ps.VPS, ps.SPS, ps.PPS, nil, sei, idr, suffix})
	var want []byte
	for _, nalu := range [][]byte{sei, idr, suffix} {
		want = binary.BigEndian.AppendUint32(want, uint32(len(nalu)))
		want = append(want, nalu...)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("PackHVCCSample mismatch:\ngot:  %x\nwant: %x", got, want)
	}
}
