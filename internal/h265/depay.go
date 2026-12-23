package h265

import (
	"bytes"
	"encoding/binary"

	"github.com/pion/rtp"
)

// MaxFrameSize is the default maximum reassembled access unit size (2 MiB).
const MaxFrameSize = 2 << 20

// AccessUnit is an immutable HEVC access unit (one video frame) consisting of
// validated raw NAL units without Annex-B start codes or AVCC length prefixes.
// Keyframe access units are normalized to include cached VPS, SPS, and PPS
// ahead of the frame NALUs when available and not already present inline.
type AccessUnit struct {
	NALUs         [][]byte
	ParameterSets ParameterSets
	Timestamp     uint32
	IsKeyframe    bool
}

// Depayloader reassembles RFC 7798 H.265 RTP packets (Single NALU, Aggregation
// Packets, and Fragmentation Units) into immutable AccessUnits.
//
// Depayloader is single-owner and not safe for concurrent use without external
// synchronization.
type Depayloader struct {
	maxFrameSize int
	ps           ParameterSets

	nalus       [][]byte
	auBytes     int
	auTS        uint32
	fuBuf       []byte
	inFU        bool
	hasSeq      bool
	lastSeq     uint16
	hasBrokenTS bool
	brokenTS    uint32
}

// NewDepayloader creates a Depayloader seeded with optional initial parameter
// sets (e.g. from SDP sprop-*) and a maximum frame size cap in bytes. If
// maxFrameSize <= 0, MaxFrameSize (2 MiB) is used.
func NewDepayloader(initialPS ParameterSets, maxFrameSize int) *Depayloader {
	if maxFrameSize <= 0 {
		maxFrameSize = MaxFrameSize
	}
	return &Depayloader{
		maxFrameSize: maxFrameSize,
		ps:           sanitizeParameterSets(initialPS),
	}
}

// Reset clears any partially assembled access unit and sequence tracking state
// (e.g. on RTSP reconnect), while retaining cached parameter sets.
func (d *Depayloader) Reset() {
	d.dropAU()
	d.hasSeq = false
	d.lastSeq = 0
	d.hasBrokenTS = false
	d.brokenTS = 0
}

// ResetWithParameterSets resets partial access unit and sequence state and
// replaces cached parameter sets (e.g. after a fresh RTSP DESCRIBE).
func (d *Depayloader) ResetWithParameterSets(ps ParameterSets) {
	d.Reset()
	d.ps = sanitizeParameterSets(ps)
}

// ParameterSets returns a cloned snapshot of the latest known parameter sets.
func (d *Depayloader) ParameterSets() ParameterSets {
	return d.ps.Clone()
}

