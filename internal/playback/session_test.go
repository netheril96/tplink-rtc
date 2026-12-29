package playback

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/h265"
	"github.com/netheril96/tplink-rtc/internal/recorder"
	"github.com/pion/rtp"
	"gopkg.in/hraban/opus.v2"
)

var _ RawMediaSink = (recorder.Session)(nil)

type recordingSink struct {
	mu      sync.Mutex
	video   []*rtp.Packet
	audio   []*rtp.Packet
	videoCh chan *rtp.Packet
	audioCh chan *rtp.Packet
}

func newRecordingSink() *recordingSink {
	return &recordingSink{
		videoCh: make(chan *rtp.Packet, 256),
		audioCh: make(chan *rtp.Packet, 256),
	}
}

func (s *recordingSink) WriteVideoRTP(pkt *rtp.Packet) error {
	cp := pkt.Clone()
	s.mu.Lock()
	s.video = append(s.video, cp)
	s.mu.Unlock()
	select {
	case s.videoCh <- cp:
	default:
	}
	return nil
}

func (s *recordingSink) WriteAudioRTP(pkt *rtp.Packet) error {
	cp := pkt.Clone()
	s.mu.Lock()
	s.audio = append(s.audio, cp)
	s.mu.Unlock()
	select {
	case s.audioCh <- cp:
	default:
	}
	return nil
}

func (s *recordingSink) snapshot() (video, audio []*rtp.Packet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	video = append([]*rtp.Packet(nil), s.video...)
	audio = append([]*rtp.Packet(nil), s.audio...)
	return video, audio
}

func waitVideoPacket(t *testing.T, sink *recordingSink) *rtp.Packet {
	t.Helper()
	select {
	case pkt := <-sink.videoCh:
		return pkt
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for video RTP packet")
		return nil
	}
}

func waitAudioPacket(t *testing.T, sink *recordingSink) *rtp.Packet {
	t.Helper()
	select {
	case pkt := <-sink.audioCh:
		return pkt
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for audio RTP packet")
		return nil
	}
}

func waitState(t *testing.T, ch <-chan StateUpdate, pred func(StateUpdate) bool, desc string) StateUpdate {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case st := <-ch:
			if pred(st) {
				return st
			}
		case <-deadline:
			t.Fatalf("timed out waiting for state: %s", desc)
			return StateUpdate{}
		}
	}
}

func makeRawH265Packet(seq uint16, ts uint32, marker bool, nalu []byte, wallClockSec uint32, withWallClock bool) []byte {
	if withWallClock {
		ext := make([]byte, 12)
		copy(ext[:8], wallClockExtPrefix[:])
		binary.BigEndian.PutUint32(ext[8:12], wallClockSec)
		buf := make([]byte, 12+4+12+len(nalu))
		buf[0] = 0x90 // V=2, X=1
		buf[1] = 96
		if marker {
			buf[1] |= 0x80
		}
		binary.BigEndian.PutUint16(buf[2:4], seq)
		binary.BigEndian.PutUint32(buf[4:8], ts)
		binary.BigEndian.PutUint32(buf[8:12], 0xAABBCCDD)
		binary.BigEndian.PutUint16(buf[12:14], wallClockExtProfile)
		binary.BigEndian.PutUint16(buf[14:16], 3) // 3 x 32-bit words
		copy(buf[16:28], ext)
		copy(buf[28:], nalu)
		return buf
	}
	pkt := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Marker:         marker,
			PayloadType:    96,
			SequenceNumber: seq,
			Timestamp:      ts,
			SSRC:           0xAABBCCDD,
		},
		Payload: nalu,
	}
	b, _ := pkt.Marshal()
	return b
}

func makeRawAudio16kPacket(seq uint16, ts uint32, nBytes int) []byte {
	payload := make([]byte, nBytes)
	for i := range payload {
		payload[i] = audio.ULawSilence
	}
	pkt := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Marker:         true,
			PayloadType:    0,
			SequenceNumber: seq,
			Timestamp:      ts,
			SSRC:           0x11223344,
		},
		Payload: payload,
	}
	b, _ := pkt.Marshal()
	return b
}

// sendKeyframe emits VPS (with wall-clock extension) -> SPS -> PPS -> IDR over channel 0.
func sendKeyframe(w *net.Conn, seq *uint16, ts uint32, wallClockSec uint32, tag byte) error {
	vps := []byte{0x40, 0x01, 0x0c, 0x01, tag} // NALU type 32 (VPS)
	sps := []byte{0x42, 0x01, 0x01, 0x02, tag} // NALU type 33 (SPS)
	pps := []byte{0x44, 0x01, 0xc0, 0x03, tag} // NALU type 34 (PPS)
	idr := []byte{0x26, 0x01, 0xaf, 0x04, tag} // NALU type 19 (IDR_W_RADL)

	pkts := [][]byte{
		makeRawH265Packet(*seq, ts, false, vps, wallClockSec, true),
		makeRawH265Packet(*seq+1, ts, false, sps, 0, false),
		makeRawH265Packet(*seq+2, ts, false, pps, 0, false),
		makeRawH265Packet(*seq+3, ts, true, idr, 0, false),
	}
	*seq += 4
	for _, p := range pkts {
		if err := writeInterleavedFrame(*w, 0, p); err != nil {
			return err
		}
	}
	return nil
}

func sendPFrame(w *net.Conn, seq *uint16, ts uint32, tag byte) error {
	pframe := []byte{0x02, 0x01, 0xd0, tag} // NALU type 1 (TRAIL_R)
	raw := makeRawH265Packet(*seq, ts, true, pframe, 0, false)
	*seq++
	return writeInterleavedFrame(*w, 0, raw)
}

func assertMonotonicVideoRTP(t *testing.T, pkts []*rtp.Packet) {
	t.Helper()
	if len(pkts) == 0 {
		t.Fatal("expected at least 1 video RTP packet")
	}
	ssrc := pkts[0].SSRC
	for i := 1; i < len(pkts); i++ {
		if pkts[i].SSRC != ssrc {
			t.Fatalf("video pkt[%d] SSRC changed: 0x%x != 0x%x", i, pkts[i].SSRC, ssrc)
		}
		if pkts[i].SequenceNumber != pkts[i-1].SequenceNumber+1 {
			t.Fatalf("video pkt[%d] seq = %d, want %d", i, pkts[i].SequenceNumber, pkts[i-1].SequenceNumber+1)
		}
		delta := pkts[i].Timestamp - pkts[i-1].Timestamp
		if delta >= 1<<31 {
			t.Fatalf("video pkt[%d] timestamp went backward: prev=%d cur=%d", i, pkts[i-1].Timestamp, pkts[i].Timestamp)
		}
	}
}

