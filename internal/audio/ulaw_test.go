package audio

import (
	"bytes"
	"math"
	"testing"
)

func TestULawSilenceConstant(t *testing.T) {
	t.Parallel()

	if ULawSilence != 0xFF {
		t.Fatalf("ULawSilence = 0x%02X, want 0xFF", ULawSilence)
	}
	if got := EncodeULawSample(0); got != ULawSilence {
		t.Fatalf("EncodeULawSample(0) = 0x%02X, want 0x%02X", got, ULawSilence)
	}
	if got := DecodeULawSample(ULawSilence); got != 0 {
		t.Fatalf("DecodeULawSample(ULawSilence) = %d, want 0", got)
	}
	// Negative zero (0x7F) also decodes to linear 0.
	if got := DecodeULawSample(0x7F); got != 0 {
		t.Fatalf("DecodeULawSample(0x7F) = %d, want 0", got)
	}
}

func TestULawDecodeEncodeAllCodes(t *testing.T) {
	t.Parallel()

	// Odd symmetry across all 256 codes: toggling bit 7 (0x80) negates linear PCM.
	for i := range 256 {
		u := byte(i)
		pos := DecodeULawSample(u)
		neg := DecodeULawSample(u ^ 0x80)
		if int32(pos) != -int32(neg) {
			t.Fatalf("sign symmetry failed for 0x%02X (%d) vs 0x%02X (%d)", u, pos, u^0x80, neg)
		}
	}

	// Strictly monotonic magnitude for positive codes (0xFF -> 0x80) and negative codes (0x7F -> 0x00).
	for u := 0xFF; u > 0x80; u-- {
		lo := DecodeULawSample(byte(u))
		hi := DecodeULawSample(byte(u - 1))
		if !(lo < hi) {
			t.Fatalf("positive monotonicity violated: decode(0x%02X)=%d >= decode(0x%02X)=%d", u, lo, u-1, hi)
		}
	}
	for u := 0x7F; u > 0x00; u-- {
		hi := DecodeULawSample(byte(u))
		lo := DecodeULawSample(byte(u - 1))
		if !(lo < hi) {
			t.Fatalf("negative monotonicity violated: decode(0x%02X)=%d >= decode(0x%02X)=%d", u-1, lo, u, hi)
		}
	}

	// Exact round-trip decode -> encode for every code (0x7F canonicalizes to 0xFF).
	for i := range 256 {
		u := byte(i)
		pcm := DecodeULawSample(u)
		got := EncodeULawSample(pcm)
		want := u
		if u == 0x7F {
			want = ULawSilence
		}
		if got != want {
			t.Fatalf("round-trip failed for 0x%02X: decoded=%d, re-encoded=0x%02X, want 0x%02X", u, pcm, got, want)
		}
	}
}

