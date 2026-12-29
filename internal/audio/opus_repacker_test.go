package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pion/rtp"
	"gopkg.in/hraban/opus.v2"
)

func seqBytes(start byte, n int) []byte {
	b := make([]byte, n)
	for i := range n {
		b[i] = start + byte(i)
	}
	return b
}

// fakeOpusEncoder deterministically serializes the decoded 16-bit PCM frame
// (little-endian int16s, 640 bytes for 320 samples) into the output buffer so
// tests can verify exact framing, μ-law decoding, buffer isolation, and error
// handling without CGO nondeterminism.
type fakeOpusEncoder struct {
	mu          sync.Mutex
	encodeCalls int
	resetCalls  int
	lastPCMLen  int
	lastOutCap  int
	resetErr    error
	encodeHook  func(callIdx int, pcm []int16, data []byte) (int, error)
}

func (f *fakeOpusEncoder) Encode(pcm []int16, data []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	callIdx := f.encodeCalls
	f.encodeCalls++
	f.lastPCMLen = len(pcm)
	f.lastOutCap = len(data)

	if f.encodeHook != nil {
		return f.encodeHook(callIdx, pcm, data)
	}
	if len(pcm)*2 > len(data) {
		return 0, errors.New("fakeOpusEncoder: output scratch too small")
	}
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(data[i*2:], uint16(s))
	}
	return len(pcm) * 2, nil
}

func (f *fakeOpusEncoder) Reset() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.resetCalls++
	return f.resetErr
}

