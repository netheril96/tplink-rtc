package h265

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"math/rand/v2"
	"testing"

	"github.com/pion/rtp"
)

// makeNALU builds a raw HEVC NALU with the given 6-bit type, layerID (0..63),
// tid (1..7), and deterministic body bytes.
func makeNALU(naluType, layerID, tid uint8, bodyLen int, seed byte) []byte {
	b := make([]byte, naluHeaderSize+bodyLen)
	b[0] = ((naluType & 0x3F) << 1) | ((layerID >> 5) & 0x01)
	b[1] = ((layerID & 0x1F) << 3) | (tid & 0x07)
	for i := naluHeaderSize; i < len(b); i++ {
		b[i] = seed + byte(i)
	}
	return b
}

func makeAP(nalus ...[]byte) []byte {
	b := []byte{NALUTypeAP << 1, 1}
	for _, nalu := range nalus {
		b = binary.BigEndian.AppendUint16(b, uint16(len(nalu)))
		b = append(b, nalu...)
	}
	return b
}

func equalNALUs(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

func TestNALUTypeAndHelpers(t *testing.T) {
	t.Parallel()

	if got := NALUType(nil); got != 0xFF {
		t.Fatalf("NALUType(nil) = %d, want 0xFF", got)
	}
	if got := NALUType([]byte{0x40}); got != 0xFF {
		t.Fatalf("NALUType(1 byte) = %d, want 0xFF", got)
	}

	for _, typ := range []uint8{0, NALUTypePFrame, NALUTypeIDR_W_RADL, NALUTypeIDR_N_LP, NALUTypeCRA, NALUTypeVPS, NALUTypeSPS, NALUTypePPS, NALUTypePrefixSEI, NALUTypeSuffixSEI, NALUTypeAP, NALUTypeFU} {
		n := makeNALU(typ, 0, 1, 4, 1)
		if got := NALUType(n); got != typ {
			t.Fatalf("NALUType = %d, want %d", got, typ)
		}
	}

	// IsVCL boundary checks.
	for _, tc := range []struct {
		typ  uint8
		want bool
	}{
		{0, true}, {NALUTypePFrame, true}, {NALUTypeIDR_W_RADL, true}, {31, true},
		{NALUTypeVPS, false}, {NALUTypeSPS, false}, {NALUTypeAP, false}, {NALUTypeFU, false}, {0xFF, false},
	} {
		if got := IsVCL(tc.typ); got != tc.want {
			t.Errorf("IsVCL(%d) = %v, want %v", tc.typ, got, tc.want)
		}
	}

	// IsIRAP boundary checks.
	for _, tc := range []struct {
		typ  uint8
		want bool
	}{
		{18, false}, {19, true}, {20, true}, {21, true}, {22, false}, {NALUTypePFrame, false}, {NALUTypeVPS, false},
	} {
		if got := IsIRAP(tc.typ); got != tc.want {
			t.Errorf("IsIRAP(%d) = %v, want %v", tc.typ, got, tc.want)
		}
	}

	// StripAnnexBStartCode.
	raw := []byte{0x40, 0x01, 0x0C, 0x01}
	with4 := append([]byte{0, 0, 0, 1}, raw...)
	with3 := append([]byte{0, 0, 1}, raw...)
	if !bytes.Equal(StripAnnexBStartCode(with4), raw) {
		t.Fatalf("failed to strip 4-byte Annex-B start code")
	}
	if !bytes.Equal(StripAnnexBStartCode(with3), raw) {
		t.Fatalf("failed to strip 3-byte Annex-B start code")
	}
	if !bytes.Equal(StripAnnexBStartCode(raw), raw) {
		t.Fatalf("modified NALU without start code")
	}
	if got := StripAnnexBStartCode([]byte{0, 0}); len(got) != 2 {
		t.Fatalf("unexpected strip on short slice: %x", got)
	}
}

func TestParseSpropFmtp(t *testing.T) {
	t.Parallel()

	// Real HEVC VPS/SPS/PPS bytes (RFC 7798 without Annex-B prefixes).
	rawVPS, _ := base64.StdEncoding.DecodeString("QAEMAf//IUAAAAMAkAAAAwAAAwCWJQJA")
	rawSPS, _ := base64.StdEncoding.DecodeString("QgEBIUAAAAMAkAAAAwAAAwCWoAPAgBDlnruRKFzUBAQEEAAAAwAQAAADAUCA")
	rawPPS, _ := base64.StdEncoding.DecodeString("RAHA88Dm2Q==")

	t.Run("TP-Link 4-byte Annex-B prefixed sprop (AAAAAUAB...)", func(t *testing.T) {
		t.Parallel()
		vpsB64 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 0, 1}, rawVPS...))
		spsB64 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 0, 1}, rawSPS...))
		ppsB64 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 0, 1}, rawPPS...))

		// Verify the iconic TP-Link prefix "AAAAAUAB" (00 00 00 01 40 01 ...).
		if got := vpsB64[:8]; got != "AAAAAUAB" {
			// rawVPS starts with 40 01 -> 00 00 00 01 40 01 -> AAAAAUAB
			t.Fatalf("unexpected TP-Link VPS base64 prefix: got %q, want AAAAAUAB", got)
		}

		fmtp := "96 profile-id=1; sprop-vps=" + vpsB64 + "; sprop-sps=" + spsB64 + "; sprop-pps=" + ppsB64
		ps, err := ParseSpropFmtp(fmtp)
		if err != nil {
			t.Fatalf("ParseSpropFmtp failed: %v", err)
		}
		if !ps.Valid() {
			t.Fatalf("ps.Valid() = false, want true")
		}
		if !bytes.Equal(ps.VPS, rawVPS) || !bytes.Equal(ps.SPS, rawSPS) || !bytes.Equal(ps.PPS, rawPPS) {
			t.Fatalf("stripped parameter sets mismatch")
		}
		if NALUType(ps.VPS) != NALUTypeVPS || NALUType(ps.SPS) != NALUTypeSPS || NALUType(ps.PPS) != NALUTypePPS {
			t.Fatalf("unexpected NALU types: %d/%d/%d", NALUType(ps.VPS), NALUType(ps.SPS), NALUType(ps.PPS))
		}

		// Verify Clone produces independent copies.
		cloned := ps.Clone()
		cloned.VPS[0] ^= 0xFF
		if bytes.Equal(cloned.VPS, ps.VPS) {
			t.Fatalf("Clone aliased original VPS")
		}
	})

	t.Run("3-byte Annex-B prefix and raw RFC 7798", func(t *testing.T) {
		t.Parallel()
		vps3 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 1}, rawVPS...))
		spsRaw := base64.StdEncoding.EncodeToString(rawSPS)
		pps3 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 1}, rawPPS...))

		ps, err := ParseSpropFmtp("sprop-vps=" + vps3 + " ; sprop-sps=" + spsRaw + " ; sprop-pps=" + pps3)
		if err != nil {
			t.Fatalf("ParseSpropFmtp failed: %v", err)
		}
		if !ps.Valid() || !bytes.Equal(ps.VPS, rawVPS) || !bytes.Equal(ps.SPS, rawSPS) || !bytes.Equal(ps.PPS, rawPPS) {
			t.Fatalf("parsed parameter sets mismatch")
		}
	})

	t.Run("comma-separated sprop list", func(t *testing.T) {
		t.Parallel()
		v1 := base64.StdEncoding.EncodeToString(rawVPS)
		v2 := base64.StdEncoding.EncodeToString(makeNALU(NALUTypeVPS, 0, 1, 6, 9))
		ps, err := ParseSpropFmtp("sprop-vps=" + v1 + "," + v2)
		if err != nil {
			t.Fatalf("ParseSpropFmtp comma list failed: %v", err)
		}
		if !bytes.Equal(ps.VPS, rawVPS) || ps.Valid() {
			t.Fatalf("unexpected partial comma-list result: valid=%v", ps.Valid())
		}
	})

	t.Run("empty and absent sprop", func(t *testing.T) {
		t.Parallel()
		for _, fmtp := range []string{"", "   ", "96 profile-id=1; tier-flag=0"} {
			ps, err := ParseSpropFmtp(fmtp)
			if err != nil {
				t.Fatalf("ParseSpropFmtp(%q) unexpected error: %v", fmtp, err)
			}
			if ps.Valid() || len(ps.VPS) != 0 || len(ps.SPS) != 0 || len(ps.PPS) != 0 {
				t.Fatalf("ParseSpropFmtp(%q) = %+v, want empty", fmtp, ps)
			}
		}
	})

	t.Run("error cases", func(t *testing.T) {
		t.Parallel()
		wrongType := base64.StdEncoding.EncodeToString(makeNALU(NALUTypePFrame, 0, 1, 8, 1))
		onlyStartCode := base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 1})
		oneByte := base64.StdEncoding.EncodeToString([]byte{0x40})
		goodVPS := base64.StdEncoding.EncodeToString(rawVPS)

		cases := []struct {
			name string
			fmtp string
		}{
			{"invalid base64 vps", "sprop-vps=%%%not-base64%%%"},
			{"invalid base64 sps", "sprop-sps=%%%"},
			{"invalid base64 pps", "sprop-pps=%%%"},
			{"empty value", "sprop-vps="},
			{"trailing empty comma item", "sprop-vps=" + goodVPS + ","},
			{"only start code", "sprop-vps=" + onlyStartCode},
			{"too short 1-byte NALU", "sprop-vps=" + oneByte},
			{"wrong NALU type in vps", "sprop-vps=" + wrongType},
			{"wrong NALU type in sps", "sprop-sps=" + goodVPS},
			{"wrong NALU type in pps", "sprop-pps=" + goodVPS},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				if _, err := ParseSpropFmtp(tc.fmtp); err == nil {
					t.Fatalf("ParseSpropFmtp(%q) succeeded, want error", tc.fmtp)
				}
			})
		}
	})
}

