package h265

import (
	"bytes"
	"encoding/binary"

	"github.com/pion/rtp"
)

const (
	// DefaultMTU is the WebRTC-safe RTP packet MTU (including 12-byte RTP header).
	DefaultMTU uint16 = 1200

	rtpHeaderSize uint16 = 12
	minPayloadMTU uint16 = 16
)

// Payloader is a per-viewer stateful RFC 7798 H.265 RTP payloader.
// It packs small NALUs into Aggregation Packets (AP, type 48) or Single NALU
// packets, fragments large NALUs into Fragmentation Units (FU, type 49) within
// mtu - 12 payload bytes, maintains a strictly monotonic wrapping SequenceNumber,
// and sets Marker=true only on the final packet of each access unit.
//
// Payloader is single-owner and not safe for concurrent use without external
// synchronization.
type Payloader struct {
	maxPayload  int
	ssrc        uint32
	seq         uint16
	payloadType uint8
}

// NewPayloader creates a Payloader with deterministic RTP header fields.
// If mtu == 0, DefaultMTU (1200) is used.
func NewPayloader(mtu uint16, ssrc uint32, initialSeq uint16, payloadType uint8) *Payloader {
	if mtu == 0 {
		mtu = DefaultMTU
	}
	maxPayload := int(mtu) - int(rtpHeaderSize)
	if maxPayload < int(minPayloadMTU) {
		maxPayload = int(minPayloadMTU)
	}
	return &Payloader{
		maxPayload:  maxPayload,
		ssrc:        ssrc,
		seq:         initialSeq,
		payloadType: payloadType,
	}
}

// Packetize packetizes an AccessUnit into RFC 7798 RTP packets.
func (p *Payloader) Packetize(au AccessUnit) []*rtp.Packet {
	return p.PacketizeNALUs(au.NALUs, au.Timestamp)
}

// PacketizeNALUs packetizes a slice of raw HEVC NAL units sharing timestamp
// into RFC 7798 RTP packets. Each emitted packet owns an independent Payload slice.
func (p *Payloader) PacketizeNALUs(nalus [][]byte, timestamp uint32) []*rtp.Packet {
	if len(nalus) == 0 {
		return nil
	}

	var (
		payloads            [][]byte
		pending             [][]byte
		pendingPayloadBytes int // sum of (2 + len(nalu)) for NALUs in pending
	)

	flushPending := func() {
		if len(pending) == 0 {
			return
		}
		if len(pending) == 1 {
			// Single NALU packet (independent copy so caller buffers are never aliased).
			payloads = append(payloads, bytes.Clone(pending[0]))
		} else {
			// RFC 7798 §4.4.2 Aggregation Packet (AP, type 48).
			// Header: F = OR(F_i), Type = 48, LayerID = min(LayerID_i), TID = min(TID_i).
			buf := make([]byte, naluHeaderSize+pendingPayloadBytes)
			var (
				fBit       byte
				minLayerID uint8 = 0x3F
				minTID     uint8 = 0x07
			)
			for _, nalu := range pending {
				fBit |= nalu[0] & 0x80
				layerID := ((nalu[0] & 0x01) << 5) | (nalu[1] >> 3)
				tid := nalu[1] & 0x07
				if layerID < minLayerID {
					minLayerID = layerID
				}
				if tid < minTID {
					minTID = tid
				}
			}
			buf[0] = fBit | (NALUTypeAP << 1) | ((minLayerID >> 5) & 0x01)
			buf[1] = (minLayerID << 3) | minTID

			off := naluHeaderSize
			for _, nalu := range pending {
				binary.BigEndian.PutUint16(buf[off:off+2], uint16(len(nalu)))
				off += 2
				off += copy(buf[off:], nalu)
			}
			payloads = append(payloads, buf)
		}
		pending = pending[:0]
		pendingPayloadBytes = 0
	}

	for _, nalu := range nalus {
		if len(nalu) < naluHeaderSize {
			continue
		}

		if len(nalu) <= p.maxPayload {
			// Fits as a single NALU packet or inside an AP.
			marginal := 2 + len(nalu)
			if len(pending) > 0 && naluHeaderSize+pendingPayloadBytes+marginal > p.maxPayload {
				flushPending()
			}
			pending = append(pending, nalu)
			pendingPayloadBytes += marginal
			continue
		}

		// Larger than maxPayload: flush buffered small NALUs first, then emit FUs.
		flushPending()

		const fuHdrTotal = naluHeaderSize + fuHeaderSize
		maxFrag := p.maxPayload - fuHdrTotal
		naluType := (nalu[0] >> 1) & 0x3F
		hdr0 := (nalu[0] & 0x81) | (NALUTypeFU << 1)
		hdr1 := nalu[1]

		body := nalu[naluHeaderSize:]
		first := true
		for len(body) > 0 {
			n := min(len(body), maxFrag)
			last := n == len(body)

			fuHdr := naluType
			if first {
				fuHdr |= 0x80
				first = false
			}
			if last {
				fuHdr |= 0x40
			}

			buf := make([]byte, fuHdrTotal+n)
			buf[0] = hdr0
			buf[1] = hdr1
			buf[2] = fuHdr
			copy(buf[fuHdrTotal:], body[:n])
			payloads = append(payloads, buf)

			body = body[n:]
		}
	}

	flushPending()

	if len(payloads) == 0 {
		return nil
	}

	pkts := make([]*rtp.Packet, len(payloads))
	lastIdx := len(payloads) - 1
	for i, payload := range payloads {
		pkts[i] = &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				Marker:         i == lastIdx,
				PayloadType:    p.payloadType,
				SequenceNumber: p.seq,
				Timestamp:      timestamp,
				SSRC:           p.ssrc,
			},
			Payload: payload,
		}
		p.seq++
	}
	return pkts
}

// KeyframeGate wraps a Payloader with per-viewer IRAP keyframe gating.
// Until the first keyframe arrives (and again after ResetGate), non-keyframe
// access units are dropped without advancing the Payloader's sequence number.
type KeyframeGate struct {
	payloader        *Payloader
	awaitingKeyframe bool
}

// NewKeyframeGate creates a KeyframeGate initially awaiting a keyframe.
func NewKeyframeGate(payloader *Payloader) *KeyframeGate {
	return &KeyframeGate{
		payloader:        payloader,
		awaitingKeyframe: true,
	}
}

// Packetize drops non-keyframe access units while awaiting a keyframe. Once a
// non-empty keyframe arrives, the gate opens and packetizes it and subsequent
// access units with contiguous RTP sequence numbers.
func (g *KeyframeGate) Packetize(au AccessUnit) []*rtp.Packet {
	if g.awaitingKeyframe {
		if !au.IsKeyframe || len(au.NALUs) == 0 {
			return nil
		}
		pkts := g.payloader.Packetize(au)
		if len(pkts) == 0 {
			return nil
		}
		g.awaitingKeyframe = false
		return pkts
	}
	return g.payloader.Packetize(au)
}

// ResetGate re-arms keyframe gating (e.g. on RTSP reconnect or slow-consumer
// drop) while preserving monotonic RTP sequence numbers.
func (g *KeyframeGate) ResetGate() {
	g.awaitingKeyframe = true
}

// AwaitingKeyframe reports whether the gate is currently waiting for a keyframe.
func (g *KeyframeGate) AwaitingKeyframe() bool {
	return g.awaitingKeyframe
}
