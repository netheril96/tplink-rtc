package audio

import (
	"bytes"
	"sync"
	"testing"

	"github.com/pion/rtp"
)

func seqBytes(start byte, n int) []byte {
	b := make([]byte, n)
	for i := range n {
		b[i] = start + byte(i)
	}
	return b
}

func TestRepackerExactBoundaries(t *testing.T) {
	t.Parallel()

	const (
		ssrc = uint32(0x12345678)
		pt   = uint8(0)
	)

	t.Run("empty and sub-frame accumulation 1+158+1", func(t *testing.T) {
		t.Parallel()
		r := NewRepacker(ssrc, 100, 1000, pt)

		if pkts := r.Push(nil); pkts != nil {
			t.Fatalf("Push(nil) = %v, want nil", pkts)
		}
		if pkts := r.Push([]byte{}); pkts != nil {
			t.Fatalf("Push(empty) = %v, want nil", pkts)
		}

		frame := seqBytes(1, PCMU8kFrameSize)
		if pkts := r.Push(frame[:1]); pkts != nil {
			t.Fatalf("Push(1 byte) = %v, want nil", pkts)
		}
		if pkts := r.Push(frame[1:159]); pkts != nil {
			t.Fatalf("Push(158 bytes, total 159) = %v, want nil", pkts)
		}
		pkts := r.Push(frame[159:160])
		if len(pkts) != 1 {
			t.Fatalf("Push(final 1 byte, total 160) emitted %d packets, want 1", len(pkts))
		}
		p := pkts[0]
		if p.Version != 2 || p.PayloadType != pt || p.SSRC != ssrc || p.SequenceNumber != 100 || p.Timestamp != 1000 || !p.Marker {
			t.Fatalf("unexpected RTP header: %+v", p.Header)
		}
		if !bytes.Equal(p.Payload, frame) {
			t.Fatalf("payload mismatch")
		}
		if cap(p.Payload) != PCMU8kFrameSize {
			t.Fatalf("cap(Payload) = %d, want %d", cap(p.Payload), PCMU8kFrameSize)
		}

		// Verify real pion/rtp marshal + unmarshal round-trip.
		raw, err := p.Marshal()
		if err != nil {
			t.Fatalf("Marshal failed: %v", err)
		}
		var parsed rtp.Packet
		if err := parsed.Unmarshal(raw); err != nil {
			t.Fatalf("Unmarshal failed: %v", err)
		}
		if parsed.Version != 2 || !parsed.Marker || parsed.SequenceNumber != 100 || parsed.Timestamp != 1000 || parsed.SSRC != ssrc || !bytes.Equal(parsed.Payload, frame) {
			t.Fatalf("unmarshaled packet mismatch: header=%+v len(payload)=%d", parsed.Header, len(parsed.Payload))
		}
	})

	t.Run("exact 160, 161+159, 320, 480", func(t *testing.T) {
		t.Parallel()
		r := NewRepacker(ssrc, 10, 5000, pt)

		// 160 bytes -> 1 packet
		in160 := seqBytes(10, 160)
		pkts := r.Push(in160)
		if len(pkts) != 1 || !bytes.Equal(pkts[0].Payload, in160) || !pkts[0].Marker || pkts[0].SequenceNumber != 10 || pkts[0].Timestamp != 5000 {
			t.Fatalf("Push(160) unexpected result: count=%d", len(pkts))
		}

		// 161 bytes -> 1 packet + 1 byte carried over
		in161 := seqBytes(20, 161)
		pkts = r.Push(in161)
		if len(pkts) != 1 || !bytes.Equal(pkts[0].Payload, in161[:160]) || pkts[0].Marker || pkts[0].SequenceNumber != 11 || pkts[0].Timestamp != 5160 {
			t.Fatalf("Push(161) unexpected result: count=%d", len(pkts))
		}

		// 159 bytes -> completes carried-over byte into 1 packet
		in159 := seqBytes(30, 159)
		pkts = r.Push(in159)
		wantCarried := append([]byte{in161[160]}, in159...)
		if len(pkts) != 1 || !bytes.Equal(pkts[0].Payload, wantCarried) || pkts[0].Marker || pkts[0].SequenceNumber != 12 || pkts[0].Timestamp != 5320 {
			t.Fatalf("Push(159 after 161) unexpected result: count=%d", len(pkts))
		}

		// 320 bytes -> 2 packets
		in320 := seqBytes(40, 320)
		pkts = r.Push(in320)
		if len(pkts) != 2 {
			t.Fatalf("Push(320) emitted %d packets, want 2", len(pkts))
		}
		for i, p := range pkts {
			wantSeq := uint16(13 + i)
			wantTS := uint32(5480 + i*PCMU8kFrameSize)
			if p.Marker || p.SequenceNumber != wantSeq || p.Timestamp != wantTS || !bytes.Equal(p.Payload, in320[i*160:(i+1)*160]) {
				t.Fatalf("Push(320)[%d] mismatch: seq=%d ts=%d marker=%v", i, p.SequenceNumber, p.Timestamp, p.Marker)
			}
		}

		// 480 bytes -> 3 packets
		in480 := seqBytes(50, 480)
		pkts = r.Push(in480)
		if len(pkts) != 3 {
			t.Fatalf("Push(480) emitted %d packets, want 3", len(pkts))
		}
		for i, p := range pkts {
			wantSeq := uint16(15 + i)
			wantTS := uint32(5800 + i*PCMU8kFrameSize)
			if p.Marker || p.SequenceNumber != wantSeq || p.Timestamp != wantTS || !bytes.Equal(p.Payload, in480[i*160:(i+1)*160]) {
				t.Fatalf("Push(480)[%d] mismatch: seq=%d ts=%d marker=%v", i, p.SequenceNumber, p.Timestamp, p.Marker)
			}
		}
	})
}