func fakeEncodeULawFrame(ulaw []byte) []byte {
	pcm := DecodeULaw(ulaw)
	out := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

func TestOpusConstructorsAndConfig(t *testing.T) {
	t.Parallel()

	t.Run("nil encoder rejected", func(t *testing.T) {
		t.Parallel()
		if enc, err := NewOpusFrameEncoder(nil); err == nil || enc != nil {
			t.Fatalf("NewOpusFrameEncoder(nil) = (%v, %v), want (nil, error)", enc, err)
		}
		if rep, err := NewOpusRepacker(nil, 1, 2, 3, DefaultOpusPayloadType); err == nil || rep != nil {
			t.Fatalf("NewOpusRepacker(nil, ...) = (%v, %v), want (nil, error)", rep, err)
		}
	})

	t.Run("libopus 16k mono configuration", func(t *testing.T) {
		t.Parallel()
		rawEnc, err := NewLibOpus16kMonoEncoder()
		if err != nil {
			t.Fatalf("NewLibOpus16kMonoEncoder: %v", err)
		}
		enc, ok := rawEnc.(*opus.Encoder)
		if !ok {
			t.Fatalf("expected *opus.Encoder, got %T", rawEnc)
		}
		if sr, err := enc.SampleRate(); err != nil || sr != 16000 {
			t.Fatalf("SampleRate() = (%d, %v), want (16000, nil)", sr, err)
		}
		if br, err := enc.Bitrate(); err != nil || br != DefaultOpusBitrate {
			t.Fatalf("Bitrate() = (%d, %v), want (%d, nil)", br, err, DefaultOpusBitrate)
		}
		if fec, err := enc.InBandFEC(); err != nil || !fec {
			t.Fatalf("InBandFEC() = (%v, %v), want (true, nil)", fec, err)
		}
		if loss, err := enc.PacketLossPerc(); err != nil || loss != 5 {
			t.Fatalf("PacketLossPerc() = (%d, %v), want (5, nil)", loss, err)
		}
		if dtx, err := enc.DTX(); err != nil || dtx {
			t.Fatalf("DTX() = (%v, %v), want (false, nil)", dtx, err)
		}
	})

	t.Run("default constructors", func(t *testing.T) {
		t.Parallel()
		fe, err := NewDefaultOpusFrameEncoder()
		if err != nil {
			t.Fatalf("NewDefaultOpusFrameEncoder: %v", err)
		}
		frames, err := fe.Push(bytes.Repeat([]byte{ULawSilence}, Opus16kFrameSize))
		if err != nil || len(frames) != 1 || len(frames[0]) == 0 {
			t.Fatalf("NewDefaultOpusFrameEncoder.Push = (len=%d, err=%v), want 1 non-empty frame", len(frames), err)
		}

		p := NewDefaultOpusPacketizer()
		pkt0 := p.Packetize(frames[0])
		pkt1 := p.Packetize(frames[0])
		if pkt0 == nil || pkt1 == nil {
			t.Fatalf("Packetize returned nil for non-empty frame")
		}
		if pkt0.Version != 2 || pkt0.PayloadType != DefaultOpusPayloadType || !pkt0.Marker {
			t.Fatalf("unexpected pkt0 header: %+v", pkt0.Header)
		}
		if pkt1.Marker || pkt1.SSRC != pkt0.SSRC || pkt1.SequenceNumber != pkt0.SequenceNumber+1 || pkt1.Timestamp != pkt0.Timestamp+OpusRTPClockStep {
			t.Fatalf("unexpected pkt1 header: %+v (pkt0: %+v)", pkt1.Header, pkt0.Header)
		}

		rep, err := NewDefaultOpusRepacker()
		if err != nil {
			t.Fatalf("NewDefaultOpusRepacker: %v", err)
		}
		pkts, err := rep.Push(bytes.Repeat([]byte{ULawSilence}, 2*Opus16kFrameSize))
		if err != nil || len(pkts) != 2 {
			t.Fatalf("NewDefaultOpusRepacker.Push = (len=%d, err=%v), want 2 packets", len(pkts), err)
		}
		if pkts[0].Version != 2 || pkts[0].PayloadType != DefaultOpusPayloadType || !pkts[0].Marker {
			t.Fatalf("unexpected repacker pkt[0] header: %+v", pkts[0].Header)
		}
		if pkts[1].Marker || pkts[1].SSRC != pkts[0].SSRC || pkts[1].SequenceNumber != pkts[0].SequenceNumber+1 || pkts[1].Timestamp != pkts[0].Timestamp+OpusRTPClockStep {
			t.Fatalf("unexpected repacker pkt[1] header: %+v (pkt[0]: %+v)", pkts[1].Header, pkts[0].Header)
		}
	})
}

func TestOpusFrameEncoderBoundariesAndEquivalence(t *testing.T) {
	t.Parallel()

	t.Run("empty and sub-frame accumulation 1+318+1", func(t *testing.T) {
		t.Parallel()
		fake := &fakeOpusEncoder{}
		fe, err := NewOpusFrameEncoder(fake)
		if err != nil {
			t.Fatalf("NewOpusFrameEncoder: %v", err)
		}

		if frames, err := fe.Push(nil); err != nil || frames != nil {
			t.Fatalf("Push(nil) = (%v, %v), want (nil, nil)", frames, err)
		}
		if frames, err := fe.Push([]byte{}); err != nil || frames != nil {
			t.Fatalf("Push(empty) = (%v, %v), want (nil, nil)", frames, err)
		}

		frame := seqBytes(1, Opus16kFrameSize)
		if frames, err := fe.Push(frame[:1]); err != nil || frames != nil {
			t.Fatalf("Push(1 byte) = (%v, %v), want (nil, nil)", frames, err)
		}
		if frames, err := fe.Push(frame[1 : Opus16kFrameSize-1]); err != nil || frames != nil {
			t.Fatalf("Push(318 bytes, total 319) = (%v, %v), want (nil, nil)", frames, err)
		}
		frames, err := fe.Push(frame[Opus16kFrameSize-1:])
		if err != nil || len(frames) != 1 {
			t.Fatalf("Push(final 1 byte, total 320) = (len=%d, err=%v), want (1, nil)", len(frames), err)
		}
		if fake.lastPCMLen != Opus16kFrameSize || fake.lastOutCap != maxOpusPacketBytes {
			t.Fatalf("encoder saw pcmLen=%d outCap=%d, want %d/%d", fake.lastPCMLen, fake.lastOutCap, Opus16kFrameSize, maxOpusPacketBytes)
		}
		if !bytes.Equal(frames[0], fakeEncodeULawFrame(frame)) {
			t.Fatalf("encoded frame payload mismatch")
		}
	})

	t.Run("exact 320, 321+319, 640, 960", func(t *testing.T) {
		t.Parallel()
		fake := &fakeOpusEncoder{}
		fe, err := NewOpusFrameEncoder(fake)
		if err != nil {
			t.Fatalf("NewOpusFrameEncoder: %v", err)
		}

		in320 := seqBytes(10, Opus16kFrameSize)
		frames, err := fe.Push(in320)
		if err != nil || len(frames) != 1 || !bytes.Equal(frames[0], fakeEncodeULawFrame(in320)) {
			t.Fatalf("Push(320) unexpected: len=%d err=%v", len(frames), err)
		}

		in321 := seqBytes(20, Opus16kFrameSize+1)
		frames, err = fe.Push(in321)
		if err != nil || len(frames) != 1 || !bytes.Equal(frames[0], fakeEncodeULawFrame(in321[:Opus16kFrameSize])) {
			t.Fatalf("Push(321) unexpected: len=%d err=%v", len(frames), err)
		}

		in319 := seqBytes(30, Opus16kFrameSize-1)
		frames, err = fe.Push(in319)
		wantCarried := append([]byte{in321[Opus16kFrameSize]}, in319...)
		if err != nil || len(frames) != 1 || !bytes.Equal(frames[0], fakeEncodeULawFrame(wantCarried)) {
			t.Fatalf("Push(319 after 321) unexpected: len=%d err=%v", len(frames), err)
		}

		in640 := seqBytes(40, 2*Opus16kFrameSize)
		frames, err = fe.Push(in640)
		if err != nil || len(frames) != 2 {
			t.Fatalf("Push(640) unexpected: len=%d err=%v", len(frames), err)
		}
		for i := range 2 {
			want := fakeEncodeULawFrame(in640[i*Opus16kFrameSize : (i+1)*Opus16kFrameSize])
			if !bytes.Equal(frames[i], want) {
				t.Fatalf("Push(640)[%d] mismatch", i)
			}
		}

		in960 := seqBytes(50, 3*Opus16kFrameSize)
		frames, err = fe.Push(in960)
		if err != nil || len(frames) != 3 {
			t.Fatalf("Push(960) unexpected: len=%d err=%v", len(frames), err)
		}
		for i := range 3 {
			want := fakeEncodeULawFrame(in960[i*Opus16kFrameSize : (i+1)*Opus16kFrameSize])
			if !bytes.Equal(frames[i], want) {
				t.Fatalf("Push(960)[%d] mismatch", i)
			}
		}
	})

	t.Run("chunk-split equivalence vs one-shot push (fake and real libopus)", func(t *testing.T) {
		t.Parallel()
		rng := rand.New(rand.NewPCG(2026, 42))

		// Build 50 full frames + 137 trailing bytes of varied μ-law audio.
		const fullFrames = 50
		stream := make([]byte, fullFrames*Opus16kFrameSize+137)
		for i := range stream {
			stream[i] = byte(rng.Uint32())
		}

		// Deterministic chunk sizes covering 0, 1, sub-frame, boundary, and multi-frame.
		var chunks [][]byte
		sizes := []int{0, 1, 17, 319, 320, 321, 500, 640, 777, 1000}
		off := 0
		for off < len(stream) {
			sz := sizes[rng.IntN(len(sizes))]
			if off+sz > len(stream) {
				sz = len(stream) - off
			}
			chunks = append(chunks, stream[off:off+sz])
			off += sz
		}

		checkParity := func(name string, newEnc func() (*OpusFrameEncoder, error)) {
			t.Helper()
			refEnc, err := newEnc()
			if err != nil {
				t.Fatalf("%s ref init: %v", name, err)
			}
			refFrames, err := refEnc.Push(stream)
			if err != nil {
				t.Fatalf("%s ref push: %v", name, err)
			}
			if len(refFrames) != fullFrames {
				t.Fatalf("%s ref frames = %d, want %d", name, len(refFrames), fullFrames)
			}

			chunkEnc, err := newEnc()
			if err != nil {
				t.Fatalf("%s chunk init: %v", name, err)
			}
			var gotFrames [][]byte
			for _, c := range chunks {
				out, err := chunkEnc.Push(c)
				if err != nil {
					t.Fatalf("%s chunk push: %v", name, err)
				}
				gotFrames = append(gotFrames, out...)
			}
			if len(gotFrames) != len(refFrames) {
				t.Fatalf("%s chunk frames = %d, want %d", name, len(gotFrames), len(refFrames))
			}
			for i := range refFrames {
				if !bytes.Equal(gotFrames[i], refFrames[i]) {
					t.Fatalf("%s frame[%d] mismatch between chunked and one-shot push", name, i)
				}
			}
			if chunkEnc.buffered != refEnc.buffered || chunkEnc.buffered != 137 {
				t.Fatalf("%s buffered tail mismatch: got=%d ref=%d want=137", name, chunkEnc.buffered, refEnc.buffered)
			}
		}

		checkParity("fake", func() (*OpusFrameEncoder, error) {
			return NewOpusFrameEncoder(&fakeOpusEncoder{})
		})
		checkParity("libopus", NewDefaultOpusFrameEncoder)
	})

	t.Run("no backing array growth over long odd-chunk stream", func(t *testing.T) {
		t.Parallel()
		fake := &fakeOpusEncoder{}
		fe, err := NewOpusFrameEncoder(fake)
		if err != nil {
			t.Fatalf("NewOpusFrameEncoder: %v", err)
		}

		const (
			iterations = 5_000
			chunkSize  = 137 // prime, coprime with 320
		)
		chunk := make([]byte, chunkSize)
		totalFrames := 0
		for iter := range iterations {
			for j := range chunkSize {
				chunk[j] = byte((iter*chunkSize + j) & 0xFF)
			}
			frames, err := fe.Push(chunk)
			if err != nil {
				t.Fatalf("iter %d Push error: %v", iter, err)
			}
			totalFrames += len(frames)
		}
		if want := (iterations * chunkSize) / Opus16kFrameSize; totalFrames != want {
			t.Fatalf("totalFrames = %d, want %d", totalFrames, want)
		}
		if wantBuf := (iterations * chunkSize) % Opus16kFrameSize; fe.buffered != wantBuf {
			t.Fatalf("buffered = %d, want %d", fe.buffered, wantBuf)
		}
		if len(fe.buf) != Opus16kFrameSize {
			t.Fatalf("len(fe.buf) = %d, want fixed %d", len(fe.buf), Opus16kFrameSize)
		}
	})
}

func TestOpusResetAndMarkDiscontinuity(t *testing.T) {
	t.Parallel()

	t.Run("OpusFrameEncoder.Reset discards partial tail and resets encoder", func(t *testing.T) {
		t.Parallel()
		fake := &fakeOpusEncoder{}
		fe, err := NewOpusFrameEncoder(fake)
		if err != nil {
			t.Fatalf("NewOpusFrameEncoder: %v", err)
		}

		// Reset before any data is safe and invokes enc.Reset().
		if err := fe.Reset(); err != nil {
			t.Fatalf("initial Reset: %v", err)
		}
		if fake.resetCalls != 1 {
			t.Fatalf("resetCalls = %d, want 1", fake.resetCalls)
		}

		// Buffer 200 bytes of 0xAA, then reset twice (idempotent).
		if frames, err := fe.Push(bytes.Repeat([]byte{0xAA}, 200)); err != nil || frames != nil {
			t.Fatalf("Push(200) = (%v, %v), want (nil, nil)", frames, err)
		}
		if err := fe.Reset(); err != nil {
			t.Fatalf("Reset after partial: %v", err)
		}
		if err := fe.Reset(); err != nil {
			t.Fatalf("second Reset: %v", err)
		}
		if fake.resetCalls != 3 || fe.buffered != 0 {
			t.Fatalf("resetCalls=%d buffered=%d, want 3/0", fake.resetCalls, fe.buffered)
		}

		// Next 320-byte frame must not be contaminated by discarded 0xAA bytes.
		cleanFrame := bytes.Repeat([]byte{0x33}, Opus16kFrameSize)
		frames, err := fe.Push(cleanFrame)
		if err != nil || len(frames) != 1 || !bytes.Equal(frames[0], fakeEncodeULawFrame(cleanFrame)) {
			t.Fatalf("post-Reset frame contaminated or missing: len=%d err=%v", len(frames), err)
		}

		// Reset error is propagated while still clearing buffered partial tail.
		wantResetErr := errors.New("reset failed")
		fake.resetErr = wantResetErr
		if _, err := fe.Push(bytes.Repeat([]byte{0xBB}, 150)); err != nil {
			t.Fatalf("Push(150): %v", err)
		}
		err = fe.Reset()
		if !errors.Is(err, wantResetErr) {
			t.Fatalf("Reset error = %v, want %v", err, wantResetErr)
		}
		if fe.buffered != 0 {
			t.Fatalf("buffered = %d after failed enc.Reset, want 0", fe.buffered)
		}
	})

	t.Run("OpusPacketizer empty input and MarkDiscontinuity", func(t *testing.T) {
		t.Parallel()
		p := NewOpusPacketizer(0x11223344, 500, 9600, DefaultOpusPayloadType)

		// Empty inputs must not advance seq/ts or clear initial Marker=true.
		if pkt := p.Packetize(nil); pkt != nil {
			t.Fatalf("Packetize(nil) = %v, want nil", pkt)
		}
		if pkt := p.Packetize([]byte{}); pkt != nil {
			t.Fatalf("Packetize(empty) = %v, want nil", pkt)
		}

		// MarkDiscontinuity before first packet is a safe no-op.
		p.MarkDiscontinuity()

		p0 := p.Packetize([]byte{0x01, 0x02})
		if p0 == nil || p0.Version != 2 || p0.PayloadType != DefaultOpusPayloadType || p0.SSRC != 0x11223344 ||
			!p0.Marker || p0.SequenceNumber != 500 || p0.Timestamp != 9600 {
			t.Fatalf("unexpected p0: %+v", p0)
		}

		// Real pion/rtp marshal + unmarshal round-trip.
		raw, err := p0.Marshal()
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		var parsed rtp.Packet
		if err := parsed.Unmarshal(raw); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if parsed.Version != 2 || !parsed.Marker || parsed.PayloadType != DefaultOpusPayloadType ||
			parsed.SequenceNumber != 500 || parsed.Timestamp != 9600 || parsed.SSRC != 0x11223344 ||
			!bytes.Equal(parsed.Payload, []byte{0x01, 0x02}) {
			t.Fatalf("unmarshaled RTP packet mismatch: %+v", parsed)
		}

		p1 := p.Packetize([]byte{0x03, 0x04})
		if p1.Marker || p1.SequenceNumber != 501 || p1.Timestamp != 9600+OpusRTPClockStep {
			t.Fatalf("unexpected p1: %+v", p1.Header)
		}

		p.MarkDiscontinuity()
		p.MarkDiscontinuity()
		if pkt := p.Packetize(nil); pkt != nil {
			t.Fatalf("Packetize(nil) after MarkDiscontinuity = %v, want nil", pkt)
		}

		p2 := p.Packetize([]byte{0x05})
		if !p2.Marker || p2.SequenceNumber != 502 || p2.Timestamp != 9600+2*OpusRTPClockStep {
			t.Fatalf("unexpected p2 after discontinuity: %+v", p2.Header)
		}

		p3 := p.Packetize([]byte{0x06})
		if p3.Marker || p3.SequenceNumber != 503 || p3.Timestamp != 9600+3*OpusRTPClockStep {
			t.Fatalf("unexpected p3: %+v", p3.Header)
		}
	})

	t.Run("OpusRepacker.MarkDiscontinuity resets encoder, drops tail, sets Marker, preserves seq/ts", func(t *testing.T) {
		t.Parallel()
		fake := &fakeOpusEncoder{}
		rep, err := NewOpusRepacker(fake, 0x42, 700, 19200, 111)
		if err != nil {
			t.Fatalf("NewOpusRepacker: %v", err)
		}

		fA := bytes.Repeat([]byte{0x11}, Opus16kFrameSize)
		fB := bytes.Repeat([]byte{0x22}, Opus16kFrameSize)
		fC := bytes.Repeat([]byte{0x33}, Opus16kFrameSize)
		fD := bytes.Repeat([]byte{0x44}, Opus16kFrameSize)

		p0, err := rep.Push(fA)
		if err != nil || len(p0) != 1 || !p0[0].Marker || p0[0].SequenceNumber != 700 || p0[0].Timestamp != 19200 {
			t.Fatalf("p0 unexpected: len=%d err=%v", len(p0), err)
		}
		p1, err := rep.Push(fB)
		if err != nil || len(p1) != 1 || p1[0].Marker || p1[0].SequenceNumber != 701 || p1[0].Timestamp != 19200+OpusRTPClockStep {
			t.Fatalf("p1 unexpected: len=%d err=%v", len(p1), err)
		}

		// Push partial tail then MarkDiscontinuity twice.
		if pkts, err := rep.Push(bytes.Repeat([]byte{0xAA}, 250)); err != nil || pkts != nil {
			t.Fatalf("partial Push = (%v, %v), want (nil, nil)", pkts, err)
		}
		if err := rep.MarkDiscontinuity(); err != nil {
			t.Fatalf("MarkDiscontinuity #1: %v", err)
		}
		if err := rep.MarkDiscontinuity(); err != nil {
			t.Fatalf("MarkDiscontinuity #2: %v", err)
		}
		if fake.resetCalls != 2 {
			t.Fatalf("resetCalls = %d, want 2", fake.resetCalls)
		}

		p2, err := rep.Push(fC)
		if err != nil || len(p2) != 1 {
			t.Fatalf("p2 unexpected: len=%d err=%v", len(p2), err)
		}
		if !p2[0].Marker || p2[0].SequenceNumber != 702 || p2[0].Timestamp != 19200+2*OpusRTPClockStep {
			t.Fatalf("p2 header = %+v, want Marker=true seq=702 ts=%d", p2[0].Header, 19200+2*OpusRTPClockStep)
		}
		if !bytes.Equal(p2[0].Payload, fakeEncodeULawFrame(fC)) {
			t.Fatalf("p2 payload contaminated by discarded partial tail")
		}

		// Even if enc.Reset() fails, Marker must still be armed on the next packet.
		wantErr := errors.New("boom reset")
		fake.resetErr = wantErr
		if err := rep.MarkDiscontinuity(); !errors.Is(err, wantErr) {
			t.Fatalf("MarkDiscontinuity error = %v, want %v", err, wantErr)
		}
		p3, err := rep.Push(fD)
		if err != nil || len(p3) != 1 || !p3[0].Marker || p3[0].SequenceNumber != 703 || p3[0].Timestamp != 19200+3*OpusRTPClockStep {
			t.Fatalf("p3 after errored MarkDiscontinuity unexpected: len=%d err=%v", len(p3), err)
		}
	})
}

func TestOpusWrapAround(t *testing.T) {
	t.Parallel()

	// Exact uint16 seq wrap (0xFFFF -> 0) and exact uint32 ts wrap (0xFFFFFC40 + 960 -> 0).
	const exactWrapStartTS = uint32(0xFFFFFFFF - OpusRTPClockStep + 1) // 0xFFFFFC40
	p := NewOpusPacketizer(0x99, 0xFFFE, exactWrapStartTS, DefaultOpusPayloadType)

	want := []struct {
		seq    uint16
		ts     uint32
		marker bool
	}{
		{0xFFFE, 0xFFFFFC40, true},
		{0xFFFF, 0x00000000, false},
		{0x0000, 0x000003C0, false},
		{0x0001, 0x00000780, false},
	}
	for i, w := range want {
		pkt := p.Packetize([]byte{byte(i + 1)})
		if pkt.SequenceNumber != w.seq || pkt.Timestamp != w.ts || pkt.Marker != w.marker {
			t.Fatalf("pkt[%d]: got (seq=0x%04X, ts=0x%08X, marker=%v), want (0x%04X, 0x%08X, %v)",
				i, pkt.SequenceNumber, pkt.Timestamp, pkt.Marker, w.seq, w.ts, w.marker)
		}
	}

	// Unaligned uint32 ts wrap via OpusRepacker (0xFFFFFF00 + 960 -> 0x000002C0).
	rep, err := NewOpusRepacker(&fakeOpusEncoder{}, 0xAA, 0xFFFF, 0xFFFFFF00, DefaultOpusPayloadType)
	if err != nil {
		t.Fatalf("NewOpusRepacker: %v", err)
	}
	pkts, err := rep.Push(make([]byte, 2*Opus16kFrameSize))
	if err != nil || len(pkts) != 2 {
		t.Fatalf("Push(2 frames) = (len=%d, err=%v), want (2, nil)", len(pkts), err)
	}
	if pkts[0].SequenceNumber != 0xFFFF || pkts[0].Timestamp != 0xFFFFFF00 || !pkts[0].Marker {
		t.Fatalf("pkt[0] header = %+v", pkts[0].Header)
	}
	if pkts[1].SequenceNumber != 0x0000 || pkts[1].Timestamp != 0x000002C0 || pkts[1].Marker {
		t.Fatalf("pkt[1] header = %+v", pkts[1].Header)
	}
}

func TestOpusPayloadIsolation(t *testing.T) {
	t.Parallel()

	t.Run("OpusFrameEncoder isolates input, tail, and emitted frames", func(t *testing.T) {
		t.Parallel()
		fe, err := NewOpusFrameEncoder(&fakeOpusEncoder{})
		if err != nil {
			t.Fatalf("NewOpusFrameEncoder: %v", err)
		}

		// 2 full frames + 120-byte tail = 760 bytes.
		in := seqBytes(7, 2*Opus16kFrameSize+120)
		want0 := fakeEncodeULawFrame(in[0:Opus16kFrameSize])
		want1 := fakeEncodeULawFrame(in[Opus16kFrameSize : 2*Opus16kFrameSize])
		wantTail := bytes.Clone(in[2*Opus16kFrameSize:])

		frames, err := fe.Push(in)
		if err != nil || len(frames) != 2 {
			t.Fatalf("Push = (len=%d, err=%v), want (2, nil)", len(frames), err)
		}

		// Mutate caller's input buffer after Push.
		for i := range in {
			in[i] ^= 0xFF
		}
		if !bytes.Equal(frames[0], want0) || !bytes.Equal(frames[1], want1) {
			t.Fatalf("emitted frames aliased caller input")
		}

		// Mutate frame[0] and verify frame[1] is unaffected.
		for i := range frames[0] {
			frames[0][i] = 0x55
		}
		if !bytes.Equal(frames[1], want1) {
			t.Fatalf("mutating frames[0] affected frames[1]")
		}

		// Complete 3rd frame and verify retained tail was also isolated from caller input.
		rest := seqBytes(99, Opus16kFrameSize-120)
		want2 := fakeEncodeULawFrame(append(wantTail, rest...))
		frames2, err := fe.Push(rest)
		if err != nil || len(frames2) != 1 || !bytes.Equal(frames2[0], want2) {
			t.Fatalf("retained tail aliased caller input")
		}
	})

	t.Run("OpusPacketizer isolates caller slice and distinct packets", func(t *testing.T) {
		t.Parallel()
		p := NewOpusPacketizer(0x1234, 1, 0, DefaultOpusPayloadType)

		src := []byte{0xDE, 0xAD, 0xBE, 0xEF}
		want := bytes.Clone(src)

		pkt0 := p.Packetize(src)
		pkt1 := p.Packetize(src)
		for i := range src {
			src[i] = 0x00
		}
		if !bytes.Equal(pkt0.Payload, want) || !bytes.Equal(pkt1.Payload, want) {
			t.Fatalf("packet payload aliased caller input slice")
		}
		pkt0.Payload[0] = 0xFF
		if !bytes.Equal(pkt1.Payload, want) {
			t.Fatalf("mutating pkt0.Payload affected pkt1.Payload")
		}
	})
}

func TestOpusEncoderFailClosed(t *testing.T) {
	t.Parallel()

	errEncodeBoom := errors.New("libopus encode failure")

	cases := []struct {
		name    string
		hook    func(callIdx int, pcm []int16, data []byte) (int, error)
		wantErr bool
		wantLen int
	}{
		{
			name: "encode returns error",
			hook: func(int, []int16, []byte) (int, error) {
				return 0, errEncodeBoom
			},
			wantErr: true,
			wantLen: 0,
		},
		{
			name: "encode returns error with non-zero n",
			hook: func(int, []int16, []byte) (int, error) {
				return 42, errEncodeBoom
			},
			wantErr: true,
			wantLen: 0,
		},
		{
			name: "encode returns n == 0",
			hook: func(int, []int16, []byte) (int, error) {
				return 0, nil
			},
			wantErr: true,
			wantLen: 0,
		},
		{
			name: "encode returns negative n",
			hook: func(int, []int16, []byte) (int, error) {
				return -5, nil
			},
			wantErr: true,
			wantLen: 0,
		},
		{
			name: "encode returns n > maxOpusPacketBytes",
			hook: func(int, []int16, []byte) (int, error) {
				return maxOpusPacketBytes + 1, nil
			},
			wantErr: true,
			wantLen: 0,
		},
		{
			name: "encode returns exact boundary n == maxOpusPacketBytes",
			hook: func(_ int, _ []int16, data []byte) (int, error) {
				for i := range data {
					data[i] = byte(i)
				}
				return maxOpusPacketBytes, nil
			},
			wantErr: false,
			wantLen: maxOpusPacketBytes,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fe, err := NewOpusFrameEncoder(&fakeOpusEncoder{encodeHook: tc.hook})
			if err != nil {
				t.Fatalf("NewOpusFrameEncoder: %v", err)
			}
			frames, err := fe.Push(bytes.Repeat([]byte{ULawSilence}, Opus16kFrameSize))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected non-nil error, got nil")
				}
				if frames != nil {
					t.Fatalf("expected nil frames on fail-closed drop, got %d frames", len(frames))
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(frames) != 1 || len(frames[0]) != tc.wantLen {
					t.Fatalf("got len(frames)=%d payloadLen=%d, want 1/%d", len(frames), len(frames[0]), tc.wantLen)
				}
			}
		})
	}

	t.Run("partial failure across multi-frame push preserves valid frames and tail", func(t *testing.T) {
		t.Parallel()
		// Frame 0 succeeds, frame 1 errors, frame 2 returns n=0, frame 3 succeeds, + 17-byte tail.
		fake := &fakeOpusEncoder{
			encodeHook: func(callIdx int, _ []int16, data []byte) (int, error) {
				switch callIdx {
				case 1:
					return 0, errEncodeBoom
				case 2:
					return 0, nil
				default:
					data[0] = byte(0xA0 + callIdx)
					return 1, nil
				}
			},
		}
		rep, err := NewOpusRepacker(fake, 0x555, 10, 48000, DefaultOpusPayloadType)
		if err != nil {
			t.Fatalf("NewOpusRepacker: %v", err)
		}

		// Push 4 full frames + 17 tail bytes.
		pkts, err := rep.Push(bytes.Repeat([]byte{0x12}, 4*Opus16kFrameSize+17))
		if !errors.Is(err, errEncodeBoom) {
			t.Fatalf("expected joined error containing errEncodeBoom, got %v", err)
		}
		if len(pkts) != 2 {
			t.Fatalf("emitted %d packets, want 2 (frames 0 and 3)", len(pkts))
		}
		if !bytes.Equal(pkts[0].Payload, []byte{0xA0}) || !pkts[0].Marker || pkts[0].SequenceNumber != 10 || pkts[0].Timestamp != 48000 {
			t.Fatalf("pkt[0] unexpected: header=%+v payload=%x", pkts[0].Header, pkts[0].Payload)
		}
		if !bytes.Equal(pkts[1].Payload, []byte{0xA3}) || pkts[1].Marker || pkts[1].SequenceNumber != 11 || pkts[1].Timestamp != 48000+OpusRTPClockStep {
			t.Fatalf("pkt[1] unexpected: header=%+v payload=%x", pkts[1].Header, pkts[1].Payload)
		}

		// Complete the 17-byte tail with 303 more bytes -> frame 4 succeeds cleanly.
		pkts2, err := rep.Push(bytes.Repeat([]byte{0x34}, Opus16kFrameSize-17))
		if err != nil || len(pkts2) != 1 || !bytes.Equal(pkts2[0].Payload, []byte{0xA4}) || pkts2[0].SequenceNumber != 12 {
			t.Fatalf("tail completion unexpected: len=%d err=%v", len(pkts2), err)
		}
	})
}