// Push feeds one RTP packet into the depayloader. When a complete VCL access
// unit finishes, Push returns the immutable AccessUnit and ok=true.
func (d *Depayloader) Push(pkt *rtp.Packet) (AccessUnit, bool) {
	if pkt == nil {
		return AccessUnit{}, false
	}

	seqGap := d.hasSeq && (pkt.SequenceNumber-d.lastSeq) != 1
	d.lastSeq = pkt.SequenceNumber
	d.hasSeq = true

	// If a previous packet broke the current timestamp's AU, discard remaining
	// packets carrying that broken timestamp until its Marker or a new timestamp.
	if d.hasBrokenTS {
		if pkt.Timestamp == d.brokenTS {
			if pkt.Marker {
				d.hasBrokenTS = false
			}
			return AccessUnit{}, false
		}
		d.hasBrokenTS = false
	}

	// On an RTP sequence discontinuity while an AU is partially assembled, drop
	// the incomplete AU. If this packet still belongs to that broken AU's
	// timestamp, discard it as well; otherwise start fresh on the new AU.
	if seqGap && d.hasActiveAU() {
		prevTS := d.auTS
		d.dropAU()
		if pkt.Timestamp == prevTS {
			if !pkt.Marker {
				d.hasBrokenTS = true
				d.brokenTS = prevTS
			}
			return AccessUnit{}, false
		}
	}

	// If a new RTP timestamp begins while an incomplete AU is still buffered
	// (e.g. missing Marker or unclosed FU), discard the stale AU cleanly while
	// preserving cached parameter sets.
	if d.hasActiveAU() && pkt.Timestamp != d.auTS {
		d.dropAU()
	}

	data := pkt.Payload
	if len(data) < naluHeaderSize {
		d.failPacket(pkt)
		return AccessUnit{}, false
	}

	nuType := (data[0] >> 1) & 0x3F

	// An active FU must be continued or ended before any non-FU or new FU start.
	if d.inFU && (nuType != NALUTypeFU || len(data) < naluHeaderSize+fuHeaderSize || (data[2]&0x80) != 0) {
		d.failPacket(pkt)
		return AccessUnit{}, false
	}

	// Track AU timestamp for active packets.
	d.auTS = pkt.Timestamp

	switch nuType {
	case NALUTypeFU:
		if !d.handleFU(pkt, data) {
			return AccessUnit{}, false
		}
	case NALUTypeAP:
		if !d.handleAP(pkt, data) {
			return AccessUnit{}, false
		}
	case NALUTypePACI:
		// PACI packets (RFC 7798 §4.4.4) are unsupported; fail closed on current AU.
		d.failPacket(pkt)
		return AccessUnit{}, false
	default:
		// Standalone marked SEI before any VCL NALU is skipped without disturbing
		// already-buffered parameter sets (e.g. VPS, SPS, PPS, SEI, IDR quirks).
		if pkt.Marker && (nuType == NALUTypePrefixSEI || nuType == NALUTypeSuffixSEI) && !d.hasVCL() {
			if !d.onlyParameterSets() {
				d.dropAU()
			}
			return AccessUnit{}, false
		}
		if d.auBytes+len(data) > d.maxFrameSize {
			d.failPacket(pkt)
			return AccessUnit{}, false
		}
		nalu := bytes.Clone(data)
		d.nalus = append(d.nalus, nalu)
		d.auBytes += len(nalu)
		d.updateParameterSet(nalu)
	}

	// Wait for the final RTP packet of the access unit. If the sender set
	// Marker=true while an FU is still unclosed (E=0), discard the broken AU so
	// it cannot poison subsequent packets.
	if d.inFU {
		if pkt.Marker {
			d.dropAU()
		}
		return AccessUnit{}, false
	}
	if !pkt.Marker {
		return AccessUnit{}, false
	}

	// Do not flush parameter-set-only packets (cameras that set Marker=true on
	// standalone VPS/SPS/PPS); keep them attached to the following VCL AU.
	if !d.hasVCL() {
		if !d.onlyParameterSets() {
			d.dropAU()
		}
		return AccessUnit{}, false
	}

	return d.emitAU(pkt.Timestamp), true
}