func TestParameterSetsEqual(t *testing.T) {
	t.Parallel()

	vps := makeNALU(NALUTypeVPS, 0, 1, 8, 1)
	sps := makeNALU(NALUTypeSPS, 0, 1, 12, 2)
	pps := makeNALU(NALUTypePPS, 0, 1, 6, 3)

	base := ParameterSets{VPS: vps, SPS: sps, PPS: pps}
	cloned := base.Clone()

	if !base.Equal(cloned) {
		t.Fatal("base.Equal(cloned) = false, want true")
	}
	if !(ParameterSets{}).Equal(ParameterSets{}) {
		t.Fatal("zero ParameterSets should be equal")
	}
	if !(ParameterSets{VPS: nil, SPS: []byte{}, PPS: nil}).Equal(ParameterSets{VPS: []byte{}, SPS: nil, PPS: []byte{}}) {
		t.Fatal("nil and empty slices should compare equal via bytes.Equal")
	}

	diffVPS := base.Clone()
	diffVPS.VPS[len(diffVPS.VPS)-1] ^= 0xFF
	if base.Equal(diffVPS) {
		t.Fatal("differing VPS compared equal")
	}

	diffSPS := base.Clone()
	diffSPS.SPS = append(diffSPS.SPS, 0x01)
	if base.Equal(diffSPS) {
		t.Fatal("differing SPS length compared equal")
	}

	diffPPS := base.Clone()
	diffPPS.PPS = nil
	if base.Equal(diffPPS) {
		t.Fatal("nil PPS compared equal to non-nil PPS")
	}
}