func TestRepackerPayloadSliceIndependence(t *testing.T) {
	t.Parallel()

	r := NewRepacker(0xABCDEF01, 1, 0, DefaultPCMUPayloadType)

	// Push 400 bytes: emits 2 full packets + retains 80-byte tail.
	in := seqBytes(7, 400)
	want0 := bytes.Clone(in[0:160])
	want1 := bytes.Clone(in[160:320])
	wantTail := bytes.Clone(in[320:400])

	pkts := r.Push(in)
	if len(pkts) != 2 {
		t.Fatalf("emitted %d packets, want 2", len(pkts))
	}

	// Mutate caller's input buffer after Push.
	for i := range in {
		in[i] ^= 0xFF
	}

	// Emitted packets must be unaffected by input mutation.
	if !bytes.Equal(pkts[0].Payload, want0) || !bytes.Equal(pkts[1].Payload, want1) {
		t.Fatalf("emitted payload aliased caller input slice")
	}

	// Mutate packet 0's payload and verify packet 1 is unaffected.
	for i := range pkts[0].Payload {
		pkts[0].Payload[i] = 0x55
	}
	if !bytes.Equal(pkts[1].Payload, want1) {
		t.Fatalf("mutating pkt[0].Payload affected pkt[1].Payload")
	}

	// Complete the 3rd packet and verify buffered tail was also independent of caller input.
	rest := seqBytes(99, 80)
	pkts2 := r.Push(rest)
	if len(pkts2) != 1 {
		t.Fatalf("emitted %d packets, want 1", len(pkts2))
	}
	want2 := append(wantTail, rest...)
	if !bytes.Equal(pkts2[0].Payload, want2) {
		t.Fatalf("buffered tail aliased caller input slice")
	}
}

