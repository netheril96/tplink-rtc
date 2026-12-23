package audio

import (
	"math/rand/v2"
	"sync"

	"github.com/pion/rtp"
)

// PCMU8kFrameSize is the payload size in bytes for a standard 20 ms 8 kHz G.711 μ-law RTP frame.
const PCMU8kFrameSize = 160

// DefaultPCMUPayloadType is the RFC 3551 static RTP payload type for PCMU/8000.
const DefaultPCMUPayloadType uint8 = 0

// Repacker buffers arbitrary 8 kHz μ-law byte chunks and emits fixed-size
// PCMU8kFrameSize (160-byte / 20 ms) RTP packets with strictly monotonic
// sequence numbers and timestamps.
//
// Each emitted packet owns an independent 160-byte payload slice, and partial
// tail bytes (< 160) are stored inside a fixed-size internal array so backing
// memory never grows. Repacker is safe for concurrent use.
type Repacker struct {
	mu          sync.Mutex
	buf         [PCMU8kFrameSize]byte
	buffered    int // invariant: 0 <= buffered < PCMU8kFrameSize
	ssrc        uint32
	seq         uint16
	ts          uint32
	payloadType uint8
	nextMarker  bool
}

// NewRepacker constructs a Repacker with deterministic initial RTP header fields.
// The first emitted packet will have Marker set to true.
func NewRepacker(ssrc uint32, initialSeq uint16, initialTS uint32, payloadType uint8) *Repacker {
	return &Repacker{
		ssrc:        ssrc,
		seq:         initialSeq,
		ts:          initialTS,
		payloadType: payloadType,
		nextMarker:  true,
	}
}

// NewDefaultRepacker constructs a Repacker with randomized SSRC, initial
// sequence number, and initial timestamp, using DefaultPCMUPayloadType (0).
func NewDefaultRepacker() *Repacker {
	return NewRepacker(rand.Uint32(), uint16(rand.Uint32()), rand.Uint32(), DefaultPCMUPayloadType)
}

// Push appends 8 kHz μ-law audio bytes and returns zero or more complete
// PCMU8kFrameSize-byte RTP packets. Each packet has an independently allocated
// 160-byte Payload slice. Remaining tail bytes (< 160) are retained in the
// fixed internal buffer for the next Push.
func (r *Repacker) Push(ulaw8k []byte) []*rtp.Packet {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(ulaw8k) == 0 {
		return nil
	}

	total := r.buffered + len(ulaw8k)
	if total < PCMU8kFrameSize {
		copy(r.buf[r.buffered:], ulaw8k)
		r.buffered += len(ulaw8k)
		return nil
	}

	pkts := make([]*rtp.Packet, 0, total/PCMU8kFrameSize)

	if r.buffered > 0 {
		payload := make([]byte, PCMU8kFrameSize)
		copy(payload, r.buf[:r.buffered])
		need := PCMU8kFrameSize - r.buffered
		copy(payload[r.buffered:], ulaw8k[:need])
		r.buffered = 0
		ulaw8k = ulaw8k[need:]
		pkts = append(pkts, r.buildPacketLocked(payload))
	}

	for len(ulaw8k) >= PCMU8kFrameSize {
		payload := make([]byte, PCMU8kFrameSize)
		copy(payload, ulaw8k[:PCMU8kFrameSize])
		ulaw8k = ulaw8k[PCMU8kFrameSize:]
		pkts = append(pkts, r.buildPacketLocked(payload))
	}

	if len(ulaw8k) > 0 {
		copy(r.buf[:], ulaw8k)
		r.buffered = len(ulaw8k)
	}

	return pkts
}

// MarkDiscontinuity discards any partial buffered tail (< PCMU8kFrameSize) and
// marks the next emitted packet with Marker=true, while preserving sequence
// number and timestamp continuity (e.g. across an upstream RTSP reconnect).
func (r *Repacker) MarkDiscontinuity() {
	r.mu.Lock()
	defer r.mu.Unlock()

	clear(r.buf[:r.buffered])
	r.buffered = 0
	r.nextMarker = true
}

func (r *Repacker) buildPacketLocked(payload []byte) *rtp.Packet {
	marker := r.nextMarker
	r.nextMarker = false

	pkt := &rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Marker:         marker,
			PayloadType:    r.payloadType,
			SequenceNumber: r.seq,
			Timestamp:      r.ts,
			SSRC:           r.ssrc,
		},
		Payload: payload,
	}
	r.seq++
	r.ts += PCMU8kFrameSize
	return pkt
}