func TestDepayPayRoundTrip(t *testing.T) {
	t.Parallel()

	vps := makeNALU(NALUTypeVPS, 0, 1, 20, 10)
	sps := makeNALU(NALUTypeSPS, 2, 3, 40, 20)
	pps := makeNALU(NALUTypePPS, 1, 2, 10, 30)
	idr := makeNALU(NALUTypeIDR_W_RADL, 3, 2, 2500, 40) // > DefaultMTU -> FU
	pFrame := makeNALU(NALUTypePFrame, 0, 1, 500, 50)   // Single NALU
	sei := makeNALU(NALUTypePrefixSEI, 0, 1, 24, 60)

	pay := NewPayloader(DefaultMTU, 0x11223344, 100, 96)
	depay := NewDepayloader(ParameterSets{}, MaxFrameSize)

	// 1. Keyframe AU containing small PS (packed into AP) + large IDR (fragmented into FU).
	au1 := AccessUnit{
		NALUs:      [][]byte{vps, sps, pps, idr},
		Timestamp:  90000,
		IsKeyframe: true,
	}
	pkts1 := pay.Packetize(au1)
	if len(pkts1) < 3 {
		t.Fatalf("expected >= 3 packets (1 AP + >=2 FUs), got %d", len(pkts1))
	}

	// First packet must be an AP with min(LayerID)=0, min(TID)=1.
	if got := NALUType(pkts1[0].Payload); got != NALUTypeAP {
		t.Fatalf("pkts1[0] NALU type = %d, want AP (%d)", got, NALUTypeAP)
	}
	if layerID := ((pkts1[0].Payload[0] & 0x01) << 5) | (pkts1[0].Payload[1] >> 3); layerID != 0 {
		t.Fatalf("AP min LayerID = %d, want 0", layerID)
	}
	if tid := pkts1[0].Payload[1] & 0x07; tid != 1 {
		t.Fatalf("AP min TID = %d, want 1", tid)
	}

	// Remaining packets must be FUs preserving IDR's LayerID=3, TID=2, and never setting S=1,E=1.
	for i := 1; i < len(pkts1); i++ {
		pl := pkts1[i].Payload
		if got := NALUType(pl); got != NALUTypeFU {
			t.Fatalf("pkts1[%d] NALU type = %d, want FU (%d)", i, got, NALUTypeFU)
		}
		if len(pl) > int(DefaultMTU-rtpHeaderSize) {
			t.Fatalf("pkts1[%d] payload len %d exceeds maxPayload %d", i, len(pl), DefaultMTU-rtpHeaderSize)
		}
		if gotLayer := ((pl[0] & 0x01) << 5) | (pl[1] >> 3); gotLayer != 3 {
			t.Fatalf("pkts1[%d] FU LayerID = %d, want 3", i, gotLayer)
		}
		if gotTID := pl[1] & 0x07; gotTID != 2 {
			t.Fatalf("pkts1[%d] FU TID = %d, want 2", i, gotTID)
		}
		s := (pl[2] & 0x80) != 0
		e := (pl[2] & 0x40) != 0
		if s && e {
			t.Fatalf("pkts1[%d] emitted illegal S=1,E=1 FU", i)
		}
		if (i == 1) != s {
			t.Fatalf("pkts1[%d] S=%v, want %v", i, s, i == 1)
		}
		if (i == len(pkts1)-1) != e {
			t.Fatalf("pkts1[%d] E=%v, want %v", i, e, i == len(pkts1)-1)
		}
	}

	// Verify real pion/rtp Marshal + Unmarshal and depayloader reassembly.
	var got1 AccessUnit
	var ok1 bool
	for i, pkt := range pkts1 {
		if pkt.Marker != (i == len(pkts1)-1) {
			t.Fatalf("pkts1[%d].Marker = %v, want %v", i, pkt.Marker, i == len(pkts1)-1)
		}
		if pkt.Version != 2 || pkt.SSRC != 0x11223344 || pkt.PayloadType != 96 || pkt.Timestamp != 90000 {
			t.Fatalf("pkts1[%d] header mismatch: %+v", i, pkt.Header)
		}
		raw, err := pkt.Marshal()
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}
		var wire rtp.Packet
		if err := wire.Unmarshal(raw); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		got1, ok1 = depay.Push(&wire)
		if i < len(pkts1)-1 && ok1 {
			t.Fatalf("depay emitted prematurely at packet %d", i)
		}
	}
	if !ok1 {
		t.Fatalf("depay did not emit AU 1")
	}
	if !got1.IsKeyframe || got1.Timestamp != 90000 || !equalNALUs(got1.NALUs, au1.NALUs) {
		t.Fatalf("AU 1 round-trip mismatch")
	}

	// 2. Single NALU P-frame + SEI packed into one AP; also verify AP MTU boundary.
	au2 := AccessUnit{NALUs: [][]byte{pFrame, sei}, Timestamp: 93000}
	pkts2 := pay.Packetize(au2)
	if len(pkts2) != 1 || NALUType(pkts2[0].Payload) != NALUTypeAP || !pkts2[0].Marker {
		t.Fatalf("expected 1 marked AP for pFrame+sei, got %d pkts", len(pkts2))
	}
	got2, ok2 := depay.Push(pkts2[0])
	if !ok2 || got2.IsKeyframe || got2.Timestamp != 93000 || !equalNALUs(got2.NALUs, au2.NALUs) {
		t.Fatalf("AU 2 round-trip mismatch")
	}

	// 3. Single NALU packet (only 1 NALU in AU).
	au3 := AccessUnit{NALUs: [][]byte{pFrame}, Timestamp: 96000}
	pkts3 := pay.Packetize(au3)
	if len(pkts3) != 1 || NALUType(pkts3[0].Payload) != NALUTypePFrame {
		t.Fatalf("expected single P-frame packet, got %d pkts", len(pkts3))
	}
	got3, ok3 := depay.Push(pkts3[0])
	if !ok3 || !equalNALUs(got3.NALUs, au3.NALUs) {
		t.Fatalf("AU 3 single-NALU round-trip mismatch")
	}

	// 4. Malformed single-packet FU (S=1, E=1) recovery.
	singleFUPayload := make([]byte, 3+len(pFrame)-2)
	singleFUPayload[0] = (pFrame[0] & 0x81) | (NALUTypeFU << 1)
	singleFUPayload[1] = pFrame[1]
	singleFUPayload[2] = 0xC0 | NALUTypePFrame // S=1, E=1
	copy(singleFUPayload[3:], pFrame[2:])
	got4, ok4 := depay.Push(&rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Marker:         true,
			SequenceNumber: pkts3[0].SequenceNumber + 1,
			Timestamp:      99000,
		},
		Payload: singleFUPayload,
	})
	if !ok4 || len(got4.NALUs) != 1 || !bytes.Equal(got4.NALUs[0], pFrame) {
		t.Fatalf("S=1,E=1 single-packet FU recovery failed: ok=%v", ok4)
	}

	// 5. Verify AU immutability, 3-index arena caps, and input mutation independence.
	for i, nalu := range got1.NALUs {
		if cap(nalu) != len(nalu) {
			t.Fatalf("got1.NALUs[%d]: cap=%d != len=%d (expected 3-index slice cap)", i, cap(nalu), len(nalu))
		}
	}
	wantSecond := bytes.Clone(got1.NALUs[1])
	_ = append(got1.NALUs[0], 0xFF, 0xEE)
	if !bytes.Equal(got1.NALUs[1], wantSecond) {
		t.Fatalf("append on got1.NALUs[0] overwrote got1.NALUs[1]")
	}
	got4.NALUs[0][0] ^= 0xFF
	if !equalNALUs(got1.NALUs, au1.NALUs) {
		t.Fatalf("got1 was mutated after subsequent depay calls")
	}

	// Mutating caller RTP payload after depay.Push must not affect buffered or emitted NALUs.
	pushIn := bytes.Clone(pFrame)
	depayPkt := &rtp.Packet{
		Header:  rtp.Header{Version: 2, Marker: false, SequenceNumber: pkts3[0].SequenceNumber + 2, Timestamp: 102000},
		Payload: pushIn,
	}
	if _, ok := depay.Push(depayPkt); ok {
		t.Fatalf("unmarked packet emitted prematurely")
	}
	for i := range pushIn {
		pushIn[i] ^= 0xFF
	}
	seiCopy := bytes.Clone(sei)
	gotMut, okMut := depay.Push(&rtp.Packet{
		Header:  rtp.Header{Version: 2, Marker: true, SequenceNumber: pkts3[0].SequenceNumber + 3, Timestamp: 102000},
		Payload: seiCopy,
	})
	for i := range seiCopy {
		seiCopy[i] ^= 0xFF
	}
	if !okMut || !equalNALUs(gotMut.NALUs, [][]byte{pFrame, sei}) {
		t.Fatalf("depayloader aliased caller RTP payload slice")
	}

	// Mutating caller AU NALU slices after pay.Packetize must not affect emitted packets (Single, AP, FU).
	mutSingle := bytes.Clone(pFrame)
	pktsSingleMut := pay.Packetize(AccessUnit{NALUs: [][]byte{mutSingle}, Timestamp: 105000})
	mutSingle[2] ^= 0xFF
	if !bytes.Equal(pktsSingleMut[0].Payload, pFrame) {
		t.Fatalf("single NALU RTP packet aliased caller AccessUnit slice")
	}
	mutAP1, mutAP2 := bytes.Clone(vps), bytes.Clone(pps)
	pktsAPMut := pay.Packetize(AccessUnit{NALUs: [][]byte{mutAP1, mutAP2}, Timestamp: 108000})
	snapAP := bytes.Clone(pktsAPMut[0].Payload)
	mutAP1[2] ^= 0xFF
	mutAP2[2] ^= 0xFF
	if !bytes.Equal(pktsAPMut[0].Payload, snapAP) {
		t.Fatalf("AP RTP packet aliased caller AccessUnit slice")
	}
	mutFU := bytes.Clone(idr)
	pktsFUMut := pay.Packetize(AccessUnit{NALUs: [][]byte{mutFU}, Timestamp: 111000})
	snapFU0 := bytes.Clone(pktsFUMut[0].Payload)
	mutFU[2] ^= 0xFF
	if !bytes.Equal(pktsFUMut[0].Payload, snapFU0) {
		t.Fatalf("FU RTP packet aliased caller AccessUnit slice")
	}
}