func assertMonotonicAudioRTP(t *testing.T, pkts []*rtp.Packet) {
	t.Helper()
	if len(pkts) == 0 {
		t.Fatal("expected at least 1 audio RTP packet")
	}
	dec, err := opus.NewDecoder(16000, 1)
	if err != nil {
		t.Fatalf("opus.NewDecoder(16000, 1): %v", err)
	}
	pcmBuf := make([]int16, audio.Opus16kFrameSize*2)
	ssrc := pkts[0].SSRC
	for i, pkt := range pkts {
		if len(pkt.Payload) == 0 {
			t.Fatalf("audio pkt[%d] has empty Opus payload", i)
		}
		if pkt.PayloadType != audio.DefaultOpusPayloadType {
			t.Fatalf("audio pkt[%d] PT = %d, want %d", i, pkt.PayloadType, audio.DefaultOpusPayloadType)
		}
		if pkt.SSRC != ssrc {
			t.Fatalf("audio pkt[%d] SSRC changed", i)
		}
		if n, err := dec.Decode(pkt.Payload, pcmBuf); err != nil || n != audio.Opus16kFrameSize {
			t.Fatalf("audio pkt[%d] failed Opus decode: n=%d err=%v (want %d samples)", i, n, err, audio.Opus16kFrameSize)
		}
		if i > 0 {
			if pkt.SequenceNumber != pkts[i-1].SequenceNumber+1 {
				t.Fatalf("audio pkt[%d] seq = %d, want %d", i, pkt.SequenceNumber, pkts[i-1].SequenceNumber+1)
			}
			if pkt.Timestamp != pkts[i-1].Timestamp+audio.OpusRTPClockStep {
				t.Fatalf("audio pkt[%d] ts = %d, want %d", i, pkt.Timestamp, pkts[i-1].Timestamp+audio.OpusRTPClockStep)
			}
		}
	}
}

func testPlaybackCameras() map[config.CameraName]config.CameraConfig {
	return map[config.CameraName]config.CameraConfig{
		"cam1": {
			Host:     "10.88.40.31",
			RTSPPort: 554,
			User:     "admin",
			Password: config.NewSecretString("cam-secret-pw"),
		},
		"ipv6cam": {
			Host:     "2001:db8::1",
			RTSPPort: 554,
			User:     "admin",
			Password: config.NewSecretString("cam-secret-pw"),
		},
	}
}

