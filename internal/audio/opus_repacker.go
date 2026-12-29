package audio

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"

	"github.com/pion/rtp"
	"gopkg.in/hraban/opus.v2"
)

// Opus16kFrameSize is the number of 16 kHz mono samples (and μ-law bytes) in a
// standard 20 ms Opus frame.
const Opus16kFrameSize = 320

// OpusRTPClockStep is the RFC 7587 RTP timestamp increment for a 20 ms Opus
// frame on the 48 kHz Opus RTP clock.
const OpusRTPClockStep = 960

// DefaultOpusPayloadType is the default dynamic RTP payload type for opus/48000/2.
const DefaultOpusPayloadType uint8 = 111

// DefaultOpusBitrate is the default target bitrate in bits per second for
// 16 kHz wideband mono VoIP Opus encoding.
const DefaultOpusBitrate = 32000

// maxOpusPacketBytes is the RFC 6716 maximum single-frame Opus payload size.
const maxOpusPacketBytes = 1275

// OpusEncoder encodes a single 20 ms 16 kHz mono signed 16-bit PCM frame into
// an Opus payload.
type OpusEncoder interface {
	Encode(pcm []int16, data []byte) (int, error)
	Reset() error
}

// NewLibOpus16kMonoEncoder constructs a CGO libopus 16 kHz mono VoIP encoder
// configured for wideband downlink audio with in-band FEC enabled and DTX
// disabled so RTP packet pacing remains continuous.
func NewLibOpus16kMonoEncoder() (OpusEncoder, error) {
	enc, err := opus.NewEncoder(16000, 1, opus.AppVoIP)
	if err != nil {
		return nil, fmt.Errorf("audio: init opus encoder: %w", err)
	}
	if err := enc.SetBitrate(DefaultOpusBitrate); err != nil {
		return nil, fmt.Errorf("audio: set opus bitrate: %w", err)
	}
	if err := enc.SetInBandFEC(true); err != nil {
		return nil, fmt.Errorf("audio: set opus in-band FEC: %w", err)
	}
	if err := enc.SetPacketLossPerc(5); err != nil {
		return nil, fmt.Errorf("audio: set opus packet loss percentage: %w", err)
	}
	if err := enc.SetDTX(false); err != nil {
		return nil, fmt.Errorf("audio: set opus DTX: %w", err)
	}
	return enc, nil
}

// OpusFrameEncoder buffers arbitrary 16 kHz μ-law byte chunks into exact
// Opus16kFrameSize (320-byte / 20 ms) frames, decodes each frame to 16-bit
// linear PCM, and encodes it via an OpusEncoder.
//
// Each emitted Opus payload is an independently allocated byte slice, and
// partial tail bytes (< 320) are stored inside a fixed-size internal array so
// backing memory never grows. OpusFrameEncoder is safe for concurrent use.
type OpusFrameEncoder struct {
	mu         sync.Mutex
	enc        OpusEncoder
	buf        [Opus16kFrameSize]byte
	buffered   int // invariant: 0 <= buffered < Opus16kFrameSize
	pcmScratch [Opus16kFrameSize]int16
	outScratch [maxOpusPacketBytes]byte
}

// NewOpusFrameEncoder constructs an OpusFrameEncoder using the given encoder.
// It fails fast if enc is nil.
func NewOpusFrameEncoder(enc OpusEncoder) (*OpusFrameEncoder, error) {
	if enc == nil {
		return nil, errors.New("audio: nil opus encoder")
	}
	return &OpusFrameEncoder{enc: enc}, nil
}

// NewDefaultOpusFrameEncoder constructs an OpusFrameEncoder backed by
// NewLibOpus16kMonoEncoder.
func NewDefaultOpusFrameEncoder() (*OpusFrameEncoder, error) {
	enc, err := NewLibOpus16kMonoEncoder()
	if err != nil {
		return nil, err
	}
	return NewOpusFrameEncoder(enc)
}