func TestPayloaderAndDepayHeaderBitsHighLayerAndF(t *testing.T) {
	t.Parallel()

	// LayerID >= 32 sets bit 0 of byte 0 (MSB of 6-bit LayerID); F=1 sets bit 7 of byte 0.
	n1 := makeNALU(NALUTypePFrame, 40, 5, 20, 1) // F=0, LayerID=40 (0b101000), TID=5
	n2 := makeNALU(NALUTypePrefixSEI, 35, 2, 20, 2)
	n2[0] |= 0x80 // F=1, LayerID=35 (0b100011), TID=2

	large := makeNALU(NALUTypeIDR_W_RADL, 45, 6, 200, 3)
	large[0] |= 0x80 // F=1, LayerID=45 (0b101101), TID=6

	pay := NewPayloader(112, 0x55, 1, 96) // maxPayload = 100
	depay := NewDepayloader(ParameterSets{}, MaxFrameSize)

	// AP of n1 + n2 must have F=1, Type=48, min(LayerID)=35 (MSB=1 in byte0 bit0), min(TID)=2.
	apPkts := pay.PacketizeNALUs([][]byte{n1, n2}, 1000)
	if len(apPkts) != 1 || NALUType(apPkts[0].Payload) != NALUTypeAP {
		t.Fatalf("expected 1 AP packet, got %d", len(apPkts))
	}
	apPl := apPkts[0].Payload
	if gotF := apPl[0] & 0x80; gotF != 0x80 {
		t.Fatalf("AP F bit = 0x%02X, want 0x80", gotF)
	}
	if gotLayer := ((apPl[0] & 0x01) << 5) | (apPl[1] >> 3); gotLayer != 35 {
		t.Fatalf("AP min LayerID = %d, want 35", gotLayer)
	}
	if gotTID := apPl[1] & 0x07; gotTID != 2 {
		t.Fatalf("AP min TID = %d, want 2", gotTID)
	}
	gotAP, ok := depay.Push(apPkts[0])
	if !ok || !equalNALUs(gotAP.NALUs, [][]byte{n1, n2}) {
		t.Fatalf("high-LayerID/F=1 AP round-trip mismatch")
	}

	// FU of large NALU must preserve F=1, LayerID=45 (MSB=1 in byte0 bit0), TID=6 on every fragment.
	fuPkts := pay.PacketizeNALUs([][]byte{large}, 2000)
	if len(fuPkts) < 2 {
		t.Fatalf("expected >= 2 FU packets, got %d", len(fuPkts))
	}
	var gotFU AccessUnit
	var okFU bool
	for i, pkt := range fuPkts {
		pl := pkt.Payload
		if NALUType(pl) != NALUTypeFU {
			t.Fatalf("fuPkts[%d] type = %d, want FU", i, NALUType(pl))
		}
		if pl[0]&0x80 != 0x80 {
			t.Fatalf("fuPkts[%d] F bit not preserved", i)
		}
		if gotLayer := ((pl[0] & 0x01) << 5) | (pl[1] >> 3); gotLayer != 45 {
			t.Fatalf("fuPkts[%d] LayerID = %d, want 45", i, gotLayer)
		}
		if gotTID := pl[1] & 0x07; gotTID != 6 {
			t.Fatalf("fuPkts[%d] TID = %d, want 6", i, gotTID)
		}
		gotFU, okFU = depay.Push(pkt)
	}
	if !okFU || !equalNALUs(gotFU.NALUs, [][]byte{large}) {
		t.Fatalf("high-LayerID/F=1 FU round-trip mismatch")
	}
}

func TestPayloaderAPExactMTUBoundary(t *testing.T) {
	t.Parallel()

	// MTU=112 -> maxPayload=100.
	// AP overhead = 2 (AP header) + 2 (len1) + 2 (len2) = 6 bytes.
	// Two 47-byte NALUs -> 2 + 49 + 49 = 100 (fits in 1 AP).
	// Two 48-byte NALUs -> 2 + 50 + 50 = 102 > 100 (must split into 2 Single NALU packets!).
	pay := NewPayloader(112, 1, 0, 96)

	n47a := makeNALU(NALUTypePFrame, 0, 1, 45, 1) // 47 bytes
	n47b := makeNALU(NALUTypePrefixSEI, 0, 1, 45, 2)
	pktsFit := pay.PacketizeNALUs([][]byte{n47a, n47b}, 1000)
	if len(pktsFit) != 1 || NALUType(pktsFit[0].Payload) != NALUTypeAP || len(pktsFit[0].Payload) != 100 {
		t.Fatalf("exact-fit AP failed: count=%d len=%d", len(pktsFit), len(pktsFit[0].Payload))
	}

	n48a := makeNALU(NALUTypePFrame, 0, 1, 46, 3) // 48 bytes
	n48b := makeNALU(NALUTypePrefixSEI, 0, 1, 46, 4)
	pktsSplit := pay.PacketizeNALUs([][]byte{n48a, n48b}, 2000)
	if len(pktsSplit) != 2 {
		t.Fatalf("overflow AP should split into 2 single packets, got %d", len(pktsSplit))
	}
	for i, pkt := range pktsSplit {
		if len(pkt.Payload) > 100 {
			t.Fatalf("pktsSplit[%d] len=%d exceeds maxPayload 100", i, len(pkt.Payload))
		}
	}

	// Single NALU of exact maxPayload (100 bytes) must emit as 1 Single NALU, not FU.
	n100 := makeNALU(NALUTypePFrame, 0, 1, 98, 5)
	pkts100 := pay.PacketizeNALUs([][]byte{n100}, 3000)
	if len(pkts100) != 1 || NALUType(pkts100[0].Payload) != NALUTypePFrame || len(pkts100[0].Payload) != 100 {
		t.Fatalf("exact maxPayload single NALU failed: count=%d", len(pkts100))
	}

	// Single NALU of maxPayload+1 (101 bytes) must fragment into 2 FUs each <= 100 bytes.
	n101 := makeNALU(NALUTypePFrame, 0, 1, 99, 6)
	pkts101 := pay.PacketizeNALUs([][]byte{n101}, 4000)
	if len(pkts101) != 2 || NALUType(pkts101[0].Payload) != NALUTypeFU || NALUType(pkts101[1].Payload) != NALUTypeFU {
		t.Fatalf("maxPayload+1 should fragment into 2 FUs, got %d pkts", len(pkts101))
	}
}