func TestOpusConcurrentSafety(t *testing.T) {
	t.Parallel()

	t.Run("OpusFrameEncoder concurrent Push and Reset", func(t *testing.T) {
		t.Parallel()
		fe, err := NewOpusFrameEncoder(&fakeOpusEncoder{})
		if err != nil {
			t.Fatalf("NewOpusFrameEncoder: %v", err)
		}

		const (
			workers = 6
			pushes  = 150
		)
		var (
			wg          sync.WaitGroup
			totalFrames atomic.Int64
		)
		wg.Add(workers + 1)
		for w := range workers {
			go func(id int) {
				defer wg.Done()
				chunk := bytes.Repeat([]byte{byte(id)}, 200)
				for range pushes {
					frames, err := fe.Push(chunk)
					if err != nil {
						t.Errorf("Push error: %v", err)
						return
					}
					for _, f := range frames {
						if len(f) != Opus16kFrameSize*2 {
							t.Errorf("unexpected frame length %d", len(f))
						}
					}
					totalFrames.Add(int64(len(frames)))
				}
			}(w)
		}
		go func() {
			defer wg.Done()
			for range 40 {
				if err := fe.Reset(); err != nil {
					t.Errorf("Reset error: %v", err)
					return
				}
			}
		}()
		wg.Wait()
		if totalFrames.Load() == 0 {
			t.Fatalf("expected encoded frames under concurrent pushes")
		}
	})

	t.Run("OpusPacketizer concurrent Packetize and MarkDiscontinuity", func(t *testing.T) {
		t.Parallel()
		p := NewOpusPacketizer(0x777, 0, 0, DefaultOpusPayloadType)

		const (
			workers = 8
			calls   = 200
		)
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			seqs = make(map[uint16]uint32, workers*calls)
		)
		wg.Add(workers + 1)
		for w := range workers {
			go func(id int) {
				defer wg.Done()
				payload := []byte{byte(id), 0xAA, 0xBB}
				for range calls {
					pkt := p.Packetize(payload)
					if pkt == nil {
						t.Errorf("Packetize returned nil")
						return
					}
					mu.Lock()
					if pkt.Version != 2 || pkt.SSRC != 0x777 || pkt.PayloadType != DefaultOpusPayloadType {
						t.Errorf("invalid header: %+v", pkt.Header)
					}
					if wantTS := uint32(pkt.SequenceNumber) * OpusRTPClockStep; pkt.Timestamp != wantTS {
						t.Errorf("seq/ts desync: seq=%d ts=%d want=%d", pkt.SequenceNumber, pkt.Timestamp, wantTS)
					}
					if prevTS, dup := seqs[pkt.SequenceNumber]; dup {
						t.Errorf("duplicate seq %d (prev ts=%d, new ts=%d)", pkt.SequenceNumber, prevTS, pkt.Timestamp)
					}
					seqs[pkt.SequenceNumber] = pkt.Timestamp
					mu.Unlock()
				}
			}(w)
		}
		go func() {
			defer wg.Done()
			for range 50 {
				p.MarkDiscontinuity()
			}
		}()
		wg.Wait()
		if len(seqs) != workers*calls {
			t.Fatalf("emitted %d unique packets, want %d", len(seqs), workers*calls)
		}
	})

	t.Run("OpusRepacker concurrent Push and MarkDiscontinuity", func(t *testing.T) {
		t.Parallel()
		rep, err := NewOpusRepacker(&fakeOpusEncoder{}, 0x888, 0, 0, DefaultOpusPayloadType)
		if err != nil {
			t.Fatalf("NewOpusRepacker: %v", err)
		}

		const (
			workers = 6
			pushes  = 150
		)
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			seqs = make(map[uint16]uint32, workers*pushes)
		)
		wg.Add(workers + 1)
		for w := range workers {
			go func(id int) {
				defer wg.Done()
				chunk := bytes.Repeat([]byte{byte(id)}, 200)
				for range pushes {
					pkts, err := rep.Push(chunk)
					if err != nil {
						t.Errorf("Push error: %v", err)
						return
					}
					if len(pkts) == 0 {
						continue
					}
					mu.Lock()
					for _, pkt := range pkts {
						if pkt.Version != 2 || pkt.SSRC != 0x888 || pkt.PayloadType != DefaultOpusPayloadType {
							t.Errorf("invalid header: %+v", pkt.Header)
						}
						if wantTS := uint32(pkt.SequenceNumber) * OpusRTPClockStep; pkt.Timestamp != wantTS {
							t.Errorf("seq/ts desync: seq=%d ts=%d want=%d", pkt.SequenceNumber, pkt.Timestamp, wantTS)
						}
						if prevTS, dup := seqs[pkt.SequenceNumber]; dup {
							t.Errorf("duplicate seq %d (prev ts=%d, new ts=%d)", pkt.SequenceNumber, prevTS, pkt.Timestamp)
						}
						seqs[pkt.SequenceNumber] = pkt.Timestamp
					}
					mu.Unlock()
				}
			}(w)
		}
		go func() {
			defer wg.Done()
			for range 40 {
				if err := rep.MarkDiscontinuity(); err != nil {
					t.Errorf("MarkDiscontinuity error: %v", err)
					return
				}
			}
		}()
		wg.Wait()
		if len(seqs) == 0 {
			t.Fatalf("expected packets under concurrent pushes")
		}
	})
}

