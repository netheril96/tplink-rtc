package audio

import (
	"bytes"
	"math"
	"math/rand/v2"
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

func TestDownsamplerImpulseResponse(t *testing.T) {
	t.Parallel()

	pulses := []byte{
		EncodeULawSample(16000),
		EncodeULawSample(-16000),
	}

	const inputLen = 16 // produces 8 output samples

	for _, pulseCode := range pulses {
		amp := float64(DecodeULawSample(pulseCode))
		expectedCode := func(weight int) byte {
			return EncodeULawSample(int16(math.Round(float64(weight) * amp / 16.0)))
		}

		// Even input index (4): taps 4 and 4 align with outputs 2 and 3.
		evenIn := bytes.Repeat([]byte{ULawSilence}, inputLen)
		evenIn[4] = pulseCode
		evenOut := NewDownsampler16kTo8k().ProcessULaw(evenIn)
		wantEven := bytes.Repeat([]byte{ULawSilence}, inputLen/2)
		wantEven[2] = expectedCode(4)
		wantEven[3] = expectedCode(4)
		if !bytes.Equal(evenOut, wantEven) {
			t.Fatalf("even impulse (pulse=0x%02X): got %x, want %x", pulseCode, evenOut, wantEven)
		}

		// Odd input index (5): taps 1, 6, 1 align with outputs 2, 3, 4.
		oddIn := bytes.Repeat([]byte{ULawSilence}, inputLen)
		oddIn[5] = pulseCode
		oddOut := NewDownsampler16kTo8k().ProcessULaw(oddIn)
		wantOdd := bytes.Repeat([]byte{ULawSilence}, inputLen/2)
		wantOdd[2] = expectedCode(1)
		wantOdd[3] = expectedCode(6)
		wantOdd[4] = expectedCode(1)
		if !bytes.Equal(oddOut, wantOdd) {
			t.Fatalf("odd impulse (pulse=0x%02X): got %x, want %x", pulseCode, oddOut, wantOdd)
		}
	}
}

func TestDownsamplerDCPreservation(t *testing.T) {
	t.Parallel()

	dcCodes := []byte{
		ULawSilence, // 0
		0xFE,        // +8
		0x7E,        // -8
		0xC0,        // mid positive
		0x40,        // mid negative
		0x80,        // max positive (+32124)
		0x00,        // max negative (-32124)
	}

	for _, code := range dcCodes {
		ds := NewDownsampler16kTo8k()
		in := bytes.Repeat([]byte{code}, 64)
		out := ds.ProcessULaw(in)
		if len(out) != 32 {
			t.Fatalf("code 0x%02X: len(out) = %d, want 32", code, len(out))
		}
		// After the 2-sample (4-input-sample) initial filter transient, DC must be exact.
		for i := 2; i < len(out); i++ {
			if out[i] != code {
				t.Fatalf("code 0x%02X: out[%d] = 0x%02X, want 0x%02X (DC drift)", code, i, out[i], code)
			}
		}
	}
}

func TestDownsamplerFrequencyResponse(t *testing.T) {
	t.Parallel()

	const (
		fs16k     = 16000.0
		numSample = 3200 // 200 ms at 16 kHz -> 1600 output samples at 8 kHz
		amp       = 20000.0
		skipOut   = 16 // skip initial transient
	)

	measureRatio := func(freqHz float64) float64 {
		inPCM := make([]int16, numSample)
		for i := range numSample {
			inPCM[i] = int16(math.Round(amp * math.Sin(2*math.Pi*freqHz*float64(i)/fs16k)))
		}
		inULaw := EncodeULaw(inPCM)
		inDecoded := DecodeULaw(inULaw)

		var ds Downsampler16kTo8k
		outULaw := ds.ProcessULaw(inULaw)
		outPCM := DecodeULaw(outULaw)

		var inEnergy, outEnergy float64
		for i := skipOut * 2; i < len(inDecoded); i++ {
			v := float64(inDecoded[i])
			inEnergy += v * v
		}
		for i := skipOut; i < len(outPCM); i++ {
			v := float64(outPCM[i])
			outEnergy += v * v
		}
		inRMS := math.Sqrt(inEnergy / float64(len(inDecoded)-skipOut*2))
		outRMS := math.Sqrt(outEnergy / float64(len(outPCM)-skipOut))
		return outRMS / inRMS
	}

	// Low-frequency tones in passband (500-1000 Hz) must be well preserved.
	// Theoretical cos^4(pi*f/16000): 500 Hz -> 0.981, 1000 Hz -> 0.925.
	for _, tc := range []struct {
		freqHz   float64
		minRatio float64
		maxRatio float64
	}{
		{500, 0.94, 1.02},
		{1000, 0.88, 0.97},
	} {
		ratio := measureRatio(tc.freqHz)
		if ratio < tc.minRatio || ratio > tc.maxRatio {
			t.Errorf("passband %.0f Hz: RMS ratio = %.4f, want in [%.2f, %.2f]",
				tc.freqHz, ratio, tc.minRatio, tc.maxRatio)
		}
	}

	// High-frequency tones above 8 kHz Nyquist (6-7.5 kHz) must be strongly attenuated.
	// Without anti-aliasing, 2:1 decimation aliases these tones at ~1.0 (0 dB).
	// With the 5-tap FIR filter, theoretical filter gain cos^4(pi*f/16000) is:
	//   6000 Hz -> 0.021 (-33.4 dB), 7000 Hz -> 0.00145 (-56.8 dB), 7500 Hz -> 0.00009 (-80.7 dB).
	// Through 8-bit G.711 μ-law (~38 dB SNR floor), residual passband quantization harmonics
	// cap total RMS attenuation around ~0.014 (-37 dB) at 7000 Hz.
	for _, tc := range []struct {
		freqHz   float64
		maxRatio float64
	}{
		{6000, 0.04},  // > 28 dB attenuation
		{7000, 0.02},  // > 34 dB attenuation (limited by G.711 ~38 dB quantization floor)
		{7500, 0.005}, // > 46 dB attenuation
	} {
		ratio := measureRatio(tc.freqHz)
		if ratio > tc.maxRatio {
			t.Errorf("stopband %.0f Hz: RMS ratio = %.5f, want <= %.5f",
				tc.freqHz, ratio, tc.maxRatio)
		}
	}

	// Exact Nyquist (8 kHz: alternating +A, -A) must cancel completely to silence after transient.
	nyquistIn := make([]byte, 64)
	posCode := EncodeULawSample(16000)
	negCode := EncodeULawSample(-16000)
	for i := range nyquistIn {
		if i%2 == 0 {
			nyquistIn[i] = posCode
		} else {
			nyquistIn[i] = negCode
		}
	}
	var ds Downsampler16kTo8k
	nyquistOut := ds.ProcessULaw(nyquistIn)
	for i := 2; i < len(nyquistOut); i++ {
		if nyquistOut[i] != ULawSilence {
			t.Fatalf("Nyquist cancellation failed at out[%d]: got 0x%02X, want 0x%02X", i, nyquistOut[i], ULawSilence)
		}
	}
}

func TestDownsamplerChunkBoundaryEquivalence(t *testing.T) {
	t.Parallel()

	// Build a diverse 1001-byte (odd total length) 16 kHz μ-law stream combining
	// tones and pseudorandom values.
	rng := rand.New(rand.NewPCG(42, 99))
	input := make([]byte, 1001)
	for i := range input {
		if i < 500 {
			s := int16(15000*math.Sin(2*math.Pi*700*float64(i)/16000) +
				8000*math.Cos(2*math.Pi*6300*float64(i)/16000))
			input[i] = EncodeULawSample(s)
		} else {
			input[i] = byte(rng.UintN(256))
		}
	}

	var refDS Downsampler16kTo8k
	refOut := refDS.ProcessULaw(input)
	if len(refOut) != len(input)/2 {
		t.Fatalf("len(refOut) = %d, want %d", len(refOut), len(input)/2)
	}

	// Fixed chunk sizes: 1 (single-sample), 2, 3 (odd), 7 (odd), 159, 320, 321.
	for _, chunkSize := range []int{1, 2, 3, 7, 159, 320, 321} {
		var ds Downsampler16kTo8k
		var got []byte
		for off := 0; off < len(input); off += chunkSize {
			end := min(off+chunkSize, len(input))
			got = append(got, ds.ProcessULaw(input[off:end])...)
		}
		if !bytes.Equal(got, refOut) {
			t.Fatalf("chunkSize=%d produced mismatched output (len=%d vs %d)", chunkSize, len(got), len(refOut))
		}
	}

	// Explicit mid-stream nil and empty slice calls (both even and odd phase) must be no-ops.
	{
		var ds Downsampler16kTo8k
		var got []byte
		if out := ds.ProcessULaw(nil); out != nil {
			t.Fatalf("initial ProcessULaw(nil) = %v, want nil", out)
		}
		if out := ds.ProcessULaw([]byte{}); out != nil {
			t.Fatalf("initial ProcessULaw(empty) = %v, want nil", out)
		}
		// Feed 1 byte so odd == true, then call nil and empty mid-stream.
		if out := ds.ProcessULaw(input[:1]); out != nil {
			t.Fatalf("ProcessULaw(1 byte) = %v, want nil", out)
		}
		if out := ds.ProcessULaw(nil); out != nil {
			t.Fatalf("mid-stream odd ProcessULaw(nil) = %v, want nil", out)
		}
		if out := ds.ProcessULaw([]byte{}); out != nil {
			t.Fatalf("mid-stream odd ProcessULaw(empty) = %v, want nil", out)
		}
		// Feed 1 more byte so odd == false, then call nil and empty again.
		got = append(got, ds.ProcessULaw(input[1:2])...)
		if out := ds.ProcessULaw(nil); out != nil {
			t.Fatalf("mid-stream even ProcessULaw(nil) = %v, want nil", out)
		}
		if out := ds.ProcessULaw([]byte{}); out != nil {
			t.Fatalf("mid-stream even ProcessULaw(empty) = %v, want nil", out)
		}
		got = append(got, ds.ProcessULaw(input[2:])...)
		if !bytes.Equal(got, refOut) {
			t.Fatalf("mid-stream nil/empty calls perturbed downsampler state")
		}
	}

	// Deterministic seeded random chunk sizes including 0-byte empty chunks.
	var ds Downsampler16kTo8k
	var got []byte
	chunkRNG := rand.New(rand.NewPCG(1234, 5678))
	zeroChunks := 0
	off := 0
	for off < len(input) {
		n := chunkRNG.IntN(17) // 0..16 bytes
		if off+n > len(input) {
			n = len(input) - off
		}
		out := ds.ProcessULaw(input[off : off+n])
		if n == 0 {
			zeroChunks++
			if out != nil {
				t.Fatalf("ProcessULaw(empty) = %v, want nil", out)
			}
		}
		got = append(got, out...)
		off += n
	}
	if zeroChunks == 0 {
		t.Fatalf("expected at least one 0-byte chunk in randomized chunking test")
	}
	if !bytes.Equal(got, refOut) {
		t.Fatalf("random chunking produced mismatched output")
	}
}

func TestDownsamplerReset(t *testing.T) {
	t.Parallel()

	payload := make([]byte, 128)
	for i := range payload {
		payload[i] = EncodeULawSample(int16((i*373)%30000 - 15000))
	}

	// Reference output from a brand-new downsampler.
	fresh := NewDownsampler16kTo8k()
	want := fresh.ProcessULaw(payload)

	// Dirty a downsampler with an odd number of non-zero samples (so both hist and odd=true are set).
	reused := NewDownsampler16kTo8k()
	_ = reused.ProcessULaw([]byte{0x80, 0x00, 0x85, 0x10, 0x92})
	reused.Reset()

	got := reused.ProcessULaw(payload)
	if !bytes.Equal(got, want) {
		t.Fatalf("output after Reset() differs from fresh downsampler")
	}
}