func TestSessionMidSessionSeekPreSeekSuppressionAndSpeeds(t *testing.T) {
	t.Parallel()

	var ackReceived atomic.Int32
	ackSeen := make(chan struct{})
	serverDone := make(chan struct{})

	mgr := NewManager(testPlaybackCameras(), WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		go func() {
			defer close(serverDone)
			defer serverConn.Close()

			br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
			if br == nil {
				return
			}

			var vSeq uint16 = 1
			var aSeq uint16 = 1

			// 1x playback:
			// Pre-IDR P-frame (MUST be dropped before TSRebaser!).
			_ = sendPFrame(&serverConn, &vSeq, 9000, 0x01)
			// Keyframe 1 (epoch 1798041600, TS=0) + P-frame (TS=4500) + 1024-byte 16k audio.
			_ = sendKeyframe(&serverConn, &vSeq, 0, 1798041600, 0x10)
			_ = sendPFrame(&serverConn, &vSeq, 4500, 0x11)
			_ = writeInterleavedFrame(serverConn, 1, makeRawAudio16kPacket(aSeq, 0, 1024))
			aSeq++

			// sequence: 0 (must be skipped) and sequence: 25 (must be ACKed).
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Data-Sequence": "0"},
				`{"type":"notification","params":{"event_type":"stream_sequence","sequence":0}}`)
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Data-Sequence": "25"},
				`{"type":"notification","params":{"event_type":"stream_sequence","sequence":25}}`)

			// Expect X-Data-Received: 25, then signal ackSeen before test sends do.play 2/1.
			ackReq, err := readFakeRTSPRequest(br)
			if err != nil {
				t.Errorf("read ack: %v", err)
				return
			}
			if ackReq.Headers.Get("X-Data-Received") == "25" {
				ackReceived.Add(1)
			}
			close(ackSeen)

			play2x, err := readFakeRTSPRequest(br)
			if err != nil {
				t.Errorf("read do.play 2/1: %v", err)
				return
			}
			if !strings.Contains(string(play2x.Body), `"scale":"2/1"`) {
				t.Errorf("expected 2/1 play, got %s", string(play2x.Body))
			}

			// Emit STALE trailing pre-seek VPS (epoch 1798041602) + P-frame BEFORE do.play response!
			_ = sendKeyframe(&serverConn, &vSeq, 9000, 1798041602, 0xEE)
			_ = sendPFrame(&serverConn, &vSeq, 13500, 0xEF)

			// Now emit do.play response for seq 1.
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "0"},
				`{"type":"response","seq":1,"params":{"error_code":0}}`)

			// Post-seek: camera resets TS to 0; send non-IDR P-frame first (dropped before TSRebaser!),
			// then Keyframe 2 (epoch 1798049400, TS=2250), P-frame (TS=4500), and a stray audio packet
			// (must be suppressed because activeScale == Scale2x).
			_ = sendPFrame(&serverConn, &vSeq, 0, 0x20)
			_ = sendKeyframe(&serverConn, &vSeq, 2250, 1798049400, 0x21)
			_ = sendPFrame(&serverConn, &vSeq, 4500, 0x22)
			_ = writeInterleavedFrame(serverConn, 1, makeRawAudio16kPacket(aSeq, 1024, 1024))
			aSeq++

			// Expect do.play for 4/1.
			play4x, err := readFakeRTSPRequest(br)
			if err != nil {
				t.Errorf("read do.play 4/1: %v", err)
				return
			}
			if !strings.Contains(string(play4x.Body), `"scale":"4/1"`) {
				t.Errorf("expected 4/1 play, got %s", string(play4x.Body))
			}
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "0"},
				`{"type":"response","seq":2,"params":{"error_code":0}}`)
			_ = sendKeyframe(&serverConn, &vSeq, 0, 1798050000, 0x31)
			_ = writeInterleavedFrame(serverConn, 1, makeRawAudio16kPacket(aSeq, 2048, 1024))
			_ = sendKeyframe(&serverConn, &vSeq, 45000, 1798050002, 0x32)

			// Drain until client closes.
			_, _ = readFakeRTSPRequest(br)
		}()
		return clientConn, nil
	}))
	defer mgr.Close()

	sink := newRecordingSink()
	states := make(chan StateUpdate, 64)
	var allStatesMu sync.Mutex
	var allStates []StateUpdate

	sess, err := mgr.Open("cam1", sink, SessionCallbacks{
		OnStateChange: func(st StateUpdate) {
			allStatesMu.Lock()
			allStates = append(allStates, st)
			allStatesMu.Unlock()
			states <- st
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()

	req1, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	if err := sess.Play(context.Background(), req1); err != nil {
		t.Fatalf("Play 1/1: %v", err)
	}

	// Wait for initial 2 video AUs (Keyframe 1 + P-frame), 3 audio packets (1024 / 320 = 3 Opus frames),
	// and X-Data-Received: 25 ACK before initiating mid-session seek.
	v1 := waitVideoPacket(t, sink)
	v2 := waitVideoPacket(t, sink)
	for i := 0; i < 3; i++ {
		waitAudioPacket(t, sink)
	}
	select {
	case <-ackSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for X-Data-Received: 25 ACK")
	}
	if v2.Timestamp-v1.Timestamp != 4500 {
		t.Fatalf("1x video TS delta = %d, want 4500", v2.Timestamp-v1.Timestamp)
	}

	// Mid-session seek to 2/1 with gen=2.
	req2, _ := ParsePlayRequest(1798049400, 1798127999, "2/1", 2)
	if err := sess.Play(context.Background(), req2); err != nil {
		t.Fatalf("Play 2/1: %v", err)
	}

	// Wait for post-seek Keyframe 2 + P-frame (pre-seek packets and pre-IDR P-frame must be dropped!).
	v3 := waitVideoPacket(t, sink)
	v4 := waitVideoPacket(t, sink)
	// KeyframeGate check before TSRebaser ensures v3 advances by exact discontinuityStep (4500),
	// NOT 2*4500 from the dropped pre-IDR P-frame!
	if v3.Timestamp-v2.Timestamp != discontinuityStep {
		t.Fatalf("post-seek TS jump = %d, want %d", v3.Timestamp-v2.Timestamp, discontinuityStep)
	}
	if v4.Timestamp-v3.Timestamp != 2250 {
		t.Fatalf("2x video TS delta = %d, want 2250", v4.Timestamp-v3.Timestamp)
	}
	waitState(t, states, func(st StateUpdate) bool {
		return st.State == StatePlaying && st.Time == 1798049400 && st.Scale == Scale2x && st.Gen == 2
	}, "2x wall clock 1798049400 gen 2")

	// Mid-session speed switch to 4/1 with gen=3.
	req3, _ := ParsePlayRequest(1798050000, 1798127999, "4/1", 3)
	if err := sess.Play(context.Background(), req3); err != nil {
		t.Fatalf("Play 4/1: %v", err)
	}
	v5 := waitVideoPacket(t, sink)
	v6 := waitVideoPacket(t, sink)
	if v5.Timestamp-v4.Timestamp != discontinuityStep {
		t.Fatalf("4x discontinuity jump = %d, want %d", v5.Timestamp-v4.Timestamp, discontinuityStep)
	}
	if v6.Timestamp-v5.Timestamp != 45000 {
		t.Fatalf("4x video TS delta = %d, want 45000", v6.Timestamp-v5.Timestamp)
	}
	waitState(t, states, func(st StateUpdate) bool {
		return st.State == StatePlaying && st.Time == 1798050002 && st.Scale == Scale4x && st.Gen == 3
	}, "4x wall clock 1798050002 gen 3")

	_ = sess.Close()
	<-serverDone

	if ackReceived.Load() != 1 {
		t.Fatalf("expected 1 X-Data-Received: 25 ACK, got %d", ackReceived.Load())
	}

	vPkts, aPkts := sink.snapshot()
	if len(vPkts) != 6 {
		t.Fatalf("total video pkts = %d, want 6 (trailing pre-seek and pre-IDR frames must be dropped)", len(vPkts))
	}
	if len(aPkts) != 3 {
		t.Fatalf("total audio pkts = %d, want 3 (stray 2x/4x audio packets must be dropped)", len(aPkts))
	}
	assertMonotonicVideoRTP(t, vPkts)
	assertMonotonicAudioRTP(t, aPkts)

	allStatesMu.Lock()
	for _, st := range allStates {
		if st.Time == 1798041602 {
			t.Fatalf("stale pre-seek wall-clock epoch 1798041602 leaked into OnStateChange: %+v", st)
		}
	}
	allStatesMu.Unlock()
}

func TestSessionPauseSlotReleaseAndResumeContinuity(t *testing.T) {
	t.Parallel()

	var (
		connCount    atomic.Int32
		stopObserved atomic.Int32
		tdObserved   atomic.Int32
		serverWG     sync.WaitGroup
	)

	mgr := NewManager(
		testPlaybackCameras(),
		WithMaxSessionsPerCamera(2),
		WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			id := connCount.Add(1)
			clientConn, serverConn := net.Pipe()
			serverWG.Add(1)
			go func() {
				defer serverWG.Done()
				defer serverConn.Close()
				br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", fmt.Sprintf("%d", id))
				if br == nil {
					return
				}
				var vSeq uint16 = 1
				var aSeq uint16 = 1
				epoch := uint32(1798041600 + id*10)
				_ = sendKeyframe(&serverConn, &vSeq, 0, epoch, byte(id))
				_ = writeInterleavedFrame(serverConn, 1, makeRawAudio16kPacket(aSeq, 0, 1024))

				for {
					req, err := readFakeRTSPRequest(br)
					if err != nil {
						return
					}
					if strings.Contains(string(req.Body), `"stop":"null"`) {
						stopObserved.Add(1)
					}
					if req.Method == "TEARDOWN" {
						tdObserved.Add(1)
						return
					}
				}
			}()
			return clientConn, nil
		}),
	)
	defer mgr.Close()

	sink1 := newRecordingSink()
	sink2 := newRecordingSink()
	sink3 := newRecordingSink()
	states1 := make(chan StateUpdate, 32)

	s1, err := mgr.Open("cam1", sink1, SessionCallbacks{OnStateChange: func(st StateUpdate) { states1 <- st }})
	if err != nil {
		t.Fatalf("Open s1: %v", err)
	}
	s2, err := mgr.Open("cam1", sink2, SessionCallbacks{})
	if err != nil {
		t.Fatalf("Open s2: %v", err)
	}
	s3, err := mgr.Open("cam1", sink3, SessionCallbacks{})
	if err != nil {
		t.Fatalf("Open s3: %v", err)
	}

	req1, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	if err := s1.Play(context.Background(), req1); err != nil {
		t.Fatalf("s1.Play: %v", err)
	}
	if err := s2.Play(context.Background(), req1); err != nil {
		t.Fatalf("s2.Play: %v", err)
	}

	// Wait for media on s1 so wall-clock epoch and RTP state are established.
	waitVideoPacket(t, sink1)
	for i := 0; i < 3; i++ {
		waitAudioPacket(t, sink1)
	}
	waitState(t, states1, func(st StateUpdate) bool {
		return st.State == StatePlaying && st.Time == 1798041610
	}, "s1 wall clock 1798041610")

	// 3rd active session on cam1 must be rejected with ErrTooManySessions.
	if err := s3.Play(context.Background(), req1); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("3rd Play err = %v, want ErrTooManySessions", err)
	}

	// Pause s1 -> sends do.stop + TEARDOWN and immediately releases slot!
	if err := s1.Pause(context.Background(), 2); err != nil {
		t.Fatalf("s1.Pause: %v", err)
	}
	pausedSt := waitState(t, states1, func(st StateUpdate) bool { return st.State == StatePaused }, "s1 paused")
	if pausedSt.Time != 1798041610 || pausedSt.Gen != 2 {
		t.Fatalf("paused state = %+v, want Time=1798041610 Gen=2", pausedSt)
	}

	// Now s3 MUST succeed because s1 released its slot on Pause!
	if err := s3.Play(context.Background(), req1); err != nil {
		t.Fatalf("s3.Play after s1.Pause failed: %v", err)
	}
	waitVideoPacket(t, sink3)

	// Pause s3 and resume s1 -> s1 reconnects and maintains strictly monotonic RTP seq & TS.
	if err := s3.Pause(context.Background(), 3); err != nil {
		t.Fatalf("s3.Pause: %v", err)
	}
	resumeReq, _ := ParsePlayRequest(pausedSt.Time, 1798127999, "1/1", 4)
	if err := s1.Play(context.Background(), resumeReq); err != nil {
		t.Fatalf("s1 Resume Play: %v", err)
	}
	waitVideoPacket(t, sink1)
	for i := 0; i < 3; i++ {
		waitAudioPacket(t, sink1)
	}

	_ = s1.Close()
	_ = s2.Close()
	_ = s3.Close()
	serverWG.Wait()

	vPkts, aPkts := sink1.snapshot()
	if len(vPkts) != 2 || len(aPkts) != 6 {
		t.Fatalf("s1 packets across pause/resume: video=%d audio=%d, want 2 and 6", len(vPkts), len(aPkts))
	}
	assertMonotonicVideoRTP(t, vPkts)
	assertMonotonicAudioRTP(t, aPkts)

	if stopObserved.Load() < 2 || tdObserved.Load() < 2 {
		t.Fatalf("expected do.stop and TEARDOWN on pauses, got stop=%d teardown=%d", stopObserved.Load(), tdObserved.Load())
	}
}