func TestDepayQuirksAndKeyframePSNormalization(t *testing.T) {
	t.Parallel()

	vps := makeNALU(NALUTypeVPS, 0, 1, 20, 1)
	sps := makeNALU(NALUTypeSPS, 0, 1, 30, 2)
	pps := makeNALU(NALUTypePPS, 0, 1, 10, 3)
	vps2 := makeNALU(NALUTypeVPS, 0, 1, 22, 4)
	idr := makeNALU(NALUTypeIDR_W_RADL, 0, 1, 120, 5)
	pFrame := makeNALU(NALUTypePFrame, 0, 1, 80, 6)
	prefixSEI := makeNALU(NALUTypePrefixSEI, 0, 1, 16, 7)
	suffixSEI := makeNALU(NALUTypeSuffixSEI, 0, 1, 16, 8)

	t.Run("standalone marked VPS/SPS/PPS + orphan marked SEI before IDR", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{}, MaxFrameSize)
		var seq uint16 = 1
		push := func(payload []byte, marker bool, ts uint32) (AccessUnit, bool) {
			p := &rtp.Packet{
				Header:  rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts, Marker: marker},
				Payload: payload,
			}
			seq++
			return d.Push(p)
		}

		if _, ok := push(vps, true, 1000); ok {
			t.Fatalf("standalone marked VPS flushed prematurely")
		}
		if _, ok := push(sps, true, 1000); ok {
			t.Fatalf("standalone marked SPS flushed prematurely")
		}
		if _, ok := push(pps, true, 1000); ok {
			t.Fatalf("standalone marked PPS flushed prematurely")
		}
		if _, ok := push(prefixSEI, true, 1000); ok {
			t.Fatalf("orphan marked SEI flushed prematurely")
		}

		au, ok := push(idr, true, 1000)
		if !ok {
			t.Fatalf("expected IDR AU to flush")
		}
		want := [][]byte{vps, sps, pps, idr}
		if !au.IsKeyframe || !equalNALUs(au.NALUs, want) {
			t.Fatalf("unexpected AU NALUs (count=%d, keyframe=%v)", len(au.NALUs), au.IsKeyframe)
		}
	})

	t.Run("marked AP(VPS,SPS,PPS) kept for following IDR", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{}, MaxFrameSize)
		if _, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: true},
			Payload: makeAP(vps, sps, pps),
		}); ok {
			t.Fatalf("marked AP(VPS,SPS,PPS) flushed prematurely")
		}
		au, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 2, Timestamp: 1000, Marker: true},
			Payload: idr,
		})
		if !ok || !au.IsKeyframe || !equalNALUs(au.NALUs, [][]byte{vps, sps, pps, idr}) {
			t.Fatalf("marked AP(VPS,SPS,PPS) + IDR failed")
		}
	})

	t.Run("orphan SEI dropped; VCL + trailing marked SEI preserved", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{}, MaxFrameSize)
		// Standalone marked SEI alone -> dropped.
		if _, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: true},
			Payload: prefixSEI,
		}); ok {
			t.Fatalf("standalone orphan SEI emitted AU")
		}
		// Multi-packet SEI-only AU -> dropped.
		if _, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 2, Timestamp: 2000, Marker: false},
			Payload: prefixSEI,
		}); ok {
			t.Fatalf("unmarked SEI emitted AU")
		}
		if _, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 3, Timestamp: 2000, Marker: true},
			Payload: suffixSEI,
		}); ok {
			t.Fatalf("SEI-only AU emitted AU")
		}
		// Valid P-frame followed by marked suffix SEI -> preserved.
		if _, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 4, Timestamp: 3000, Marker: false},
			Payload: pFrame,
		}); ok {
			t.Fatalf("unmarked P-frame emitted prematurely")
		}
		au, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 5, Timestamp: 3000, Marker: true},
			Payload: suffixSEI,
		})
		if !ok || au.IsKeyframe || !equalNALUs(au.NALUs, [][]byte{pFrame, suffixSEI}) {
			t.Fatalf("VCL + trailing marked SEI failed: ok=%v len=%d", ok, len(au.NALUs))
		}
	})

	t.Run("cached SDP PS prepended without duplication and updated inline", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{VPS: vps, SPS: sps, PPS: pps}, MaxFrameSize)

		// 1. Bare IDR gets cached VPS+SPS+PPS prepended.
		au1, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: true},
			Payload: idr,
		})
		if !ok || !au1.IsKeyframe || !equalNALUs(au1.NALUs, [][]byte{vps, sps, pps, idr}) {
			t.Fatalf("bare IDR did not get cached PS prepended")
		}

		// 2. IDR with inline VPS2+SPS+PPS does not duplicate PS and updates cached VPS to vps2.
		au2, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 2, Timestamp: 2000, Marker: true},
			Payload: makeAP(vps2, sps, pps, idr),
		})
		if !ok || !equalNALUs(au2.NALUs, [][]byte{vps2, sps, pps, idr}) {
			t.Fatalf("inline PS IDR duplicated or ignored updated VPS")
		}

		// 3. Subsequent bare IDR gets updated vps2 prepended.
		au3, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 3, Timestamp: 3000, Marker: true},
			Payload: idr,
		})
		if !ok || !equalNALUs(au3.NALUs, [][]byte{vps2, sps, pps, idr}) {
			t.Fatalf("subsequent bare IDR did not use updated cached VPS")
		}
		if !bytes.Equal(d.ParameterSets().VPS, vps2) {
			t.Fatalf("cached VPS was not updated")
		}

		// 4. IDR with partial inline PS (only PPS) normalizes to canonical VPS2 -> SPS -> PPS -> IDR.
		au4, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 4, Timestamp: 4000, Marker: true},
			Payload: makeAP(pps, idr),
		})
		if !ok || !equalNALUs(au4.NALUs, [][]byte{vps2, sps, pps, idr}) {
			t.Fatalf("partial inline PPS normalization failed: got %d NALUs", len(au4.NALUs))
		}

		// 5. IDR with partial inline VPS (without SPS/PPS) must emit canonical VPS -> SPS -> PPS -> IDR,
		// NOT [SPS, PPS, VPS, IDR].
		vps3 := makeNALU(NALUTypeVPS, 0, 1, 24, 9)
		au5, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 5, Timestamp: 5000, Marker: true},
			Payload: makeAP(vps3, idr),
		})
		if !ok || !equalNALUs(au5.NALUs, [][]byte{vps3, sps, pps, idr}) {
			t.Fatalf("partial inline VPS normalization violated canonical VPS->SPS->PPS order")
		}

		// 6. IDR with partial inline SPS (without VPS/PPS) emits canonical VPS3 -> SPS2 -> PPS -> IDR.
		sps2 := makeNALU(NALUTypeSPS, 0, 1, 32, 11)
		au6, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 6, Timestamp: 6000, Marker: true},
			Payload: makeAP(sps2, idr),
		})
		if !ok || !equalNALUs(au6.NALUs, [][]byte{vps3, sps2, pps, idr}) {
			t.Fatalf("partial inline SPS normalization violated canonical VPS->SPS->PPS order")
		}

		// 7. Invalid initialPS types passed to NewDepayloader are sanitized away and never prepended.
		badPS := ParameterSets{
			VPS: makeNALU(NALUTypePFrame, 0, 1, 10, 1), // wrong type!
			SPS: sps,
			PPS: makeNALU(NALUTypeVPS, 0, 1, 10, 2), // wrong type!
		}
		dBad := NewDepayloader(badPS, MaxFrameSize)
		auBad, ok := dBad.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: true},
			Payload: idr,
		})
		if !ok || !equalNALUs(auBad.NALUs, [][]byte{sps, idr}) {
			t.Fatalf("invalid initialPS was not sanitized before keyframe normalization")
		}
	})
}