func TestULawKnownVectorsAndEdges(t *testing.T) {
	t.Parallel()

	// Exact ITU-T G.711 Table 1 decision thresholds and reconstruction levels (16-bit scaled).
	vectors := []struct {
		pcm     int16
		wantEnc byte
		wantDec int16
	}{
		{math.MinInt16, 0x00, -32124}, // -32768 (must not overflow int16 negation)
		{-32767, 0x00, -32124},
		{-32636, 0x00, -32124},
		{-32635, 0x00, -32124},
		{-124, 0x6F, -132},
		{-123, 0x70, -120},
		{-4, 0x7E, -8},
		{-3, 0x7F, 0},
		{-1, 0x7F, 0},
		{0, 0xFF, 0},
		{1, 0xFF, 0},
		{3, 0xFF, 0},
		{4, 0xFE, 8},
		{123, 0xF0, 120},
		{124, 0xEF, 132},
		{32635, 0x80, 32124},
		{32636, 0x80, 32124},
		{math.MaxInt16, 0x80, 32124},
	}

	for _, tc := range vectors {
		enc := EncodeULawSample(tc.pcm)
		if enc != tc.wantEnc {
			t.Errorf("EncodeULawSample(%d) = 0x%02X, want 0x%02X", tc.pcm, enc, tc.wantEnc)
		}
		dec := DecodeULawSample(enc)
		if dec != tc.wantDec {
			t.Errorf("DecodeULawSample(0x%02X) = %d, want %d (from pcm=%d)", enc, dec, tc.wantDec, tc.pcm)
		}
	}

	// Exhaustive quantization bound check across all 65,536 int16 values.
	for s := int(math.MinInt16); s <= int(math.MaxInt16); s++ {
		pcm := int16(s)
		enc := EncodeULawSample(pcm)
		dec := DecodeULawSample(enc)

		// Sign must never flip.
		if pcm > 0 && dec < 0 {
			t.Fatalf("sign flipped for +%d -> %d", pcm, dec)
		}
		if pcm < 0 && dec > 0 {
			t.Fatalf("sign flipped for %d -> +%d", pcm, dec)
		}

		// Quantization error is bounded by half the active segment step (at most 512)
		// for in-range values, and <= 644 (32768 - 32124) for clipped extremes.
		errMag := int(pcm) - int(dec)
		if errMag < 0 {
			errMag = -errMag
		}
		exp := (^enc >> 4) & 0x07
		maxErr := 4 << exp // half step size in 16-bit space: 4, 8, 16, 32, 64, 128, 256, 512
		if s < -32124 || s > 32124 {
			maxErr = 644
		}
		if errMag > maxErr {
			t.Fatalf("quantization error too large for pcm=%d: enc=0x%02X dec=%d err=%d max=%d",
				pcm, enc, dec, errMag, maxErr)
		}
	}
}

func TestULawSliceHelpers(t *testing.T) {
	t.Parallel()

	if got := EncodeULaw(nil); got != nil {
		t.Fatalf("EncodeULaw(nil) = %v, want nil", got)
	}
	if got := EncodeULaw([]int16{}); got != nil {
		t.Fatalf("EncodeULaw(empty) = %v, want nil", got)
	}
	if got := DecodeULaw(nil); got != nil {
		t.Fatalf("DecodeULaw(nil) = %v, want nil", got)
	}
	if got := DecodeULaw([]byte{}); got != nil {
		t.Fatalf("DecodeULaw(empty) = %v, want nil", got)
	}

	pcm := []int16{math.MinInt16, -4096, -100, -1, 0, 1, 100, 4096, math.MaxInt16}
	ulaw := EncodeULaw(pcm)
	if len(ulaw) != len(pcm) {
		t.Fatalf("len(EncodeULaw) = %d, want %d", len(ulaw), len(pcm))
	}
	for i, s := range pcm {
		if want := EncodeULawSample(s); ulaw[i] != want {
			t.Fatalf("EncodeULaw[%d] = 0x%02X, want 0x%02X", i, ulaw[i], want)
		}
	}

	decoded := DecodeULaw(ulaw)
	if len(decoded) != len(ulaw) {
		t.Fatalf("len(DecodeULaw) = %d, want %d", len(decoded), len(ulaw))
	}
	for i, u := range ulaw {
		if want := DecodeULawSample(u); decoded[i] != want {
			t.Fatalf("DecodeULaw[%d] = %d, want %d", i, decoded[i], want)
		}
	}

	// Verify Append variants preserve existing prefix.
	encPrefix := []byte{0xAA, 0xBB}
	encAppended := AppendEncodeULaw(encPrefix, pcm[:2])
	wantEnc := []byte{0xAA, 0xBB, ulaw[0], ulaw[1]}
	if !bytes.Equal(encAppended, wantEnc) {
		t.Fatalf("AppendEncodeULaw = %x, want %x", encAppended, wantEnc)
	}

	decPrefix := []int16{1234}
	decAppended := AppendDecodeULaw(decPrefix, ulaw[:2])
	if len(decAppended) != 3 || decAppended[0] != 1234 || decAppended[1] != decoded[0] || decAppended[2] != decoded[1] {
		t.Fatalf("AppendDecodeULaw = %v, want [1234 %d %d]", decAppended, decoded[0], decoded[1])
	}
}