func TestSessionFinishedReleasesSlotAndAllowsReplay(t *testing.T) {
	t.Parallel()

	mgr := NewManager(
		testPlaybackCameras(),
		WithMaxSessionsPerCamera(1),
		WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
				if br == nil {
					return
				}
				var vSeq uint16 = 1
				_ = sendKeyframe(&serverConn, &vSeq, 0, 1798041700, 0x01)
				_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "0"},
					`{"type":"notification","params":{"event_type":"stream_status","status":"finished"}}`)
			}()
			return clientConn, nil
		}),
	)
	defer mgr.Close()

	sink := newRecordingSink()
	states := make(chan StateUpdate, 16)
	sess, err := mgr.Open("cam1", sink, SessionCallbacks{OnStateChange: func(st StateUpdate) { states <- st }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	req1, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	if err := sess.Play(context.Background(), req1); err != nil {
		t.Fatalf("Play 1: %v", err)
	}

	fin := waitState(t, states, func(st StateUpdate) bool { return st.State == StateFinished }, "finished")
	if fin.Time != 1798041700 || fin.Gen != 1 {
		t.Fatalf("finished update = %+v, want Time=1798041700 Gen=1", fin)
	}

	// Immediately replay on the same session (with max=1) to prove slot & readDone are already released!
	req2, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 2)
	if err := sess.Play(context.Background(), req2); err != nil {
		t.Fatalf("Replay after finished failed: %v", err)
	}
	waitState(t, states, func(st StateUpdate) bool { return st.State == StateFinished && st.Gen == 2 }, "finished gen 2")
}

func TestSessionConcurrentPauseCloseEOFNoDoubleSlotRelease(t *testing.T) {
	t.Parallel()

	var dialSeq atomic.Int32
	mgr := NewManager(
		testPlaybackCameras(),
		WithMaxSessionsPerCamera(2),
		WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			n := dialSeq.Add(1)
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", fmt.Sprintf("%d", n))
				if br == nil {
					return
				}
				if n == 1 || n == 12 {
					// Long-lived sibling session (conn 1) and verification second session (conn 12):
					// stay open until client closes.
					_, _ = io.ReadAll(br)
					return
				}
				// Churn connections immediately close serverConn to race TCP EOF against concurrent Pause & Close.
			}()
			return clientConn, nil
		}),
	)
	defer mgr.Close()

	req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)

	// Keep one live sibling session holding 1 of 2 slots throughout the churn.
	keeper, err := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{})
	if err != nil {
		t.Fatalf("Open keeper: %v", err)
	}
	if err := keeper.Play(context.Background(), req); err != nil {
		t.Fatalf("keeper.Play: %v", err)
	}

	for round := 0; round < 10; round++ {
		churn, _ := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{})
		_ = churn.Play(context.Background(), req)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = churn.Pause(context.Background(), 2) }()
		go func() { defer wg.Done(); _ = churn.Close() }()
		wg.Wait()

		// Live sibling's slot must never be under-counted by any double-release on churn.
		mgr.slotsMu.Lock()
		slots := mgr.activeSlots["cam1"]
		mgr.slotsMu.Unlock()
		if slots != 1 {
			t.Fatalf("round %d: activeSlots[cam1] = %d while keeper active, want 1", round, slots)
		}
	}

	// Verify exact remaining capacity: 2nd session succeeds, 3rd fails with ErrTooManySessions.
	second, _ := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{})
	if err := second.Play(context.Background(), req); err != nil {
		t.Fatalf("second.Play failed: %v", err)
	}
	third, _ := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{})
	if err := third.Play(context.Background(), req); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("third.Play err = %v, want ErrTooManySessions", err)
	}

	_ = keeper.Close()
	_ = second.Close()
	_ = third.Close()

	mgr.slotsMu.Lock()
	slots := mgr.activeSlots["cam1"]
	mgr.slotsMu.Unlock()
	if slots != 0 {
		t.Fatalf("activeSlots[cam1] = %d after closing all sessions, want 0", slots)
	}
}