func (d *Depayloader) handleFU(pkt *rtp.Packet, data []byte) bool {
	// Require 2-byte PayloadHdr + 1-byte FU header + at least 1 byte of FU payload.
	if len(data) < naluHeaderSize+fuHeaderSize+1 {
		d.failPacket(pkt)
		return false
	}

	fuHdr := data[2]
	start := (fuHdr & 0x80) != 0
	end := (fuHdr & 0x40) != 0
	fuType := fuHdr & 0x3F
	// RFC 7798 §4.4.3 forbids encapsulating AP, FU, or PACI inside an FU.
	if fuType == NALUTypeAP || fuType == NALUTypeFU || fuType == NALUTypePACI {
		d.failPacket(pkt)
		return false
	}
	h0 := (data[0] & 0x81) | (fuType << 1)
	h1 := data[1]
	frag := data[3:]

	switch {
	case start && !end: // S=1, E=0: begin FU
		if d.auBytes+naluHeaderSize+len(frag) > d.maxFrameSize {
			d.failPacket(pkt)
			return false
		}
		d.fuBuf = append(d.fuBuf[:0], h0, h1)
		d.fuBuf = append(d.fuBuf, frag...)
		d.auBytes += naluHeaderSize + len(frag)
		d.inFU = true
		return true

	case !start && !end: // S=0, E=0: continue FU
		if !d.inFU || fuType != NALUType(d.fuBuf) {
			d.failPacket(pkt)
			return false
		}
		if d.auBytes+len(frag) > d.maxFrameSize {
			d.failPacket(pkt)
			return false
		}
		d.fuBuf = append(d.fuBuf, frag...)
		d.auBytes += len(frag)
		return true

	case !start && end: // S=0, E=1: end FU
		if !d.inFU || fuType != NALUType(d.fuBuf) {
			d.failPacket(pkt)
			return false
		}
		if d.auBytes+len(frag) > d.maxFrameSize {
			d.failPacket(pkt)
			return false
		}
		d.fuBuf = append(d.fuBuf, frag...)
		d.auBytes += len(frag)
		nalu := bytes.Clone(d.fuBuf)
		d.fuBuf = d.fuBuf[:0]
		d.inFU = false
		d.nalus = append(d.nalus, nalu)
		d.updateParameterSet(nalu)
		return true

	default: // S=1, E=1: recover non-standard single-packet FU (e.g. OpenIPC)
		if d.auBytes+naluHeaderSize+len(frag) > d.maxFrameSize {
			d.failPacket(pkt)
			return false
		}
		nalu := make([]byte, naluHeaderSize+len(frag))
		nalu[0] = h0
		nalu[1] = h1
		copy(nalu[naluHeaderSize:], frag)
		d.nalus = append(d.nalus, nalu)
		d.auBytes += len(nalu)
		d.updateParameterSet(nalu)
		return true
	}
}

func (d *Depayloader) handleAP(pkt *rtp.Packet, data []byte) bool {
	// Require 2-byte AP header + 2-byte length + at least one 2-byte NALU.
	if len(data) < naluHeaderSize+2+naluHeaderSize {
		d.failPacket(pkt)
		return false
	}

	// Pass 1: validate every aggregated NALU atomically before mutating state.
	rest := data[naluHeaderSize:]
	apBytes := 0
	count := 0
	for len(rest) > 0 {
		if len(rest) < 2 {
			d.failPacket(pkt)
			return false
		}
		sz := int(binary.BigEndian.Uint16(rest[:2]))
		rest = rest[2:]
		if sz < naluHeaderSize || sz > len(rest) {
			d.failPacket(pkt)
			return false
		}
		innerType := NALUType(rest[:sz])
		// RFC 7798 §4.4.2 forbids AP or FU nested inside an AP.
		if innerType == NALUTypeAP || innerType == NALUTypeFU || innerType == NALUTypePACI {
			d.failPacket(pkt)
			return false
		}
		apBytes += sz
		if d.auBytes+apBytes > d.maxFrameSize {
			d.failPacket(pkt)
			return false
		}
		rest = rest[sz:]
		count++
	}
	if count == 0 {
		d.failPacket(pkt)
		return false
	}

	// Pass 2: commit all validated NALUs.
	rest = data[naluHeaderSize:]
	for len(rest) > 0 {
		sz := int(binary.BigEndian.Uint16(rest[:2]))
		rest = rest[2:]
		nalu := bytes.Clone(rest[:sz])
		d.nalus = append(d.nalus, nalu)
		d.updateParameterSet(nalu)
		rest = rest[sz:]
	}
	d.auBytes += apBytes
	return true
}