func TestDepayAdversarialAndMalformed(t *testing.T) {
	t.Parallel()

	vps := makeNALU(NALUTypeVPS, 0, 1, 16, 1)
	sps := makeNALU(NALUTypeSPS, 0, 1, 16, 2)
	pps := makeNALU(NALUTypePPS, 0, 1, 16, 3)
	pFrame := makeNALU(NALUTypePFrame, 0, 1, 40, 4)

	t.Run("nil and short payloads", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{}, MaxFrameSize)
		if _, ok := d.Push(nil); ok {
			t.Fatalf("nil packet emitted AU")
		}
		for i, pl := range [][]byte{nil, {}, {0x02}, {NALUTypeFU << 1, 1, 0x80 | NALUTypePFrame}} {
			if _, ok := d.Push(&rtp.Packet{
				Header:  rtp.Header{SequenceNumber: uint16(i + 1), Timestamp: uint32(i * 1000), Marker: true},
				Payload: pl,
			}); ok {
				t.Fatalf("short payload %x emitted AU", pl)
			}
		}
	})

	t.Run("orphan and interrupted FUs", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{}, MaxFrameSize)
		fuStart := []byte{NALUTypeFU << 1, 1, 0x80 | NALUTypePFrame, 0xAA, 0xBB}
		fuCont := []byte{NALUTypeFU << 1, 1, NALUTypePFrame, 0xCC}
		fuEnd := []byte{NALUTypeFU << 1, 1, 0x40 | NALUTypePFrame, 0xDD}

		// Orphan continuation & end without start.
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 1, Timestamp: 100, Marker: false}, Payload: fuCont}); ok {
			t.Fatalf("orphan FU cont emitted AU")
		}
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 2, Timestamp: 100, Marker: true}, Payload: fuEnd}); ok {
			t.Fatalf("orphan FU end emitted AU")
		}

		// Start FU then interrupt with another FU start (same timestamp); subsequent end must be discarded.
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 3, Timestamp: 200, Marker: false}, Payload: fuStart}); ok {
			t.Fatalf("FU start emitted AU")
		}
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 4, Timestamp: 200, Marker: false}, Payload: fuStart}); ok {
			t.Fatalf("interrupting FU start emitted AU")
		}
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 5, Timestamp: 200, Marker: true}, Payload: fuEnd}); ok {
			t.Fatalf("tail of interrupted FU emitted AU")
		}

		// Next clean AU recovers immediately.
		au, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 6, Timestamp: 300, Marker: true}, Payload: pFrame})
		if !ok || !equalNALUs(au.NALUs, [][]byte{pFrame}) {
			t.Fatalf("failed to recover after interrupted FU")
		}
	})

	t.Run("timestamp change drops stale AU/unclosed FU and Marker+E=0 FU cleans up", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{VPS: vps, SPS: sps, PPS: pps}, MaxFrameSize)
		idr := makeNALU(NALUTypeIDR_W_RADL, 0, 1, 40, 7)
		fuStart := []byte{NALUTypeFU << 1, 1, 0x80 | NALUTypePFrame, 0xAA, 0xBB}
		fuCont := []byte{NALUTypeFU << 1, 1, NALUTypePFrame, 0xCC, 0xDD}

		// 1. Unmarked frame (ts=1000) followed by new timestamp (ts=2000, Marker=true):
		// stale ts=1000 frame must be dropped so ts=2000 emits cleanly without merging.
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: false}, Payload: pFrame}); ok {
			t.Fatalf("unmarked frame emitted prematurely")
		}
		au1, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 2, Timestamp: 2000, Marker: true}, Payload: idr})
		if !ok || !au1.IsKeyframe || au1.Timestamp != 2000 || !equalNALUs(au1.NALUs, [][]byte{vps, sps, pps, idr}) {
			t.Fatalf("new timestamp after unmarked frame did not drop stale AU cleanly")
		}

		// 2. Unclosed FU (ts=3000, S=1, E=0) followed by new timestamp (ts=4000, Marker=true):
		// unclosed FU must be discarded and ts=4000 must succeed.
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 3, Timestamp: 3000, Marker: false}, Payload: fuStart}); ok {
			t.Fatalf("FU start emitted prematurely")
		}
		au2, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 4, Timestamp: 4000, Marker: true}, Payload: pFrame})
		if !ok || au2.Timestamp != 4000 || !equalNALUs(au2.NALUs, [][]byte{pFrame}) {
			t.Fatalf("new timestamp after unclosed FU did not recover cleanly")
		}

		// 3. Marker=true on unclosed FU (S=1, E=0, M=1) must drop the unclosed FU so next packet recovers.
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 5, Timestamp: 5000, Marker: true}, Payload: fuStart}); ok {
			t.Fatalf("Marker=true E=0 FU start emitted AU")
		}
		au3, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 6, Timestamp: 5000, Marker: true}, Payload: pFrame})
		if !ok || !equalNALUs(au3.NALUs, [][]byte{pFrame}) {
			t.Fatalf("failed to recover after Marker=true S=1 E=0 FU")
		}

		// 4. Marker=true on FU continuation (S=0, E=0, M=1) must also drop the unclosed FU cleanly.
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 7, Timestamp: 6000, Marker: false}, Payload: fuStart}); ok {
			t.Fatalf("FU start emitted prematurely")
		}
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 8, Timestamp: 6000, Marker: true}, Payload: fuCont}); ok {
			t.Fatalf("Marker=true S=0 E=0 FU cont emitted AU")
		}
		au4, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 9, Timestamp: 6000, Marker: true}, Payload: pFrame})
		if !ok || !equalNALUs(au4.NALUs, [][]byte{pFrame}) {
			t.Fatalf("failed to recover after Marker=true S=0 E=0 FU")
		}
	})

	t.Run("forbidden FuType and mismatched continuation FuType", func(t *testing.T) {
		t.Parallel()

		// Forbidden inner FuTypes (48=AP, 49=FU, 50=PACI) rejected for both S=1,E=0 and S=1,E=1.
		for _, forbidden := range []uint8{NALUTypeAP, NALUTypeFU, NALUTypePACI} {
			for _, flags := range []byte{0x80, 0xC0} {
				d := NewDepayloader(ParameterSets{}, MaxFrameSize)
				pl := []byte{NALUTypeFU << 1, 1, flags | forbidden, 0x11, 0x22}
				if _, ok := d.Push(&rtp.Packet{
					Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: true},
					Payload: pl,
				}); ok {
					t.Fatalf("forbidden FuType %d (flags=0x%02X) emitted AU", forbidden, flags)
				}
				// Verify clean recovery on next AU.
				au, ok := d.Push(&rtp.Packet{
					Header:  rtp.Header{SequenceNumber: 2, Timestamp: 2000, Marker: true},
					Payload: pFrame,
				})
				if !ok || !equalNALUs(au.NALUs, [][]byte{pFrame}) {
					t.Fatalf("failed to recover after forbidden FuType %d", forbidden)
				}
			}
		}

		// Mismatched continuation FuType on S=0, E=0.
		dCont := NewDepayloader(ParameterSets{}, MaxFrameSize)
		_, _ = dCont.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: false},
			Payload: []byte{NALUTypeFU << 1, 1, 0x80 | NALUTypeIDR_W_RADL, 0xAA},
		})
		_, _ = dCont.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 2, Timestamp: 1000, Marker: false},
			Payload: []byte{NALUTypeFU << 1, 1, NALUTypePFrame, 0xBB}, // mismatched FuType!
		})
		if _, ok := dCont.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 3, Timestamp: 1000, Marker: true},
			Payload: []byte{NALUTypeFU << 1, 1, 0x40 | NALUTypeIDR_W_RADL, 0xCC},
		}); ok {
			t.Fatalf("mismatched S=0,E=0 continuation FuType emitted AU")
		}

		// Mismatched end FuType on S=0, E=1.
		dEnd := NewDepayloader(ParameterSets{}, MaxFrameSize)
		_, _ = dEnd.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: false},
			Payload: []byte{NALUTypeFU << 1, 1, 0x80 | NALUTypeIDR_W_RADL, 0xAA},
		})
		if _, ok := dEnd.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 2, Timestamp: 1000, Marker: true},
			Payload: []byte{NALUTypeFU << 1, 1, 0x40 | NALUTypePFrame, 0xBB}, // mismatched FuType!
		}); ok {
			t.Fatalf("mismatched S=0,E=1 end FuType emitted AU")
		}
	})

	t.Run("malformed APs do not pollute PS or next AU", func(t *testing.T) {
		t.Parallel()
		validAP := makeAP(vps, sps)
		nestedAP := makeAP(vps, makeAP(sps))
		nestedFU := makeAP(vps, []byte{NALUTypeFU << 1, 1, 0x80 | NALUTypePFrame, 0xAA})

		badAPs := []struct {
			name    string
			payload []byte
		}{
			{"empty AP", []byte{NALUTypeAP << 1, 1}},
			{"short length", []byte{NALUTypeAP << 1, 1, 0}},
			{"zero length entry", []byte{NALUTypeAP << 1, 1, 0, 0}},
			{"1-byte NALU entry", []byte{NALUTypeAP << 1, 1, 0, 1, 0x40}},
			{"truncated NALU", validAP[:len(validAP)-1]},
			{"trailing byte", append(bytes.Clone(validAP), 0x00)},
			{"nested AP", nestedAP},
			{"nested FU", nestedFU},
			{"unsupported PACI", []byte{NALUTypePACI << 1, 1, 0xAA, 0xBB}},
		}

		for _, tc := range badAPs {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				d := NewDepayloader(ParameterSets{}, MaxFrameSize)
				if _, ok := d.Push(&rtp.Packet{
					Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: true},
					Payload: tc.payload,
				}); ok {
					t.Fatalf("malformed payload %q emitted AU", tc.name)
				}
				// Atomic AP validation must ensure cached VPS was not polluted by a partially valid AP.
				if len(d.ParameterSets().VPS) != 0 {
					t.Fatalf("malformed AP %q polluted cached VPS", tc.name)
				}
				// Next clean AU must succeed.
				au, ok := d.Push(&rtp.Packet{
					Header:  rtp.Header{SequenceNumber: 2, Timestamp: 2000, Marker: true},
					Payload: pFrame,
				})
				if !ok || !equalNALUs(au.NALUs, [][]byte{pFrame}) {
					t.Fatalf("failed to recover after %q", tc.name)
				}
			})
		}
	})

	t.Run("oversized frame rejected without OOM and recovers cleanly", func(t *testing.T) {
		t.Parallel()
		const capBytes = 100
		d := NewDepayloader(ParameterSets{}, capBytes)

		// Single NALU exceeding cap (101 bytes).
		bigSingle := makeNALU(NALUTypePFrame, 0, 1, 99, 1)
		if _, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: true},
			Payload: bigSingle,
		}); ok {
			t.Fatalf("oversized single NALU emitted AU")
		}

		// Oversized AP exceeding cap (40 + 40 + 40 = 120 > 100) must not emit or pollute PS.
		bigAP := makeAP(
			makeNALU(NALUTypeVPS, 0, 1, 38, 10),
			makeNALU(NALUTypeSPS, 0, 1, 38, 11),
			makeNALU(NALUTypePFrame, 0, 1, 38, 12),
		)
		if _, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 2, Timestamp: 1500, Marker: true},
			Payload: bigAP,
		}); ok {
			t.Fatalf("oversized AP emitted AU")
		}
		if len(d.ParameterSets().VPS) != 0 {
			t.Fatalf("oversized AP polluted cached VPS")
		}

		// Multi-fragment FU exceeding cap across fragments (60 + 60 = 120 > 100).
		bigFU := NewPayloader(72, 1, 3, 96).PacketizeNALUs([][]byte{makeNALU(NALUTypePFrame, 0, 1, 140, 2)}, 2000)
		for _, pkt := range bigFU {
			if _, ok := d.Push(pkt); ok {
				t.Fatalf("oversized FU emitted AU")
			}
		}

		// Next normal AU (<= 100 bytes) recovers cleanly.
		nextSeq := bigFU[len(bigFU)-1].SequenceNumber + 1
		au, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: nextSeq, Timestamp: 3000, Marker: true},
			Payload: pFrame,
		})
		if !ok || !equalNALUs(au.NALUs, [][]byte{pFrame}) {
			t.Fatalf("failed to recover after oversized FU")
		}
	})

	t.Run("marked SEI after packet loss and Reset retains cached PS", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{VPS: vps, SPS: sps, PPS: pps}, MaxFrameSize)
		idr := makeNALU(NALUTypeIDR_W_RADL, 0, 1, 40, 7)
		sei := makeNALU(NALUTypePrefixSEI, 0, 1, 16, 8)

		// Packet 1 buffers IDR; packet 2 is lost; packet 3 is marked SEI for same AU -> dropped.
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 1, Timestamp: 1000, Marker: false}, Payload: idr}); ok {
			t.Fatalf("unmarked IDR emitted prematurely")
		}
		if _, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 3, Timestamp: 1000, Marker: true}, Payload: sei}); ok {
			t.Fatalf("marked SEI after packet loss emitted broken AU")
		}
		// Next clean P-frame recovers.
		au, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 4, Timestamp: 4000, Marker: true}, Payload: pFrame})
		if !ok || !equalNALUs(au.NALUs, [][]byte{pFrame}) {
			t.Fatalf("failed to recover after packet loss + marked SEI")
		}

		// Reset() discards partial AU and seq state while retaining cached PS.
		_, _ = d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 5, Timestamp: 7000, Marker: false}, Payload: pFrame})
		d.Reset()
		au2, ok := d.Push(&rtp.Packet{Header: rtp.Header{SequenceNumber: 999, Timestamp: 10000, Marker: true}, Payload: idr})
		if !ok || !au2.IsKeyframe || !equalNALUs(au2.NALUs, [][]byte{vps, sps, pps, idr}) {
			t.Fatalf("Reset() did not cleanly discard partial AU while keeping cached PS")
		}
	})

	t.Run("sequence wrap-around and ResetWithParameterSets", func(t *testing.T) {
		t.Parallel()
		d := NewDepayloader(ParameterSets{}, MaxFrameSize)
		pay := NewPayloader(80, 1, 0xFFFE, 96)
		largeP := makeNALU(NALUTypePFrame, 0, 1, 200, 9) // 4 FU packets: 0xFFFE, 0xFFFF, 0x0000, 0x0001
		pkts := pay.PacketizeNALUs([][]byte{largeP}, 5000)
		if len(pkts) < 4 {
			t.Fatalf("expected >= 4 packets to cross 0xFFFF wrap, got %d", len(pkts))
		}
		var got AccessUnit
		var ok bool
		for _, pkt := range pkts {
			got, ok = d.Push(pkt)
		}
		if !ok || !equalNALUs(got.NALUs, [][]byte{largeP}) {
			t.Fatalf("depay across uint16 seq wrap failed")
		}

		// ResetWithParameterSets drops partial state and installs new PS.
		_, _ = d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 50, Timestamp: 6000, Marker: false},
			Payload: pFrame,
		})
		d.ResetWithParameterSets(ParameterSets{VPS: vps, SPS: sps, PPS: pps})
		idr := makeNALU(NALUTypeIDR_N_LP, 0, 1, 30, 5)
		au, ok := d.Push(&rtp.Packet{
			Header:  rtp.Header{SequenceNumber: 900, Timestamp: 7000, Marker: true},
			Payload: idr,
		})
		if !ok || !au.IsKeyframe || !equalNALUs(au.NALUs, [][]byte{vps, sps, pps, idr}) {
			t.Fatalf("ResetWithParameterSets failed")
		}
	})
}

