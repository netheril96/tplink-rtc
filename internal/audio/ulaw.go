package audio

import (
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