func (d *Depayloader) emitAU(timestamp uint32) AccessUnit {
	var (
		isKeyframe bool
		hasVPS     bool
		hasSPS     bool
		hasPPS     bool
	)
	for _, nalu := range d.nalus {
		t := NALUType(nalu)
		if IsIRAP(t) {
			isKeyframe = true
		}
		switch t {
		case NALUTypeVPS:
			hasVPS = true
		case NALUTypeSPS:
			hasSPS = true
		case NALUTypePPS:
			hasPPS = true
		}
	}

	// Normalize keyframes to carry parameter sets in canonical VPS -> SPS -> PPS
	// order when any parameter set is missing inline, without duplicating when
	// all three are already present inline.
	var ordered [][]byte
	if isKeyframe && !(hasVPS && hasSPS && hasPPS) {
		ordered = make([][]byte, 0, len(d.nalus)+3)
		if NALUType(d.ps.VPS) == NALUTypeVPS {
			ordered = append(ordered, d.ps.VPS)
		}
		if NALUType(d.ps.SPS) == NALUTypeSPS {
			ordered = append(ordered, d.ps.SPS)
		}
		if NALUType(d.ps.PPS) == NALUTypePPS {
			ordered = append(ordered, d.ps.PPS)
		}
		for _, nalu := range d.nalus {
			switch NALUType(nalu) {
			case NALUTypeVPS, NALUTypeSPS, NALUTypePPS:
			default:
				ordered = append(ordered, nalu)
			}
		}
	} else {
		ordered = d.nalus
	}

	totalBytes := 0
	for _, nalu := range ordered {
		totalBytes += len(nalu)
	}

	// Pack all NALUs into a single immutable flat arena with 3-index slicing so
	// no emitted NALU aliases internal state or adjacent NALUs.
	arena := make([]byte, totalBytes)
	out := make([][]byte, 0, len(ordered))
	off := 0
	for _, src := range ordered {
		n := copy(arena[off:], src)
		out = append(out, arena[off:off+n:off+n])
		off += n
	}

	d.dropAU()

	return AccessUnit{
		NALUs:         out,
		ParameterSets: d.ps.Clone(),
		Timestamp:     timestamp,
		IsKeyframe:    isKeyframe,
	}
}

func sanitizeParameterSets(ps ParameterSets) ParameterSets {
	var out ParameterSets
	if NALUType(ps.VPS) == NALUTypeVPS {
		out.VPS = bytes.Clone(ps.VPS)
	}
	if NALUType(ps.SPS) == NALUTypeSPS {
		out.SPS = bytes.Clone(ps.SPS)
	}
	if NALUType(ps.PPS) == NALUTypePPS {
		out.PPS = bytes.Clone(ps.PPS)
	}
	return out
}

func (d *Depayloader) updateParameterSet(nalu []byte) {
	switch NALUType(nalu) {
	case NALUTypeVPS:
		d.ps.VPS = bytes.Clone(nalu)
	case NALUTypeSPS:
		d.ps.SPS = bytes.Clone(nalu)
	case NALUTypePPS:
		d.ps.PPS = bytes.Clone(nalu)
	}
}

func (d *Depayloader) hasActiveAU() bool {
	return len(d.nalus) > 0 || d.inFU
}

func (d *Depayloader) hasVCL() bool {
	for _, nalu := range d.nalus {
		if IsVCL(NALUType(nalu)) {
			return true
		}
	}
	return false
}

func (d *Depayloader) onlyParameterSets() bool {
	for _, nalu := range d.nalus {
		switch NALUType(nalu) {
		case NALUTypeVPS, NALUTypeSPS, NALUTypePPS:
		default:
			return false
		}
	}
	return true
}

func (d *Depayloader) failPacket(pkt *rtp.Packet) {
	d.dropAU()
	if !pkt.Marker {
		d.hasBrokenTS = true
		d.brokenTS = pkt.Timestamp
	}
}

func (d *Depayloader) dropAU() {
	clear(d.nalus)
	d.nalus = d.nalus[:0]
	d.auBytes = 0
	d.fuBuf = d.fuBuf[:0]
	d.inFU = false
}