func TestRepackerMarkerAndDiscontinuity(t *testing.T) {
	t.Parallel()

	r := NewRepacker(0x42, 500, 8000, DefaultPCMUPayloadType)

	// MarkDiscontinuity before any packet is a safe no-op that preserves Marker=true, seq, ts.
	r.MarkDiscontinuity()

	frameA := bytes.Repeat([]byte{0x11}, PCMU8kFrameSize)
	frameB := bytes.Repeat([]byte{0x22}, PCMU8kFrameSize)
	partial := bytes.Repeat([]byte{0xAA}, 100)
	frameC := bytes.Repeat([]byte{0x33}, PCMU8kFrameSize)
	frameD := bytes.Repeat([]byte{0x44}, PCMU8kFrameSize)

	p0 := r.Push(frameA)
	if len(p0) != 1 || !p0[0].Marker || p0[0].SequenceNumber != 500 || p0[0].Timestamp != 8000 {
		t.Fatalf("p0 unexpected: %+v", p0)
	}

	p1 := r.Push(frameB)
	if len(p1) != 1 || p1[0].Marker || p1[0].SequenceNumber != 501 || p1[0].Timestamp != 8160 {
		t.Fatalf("p1 unexpected: %+v", p1)
	}

	// Buffer 100 partial bytes, then signal discontinuity twice (must be idempotent).
	if pkts := r.Push(partial); pkts != nil {
		t.Fatalf("Push(100) = %v, want nil", pkts)
	}
	r.MarkDiscontinuity()
	r.MarkDiscontinuity()

	// Next full frame must discard the 100 bytes of 0xAA, set Marker=true,
	// and keep seq/ts strictly monotonic (502, 8320).
	p2 := r.Push(frameC)
	if len(p2) != 1 {
		t.Fatalf("p2 len = %d, want 1", len(p2))
	}
	if !p2[0].Marker {
		t.Fatalf("p2.Marker = false, want true after MarkDiscontinuity")
	}
	if p2[0].SequenceNumber != 502 || p2[0].Timestamp != 8320 {
		t.Fatalf("p2 seq/ts = (%d, %d), want (502, 8320)", p2[0].SequenceNumber, p2[0].Timestamp)
	}
	if !bytes.Equal(p2[0].Payload, frameC) {
		t.Fatalf("p2 payload contaminated by discarded partial tail")
	}

	// Following continuous frame returns to Marker=false.
	p3 := r.Push(frameD)
	if len(p3) != 1 || p3[0].Marker || p3[0].SequenceNumber != 503 || p3[0].Timestamp != 8480 {
		t.Fatalf("p3 unexpected: %+v", p3)
	}
}

func TestRepackerWrapAround(t *testing.T) {
	t.Parallel()

	// Exact uint16 seq wrap (0xFFFF -> 0) and uint32 ts wrap (0xFFFFFF60 + 160 -> 0).
	r := NewRepacker(0x99, 0xFFFE, 0xFFFFFF60, DefaultPCMUPayloadType)
	pkts := r.Push(make([]byte, 4*PCMU8kFrameSize))
	if len(pkts) != 4 {
		t.Fatalf("emitted %d packets, want 4", len(pkts))
	}

	want := []struct {
		seq    uint16
		ts     uint32
		marker bool
	}{
		{0xFFFE, 0xFFFFFF60, true},
		{0xFFFF, 0x00000000, false},
		{0x0000, 0x000000A0, false},
		{0x0001, 0x00000140, false},
	}
	for i, w := range want {
		p := pkts[i]
		if p.SequenceNumber != w.seq || p.Timestamp != w.ts || p.Marker != w.marker {
			t.Fatalf("pkt[%d]: got (seq=0x%04X, ts=0x%08X, marker=%v), want (0x%04X, 0x%08X, %v)",
				i, p.SequenceNumber, p.Timestamp, p.Marker, w.seq, w.ts, w.marker)
		}
	}

	// Unaligned uint32 ts wrap (0xFFFFFF80 + 160 -> 0x00000020).
	r2 := NewRepacker(0x99, 0xFFFF, 0xFFFFFF80, DefaultPCMUPayloadType)
	pkts2 := r2.Push(make([]byte, 2*PCMU8kFrameSize))
	if len(pkts2) != 2 || pkts2[0].Timestamp != 0xFFFFFF80 || pkts2[1].Timestamp != 0x00000020 || pkts2[1].SequenceNumber != 0 {
		t.Fatalf("unaligned wrap failed: p0=%+v p1=%+v", pkts2[0].Header, pkts2[1].Header)
	}
}

