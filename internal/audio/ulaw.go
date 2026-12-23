package audio

import (
	"math"
	"math/bits"
	"slices"
)

// ULawSilence is the canonical ITU-T G.711 μ-law byte representing zero (silence).
const ULawSilence byte = 0xFF

const (
	ulawBias = 0x84   // 132: 16-bit equivalent of G.711 bias (33 << 2)
	ulawClip = 0x7F7B // 32635: max 16-bit magnitude before adding ulawBias (32767 - 132)
)

var ulawDecodeTable = buildULawDecodeTable()

func buildULawDecodeTable() [256]int16 {
	var table [256]int16
	for i := range 256 {
		u := ^byte(i)
		sign := u & 0x80
		exponent := (u >> 4) & 0x07
		mantissa := int32(u & 0x0F)
		sample := (((mantissa << 3) + ulawBias) << exponent) - ulawBias
		if sign != 0 {
			sample = -sample
		}
		table[i] = int16(sample)
	}
	return table
}

// DecodeULawSample decodes a single ITU-T G.711 μ-law byte to a signed 16-bit linear PCM sample.
func DecodeULawSample(u byte) int16 {
	return ulawDecodeTable[u]
}

// EncodeULawSample encodes a signed 16-bit linear PCM sample to ITU-T G.711 μ-law.
// All int16 values including math.MinInt16 (-32768) are handled without signed overflow.
func EncodeULawSample(s int16) byte {
	sample := int32(s)
	var sign byte
	if sample < 0 {
		sign = 0x80
		sample = -sample
	}
	if sample > ulawClip {
		sample = ulawClip
	}
	sample += ulawBias

	// sample is guaranteed in [0x0084, 0x7FFF], so bits.Len32 is in [8, 15].
	exponent := byte(bits.Len32(uint32(sample)) - 8)
	mantissa := byte((sample >> (exponent + 3)) & 0x0F)
	return ^(sign | (exponent << 4) | mantissa)
}

// EncodeULaw encodes a slice of signed 16-bit PCM samples to ITU-T G.711 μ-law bytes.
func EncodeULaw(pcm []int16) []byte {
	if len(pcm) == 0 {
		return nil
	}
	return AppendEncodeULaw(make([]byte, 0, len(pcm)), pcm)
}

// AppendEncodeULaw appends the μ-law encoding of pcm to dst and returns the extended slice.
func AppendEncodeULaw(dst []byte, pcm []int16) []byte {
	dst = slices.Grow(dst, len(pcm))
	for _, s := range pcm {
		dst = append(dst, EncodeULawSample(s))
	}
	return dst
}

// DecodeULaw decodes a slice of ITU-T G.711 μ-law bytes to signed 16-bit linear PCM samples.
func DecodeULaw(ulaw []byte) []int16 {
	if len(ulaw) == 0 {
		return nil
	}
	return AppendDecodeULaw(make([]int16, 0, len(ulaw)), ulaw)
}

// AppendDecodeULaw appends the decoded 16-bit PCM samples of ulaw to dst and returns the extended slice.
func AppendDecodeULaw(dst []int16, ulaw []byte) []int16 {
	dst = slices.Grow(dst, len(ulaw))
	for _, u := range ulaw {
		dst = append(dst, ulawDecodeTable[u])
	}
	return dst
}

// Downsampler16kTo8k is a stateful 2:1 anti-aliased downsampler converting
// 16 kHz μ-law audio (PCMU/16000) to 8 kHz μ-law audio (PCMU/8000).
//
// It applies a symmetric 5-tap low-pass FIR filter with binomial weights
// [1, 4, 6, 4, 1] / 16 (unit DC gain, zero Nyquist gain, linear phase) using
// exact integer arithmetic, preserving tap history and odd/even decimation
// phase across arbitrary chunk boundaries.
//
// A zero-value Downsampler16kTo8k is ready for use. It is single-owner and not
// safe for concurrent use without external synchronization.
type Downsampler16kTo8k struct {
	hist [4]int16 // sliding window of the 4 preceding 16 kHz PCM samples (hist[0] oldest .. hist[3] newest)
	odd  bool     // decimation phase: emits one 8 kHz sample whenever odd is true
}

// NewDownsampler16kTo8k returns a new 16 kHz to 8 kHz μ-law downsampler.
func NewDownsampler16kTo8k() *Downsampler16kTo8k {
	return &Downsampler16kTo8k{}
}

// Reset clears the filter tap history and decimation phase (e.g. on RTSP reconnect).
func (d *Downsampler16kTo8k) Reset() {
	d.hist = [4]int16{}
	d.odd = false
}

// ProcessULaw decodes 16 kHz μ-law bytes, applies the 5-tap anti-aliasing FIR
// filter with 2:1 decimation, and encodes the resulting 8 kHz samples to μ-law.
// Filter state and decimation phase are preserved across calls regardless of
// input chunk sizes.
func (d *Downsampler16kTo8k) ProcessULaw(src []byte) []byte {
	if len(src) == 0 {
		return nil
	}

	outLen := len(src) / 2
	if d.odd {
		outLen = (len(src) + 1) / 2
	}

	var out []byte
	if outLen > 0 {
		out = make([]byte, 0, outLen)
	}

	for _, u := range src {
		s := ulawDecodeTable[u]
		if d.odd {
			acc := int32(d.hist[0]) +
				4*int32(d.hist[1]) +
				6*int32(d.hist[2]) +
				4*int32(d.hist[3]) +
				int32(s)
			out = append(out, EncodeULawSample(roundClampDiv16(acc)))
		}
		d.hist[0] = d.hist[1]
		d.hist[1] = d.hist[2]
		d.hist[2] = d.hist[3]
		d.hist[3] = s
		d.odd = !d.odd
	}

	return out
}

func roundClampDiv16(acc int32) int16 {
	var v int32
	if acc >= 0 {
		v = (acc + 8) / 16
	} else {
		v = (acc - 8) / 16
	}
	if v > math.MaxInt16 {
		return math.MaxInt16
	}
	if v < math.MinInt16 {
		return math.MinInt16
	}
	return int16(v)
}