func TestSessionCloseUnblocksWedgedDialAndHandshake(t *testing.T) {
	t.Parallel()

	t.Run("wedged_dial", func(t *testing.T) {
		t.Parallel()

		dialEntered := make(chan struct{})
		mgr := NewManager(
			testPlaybackCameras(),
			WithProtocolOptions(ProtocolOptions{HandshakeTimeout: 30 * time.Second}),
			WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
				close(dialEntered)
				<-ctx.Done()
				return nil, ctx.Err()
			}),
		)
		defer mgr.Close()

		sess, err := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		playDone := make(chan error, 1)
		go func() {
			playDone <- sess.Play(context.Background(), req)
		}()

		<-dialEntered
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- sess.Close()
		}()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close blocked on wedged dial")
		}

		select {
		case err := <-playDone:
			if !errors.Is(err, ErrSessionClosed) {
				t.Fatalf("Play after Close err = %v, want ErrSessionClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Play did not return after Close aborted dial")
		}

		mgr.slotsMu.Lock()
		slots := mgr.activeSlots["cam1"]
		mgr.slotsMu.Unlock()
		if slots != 0 {
			t.Fatalf("slot leaked on aborted dial: activeSlots = %d", slots)
		}
	})

	t.Run("wedged_handshake", func(t *testing.T) {
		t.Parallel()

		cseq0Read := make(chan struct{})
		mgr := NewManager(
			testPlaybackCameras(),
			WithProtocolOptions(ProtocolOptions{HandshakeTimeout: 30 * time.Second}),
			WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
				clientConn, serverConn := net.Pipe()
				go func() {
					defer serverConn.Close()
					br := bufio.NewReader(serverConn)
					_, _ = readFakeRTSPRequest(br)
					close(cseq0Read)
					// Never respond to simulate wedged camera handshake.
					_, _ = io.ReadAll(br)
				}()
				return clientConn, nil
			}),
		)
		defer mgr.Close()

		sess, err := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		playDone := make(chan error, 1)
		go func() {
			playDone <- sess.Play(context.Background(), req)
		}()

		<-cseq0Read
		if err := sess.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		select {
		case err := <-playDone:
			if !errors.Is(err, ErrSessionClosed) {
				t.Fatalf("Play after Close err = %v, want ErrSessionClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Play did not unblock after Close aborted handshake")
		}

		mgr.slotsMu.Lock()
		slots := mgr.activeSlots["cam1"]
		mgr.slotsMu.Unlock()
		if slots != 0 {
			t.Fatalf("slot leaked on aborted handshake: activeSlots = %d", slots)
		}
	})
}

func TestSessionReentrantCallbacksNeverDeadlock(t *testing.T) {
	t.Parallel()

	t.Run("reentrant_close_inside_on_state_change", func(t *testing.T) {
		t.Parallel()

		mgr := NewManager(testPlaybackCameras(), WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
				if br == nil {
					return
				}
				var vSeq uint16 = 1
				_ = sendKeyframe(&serverConn, &vSeq, 0, 1798041800, 0x01)
				_, _ = io.ReadAll(br)
			}()
			return clientConn, nil
		}))

		closedFromCB := make(chan struct{})
		var sess Session
		var once sync.Once
		var err error
		sess, err = mgr.Open("cam1", newRecordingSink(), SessionCallbacks{
			OnStateChange: func(st StateUpdate) {
				if st.State == StatePlaying && st.Time == 1798041800 {
					once.Do(func() {
						_ = sess.Close()
						close(closedFromCB)
					})
				}
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		if err := sess.Play(context.Background(), req); err != nil {
			t.Fatalf("Play: %v", err)
		}

		select {
		case <-closedFromCB:
		case <-time.After(2 * time.Second):
			t.Fatal("re-entrant Close inside OnStateChange deadlocked")
		}

		if err := mgr.Close(); err != nil {
			t.Fatalf("mgr.Close: %v", err)
		}
	})

	t.Run("reentrant_pause_inside_on_state_change", func(t *testing.T) {
		t.Parallel()

		mgr := NewManager(testPlaybackCameras(), WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
				if br == nil {
					return
				}
				var vSeq uint16 = 1
				_ = sendKeyframe(&serverConn, &vSeq, 0, 1798041850, 0x01)
				for {
					if _, err := readFakeRTSPRequest(br); err != nil {
						return
					}
				}
			}()
			return clientConn, nil
		}))
		defer mgr.Close()

		pausedDone := make(chan StateUpdate, 1)
		var sess Session
		var once sync.Once
		var err error
		sess, err = mgr.Open("cam1", newRecordingSink(), SessionCallbacks{
			OnStateChange: func(st StateUpdate) {
				if st.State == StatePlaying && st.Time == 1798041850 {
					once.Do(func() {
						_ = sess.Pause(context.Background(), 2)
					})
				}
				if st.State == StatePaused {
					pausedDone <- st
				}
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		if err := sess.Play(context.Background(), req); err != nil {
			t.Fatalf("Play: %v", err)
		}

		select {
		case st := <-pausedDone:
			if st.Gen != 2 || st.Time != 1798041850 {
				t.Fatalf("paused state = %+v", st)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("re-entrant Pause inside OnStateChange deadlocked")
		}
	})
}

func TestManagerIPv6DialAndCloseLifecycle(t *testing.T) {
	t.Parallel()

	var dialedAddr atomic.Value
	mgr := NewManager(testPlaybackCameras(), WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialedAddr.Store(addr)
		clientConn, serverConn := net.Pipe()
		go func() {
			defer serverConn.Close()
			br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
			if br == nil {
				return
			}
			_, _ = io.ReadAll(br)
		}()
		return clientConn, nil
	}))

	if _, err := mgr.Open("unknown", newRecordingSink(), SessionCallbacks{}); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("unknown cam err = %v, want ErrCameraNotFound", err)
	}
	if _, err := mgr.Open("ipv6cam", nil, SessionCallbacks{}); err == nil {
		t.Fatal("expected error for nil sink")
	}

	sess, err := mgr.Open("ipv6cam", newRecordingSink(), SessionCallbacks{})
	if err != nil {
		t.Fatalf("Open ipv6cam: %v", err)
	}
	req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	if err := sess.Play(context.Background(), req); err != nil {
		t.Fatalf("Play ipv6cam: %v", err)
	}
	if got, _ := dialedAddr.Load().(string); got != "[2001:db8::1]:554" {
		t.Fatalf("dialed IPv6 addr = %q, want [2001:db8::1]:554", got)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	// Idempotent Manager.Close().
	if err := mgr.Close(); err != nil {
		t.Fatalf("second mgr.Close: %v", err)
	}

	if _, err := mgr.Open("ipv6cam", newRecordingSink(), SessionCallbacks{}); !errors.Is(err, ErrManagerClosed) {
		t.Fatalf("Open after Close err = %v, want ErrManagerClosed", err)
	}
	if err := sess.Play(context.Background(), req); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Play after mgr.Close err = %v, want ErrSessionClosed", err)
	}
}