func TestRealLibOpus16kWidebandRoundTrip(t *testing.T) {
	t.Parallel()

	rep, err := NewDefaultOpusRepacker()
	if err != nil {
		t.Fatalf("NewDefaultOpusRepacker: %v", err)
	}
	dec, err := opus.NewDecoder(16000, 1)
	if err != nil {
		t.Fatalf("opus.NewDecoder(16000, 1): %v", err)
	}

	const (
		fs16k        = 16000.0
		lowToneHz    = 700.0
		wideToneHz   = 5500.0 // strictly above 4000 Hz Nyquist of 8 kHz PCMU!
		numFrames    = 40     // 800 ms total
		totalSamples = numFrames * Opus16kFrameSize
		rtspChunk    = 500 // uneven chunk size matching TP-Link RTSP framing
	)

	pcmIn := make([]int16, totalSamples)
	for i := range totalSamples {
		tSec := float64(i) / fs16k
		v := 9000.0*math.Sin(2*math.Pi*lowToneHz*tSec) + 9000.0*math.Sin(2*math.Pi*wideToneHz*tSec)
		pcmIn[i] = int16(math.Round(v))
	}
	ulawIn := EncodeULaw(pcmIn)

	var pkts []*rtp.Packet
	for off := 0; off < len(ulawIn); off += rtspChunk {
		end := min(off+rtspChunk, len(ulawIn))
		out, err := rep.Push(ulawIn[off:end])
		if err != nil {
			t.Fatalf("rep.Push[%d:%d]: %v", off, end, err)
		}
		pkts = append(pkts, out...)
	}
	if len(pkts) != numFrames {
		t.Fatalf("emitted %d Opus RTP packets, want %d", len(pkts), numFrames)
	}

	// Verify RTP header continuity, wire marshal/unmarshal, and decode all payloads.
	pcmOut := make([]int16, 0, totalSamples)
	decodeBuf := make([]int16, Opus16kFrameSize*2)
	baseSSRC := pkts[0].SSRC
	baseSeq := pkts[0].SequenceNumber
	baseTS := pkts[0].Timestamp

	for i, pkt := range pkts {
		wantMarker := i == 0
		if pkt.Version != 2 || pkt.PayloadType != DefaultOpusPayloadType || pkt.SSRC != baseSSRC ||
			pkt.Marker != wantMarker || pkt.SequenceNumber != baseSeq+uint16(i) ||
			pkt.Timestamp != baseTS+uint32(i)*OpusRTPClockStep {
			t.Fatalf("pkt[%d] header mismatch: %+v", i, pkt.Header)
		}
		raw, err := pkt.Marshal()
		if err != nil {
			t.Fatalf("pkt[%d].Marshal: %v", i, err)
		}
		var parsed rtp.Packet
		if err := parsed.Unmarshal(raw); err != nil {
			t.Fatalf("pkt[%d].Unmarshal: %v", i, err)
		}

		n, err := dec.Decode(parsed.Payload, decodeBuf)
		if err != nil {
			t.Fatalf("dec.Decode[%d]: %v", i, err)
		}
		if n != Opus16kFrameSize {
			t.Fatalf("dec.Decode[%d] returned %d samples, want %d", i, n, Opus16kFrameSize)
		}
		pcmOut = append(pcmOut, decodeBuf[:n]...)
	}

	// Analyze steady-state region after Opus startup delay (skip first 4 frames = 80 ms).
	steady := pcmOut[4*Opus16kFrameSize:]
	dftMag := func(freqHz float64) float64 {
		var re, im float64
		for i, s := range steady {
			angle := 2 * math.Pi * freqHz * float64(i) / fs16k
			re += float64(s) * math.Cos(angle)
			im += float64(s) * math.Sin(angle)
		}
		return math.Hypot(re, im) / float64(len(steady))
	}

	mag700 := dftMag(lowToneHz)
	mag5500 := dftMag(wideToneHz)
	mag1500 := dftMag(1500)
	mag3000 := dftMag(3000)
	mag4200 := dftMag(4200)
	mag6800 := dftMag(6800)

	if mag700 < 2000 {
		t.Fatalf("700 Hz voiceband tone too weak: mag700=%.1f", mag700)
	}
	if mag5500 < 2000 {
		t.Fatalf("5500 Hz wideband tone lost (should survive 16 kHz Opus): mag5500=%.1f", mag5500)
	}
	noisePeak := max(mag1500, max(mag3000, max(mag4200, mag6800)))
	if mag700 < 10*noisePeak || mag5500 < 10*noisePeak {
		t.Fatalf("tones did not dominate noise floor: mag700=%.1f mag5500=%.1f noisePeak=%.1f (1500=%.1f 3000=%.1f 4200=%.1f 6800=%.1f)",
			mag700, mag5500, noisePeak, mag1500, mag3000, mag4200, mag6800)
	}

	// Verify real libopus MarkDiscontinuity resets cleanly and resumes encoding.
	if _, err := rep.Push(bytes.Repeat([]byte{ULawSilence}, 100)); err != nil {
		t.Fatalf("partial tail push: %v", err)
	}
	if err := rep.MarkDiscontinuity(); err != nil {
		t.Fatalf("real libopus MarkDiscontinuity: %v", err)
	}
	after, err := rep.Push(ulawIn[:Opus16kFrameSize])
	if err != nil || len(after) != 1 {
		t.Fatalf("post-discontinuity Push = (len=%d, err=%v), want (1, nil)", len(after), err)
	}
	if !after[0].Marker || after[0].SequenceNumber != baseSeq+uint16(numFrames) || after[0].Timestamp != baseTS+uint32(numFrames)*OpusRTPClockStep {
		t.Fatalf("post-discontinuity header mismatch: %+v", after[0].Header)
	}
	if n, err := dec.Decode(after[0].Payload, decodeBuf); err != nil || n != Opus16kFrameSize {
		t.Fatalf("post-discontinuity decode = (%d, %v), want (%d, nil)", n, err, Opus16kFrameSize)
	}
}