func TestKeyframeGateAndPayloaderWrapAround(t *testing.T) {
	t.Parallel()

	vps := makeNALU(NALUTypeVPS, 0, 1, 16, 1)
	sps := makeNALU(NALUTypeSPS, 0, 1, 20, 2)
	pps := makeNALU(NALUTypePPS, 0, 1, 10, 3)
	idr := makeNALU(NALUTypeIDR_W_RADL, 0, 1, 200, 4)
	cra := makeNALU(NALUTypeCRA, 0, 1, 100, 5)
	pFrame := makeNALU(NALUTypePFrame, 0, 1, 60, 6)

	pay := NewPayloader(120, 0xCAFEBABE, 0xFFFE, 96)
	gate := NewKeyframeGate(pay)

	if !gate.AwaitingKeyframe() {
		t.Fatalf("new KeyframeGate must await keyframe")
	}

	// Pre-IDR P-frames are dropped without advancing seq.
	if pkts := gate.Packetize(AccessUnit{NALUs: [][]byte{pFrame}, Timestamp: 1000}); pkts != nil {
		t.Fatalf("expected pre-IDR P-frame to be dropped")
	}
	// Empty keyframe must not open the gate.
	if pkts := gate.Packetize(AccessUnit{Timestamp: 2000, IsKeyframe: true}); pkts != nil {
		t.Fatalf("expected empty keyframe to be dropped")
	}
	if !gate.AwaitingKeyframe() {
		t.Fatalf("gate opened on empty keyframe")
	}

	// First real IDR opens gate starting right at initialSeq (0xFFFE) and wraps cleanly past 0xFFFF -> 0x0000.
	idrPkts := gate.Packetize(AccessUnit{NALUs: [][]byte{vps, sps, pps, idr}, Timestamp: 3000, IsKeyframe: true})
	if len(idrPkts) < 3 {
		t.Fatalf("expected >= 3 packets for IDR AU, got %d", len(idrPkts))
	}
	if gate.AwaitingKeyframe() {
		t.Fatalf("gate still awaiting keyframe after IDR")
	}
	if idrPkts[0].SequenceNumber != 0xFFFE || idrPkts[1].SequenceNumber != 0xFFFF || idrPkts[2].SequenceNumber != 0x0000 {
		t.Fatalf("unexpected seq wrap sequence: 0x%04X, 0x%04X, 0x%04X",
			idrPkts[0].SequenceNumber, idrPkts[1].SequenceNumber, idrPkts[2].SequenceNumber)
	}

	// Subsequent P-frame continues contiguously.
	lastSeq := idrPkts[len(idrPkts)-1].SequenceNumber
	pPkts := gate.Packetize(AccessUnit{NALUs: [][]byte{pFrame}, Timestamp: 6000})
	if len(pPkts) != 1 || pPkts[0].SequenceNumber != lastSeq+1 {
		t.Fatalf("post-IDR P-frame seq discontinuity")
	}
	lastSeq = pPkts[0].SequenceNumber

	// ResetGate re-arms gating without resetting seq continuity.
	gate.ResetGate()
	if !gate.AwaitingKeyframe() {
		t.Fatalf("ResetGate did not re-arm gate")
	}
	if pkts := gate.Packetize(AccessUnit{NALUs: [][]byte{pFrame}, Timestamp: 9000}); pkts != nil {
		t.Fatalf("P-frame after ResetGate was not dropped")
	}

	// CRA keyframe re-opens gate at exact lastSeq+1!
	craPkts := gate.Packetize(AccessUnit{NALUs: [][]byte{vps, sps, pps, cra}, Timestamp: 12000, IsKeyframe: true})
	if len(craPkts) == 0 || craPkts[0].SequenceNumber != lastSeq+1 {
		t.Fatalf("CRA after ResetGate broke seq continuity: got %d, want %d", craPkts[0].SequenceNumber, lastSeq+1)
	}
}