func TestSessionDoPlayErrorAndReadStallReleaseSlot(t *testing.T) {
	t.Parallel()

	t.Run("do_play_error_code_tears_down_and_releases_slot", func(t *testing.T) {
		t.Parallel()

		mgr := NewManager(
			testPlaybackCameras(),
			WithMaxSessionsPerCamera(1),
			WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
				clientConn, serverConn := net.Pipe()
				go func() {
					defer serverConn.Close()
					br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
					if br == nil {
						return
					}
					_, err := readFakeRTSPRequest(br)
					if err != nil {
						return
					}
					_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, `{"type":"response","seq":1,"params":{"error_code":-1}}`)
				}()
				return clientConn, nil
			}),
		)
		defer mgr.Close()

		sess, err := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		req1, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		if err := sess.Play(context.Background(), req1); err != nil {
			t.Fatalf("initial Play: %v", err)
		}
		req2, _ := ParsePlayRequest(1798049400, 1798127999, "2/1", 2)
		if err := sess.Play(context.Background(), req2); !errors.Is(err, ErrProtocol) {
			t.Fatalf("rejected do.play err = %v, want ErrProtocol", err)
		}

		mgr.slotsMu.Lock()
		slots := mgr.activeSlots["cam1"]
		mgr.slotsMu.Unlock()
		if slots != 0 {
			t.Fatalf("activeSlots[cam1] = %d after do.play error, want 0", slots)
		}
	})

	t.Run("read_stall_emits_error_and_releases_slot", func(t *testing.T) {
		t.Parallel()

		mgr := NewManager(
			testPlaybackCameras(),
			WithMaxSessionsPerCamera(1),
			WithReadStallTimeout(50*time.Millisecond),
			WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
				clientConn, serverConn := net.Pipe()
				go func() {
					defer serverConn.Close()
					br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
					if br == nil {
						return
					}
					// Send nothing so read stall timeout fires.
					_, _ = io.ReadAll(br)
				}()
				return clientConn, nil
			}),
		)
		defer mgr.Close()

		states := make(chan StateUpdate, 16)
		sess, err := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{
			OnStateChange: func(st StateUpdate) { states <- st },
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		if err := sess.Play(context.Background(), req); err != nil {
			t.Fatalf("Play: %v", err)
		}

		errSt := waitState(t, states, func(st StateUpdate) bool { return st.State == StateError }, "read stall StateError")
		if errSt.Error == "" || strings.Contains(errSt.Error, "cam-secret-pw") {
			t.Fatalf("unexpected StateError: %+v", errSt)
		}

		mgr.slotsMu.Lock()
		slots := mgr.activeSlots["cam1"]
		mgr.slotsMu.Unlock()
		if slots != 0 {
			t.Fatalf("activeSlots[cam1] = %d after read stall, want 0", slots)
		}
	})
}

