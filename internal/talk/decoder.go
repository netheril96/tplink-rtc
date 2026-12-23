package talk

import "gopkg.in/hraban/opus.v2"

// MaxOpus16kFrameSamples is the maximum number of mono samples in a single Opus
// frame decoded at 16 kHz (120 ms * 16 samples/ms = 1920 samples).
const MaxOpus16kFrameSamples = 1920

// OpusDecoder decodes an Opus RTP payload directly into 16 kHz mono 16-bit PCM.
type OpusDecoder interface {
	Decode(payload []byte, pcm []int16) (int, error)
}

// NewLibOpus16kMonoDecoder creates a CGO libopus decoder outputting 16 kHz mono
// signed 16-bit PCM (automatically downmixing/resampling browser 48 kHz stereo
// WebRTC Opus frames inside libopus).
func NewLibOpus16kMonoDecoder() (OpusDecoder, error) {
	return opus.NewDecoder(16000, 1)
}