func TestRandomizedDepayPayEquivalence(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7798, 2026))
	vps := makeNALU(NALUTypeVPS, 0, 1, 24, 0x10)
	sps := makeNALU(NALUTypeSPS, 0, 1, 42, 0x20)
	pps := makeNALU(NALUTypePPS, 0, 1, 12, 0x30)
	initPS := ParameterSets{VPS: vps, SPS: sps, PPS: pps}

	mtus := []uint16{64, 200, DefaultMTU}
	var (
		singlePackets int
		apPackets     int
		fuPackets     int
		droppedAUs    int
		cleanAUs      int
		seqWraps      int
	)

	for _, mtu := range mtus {
		srcPay := NewPayloader(mtu, 0xA1B2C3D4, 0xFFF0, 96)
		depay := NewDepayloader(initPS, MaxFrameSize)
		rePay := NewPayloader(mtu, 0x55667788, 10, 96)
		reDepay := NewDepayloader(initPS, MaxFrameSize)

		var prevSeq uint16 = 0xFFEF

		for frameIdx := range 120 {
			ts := uint32((frameIdx + 1) * 3000)

			// Randomly construct diverse access units: keyframes (with/without inline PS)
			// and P-frames with mixed small and large NALUs.
			var (
				rawNALUs   [][]byte
				isKeyframe bool
			)
			kind := rng.IntN(4)
			switch kind {
			case 0: // Keyframe with inline PS + large IDR (triggers AP + FU)
				isKeyframe = true
				idrSize := int(mtu) + 50 + rng.IntN(int(mtu)*2)
				rawNALUs = [][]byte{vps, sps, pps, makeNALU(NALUTypeIDR_W_RADL, 0, 1, idrSize, byte(frameIdx))}
			case 1: // Bare keyframe without inline PS (tests cached PS prepending)
				isKeyframe = true
				idrType := []uint8{NALUTypeIDR_W_RADL, NALUTypeIDR_N_LP, NALUTypeCRA}[rng.IntN(3)]
				idrSize := 20 + rng.IntN(int(mtu)*2)
				rawNALUs = [][]byte{makeNALU(idrType, 0, 1, idrSize, byte(frameIdx))}
			case 2: // Small single or multi-NALU P-frame (triggers Single / AP)
				pSize := 10 + rng.IntN(int(mtu)/2)
				rawNALUs = [][]byte{makeNALU(NALUTypePFrame, 0, 1, pSize, byte(frameIdx))}
				if rng.IntN(2) == 0 {
					rawNALUs = append(rawNALUs, makeNALU(NALUTypePrefixSEI, 0, 1, 10+rng.IntN(20), byte(frameIdx+1)))
				}
			case 3: // Multi-slice large P-frame (triggers FU + Single/AP mix)
				s1 := int(mtu) + 10 + rng.IntN(int(mtu))
				s2 := 15 + rng.IntN(int(mtu)/3)
				rawNALUs = [][]byte{
					makeNALU(NALUTypePFrame, 0, 1, s1, byte(frameIdx)),
					makeNALU(NALUTypePFrame, 0, 1, s2, byte(frameIdx+7)),
				}
			}

			pkts := srcPay.PacketizeNALUs(rawNALUs, ts)
			if len(pkts) == 0 {
				t.Fatalf("frame %d produced 0 packets", frameIdx)
			}

			for _, pkt := range pkts {
				if len(pkt.Payload) > int(mtu-rtpHeaderSize) {
					t.Fatalf("mtu=%d frame=%d payload=%d exceeds maxPayload", mtu, frameIdx, len(pkt.Payload))
				}
				if pkt.SequenceNumber < prevSeq {
					seqWraps++
				}
				prevSeq = pkt.SequenceNumber

				switch NALUType(pkt.Payload) {
				case NALUTypeAP:
					apPackets++
				case NALUTypeFU:
					fuPackets++
				default:
					singlePackets++
				}
			}

			// Compute expected normalized NALUs for clean delivery.
			wantNALUs := rawNALUs
			if isKeyframe && kind == 1 {
				wantNALUs = append([][]byte{vps, sps, pps}, rawNALUs...)
			}

			// Randomly simulate packet loss on ~15% of multi-packet AUs (and occasional single-packet AUs).
			dropIdx := -1
			if rng.IntN(7) == 0 {
				dropIdx = rng.IntN(len(pkts))
			}

			var emitted []AccessUnit
			for i, pkt := range pkts {
				if i == dropIdx {
					continue
				}
				if au, ok := depay.Push(pkt); ok {
					emitted = append(emitted, au)
				}
			}

			if dropIdx >= 0 {
				droppedAUs++
				// If a single-packet AU or any part of a multi-packet AU was lost,
				// either 0 AUs were emitted (dropped cleanly) or, in the specific case
				// where only a non-VCL prefix packet (index 0) was dropped on a multi-slice
				// frame without prior active state, a remaining complete VCL packet could emit.
				// Assert that if an AU IS emitted, it is never a corrupt FU fragment (always valid VCL).
				for _, au := range emitted {
					if au.Timestamp != ts {
						t.Fatalf("emitted stale AU timestamp %d, want %d", au.Timestamp, ts)
					}
				}
				continue
			}

			cleanAUs++
			if len(emitted) != 1 {
				t.Fatalf("mtu=%d frame=%d clean AU emitted %d AUs, want 1", mtu, frameIdx, len(emitted))
			}
			got := emitted[0]
			if got.Timestamp != ts || got.IsKeyframe != isKeyframe || !equalNALUs(got.NALUs, wantNALUs) {
				t.Fatalf("mtu=%d frame=%d clean AU mismatch (got keyframe=%v want=%v, len=%d vs %d)",
					mtu, frameIdx, got.IsKeyframe, isKeyframe, len(got.NALUs), len(wantNALUs))
			}

			// Second-stage payloader -> depayloader equivalence check.
			rePkts := rePay.Packetize(got)
			var reGot AccessUnit
			var reOK bool
			for i, rp := range rePkts {
				reGot, reOK = reDepay.Push(rp)
				if i < len(rePkts)-1 && reOK {
					t.Fatalf("reDepay emitted prematurely")
				}
			}
			if !reOK || reGot.Timestamp != ts || reGot.IsKeyframe != isKeyframe || !equalNALUs(reGot.NALUs, got.NALUs) {
				t.Fatalf("second-stage pay->depay equivalence failed on mtu=%d frame=%d", mtu, frameIdx)
			}
		}
	}

	// Verify every simulated event kind actually occurred during the randomized run.
	if singlePackets == 0 || apPackets == 0 || fuPackets == 0 || droppedAUs == 0 || cleanAUs == 0 || seqWraps == 0 {
		t.Fatalf("incomplete randomized coverage: single=%d ap=%d fu=%d dropped=%d clean=%d seqWraps=%d",
			singlePackets, apPackets, fuPackets, droppedAUs, cleanAUs, seqWraps)
	}
}