func TestSessionBoundedNotifyQueueDropsOldestPreservesLatest(t *testing.T) {
	t.Parallel()

	mgr := NewManager(testPlaybackCameras())
	defer mgr.Close()

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var mu sync.Mutex
	var delivered []StateUpdate
	latestDelivered := make(chan struct{})

	const totalUpdates = maxNotifyQueue + 20
	rawSess, err := mgr.Open("cam1", newRecordingSink(), SessionCallbacks{
		OnStateChange: func(st StateUpdate) {
			if st.Time == 1 {
				close(firstStarted)
				<-releaseFirst
			}
			mu.Lock()
			delivered = append(delivered, st)
			mu.Unlock()
			if st.Time == totalUpdates {
				close(latestDelivered)
			}
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	s := rawSess.(*session)

	// Enqueue update #1 and wait until runNotify blocks inside OnStateChange.
	s.enqueueState(StateUpdate{State: StatePlaying, Time: 1, Gen: 1})
	<-firstStarted

	// Enqueue maxNotifyQueue + 19 more updates while OnStateChange is blocked.
	for i := 2; i <= totalUpdates; i++ {
		s.enqueueState(StateUpdate{State: StatePlaying, Time: int64(i), Gen: 1})
	}

	s.notifyMu.Lock()
	qLen := len(s.notifyQueue)
	s.notifyMu.Unlock()
	if qLen != maxNotifyQueue {
		t.Fatalf("notifyQueue len = %d, want capped at %d", qLen, maxNotifyQueue)
	}

	close(releaseFirst)
	select {
	case <-latestDelivered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for latest state update")
	}

	mu.Lock()
	defer mu.Unlock()
	// Delivered: update #1 (already in callback) + latest maxNotifyQueue updates (#21..#84).
	if len(delivered) != 1+maxNotifyQueue {
		t.Fatalf("delivered count = %d, want %d", len(delivered), 1+maxNotifyQueue)
	}
	if delivered[0].Time != 1 {
		t.Fatalf("delivered[0].Time = %d, want 1", delivered[0].Time)
	}
	if delivered[1].Time != int64(totalUpdates-maxNotifyQueue+1) {
		t.Fatalf("delivered[1].Time = %d, want %d (oldest overflow entries dropped)", delivered[1].Time, totalUpdates-maxNotifyQueue+1)
	}
	if delivered[len(delivered)-1].Time != totalUpdates {
		t.Fatalf("last delivered Time = %d, want %d", delivered[len(delivered)-1].Time, totalUpdates)
	}
}

type fakePlaybackRawSink struct {
	mu       sync.Mutex
	videos   []h265.AccessUnit
	audios   [][]byte
	disconts int

	videoCh   chan h265.AccessUnit
	audioCh   chan []byte
	discontCh chan struct{}

	onVideo func(au h265.AccessUnit)
}

func newFakePlaybackRawSink() *fakePlaybackRawSink {
	return &fakePlaybackRawSink{
		videoCh:   make(chan h265.AccessUnit, 64),
		audioCh:   make(chan []byte, 64),
		discontCh: make(chan struct{}, 16),
	}
}

func (s *fakePlaybackRawSink) PushVideo(au h265.AccessUnit) {
	s.mu.Lock()
	s.videos = append(s.videos, au)
	fn := s.onVideo
	s.mu.Unlock()
	if fn != nil {
		fn(au)
	}
	select {
	case s.videoCh <- au:
	default:
	}
}

func (s *fakePlaybackRawSink) PushAudio(ulaw16k []byte) {
	s.mu.Lock()
	s.audios = append(s.audios, ulaw16k)
	s.mu.Unlock()
	select {
	case s.audioCh <- ulaw16k:
	default:
	}
}

func (s *fakePlaybackRawSink) MarkDiscontinuity() {
	s.mu.Lock()
	s.disconts++
	s.mu.Unlock()
	select {
	case s.discontCh <- struct{}{}:
	default:
	}
}

func (s *fakePlaybackRawSink) snapshot() ([]h265.AccessUnit, [][]byte, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := append([]h265.AccessUnit(nil), s.videos...)
	a := append([][]byte(nil), s.audios...)
	return v, a, s.disconts
}

func TestSessionCurrentPlaybackInfoSynchronousStates(t *testing.T) {
	t.Parallel()

	var connNum atomic.Int32
	conn2FinishedSent := make(chan struct{})
	conn3Closed := make(chan struct{})

	mgr := NewManager(testPlaybackCameras(), WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
		n := connNum.Add(1)
		clientConn, serverConn := net.Pipe()
		go func() {
			defer serverConn.Close()
			br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
			if br == nil {
				return
			}
			var vSeq uint16 = 1
			switch n {
			case 1:
				// Conn 1: send keyframe with wall-clock 1798041605, handle 2x seek, then Pause stop.
				_ = sendKeyframe(&serverConn, &vSeq, 0, 1798041605, 0x10)
				req, err := readFakeRTSPRequest(br)
				if err != nil {
					return
				}
				if strings.Contains(string(req.Body), `"scale":"2/1"`) {
					_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "0"},
						`{"type":"response","seq":1,"params":{"error_code":0}}`)
					_ = sendKeyframe(&serverConn, &vSeq, 0, 1798049405, 0x20)
				}
				// Wait for Pause (do.stop + TEARDOWN).
				for {
					r, err := readFakeRTSPRequest(br)
					if err != nil {
						return
					}
					if r.Method == "TEARDOWN" {
						_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "0"}, "")
						return
					}
					_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "0"},
						`{"type":"response","seq":2,"params":{"error_code":0}}`)
				}
			case 2:
				// Conn 2: emit keyframe then immediately finish.
				_ = sendKeyframe(&serverConn, &vSeq, 0, 1798049505, 0x30)
				_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil,
					`{"type":"notification","params":{"event_type":"stream_status","status":"finished"}}`)
				close(conn2FinishedSent)
			case 3:
				// Conn 3: emit keyframe then abruptly drop TCP to force StateError.
				_ = sendKeyframe(&serverConn, &vSeq, 0, 1798049605, 0x40)
				close(conn3Closed)
			}
		}()
		return clientConn, nil
	}))
	defer mgr.Close()

	// Block OnStateChange intentionally to prove CurrentPlaybackInfo does NOT
	// lag behind async OnStateChange callbacks!
	blockNotify := make(chan struct{})
	defer close(blockNotify)

	sink := newRecordingSink()
	sess, err := mgr.Open("cam1", sink, SessionCallbacks{
		OnStateChange: func(StateUpdate) {
			<-blockNotify
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()
	rawSess := sess.(*session)

	if st, sc, tm := sess.CurrentPlaybackInfo(); st != StateIdle || sc != "" || tm != 0 {
		t.Fatalf("initial CurrentPlaybackInfo = (%q, %q, %d), want (idle, \"\", 0)", st, sc, tm)
	}

	// 1. Cold Play 1x -> immediately StatePlaying.
	req1, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	if err := sess.Play(context.Background(), req1); err != nil {
		t.Fatalf("Play 1x: %v", err)
	}
	if st, sc, tm := sess.CurrentPlaybackInfo(); st != StatePlaying || sc != Scale1x || (tm != 1798041600 && tm != 1798041605) {
		t.Fatalf("after Play 1x: CurrentPlaybackInfo = (%q, %q, %d)", st, sc, tm)
	}
	// Wait for keyframe 1 with wall-clock 1798041605 -> wall-clock updated synchronously.
	_ = waitVideoPacket(t, sink)
	if st, sc, tm := sess.CurrentPlaybackInfo(); st != StatePlaying || sc != Scale1x || tm != 1798041605 {
		t.Fatalf("after keyframe 1: CurrentPlaybackInfo = (%q, %q, %d), want (playing, 1/1, 1798041605)", st, sc, tm)
	}

	// 2. Mid-session seek to 2x -> immediately updated on Play return!
	req2, _ := ParsePlayRequest(1798049400, 1798127999, "2/1", 2)
	if err := sess.Play(context.Background(), req2); err != nil {
		t.Fatalf("Play 2x: %v", err)
	}
	if st, sc, tm := sess.CurrentPlaybackInfo(); st != StatePlaying || sc != Scale2x || (tm != 1798049400 && tm != 1798049405) {
		t.Fatalf("after Play 2x: CurrentPlaybackInfo = (%q, %q, %d)", st, sc, tm)
	}
	_ = waitVideoPacket(t, sink)

	// 3. Pause -> immediately StatePaused!
	if err := sess.Pause(context.Background(), 3); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if st, sc, tm := sess.CurrentPlaybackInfo(); st != StatePaused || sc != Scale2x || tm != 1798049405 {
		t.Fatalf("after Pause: CurrentPlaybackInfo = (%q, %q, %d), want (paused, 2/1, 1798049405)", st, sc, tm)
	}

	// 4. Resume with a raw sink attached and hit StateFinished -> synchronously
	// updated AND raw sink auto-detached before readDone closes!
	staleSink := newFakePlaybackRawSink()
	sess.SetRawMediaSink(staleSink)
	req3, _ := ParsePlayRequest(1798049500, 1798127999, "1/1", 4)
	if err := sess.Play(context.Background(), req3); err != nil {
		t.Fatalf("Play conn2: %v", err)
	}
	rawSess.opMu.Lock()
	done2 := rawSess.readDone
	rawSess.opMu.Unlock()
	<-conn2FinishedSent
	<-done2
	if st, sc, tm := sess.CurrentPlaybackInfo(); st != StateFinished || sc != Scale1x || tm != 1798049505 {
		t.Fatalf("after Finished: CurrentPlaybackInfo = (%q, %q, %d), want (finished, 1/1, 1798049505)", st, sc, tm)
	}
	if vs, _, _ := staleSink.snapshot(); len(vs) != 1 {
		t.Fatalf("staleSink videos after conn2 = %d, want 1", len(vs))
	}

	// 5. Resume without re-attaching SetRawMediaSink -> conn3 must NOT leak frames
	// into staleSink, and abrupt TCP drop sets StateError synchronously!
	req4, _ := ParsePlayRequest(1798049600, 1798127999, "1/1", 5)
	if err := sess.Play(context.Background(), req4); err != nil {
		t.Fatalf("Play conn3: %v", err)
	}
	rawSess.opMu.Lock()
	done3 := rawSess.readDone
	rawSess.opMu.Unlock()
	<-conn3Closed
	<-done3
	if st, sc, tm := sess.CurrentPlaybackInfo(); st != StateError || sc != Scale1x || tm != 1798049605 {
		t.Fatalf("after Error: CurrentPlaybackInfo = (%q, %q, %d), want (error, 1/1, 1798049605)", st, sc, tm)
	}
	if vs, _, _ := staleSink.snapshot(); len(vs) != 1 {
		t.Fatalf("staleSink leaked cross-connection frames after StateFinished: got %d videos, want 1", len(vs))
	}

	// 6. Close -> StateIdle.
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st, _, _ := sess.CurrentPlaybackInfo(); st != StateIdle {
		t.Fatalf("after Close: CurrentPlaybackInfo state = %q, want idle", st)
	}
}

func TestSessionRawMediaSinkTapAndReentrantDetach(t *testing.T) {
	t.Parallel()

	wantAudioPayload := bytes.Repeat([]byte{0x5C}, 1024)
	makeCustomAudio := func(seq uint16, ts uint32) []byte {
		pkt := rtp.Packet{
			Header: rtp.Header{
				Version: 2, Marker: true, PayloadType: 0,
				SequenceNumber: seq, Timestamp: ts, SSRC: 0x11223344,
			},
			Payload: wantAudioPayload,
		}
		b, _ := pkt.Marshal()
		return b
	}

	sendPhase2 := make(chan struct{})
	sendPhase3 := make(chan struct{})
	serverDone := make(chan struct{})

	mgr := NewManager(testPlaybackCameras(), WithDialer(func(ctx context.Context, network, addr string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		go func() {
			defer close(serverDone)
			defer serverConn.Close()
			br, _ := performFakeCameraHandshake(t, serverConn, "admin", "cam-secret-pw", "0")
			if br == nil {
				return
			}
			var vSeq, aSeq uint16 = 1, 1

			// Phase 1 (1x): pre-IDR P-frame (must be dropped before raw sink), Keyframe 1, P-frame, raw 16k audio.
			_ = sendPFrame(&serverConn, &vSeq, 9000, 0x01)
			_ = sendKeyframe(&serverConn, &vSeq, 0, 1798041600, 0x10)
			_ = sendPFrame(&serverConn, &vSeq, 4500, 0x11)
			_ = writeInterleavedFrame(serverConn, 1, makeCustomAudio(aSeq, 0))
			aSeq++

			// Wait for 2x seek request.
			req, err := readFakeRTSPRequest(br)
			if err != nil {
				return
			}
			if !strings.Contains(string(req.Body), `"scale":"2/1"`) {
				t.Errorf("expected 2/1 play, got %s", string(req.Body))
				return
			}
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "0"},
				`{"type":"response","seq":1,"params":{"error_code":0}}`)

			// Phase 2 (2x): Keyframe 2 + stray audio (must NOT reach raw sink!).
			_ = sendKeyframe(&serverConn, &vSeq, 2250, 1798049400, 0x20)
			_ = writeInterleavedFrame(serverConn, 1, makeCustomAudio(aSeq, 1024))
			aSeq++
			<-sendPhase2

			// Phase 3: emit 2 more P-frames after test attaches re-entrant self-detaching sink!
			_ = sendPFrame(&serverConn, &vSeq, 6750, 0x30)
			_ = sendPFrame(&serverConn, &vSeq, 11250, 0x31)
			<-sendPhase3
		}()
		return clientConn, nil
	}))
	defer mgr.Close()

	sink := newRecordingSink()
	sess, err := mgr.Open("cam1", sink, SessionCallbacks{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()

	raw1 := newFakePlaybackRawSink()
	sess.SetRawMediaSink(raw1)

	req1, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	if err := sess.Play(context.Background(), req1); err != nil {
		t.Fatalf("Play 1x: %v", err)
	}

	// Expect MarkDiscontinuity on connection start, 2 rebased video AUs (no pre-IDR P-frame!),
	// and exact 1024-byte raw 16k μ-law chunk.
	select {
	case <-raw1.discontCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial MarkDiscontinuity on raw sink")
	}
	au1 := <-raw1.videoCh
	au2 := <-raw1.videoCh
	rawAud := <-raw1.audioCh

	v1 := waitVideoPacket(t, sink)
	v2 := waitVideoPacket(t, sink)
	if !au1.IsKeyframe || au1.Timestamp != v1.Timestamp {
		t.Fatalf("au1 mismatch: keyframe=%v ts=%d (want ts=%d)", au1.IsKeyframe, au1.Timestamp, v1.Timestamp)
	}
	if au2.IsKeyframe || au2.Timestamp != v2.Timestamp || au2.Timestamp-au1.Timestamp != 4500 {
		t.Fatalf("au2 mismatch: keyframe=%v ts=%d delta=%d", au2.IsKeyframe, au2.Timestamp, au2.Timestamp-au1.Timestamp)
	}
	if !bytes.Equal(rawAud, wantAudioPayload) {
		t.Fatalf("raw audio mismatch: len=%d, want 1024 bytes of 0x5C", len(rawAud))
	}

	// Mid-session seek to 2x: expect MarkDiscontinuity + post-seek Keyframe 2 + ZERO audio!
	req2, _ := ParsePlayRequest(1798049400, 1798127999, "2/1", 2)
	if err := sess.Play(context.Background(), req2); err != nil {
		t.Fatalf("Play 2x: %v", err)
	}
	select {
	case <-raw1.discontCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for seek MarkDiscontinuity on raw sink")
	}
	au3 := <-raw1.videoCh
	v3 := waitVideoPacket(t, sink)
	if !au3.IsKeyframe || au3.Timestamp != v3.Timestamp || au3.Timestamp-au2.Timestamp != discontinuityStep {
		t.Fatalf("post-seek au3 mismatch: keyframe=%v ts=%d delta=%d", au3.IsKeyframe, au3.Timestamp, au3.Timestamp-au2.Timestamp)
	}

	// Hot-swap to raw2 whose PushVideo re-entrantly detaches itself via SetRawMediaSink(nil).
	raw2 := newFakePlaybackRawSink()
	raw2.onVideo = func(h265.AccessUnit) {
		sess.SetRawMediaSink(nil)
	}
	sess.SetRawMediaSink(raw2)
	close(sendPhase2)

	// Wait for both Phase 3 video packets to reach the main WebRTC sink.
	_ = waitVideoPacket(t, sink)
	_ = waitVideoPacket(t, sink)

	close(sendPhase3)
	_ = sess.Close()
	<-serverDone

	// Verify raw1 saw 3 videos, 1 audio (2x stray audio suppressed), 2 discontinuities.
	v1s, a1s, d1 := raw1.snapshot()
	if len(v1s) != 3 || len(a1s) != 1 || d1 != 2 {
		t.Fatalf("raw1 counts = (videos=%d, audios=%d, disconts=%d), want (3, 1, 2)", len(v1s), len(a1s), d1)
	}
	// Verify raw2 received exactly 1 video before re-entrantly detaching itself (second P-frame skipped).
	v2s, a2s, _ := raw2.snapshot()
	if len(v2s) != 1 || len(a2s) != 0 {
		t.Fatalf("raw2 counts = (videos=%d, audios=%d), want (1, 0)", len(v2s), len(a2s))
	}
}