// Push appends 16 kHz μ-law audio bytes and returns zero or more independently
// allocated Opus frame payloads. Remaining tail bytes (< 320) are retained in
// the fixed internal buffer for the next Push.
//
// Encoding is fail-closed per frame: if the underlying encoder returns an error
// or an invalid length (<= 0 or > maxOpusPacketBytes), that frame is dropped,
// the error is recorded and joined, and any successfully encoded frames are
// returned alongside the non-nil error.
func (e *OpusFrameEncoder) Push(ulaw16k []byte) ([][]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if len(ulaw16k) == 0 {
		return nil, nil
	}

	total := e.buffered + len(ulaw16k)
	if total < Opus16kFrameSize {
		copy(e.buf[e.buffered:], ulaw16k)
		e.buffered += len(ulaw16k)
		return nil, nil
	}

	frames := make([][]byte, 0, total/Opus16kFrameSize)
	var errs []error

	if e.buffered > 0 {
		need := Opus16kFrameSize - e.buffered
		copy(e.buf[e.buffered:], ulaw16k[:need])
		e.buffered = 0
		ulaw16k = ulaw16k[need:]
		if payload, err := e.encodeFrameLocked(e.buf[:]); err != nil {
			errs = append(errs, err)
		} else {
			frames = append(frames, payload)
		}
	}

	for len(ulaw16k) >= Opus16kFrameSize {
		if payload, err := e.encodeFrameLocked(ulaw16k[:Opus16kFrameSize]); err != nil {
			errs = append(errs, err)
		} else {
			frames = append(frames, payload)
		}
		ulaw16k = ulaw16k[Opus16kFrameSize:]
	}

	if len(ulaw16k) > 0 {
		copy(e.buf[:], ulaw16k)
		e.buffered = len(ulaw16k)
	}

	if len(frames) == 0 {
		frames = nil
	}
	return frames, errors.Join(errs...)
}

// Reset discards any partial buffered tail (< Opus16kFrameSize) and resets the
// underlying Opus encoder state (e.g. on an upstream RTSP or playback
// discontinuity).
func (e *OpusFrameEncoder) Reset() error {
	e.mu.Lock()
	defer e.mu.Unlock()

	clear(e.buf[:e.buffered])
	e.buffered = 0
	if err := e.enc.Reset(); err != nil {
		return fmt.Errorf("audio: opus encoder reset: %w", err)
	}
	return nil
}

func (e *OpusFrameEncoder) encodeFrameLocked(ulawFrame []byte) ([]byte, error) {
	pcm := AppendDecodeULaw(e.pcmScratch[:0], ulawFrame)
	n, err := e.enc.Encode(pcm, e.outScratch[:])
	if err != nil {
		return nil, fmt.Errorf("audio: opus encode: %w", err)
	}
	if n <= 0 || n > len(e.outScratch) {
		return nil, fmt.Errorf("audio: opus encoder returned invalid payload length %d (max %d)", n, len(e.outScratch))
	}
	return bytes.Clone(e.outScratch[:n]), nil
}

// OpusPacketizer wraps pre-encoded 20 ms Opus payloads into RFC 7587 RTP
// packets with independent per-viewer SSRC, strictly monotonic sequence
// numbers, and 48 kHz (+960) timestamps. OpusPacketizer is safe for concurrent
// use and performs no CGO calls.
type OpusPacketizer struct {
	mu          sync.Mutex
	ssrc        uint32
	seq         uint16
	ts          uint32
	payloadType uint8
	nextMarker  bool
}

// NewOpusPacketizer constructs an OpusPacketizer with deterministic initial RTP
// header fields. The first emitted packet will have Marker set to true.
func NewOpusPacketizer(ssrc uint32, initialSeq uint16, initialTS uint32, payloadType uint8) *OpusPacketizer {
	return &OpusPacketizer{
		ssrc:        ssrc,
		seq:         initialSeq,
		ts:          initialTS,
		payloadType: payloadType,
		nextMarker:  true,
	}
}