func TestRepackerNoBackingArrayGrowth(t *testing.T) {
	t.Parallel()

	r := NewRepacker(1, 0, 0, DefaultPCMUPayloadType)
	const (
		iterations = 10_000
		chunkSize  = 73 // odd, coprime with 160
	)

	var (
		totalPackets int
		wantSeq      uint16
		wantTS       uint32
		byteIdx      int
		chunk        = make([]byte, chunkSize)
	)

	for iter := range iterations {
		for j := range chunkSize {
			chunk[j] = byte((iter*chunkSize + j) & 0xFF)
		}
		pkts := r.Push(chunk)
		for _, p := range pkts {
			if len(p.Payload) != PCMU8kFrameSize || cap(p.Payload) != PCMU8kFrameSize {
				t.Fatalf("pkt %d: len=%d cap=%d, want %d/%d", totalPackets, len(p.Payload), cap(p.Payload), PCMU8kFrameSize, PCMU8kFrameSize)
			}
			if p.SequenceNumber != wantSeq || p.Timestamp != wantTS {
				t.Fatalf("pkt %d: seq=%d ts=%d, want %d/%d", totalPackets, p.SequenceNumber, p.Timestamp, wantSeq, wantTS)
			}
			wantMarker := totalPackets == 0
			if p.Marker != wantMarker {
				t.Fatalf("pkt %d: marker=%v, want %v", totalPackets, p.Marker, wantMarker)
			}
			for _, b := range p.Payload {
				if b != byte(byteIdx&0xFF) {
					t.Fatalf("stream corruption at byte %d: got 0x%02X, want 0x%02X", byteIdx, b, byte(byteIdx&0xFF))
				}
				byteIdx++
			}
			wantSeq++
			wantTS += PCMU8kFrameSize
			totalPackets++
		}
	}

	wantPackets := (iterations * chunkSize) / PCMU8kFrameSize
	if totalPackets != wantPackets {
		t.Fatalf("totalPackets = %d, want %d", totalPackets, wantPackets)
	}
	wantBuffered := (iterations * chunkSize) % PCMU8kFrameSize
	if r.buffered != wantBuffered {
		t.Fatalf("r.buffered = %d, want %d", r.buffered, wantBuffered)
	}
	if len(r.buf) != PCMU8kFrameSize {
		t.Fatalf("len(r.buf) = %d, want fixed %d", len(r.buf), PCMU8kFrameSize)
	}
}

func TestRepackerConcurrentSafety(t *testing.T) {
	t.Parallel()

	r := NewRepacker(0x777, 0, 0, DefaultPCMUPayloadType)

	const (
		workers = 8
		pushes  = 200
	)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		seqs  = make(map[uint16]uint32, workers*pushes)
		count int
	)

	wg.Add(workers + 1)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			chunk := bytes.Repeat([]byte{byte(id)}, 100)
			for range pushes {
				pkts := r.Push(chunk)
				if len(pkts) == 0 {
					continue
				}
				mu.Lock()
				for _, p := range pkts {
					if len(p.Payload) != PCMU8kFrameSize || cap(p.Payload) != PCMU8kFrameSize {
						t.Errorf("invalid payload shape: len=%d cap=%d", len(p.Payload), cap(p.Payload))
					}
					if p.Version != 2 || p.SSRC != 0x777 || p.PayloadType != DefaultPCMUPayloadType {
						t.Errorf("invalid header: %+v", p.Header)
					}
					if wantTS := uint32(p.SequenceNumber) * PCMU8kFrameSize; p.Timestamp != wantTS {
						t.Errorf("seq/ts desync: seq=%d ts=%d, want ts=%d", p.SequenceNumber, p.Timestamp, wantTS)
					}
					if prevTS, dup := seqs[p.SequenceNumber]; dup {
						t.Errorf("duplicate sequence number %d (prev ts=%d, new ts=%d)", p.SequenceNumber, prevTS, p.Timestamp)
					}
					seqs[p.SequenceNumber] = p.Timestamp
					count++
				}
				mu.Unlock()
			}
		}(w)
	}

	// Concurrent discontinuity caller.
	go func() {
		defer wg.Done()
		for range 50 {
			r.MarkDiscontinuity()
		}
	}()

	wg.Wait()
	if count == 0 {
		t.Fatalf("expected packets to be emitted under concurrent pushes")
	}
}

func TestNewDefaultRepacker(t *testing.T) {
	t.Parallel()

	r := NewDefaultRepacker()
	pkts := r.Push(make([]byte, 2*PCMU8kFrameSize))
	if len(pkts) != 2 {
		t.Fatalf("emitted %d packets, want 2", len(pkts))
	}
	if pkts[0].Version != 2 || pkts[0].PayloadType != DefaultPCMUPayloadType || !pkts[0].Marker {
		t.Fatalf("unexpected first packet header: %+v", pkts[0].Header)
	}
	if pkts[1].Marker || pkts[1].SequenceNumber != pkts[0].SequenceNumber+1 || pkts[1].Timestamp != pkts[0].Timestamp+PCMU8kFrameSize {
		t.Fatalf("unexpected second packet header: %+v (first: %+v)", pkts[1].Header, pkts[0].Header)
	}
}