// NewDefaultOpusPacketizer constructs an OpusPacketizer with randomized SSRC,
// initial sequence number, and initial timestamp, using DefaultOpusPayloadType.
func NewDefaultOpusPacketizer() *OpusPacketizer {
	return NewOpusPacketizer(rand.Uint32(), uint16(rand.Uint32()), rand.Uint32(), DefaultOpusPayloadType)
}

// Packetize wraps opusFrame in a new RTP packet with a cloned payload slice,
// advancing sequence number by 1 and timestamp by OpusRTPClockStep (960).
// Returns nil if opusFrame is empty without advancing RTP state.
func (p *OpusPacketizer) Packetize(opusFrame []byte) *rtp.Packet {
	if len(opusFrame) == 0 {
		return nil
	}
	payload := bytes.Clone(opusFrame)

	p.mu.Lock()
	defer p.mu.Unlock()

	marker := p.nextMarker
	p.nextMarker = false

	pkt := &rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Marker:         marker,
			PayloadType:    p.payloadType,
			SequenceNumber: p.seq,
			Timestamp:      p.ts,
			SSRC:           p.ssrc,
		},
		Payload: payload,
	}
	p.seq++
	p.ts += OpusRTPClockStep
	return pkt
}

// MarkDiscontinuity marks the next emitted packet with Marker=true while
// preserving monotonic sequence numbers and timestamps.
func (p *OpusPacketizer) MarkDiscontinuity() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.nextMarker = true
}

// OpusRepacker composes an OpusFrameEncoder and an OpusPacketizer for 1:1
// 16 kHz μ-law to Opus RTP pipelines (such as historic playback). OpusRepacker
// is safe for concurrent use.
type OpusRepacker struct {
	mu         sync.Mutex
	encoder    *OpusFrameEncoder
	packetizer *OpusPacketizer
}

// NewOpusRepacker constructs an OpusRepacker with the given encoder and
// deterministic initial RTP header fields. It fails fast if enc is nil.
func NewOpusRepacker(enc OpusEncoder, ssrc uint32, initialSeq uint16, initialTS uint32, payloadType uint8) (*OpusRepacker, error) {
	frameEnc, err := NewOpusFrameEncoder(enc)
	if err != nil {
		return nil, err
	}
	return &OpusRepacker{
		encoder:    frameEnc,
		packetizer: NewOpusPacketizer(ssrc, initialSeq, initialTS, payloadType),
	}, nil
}

// NewDefaultOpusRepacker constructs an OpusRepacker backed by
// NewLibOpus16kMonoEncoder with randomized RTP header fields and
// DefaultOpusPayloadType.
func NewDefaultOpusRepacker() (*OpusRepacker, error) {
	frameEnc, err := NewDefaultOpusFrameEncoder()
	if err != nil {
		return nil, err
	}
	return &OpusRepacker{
		encoder:    frameEnc,
		packetizer: NewDefaultOpusPacketizer(),
	}, nil
}

// Push appends 16 kHz μ-law audio bytes and returns zero or more Opus RTP
// packets along with any per-frame encoding error.
func (r *OpusRepacker) Push(ulaw16k []byte) ([]*rtp.Packet, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	frames, err := r.encoder.Push(ulaw16k)
	if len(frames) == 0 {
		return nil, err
	}

	pkts := make([]*rtp.Packet, 0, len(frames))
	for _, frame := range frames {
		if pkt := r.packetizer.Packetize(frame); pkt != nil {
			pkts = append(pkts, pkt)
		}
	}
	return pkts, err
}

// MarkDiscontinuity discards any partial buffered tail, marks the next emitted
// packet with Marker=true while preserving monotonic sequence/timestamp state,
// and resets the underlying Opus encoder.
func (r *OpusRepacker) MarkDiscontinuity() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.packetizer.MarkDiscontinuity()
	return r.encoder.Reset()
}
