package hub

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/h265"
	"github.com/netheril96/tplink-rtc/internal/recorder"
	"github.com/netheril96/tplink-rtc/internal/rtsp"
	"github.com/pion/rtp"
)

var _ RawMediaSink = (recorder.Session)(nil)

// fakeHubOpusEncoder re-encodes 16-bit PCM back to μ-law bytes so hub tests can
// deterministically verify exact frame payloads and count encode invocations
// (proving single-encoder-per-camera fan-out).
type fakeHubOpusEncoder struct {
	encodeCalls *atomic.Int64
	failNext    *atomic.Bool
}

func (f *fakeHubOpusEncoder) Encode(pcm []int16, data []byte) (int, error) {
	if f.encodeCalls != nil {
		f.encodeCalls.Add(1)
	}
	if f.failNext != nil && f.failNext.Swap(false) {
		return 0, errors.New("fake encode error")
	}
	encoded := audio.EncodeULaw(pcm)
	n := copy(data, encoded)
	return n, nil
}

func (f *fakeHubOpusEncoder) Reset() error { return nil }

// --- Deterministic Fake Clock ---

type fakeClock struct {
	mu           sync.Mutex
	now          time.Time
	timers       []*fakeTimer
	timerCreated chan time.Duration
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:          start,
		timerCreated: make(chan time.Duration, 32),
	}
}

func (fc *fakeClock) Now() time.Time {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.now
}

func (fc *fakeClock) NewTimer(d time.Duration) clock.Timer {
	fc.mu.Lock()
	ft := &fakeTimer{
		clk:      fc,
		deadline: fc.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	if d <= 0 {
		ft.fired = true
		ft.ch <- fc.now
	} else {
		fc.timers = append(fc.timers, ft)
	}
	fc.mu.Unlock()

	select {
	case fc.timerCreated <- d:
	default:
	}
	return ft
}

func (fc *fakeClock) NewTicker(d time.Duration) clock.Ticker {
	panic("fakeClock.NewTicker not used in hub tests")
}

func (fc *fakeClock) Advance(d time.Duration) {
	fc.mu.Lock()
	fc.now = fc.now.Add(d)
	now := fc.now
	for _, ft := range fc.timers {
		if !ft.stopped && !ft.fired && !ft.deadline.After(now) {
			ft.fired = true
			select {
			case ft.ch <- now:
			default:
			}
		}
	}
	fc.mu.Unlock()
}

type fakeTimer struct {
	clk      *fakeClock
	deadline time.Time
	ch       chan time.Time
	stopped  bool
	fired    bool
}

func (ft *fakeTimer) C() <-chan time.Time { return ft.ch }

func (ft *fakeTimer) Stop() bool {
	ft.clk.mu.Lock()
	defer ft.clk.mu.Unlock()
	wasActive := !ft.stopped && !ft.fired
	ft.stopped = true
	return wasActive
}

func (ft *fakeTimer) Reset(d time.Duration) bool {
	ft.clk.mu.Lock()
	defer ft.clk.mu.Unlock()
	wasActive := !ft.stopped && !ft.fired
	ft.stopped = false
	ft.fired = false
	ft.deadline = ft.clk.now.Add(d)
	return wasActive
}

// --- Deterministic Fake RTSP Source ---

type sourceRun struct {
	handler rtsp.Handler
	ctx     context.Context
	failCh  chan error
	exited  chan struct{}
}

type fakeSourceHarness struct {
	starts    atomic.Int32
	startedCh chan *sourceRun
}

func newFakeSourceHarness() *fakeSourceHarness {
	return &fakeSourceHarness{
		startedCh: make(chan *sourceRun, 16),
	}
}

func (h *fakeSourceHarness) factory() SourceFactory {
	return func(config.CameraConfig, clock.Clock) (Source, error) {
		return h, nil
	}
}

func (h *fakeSourceHarness) Run(ctx context.Context, handler rtsp.Handler) error {
	h.starts.Add(1)
	run := &sourceRun{
		handler: handler,
		ctx:     ctx,
		failCh:  make(chan error, 1),
		exited:  make(chan struct{}),
	}
	defer close(run.exited)
	h.startedCh <- run

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-run.failCh:
		return err
	}
}

// --- Recording Media Sink ---

type recordingSink struct {
	videoCh    chan *rtp.Packet
	audioCh    chan *rtp.Packet
	blockVideo chan struct{}
	enteredBlk chan struct{}
}

func newRecordingSink(buf int) *recordingSink {
	return &recordingSink{
		videoCh: make(chan *rtp.Packet, buf),
		audioCh: make(chan *rtp.Packet, buf),
	}
}

func (s *recordingSink) WriteVideoRTP(pkt *rtp.Packet) error {
	if s.blockVideo != nil {
		if s.enteredBlk != nil {
			select {
			case s.enteredBlk <- struct{}{}:
			default:
			}
		}
		<-s.blockVideo
	}
	s.videoCh <- pkt
	return nil
}

func (s *recordingSink) WriteAudioRTP(pkt *rtp.Packet) error {
	s.audioCh <- pkt
	return nil
}

// --- Fake TalkSession ---

type fakeTalkSession struct {
	id         string
	opusCh     chan []byte
	done       chan struct{}
	closeOnce  sync.Once
	closeGate  chan struct{}
	onEvent    func(string)
	closeCalls atomic.Int32

	errMu sync.Mutex
	err   error
}

func newFakeTalkSession(id string, onEvent func(string), closeGate chan struct{}) *fakeTalkSession {
	return &fakeTalkSession{
		id:        id,
		opusCh:    make(chan []byte, 32),
		done:      make(chan struct{}),
		closeGate: closeGate,
		onEvent:   onEvent,
	}
}

func (s *fakeTalkSession) WriteOpus(payload []byte) error {
	select {
	case <-s.done:
		return errors.New("talk session closed")
	default:
	}
	s.opusCh <- bytes.Clone(payload)
	return nil
}

func (s *fakeTalkSession) Close() error {
	s.closeCalls.Add(1)
	s.closeOnce.Do(func() {
		if s.onEvent != nil {
			s.onEvent("close:" + s.id + ":start")
		}
		if s.closeGate != nil {
			<-s.closeGate
		}
		if s.onEvent != nil {
			s.onEvent("close:" + s.id + ":done")
		}
		close(s.done)
	})
	return nil
}

func (s *fakeTalkSession) Drop(err error) {
	s.errMu.Lock()
	s.err = err
	s.errMu.Unlock()
	s.closeOnce.Do(func() {
		close(s.done)
	})
}

func (s *fakeTalkSession) Done() <-chan struct{} { return s.done }

func (s *fakeTalkSession) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.err
}

// --- Sample HEVC AccessUnits ---

func makeSampleIDR(ts uint32) h265.AccessUnit {
	vps := []byte{byte(h265.NALUTypeVPS << 1), 0x01, 0xAA, 0xBB}
	sps := []byte{byte(h265.NALUTypeSPS << 1), 0x01, 0xCC, 0xDD}
	pps := []byte{byte(h265.NALUTypePPS << 1), 0x01, 0xEE, 0xFF}
	idr := []byte{byte(h265.NALUTypeIDR_W_RADL << 1), 0x01, 0x11, 0x22, 0x33, 0x44}
	return h265.AccessUnit{
		NALUs:      [][]byte{vps, sps, pps, idr},
		Timestamp:  ts,
		IsKeyframe: true,
	}
}

func makeSamplePFrame(ts uint32) h265.AccessUnit {
	trail := []byte{byte(1 << 1), 0x01, 0x55, 0x66, 0x77}
	return h265.AccessUnit{
		NALUs:      [][]byte{trail},
		Timestamp:  ts,
		IsKeyframe: false,
	}
}

func sampleCameraConfig(idleGrace time.Duration, talkEnabled, ptzEnabled bool) config.CameraConfig {
	return config.CameraConfig{
		Host:      "10.88.40.31",
		RTSPPort:  554,
		RTSPPath:  "/stream1",
		User:      "admin",
		Password:  config.NewSecretString("CamSecret!999"),
		IdleGrace: idleGrace,
		Talk: config.TalkConfig{
			Enabled:    talkEnabled,
			Port:       554,
			SampleRate: config.DefaultTalkSampleRate,
		},
		PTZ: config.PTZConfig{
			Enabled: ptzEnabled,
			Port:    2020,
		},
	}
}

func waitTimer(t *testing.T, fc *fakeClock, want time.Duration) {
	t.Helper()
	select {
	case got := <-fc.timerCreated:
		if got != want {
			t.Fatalf("timer duration = %v, want %v", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for timer(%v)", want)
	}
}

func waitSourceStart(t *testing.T, h *fakeSourceHarness) *sourceRun {
	t.Helper()
	select {
	case run := <-h.startedCh:
		return run
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RTSP source to start")
		return nil
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func TestStreamsMetadataAndValidation(t *testing.T) {
	t.Parallel()

	cam1 := config.CameraName("living_room")
	cam2 := config.CameraName("doorbell")
	cams := map[config.CameraName]config.CameraConfig{
		cam1: sampleCameraConfig(5*time.Second, true, true),
		cam2: sampleCameraConfig(0, false, false),
	}

	h := New(cams)
	defer h.Close()

	// Mutating caller map must not affect Hub.
	cams[cam1] = sampleCameraConfig(0, false, false)
	cams[config.CameraName("added")] = sampleCameraConfig(0, true, true)

	streams := h.Streams()
	if len(streams) != 2 {
		t.Fatalf("Streams len = %d, want 2", len(streams))
	}
	if !streams[cam1].PTZ || !streams[cam1].Talk {
		t.Fatalf("cam1 StreamInfo = %+v, want {PTZ:true Talk:true}", streams[cam1])
	}
	if streams[cam2].PTZ || streams[cam2].Talk {
		t.Fatalf("cam2 StreamInfo = %+v, want {PTZ:false Talk:false}", streams[cam2])
	}

	// Mutating returned Streams map must not affect Hub.
	streams[cam1] = StreamInfo{PTZ: false, Talk: false}
	if !h.Streams()[cam1].PTZ {
		t.Fatal("Streams() map was aliased")
	}

	if _, err := h.AddViewer(config.CameraName("missing"), newRecordingSink(4), nil, nil); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("unknown camera: got %v, want ErrCameraNotFound", err)
	}
	if _, err := h.AddViewer(cam1, nil, nil, nil); err == nil {
		t.Fatal("nil sink should fail")
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := h.AddViewer(cam1, newRecordingSink(4), nil, nil); !errors.Is(err, ErrHubClosed) {
		t.Fatalf("AddViewer after Close: got %v, want ErrHubClosed", err)
	}
}

func TestSharedRTSPAndPerViewerKeyframeGating(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam1")

	var factoryCalls, encodeCalls atomic.Int64
	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithOpusEncoderFactory(func() (audio.OpusEncoder, error) {
			factoryCalls.Add(1)
			return &fakeHubOpusEncoder{encodeCalls: &encodeCalls}, nil
		}),
	)
	defer h.Close()

	sink1 := newRecordingSink(32)
	vh1, err := h.AddViewer(cam, sink1, nil, nil)
	if err != nil {
		t.Fatalf("AddViewer 1: %v", err)
	}
	defer vh1.Close()

	run := waitSourceStart(t, src)

	// Pre-IDR P-frame must be dropped by Viewer 1's keyframe gate.
	run.handler.OnVideo(makeSamplePFrame(1000))
	// First IDR opens Viewer 1's gate.
	run.handler.OnVideo(makeSampleIDR(4000))

	pkt1 := <-sink1.videoCh
	if pkt1.Timestamp != 4000 {
		t.Fatalf("viewer1 first video pkt TS = %d, want 4000 (pre-IDR should have been dropped)", pkt1.Timestamp)
	}
	seq1 := pkt1.SequenceNumber

	// Viewer 2 joins mid-stream: must share RTSP (no second start) and gate independently.
	sink2 := newRecordingSink(32)
	vh2, err := h.AddViewer(cam, sink2, nil, nil)
	if err != nil {
		t.Fatalf("AddViewer 2: %v", err)
	}
	defer vh2.Close()

	if got := src.starts.Load(); got != 1 {
		t.Fatalf("source starts = %d, want 1 (shared RTSP)", got)
	}

	// Send P-frame: passes to Viewer 1 with seq1+1, dropped for Viewer 2!
	run.handler.OnVideo(makeSamplePFrame(7000))
	pkt1b := <-sink1.videoCh
	if pkt1b.Timestamp != 7000 || pkt1b.SequenceNumber != seq1+1 {
		t.Fatalf("viewer1 P-frame = (ts=%d seq=%d), want (7000, %d)", pkt1b.Timestamp, pkt1b.SequenceNumber, seq1+1)
	}

	// Send IDR: passes to Viewer 1 with seq1+2 AND opens Viewer 2's gate!
	run.handler.OnVideo(makeSampleIDR(10000))
	pkt1c := <-sink1.videoCh
	if pkt1c.Timestamp != 10000 || pkt1c.SequenceNumber != seq1+2 {
		t.Fatalf("viewer1 IDR = (ts=%d seq=%d), want (10000, %d)", pkt1c.Timestamp, pkt1c.SequenceNumber, seq1+2)
	}
	pkt2a := <-sink2.videoCh
	if pkt2a.Timestamp != 10000 {
		t.Fatalf("viewer2 first video pkt TS = %d, want 10000 (pre-IDR P-frame must be dropped)", pkt2a.Timestamp)
	}

	// Verify single-encoder-per-camera Opus fan-out and buffer isolation
	// (mutating caller slice immediately after OnAudio).
	audioChunk := bytes.Repeat([]byte{0x42}, audio.Opus16kFrameSize*2)
	run.handler.OnAudio(audioChunk)
	clear(audioChunk) // Mutate buffer immediately to prove defensive copy!

	a1 := <-sink1.audioCh
	a2 := <-sink1.audioCh
	b1 := <-sink2.audioCh
	b2 := <-sink2.audioCh
	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("opus encoder factory calls = %d, want 1 (one encoder per camera session)", got)
	}
	if got := encodeCalls.Load(); got != 2 {
		t.Fatalf("opus Encode calls = %d, want 2 (encoded once per camera, fanned out to 2 viewers)", got)
	}
	if !a1.Marker || a2.Marker || !b1.Marker || b2.Marker {
		t.Fatalf("audio markers = v1(%v,%v) v2(%v,%v), want (true,false) each", a1.Marker, a2.Marker, b1.Marker, b2.Marker)
	}
	if a1.PayloadType != audio.DefaultOpusPayloadType || b1.PayloadType != audio.DefaultOpusPayloadType {
		t.Fatalf("audio payload types = (%d,%d), want %d", a1.PayloadType, b1.PayloadType, audio.DefaultOpusPayloadType)
	}
	if a2.SequenceNumber != a1.SequenceNumber+1 || a2.Timestamp != a1.Timestamp+audio.OpusRTPClockStep {
		t.Fatalf("viewer1 audio seq/ts not monotonic: (%d,%d) -> (%d,%d)", a1.SequenceNumber, a1.Timestamp, a2.SequenceNumber, a2.Timestamp)
	}
	if b2.SequenceNumber != b1.SequenceNumber+1 || b2.Timestamp != b1.Timestamp+audio.OpusRTPClockStep {
		t.Fatalf("viewer2 audio seq/ts not monotonic: (%d,%d) -> (%d,%d)", b1.SequenceNumber, b1.Timestamp, b2.SequenceNumber, b2.Timestamp)
	}
	wantAudio := bytes.Repeat([]byte{0x42}, audio.Opus16kFrameSize)
	if !bytes.Equal(a1.Payload, wantAudio) || !bytes.Equal(a2.Payload, wantAudio) ||
		!bytes.Equal(b1.Payload, wantAudio) || !bytes.Equal(b2.Payload, wantAudio) {
		t.Fatal("audio payload was corrupted by caller buffer mutation")
	}
}

func TestSlowViewerEvictionDoesNotBlockFastViewer(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam1")

	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithViewerQueueSize(4),
	)
	defer h.Close()

	slowSink := newRecordingSink(64)
	slowSink.blockVideo = make(chan struct{})
	slowSink.enteredBlk = make(chan struct{}, 1)

	evicted := make(chan struct{}, 1)
	vhSlow, err := h.AddViewer(cam, slowSink, func() {
		evicted <- struct{}{}
	}, nil)
	if err != nil {
		t.Fatalf("AddViewer slow: %v", err)
	}
	defer func() {
		// Ensure blocked sink is released before Close waits on v.done.
		select {
		case <-slowSink.blockVideo:
		default:
			close(slowSink.blockVideo)
		}
		vhSlow.Close()
	}()

	fastSink := newRecordingSink(64)
	vhFast, err := h.AddViewer(cam, fastSink, func() {
		t.Error("fast viewer should never be evicted")
	}, nil)
	if err != nil {
		t.Fatalf("AddViewer fast: %v", err)
	}
	defer vhFast.Close()

	run := waitSourceStart(t, src)

	// Trigger slowSink to block on the first IDR.
	run.handler.OnVideo(makeSampleIDR(1000))
	waitClosed(t, slowSink.enteredBlk, "slowSink blocked in WriteVideoRTP")
	// Fast viewer received frame 1000 immediately.
	if pkt := <-fastSink.videoCh; pkt.Timestamp != 1000 {
		t.Fatalf("fast viewer first pkt TS = %d, want 1000", pkt.Timestamp)
	}

	// Push 6 more frames (exceeding queue cap 4), waiting for fastSink to consume
	// each frame so fastSink stays drained while slowSink's blocked queue fills
	// and deterministically evicts on frame 6 without stalling OnVideo or fastSink.
	for i := uint32(2); i <= 7; i++ {
		run.handler.OnVideo(makeSamplePFrame(i * 1000))
		select {
		case pkt := <-fastSink.videoCh:
			if pkt.Timestamp != i*1000 {
				t.Fatalf("fast viewer pkt TS = %d, want %d", pkt.Timestamp, i*1000)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("fast viewer stalled waiting for frame %d", i)
		}
	}

	select {
	case <-evicted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow viewer eviction callback")
	}

	// Unblock slowSink so its goroutine drains and exits cleanly.
	close(slowSink.blockVideo)
	vhSlow.Close()
}

func TestIdleGraceTimerRejoinExpiryAndZeroGrace(t *testing.T) {
	t.Parallel()

	t.Run("rejoin before grace expiry keeps RTSP alive; expiry tears down", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam1")

		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
		)
		defer h.Close()

		vh1, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer 1: %v", err)
		}
		run1 := waitSourceStart(t, src)

		// Last viewer leaves -> arms 5s grace timer, RTSP stays alive.
		vh1.Close()
		waitTimer(t, fc, 5*time.Second)

		fc.Advance(4 * time.Second)
		select {
		case <-run1.exited:
			t.Fatal("RTSP exited prematurely before grace expiry")
		default:
		}

		// Viewer 2 rejoins before 5s expiry -> cancels grace timer, reuses RTSP!
		vh2, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer 2: %v", err)
		}
		fc.Advance(10 * time.Second)
		select {
		case <-run1.exited:
			t.Fatal("RTSP exited after viewer rejoined before grace expiry")
		default:
		}
		if got := src.starts.Load(); got != 1 {
			t.Fatalf("expected 1 RTSP start across rejoin, got %d", got)
		}

		// Viewer 2 leaves -> grace timer armed again; advancing 5s cancels RTSP.
		vh2.Close()
		waitTimer(t, fc, 5*time.Second)
		fc.Advance(5 * time.Second)
		waitClosed(t, run1.exited, "RTSP teardown after grace expiry")
	})

	t.Run("idle_grace 0s tears down immediately without timer", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam0")

		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, true, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
		)
		defer h.Close()

		vh, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer: %v", err)
		}
		run := waitSourceStart(t, src)

		vh.Close()
		waitClosed(t, run.exited, "immediate RTSP teardown with idle_grace=0")

		select {
		case d := <-fc.timerCreated:
			t.Fatalf("unexpected grace timer(%v) created with idle_grace=0", d)
		default:
		}
	})

	t.Run("RTSP drop during Draining stops cleanly without reconnecting", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam_drain")

		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
		)
		defer h.Close()

		vh1, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer 1: %v", err)
		}
		run1 := waitSourceStart(t, src)

		vh1.Close()
		waitTimer(t, fc, 5*time.Second)

		// Camera drops RTSP while 0 viewers are draining.
		run1.failCh <- errors.New("eof during drain")
		waitClosed(t, run1.exited, "run1 exit")

		// Advancing clock must NOT trigger a reconnect with 0 viewers.
		fc.Advance(10 * time.Second)
		if got := src.starts.Load(); got != 1 {
			t.Fatalf("expected no reconnect while draining with 0 viewers, got %d starts", got)
		}

		// Joining a new viewer later starts RTSP #2 cleanly.
		vh2, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer 2: %v", err)
		}
		defer vh2.Close()
		_ = waitSourceStart(t, src)
		if got := src.starts.Load(); got != 2 {
			t.Fatalf("expected 2nd RTSP start for new viewer, got %d", got)
		}
	})
}

func TestRTSPReconnectBackoffAndContinuity(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam_reconn")

	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithOpusEncoderFactory(func() (audio.OpusEncoder, error) {
			return &fakeHubOpusEncoder{}, nil
		}),
		WithBackoff(500*time.Millisecond, 2*time.Second),
	)
	defer h.Close()

	sink := newRecordingSink(32)
	vh, err := h.AddViewer(cam, sink, nil, nil)
	if err != nil {
		t.Fatalf("AddViewer: %v", err)
	}
	defer vh.Close()

	// Run 1: stream video IDR + audio so gate is open and seq/ts are established.
	run1 := waitSourceStart(t, src)
	run1.handler.OnVideo(makeSampleIDR(1000))
	v1 := <-sink.videoCh
	run1.handler.OnAudio(bytes.Repeat([]byte{0x11}, audio.Opus16kFrameSize+20)) // 1 full + 20 partial tail
	a1 := <-sink.audioCh
	if !a1.Marker {
		t.Fatal("first audio pkt should have Marker=true")
	}

	// Disconnect #1 -> 500ms backoff.
	run1.failCh <- errors.New("drop 1")
	waitTimer(t, fc, 500*time.Millisecond)
	fc.Advance(500 * time.Millisecond)

	// Run 2 fails immediately -> 1s backoff.
	run2 := waitSourceStart(t, src)
	run2.failCh <- errors.New("drop 2")
	waitTimer(t, fc, 1*time.Second)
	fc.Advance(1 * time.Second)

	// Run 3 fails immediately -> 2s backoff (capped at max=2s).
	run3 := waitSourceStart(t, src)
	run3.failCh <- errors.New("drop 3")
	waitTimer(t, fc, 2*time.Second)
	fc.Advance(2 * time.Second)

	// Run 4 succeeds: verify keyframe gate re-armed AND audio discontinuity marker + monotonic seq/ts!
	run4 := waitSourceStart(t, src)
	run4.handler.OnVideo(makeSamplePFrame(2000)) // must be dropped after reconnect!
	run4.handler.OnVideo(makeSampleIDR(5000))
	v2 := <-sink.videoCh
	if v2.Timestamp != 5000 {
		t.Fatalf("post-reconnect video TS = %d, want 5000 (P-frame should be gated)", v2.Timestamp)
	}
	if v2.SequenceNumber != v1.SequenceNumber+1 {
		t.Fatalf("post-reconnect video seq = %d, want %d (contiguous)", v2.SequenceNumber, v1.SequenceNumber+1)
	}

	run4.handler.OnAudio(bytes.Repeat([]byte{0x22}, audio.Opus16kFrameSize))
	a2 := <-sink.audioCh
	if !a2.Marker {
		t.Fatal("post-reconnect audio pkt should have Marker=true after discontinuity")
	}
	if a2.SequenceNumber != a1.SequenceNumber+1 || a2.Timestamp != a1.Timestamp+audio.OpusRTPClockStep {
		t.Fatalf("post-reconnect audio seq/ts = (%d,%d), want (%d,%d)",
			a2.SequenceNumber, a2.Timestamp, a1.SequenceNumber+1, a1.Timestamp+audio.OpusRTPClockStep)
	}
	// Verify partial 20-byte tail from Run 1 was discarded on discontinuity.
	if !bytes.Equal(a2.Payload, bytes.Repeat([]byte{0x22}, audio.Opus16kFrameSize)) {
		t.Fatal("post-reconnect audio payload retained stale tail bytes from before reconnect")
	}

	// After a healthy run (>= 5s), disconnecting must reset backoff back to 500ms!
	fc.Advance(6 * time.Second)
	run4.failCh <- errors.New("drop after healthy run")
	waitTimer(t, fc, 500*time.Millisecond)
}

func TestSerializedTalkPreemptionAndOrdering(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam_talk")

	var (
		evMu      sync.Mutex
		events    []string
		closeGate = make(chan struct{})
		closeAHit = make(chan struct{}, 1)
		openCount atomic.Int32
		sessA     *fakeTalkSession
		sessB     *fakeTalkSession
	)
	record := func(e string) {
		evMu.Lock()
		events = append(events, e)
		evMu.Unlock()
		if e == "close:A:start" {
			closeAHit <- struct{}{}
		}
	}

	opener := func(_ context.Context, _ config.CameraConfig) (TalkSession, error) {
		n := openCount.Add(1)
		if n == 1 {
			record("open:A")
			sessA = newFakeTalkSession("A", record, closeGate)
			return sessA, nil
		}
		record("open:B")
		sessB = newFakeTalkSession("B", record, nil)
		return sessB, nil
	}

	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithTalkOpener(opener),
	)
	defer h.Close()

	stateA := make(chan TalkState, 8)
	stateB := make(chan TalkState, 8)

	vhA, err := h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) { stateA <- st })
	if err != nil {
		t.Fatalf("AddViewer A: %v", err)
	}
	defer vhA.Close()

	vhB, err := h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) { stateB <- st })
	if err != nil {
		t.Fatalf("AddViewer B: %v", err)
	}
	defer vhB.Close()

	// Viewer A starts talk.
	if err := vhA.StartTalk(context.Background()); err != nil {
		t.Fatalf("A StartTalk: %v", err)
	}
	if st := <-stateA; !st.Active || st.Reason != TalkReasonStarted {
		t.Fatalf("A state #1 = %+v, want started", st)
	}
	// Duplicate StartTalk on same active talker is a silent idempotent no-op.
	if err := vhA.StartTalk(context.Background()); err != nil {
		t.Fatalf("duplicate A StartTalk: %v", err)
	}
	if got := openCount.Load(); got != 1 {
		t.Fatalf("duplicate StartTalk redialed: openCount = %d", got)
	}

	// Verify Opus routes to Session A.
	vhA.WriteTalkOpus([]byte{0xAA, 0x01})
	if got := <-sessA.opusCh; !bytes.Equal(got, []byte{0xAA, 0x01}) {
		t.Fatalf("sessA opus = %x, want aa01", got)
	}

	// Viewer B preempts Viewer A concurrently; Session A's Close() is held on closeGate.
	preemptDone := make(chan error, 1)
	go func() {
		preemptDone <- vhB.StartTalk(context.Background())
	}()

	select {
	case <-closeAHit:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Session A Close() to begin")
	}

	// While Session A Close() is blocked, Viewer B's TalkOpener MUST NOT have been called yet!
	if got := openCount.Load(); got != 1 {
		t.Fatalf("TalkOpener for B started before Session A Close() finished! openCount=%d", got)
	}

	// Release Session A's Close() -> preemption completes and opens Session B.
	close(closeGate)
	if err := <-preemptDone; err != nil {
		t.Fatalf("B StartTalk preemption failed: %v", err)
	}

	if st := <-stateA; st.Active || st.Reason != TalkReasonPreempted {
		t.Fatalf("A state #2 = %+v, want preempted", st)
	}
	if st := <-stateB; !st.Active || st.Reason != TalkReasonStarted {
		t.Fatalf("B state #1 = %+v, want started", st)
	}

	// Assert exact happens-before ordering: close:A:done strictly precedes open:B!
	evMu.Lock()
	gotEvents := append([]string(nil), events...)
	evMu.Unlock()
	wantEvents := []string{"open:A", "close:A:start", "close:A:done", "open:B"}
	if len(gotEvents) != len(wantEvents) {
		t.Fatalf("events = %v, want %v", gotEvents, wantEvents)
	}
	for i := range wantEvents {
		if gotEvents[i] != wantEvents[i] {
			t.Fatalf("events[%d] = %q, want %q (full=%v)", i, gotEvents[i], wantEvents[i], gotEvents)
		}
	}

	// Viewer A's Opus is dropped after preemption; Viewer B's Opus reaches Session B.
	vhA.WriteTalkOpus([]byte{0xDE, 0xAD})
	vhB.WriteTalkOpus([]byte{0xBB, 0x02})
	if got := <-sessB.opusCh; !bytes.Equal(got, []byte{0xBB, 0x02}) {
		t.Fatalf("sessB opus = %x, want bb02", got)
	}

	// Viewer B stops talk twice (idempotent: only one stopped event and one Close).
	vhB.StopTalk()
	vhB.StopTalk()
	if st := <-stateB; st.Active || st.Reason != TalkReasonStopped {
		t.Fatalf("B state #2 = %+v, want stopped", st)
	}
	select {
	case dup := <-stateB:
		t.Fatalf("unexpected duplicate talk state after second StopTalk: %+v", dup)
	default:
	}
	if got := sessB.closeCalls.Load(); got != 1 {
		t.Fatalf("sessB close calls = %d, want 1", got)
	}
}

func TestTalkDisabledDialErrorMidTalkDropAndHubClose(t *testing.T) {
	t.Parallel()

	t.Run("talk disabled fails fast without dialing", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("no_talk")
		var openCalls atomic.Int32

		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, false, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithTalkOpener(func(context.Context, config.CameraConfig) (TalkSession, error) {
				openCalls.Add(1)
				return nil, errors.New("should not be called")
			}),
		)
		defer h.Close()

		stateCh := make(chan TalkState, 4)
		vh, err := h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) { stateCh <- st })
		if err != nil {
			t.Fatalf("AddViewer: %v", err)
		}
		defer vh.Close()

		if err := vh.StartTalk(context.Background()); !errors.Is(err, ErrTalkDisabled) {
			t.Fatalf("StartTalk on disabled camera: got %v, want ErrTalkDisabled", err)
		}
		if got := openCalls.Load(); got != 0 {
			t.Fatalf("TalkOpener called %d times on disabled camera", got)
		}
		st := <-stateCh
		if st.Active || st.Reason != TalkReasonError || st.Error == "" {
			t.Fatalf("unexpected talk state on disabled camera: %+v", st)
		}
	})

	t.Run("talk dial error emits sanitized TalkReasonError without leaking password", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam_err")
		camCfg := sampleCameraConfig(0, true, true)
		secret := camCfg.Password.Value()

		h := New(
			map[config.CameraName]config.CameraConfig{cam: camCfg},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithTalkOpener(func(context.Context, config.CameraConfig) (TalkSession, error) {
				return nil, errors.New("auth rejected for password=" + secret)
			}),
		)
		defer h.Close()

		stateCh := make(chan TalkState, 4)
		vh, err := h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) { stateCh <- st })
		if err != nil {
			t.Fatalf("AddViewer: %v", err)
		}
		defer vh.Close()

		err = vh.StartTalk(context.Background())
		if err == nil {
			t.Fatal("expected dial error")
		}
		if bytes.Contains([]byte(err.Error()), []byte(secret)) {
			t.Fatalf("password leaked in returned error: %q", err.Error())
		}
		st := <-stateCh
		if st.Active || st.Reason != TalkReasonError || bytes.Contains([]byte(st.Error), []byte(secret)) {
			t.Fatalf("unexpected or password-leaking TalkState: %+v", st)
		}
	})

	t.Run("unexpected mid-talk drop emits TalkReasonError and clears state", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam_drop")

		sess := newFakeTalkSession("drop", nil, nil)
		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, true, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithTalkOpener(func(context.Context, config.CameraConfig) (TalkSession, error) {
				return sess, nil
			}),
		)
		defer h.Close()

		stateCh := make(chan TalkState, 8)
		vh, err := h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) { stateCh <- st })
		if err != nil {
			t.Fatalf("AddViewer: %v", err)
		}
		defer vh.Close()

		if err := vh.StartTalk(context.Background()); err != nil {
			t.Fatalf("StartTalk: %v", err)
		}
		if st := <-stateCh; !st.Active || st.Reason != TalkReasonStarted {
			t.Fatalf("state #1 = %+v, want started", st)
		}

		// Simulate camera closing MULTITRANS TCP unexpectedly.
		sess.Drop(errors.New("camera reset connection"))

		select {
		case st := <-stateCh:
			if st.Active || st.Reason != TalkReasonError || st.Error != "camera reset connection" {
				t.Fatalf("state #2 = %+v, want error 'camera reset connection'", st)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for mid-talk drop TalkReasonError")
		}

		// Subsequent StopTalk must be an idempotent no-op (no duplicate stopped).
		vh.StopTalk()
		select {
		case dup := <-stateCh:
			t.Fatalf("unexpected state after drop + StopTalk: %+v", dup)
		default:
		}
	})

	t.Run("Hub.Close cancels active RTSP, talk session, and in-flight talk dial cleanly", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam1 := config.CameraName("cam_active_talk")
		cam2 := config.CameraName("cam_dialing_talk")

		cfg1 := sampleCameraConfig(5*time.Second, true, true)
		cfg1.Host = "10.0.0.1"
		cfg2 := sampleCameraConfig(5*time.Second, true, true)
		cfg2.Host = "10.0.0.2"

		activeSess := newFakeTalkSession("active", nil, nil)
		dialEntered := make(chan struct{}, 1)

		h := New(
			map[config.CameraName]config.CameraConfig{
				cam1: cfg1,
				cam2: cfg2,
			},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithTalkOpener(func(ctx context.Context, cam config.CameraConfig) (TalkSession, error) {
				if cam.Host == "10.0.0.1" {
					return activeSess, nil
				}
				dialEntered <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			}),
		)

		vh1, err := h.AddViewer(cam1, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer cam1: %v", err)
		}
		vh2, err := h.AddViewer(cam2, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer cam2: %v", err)
		}

		run1 := waitSourceStart(t, src)
		run2 := waitSourceStart(t, src)

		if err := vh1.StartTalk(context.Background()); err != nil {
			t.Fatalf("cam1 StartTalk: %v", err)
		}

		dialErrCh := make(chan error, 1)
		go func() {
			dialErrCh <- vh2.StartTalk(context.Background())
		}()
		select {
		case <-dialEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("cam2 StartTalk did not enter TalkOpener")
		}

		// Hub.Close must cancel both RTSP runs, close activeSess, and abort cam2's dial.
		if err := h.Close(); err != nil {
			t.Fatalf("Hub.Close: %v", err)
		}
		waitClosed(t, run1.exited, "cam1 RTSP exit")
		waitClosed(t, run2.exited, "cam2 RTSP exit")
		waitClosed(t, activeSess.Done(), "cam1 active talk close")

		select {
		case err := <-dialErrCh:
			if err == nil {
				t.Fatal("expected cam2 in-flight dial to fail on Hub.Close")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cam2 in-flight dial did not abort on Hub.Close")
		}

		// Closing viewer handles after Hub.Close must be safe no-ops.
		vh1.Close()
		vh2.Close()
	})

	t.Run("nested unwrapped secret error is redacted while preserving context sentinel", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam_nested_secret")
		camCfg := sampleCameraConfig(0, true, true)
		secret := camCfg.Password.Value()

		h := New(
			map[config.CameraName]config.CameraConfig{cam: camCfg},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithTalkOpener(func(context.Context, config.CameraConfig) (TalkSession, error) {
				return nil, &opaqueTalkWrapperErr{
					msg:   "dial failed",
					inner: errors.Join(context.DeadlineExceeded, errors.New("pw="+secret)),
				}
			}),
		)
		defer h.Close()

		stateCh := make(chan TalkState, 4)
		vh, err := h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) { stateCh <- st })
		if err != nil {
			t.Fatalf("AddViewer: %v", err)
		}
		defer vh.Close()

		err = vh.StartTalk(context.Background())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded via errors.Is, got %v", err)
		}
		if errorChainContainsSecret(err, secret) {
			t.Fatalf("password leaked in error unwrap chain: %v", err)
		}
		st := <-stateCh
		if st.Active || st.Reason != TalkReasonError || bytes.Contains([]byte(st.Error), []byte(secret)) {
			t.Fatalf("unexpected TalkState: %+v", st)
		}
	})
}

type opaqueTalkWrapperErr struct {
	msg   string
	inner error
}

func (e *opaqueTalkWrapperErr) Error() string { return e.msg }
func (e *opaqueTalkWrapperErr) Unwrap() error { return e.inner }

func TestReentrantCallbacksNoDeadlock(t *testing.T) {
	t.Parallel()

	t.Run("re-entrant StopTalk and Close from onTalkState(Preempted)", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam_reent_preempt")

		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithTalkOpener(func(context.Context, config.CameraConfig) (TalkSession, error) {
				return newFakeTalkSession("sess", nil, nil), nil
			}),
		)
		defer h.Close()

		preemptHandled := make(chan struct{})
		var vhA *ViewerHandle
		var err error
		vhA, err = h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) {
			if st.Reason == TalkReasonPreempted {
				// Re-entering StopTalk and Close synchronously from onTalkState MUST NOT deadlock.
				vhA.StopTalk()
				vhA.Close()
				close(preemptHandled)
			}
		})
		if err != nil {
			t.Fatalf("AddViewer A: %v", err)
		}
		defer vhA.Close()

		vhB, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
		if err != nil {
			t.Fatalf("AddViewer B: %v", err)
		}
		defer vhB.Close()

		if err := vhA.StartTalk(context.Background()); err != nil {
			t.Fatalf("A StartTalk: %v", err)
		}
		if err := vhB.StartTalk(context.Background()); err != nil {
			t.Fatalf("B StartTalk: %v", err)
		}

		waitClosed(t, preemptHandled, "re-entrant StopTalk/Close from onTalkState(Preempted)")
	})

	t.Run("re-entrant StopTalk from onTalkState(Started)", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam_reent_started")

		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithTalkOpener(func(context.Context, config.CameraConfig) (TalkSession, error) {
				return newFakeTalkSession("sess", nil, nil), nil
			}),
		)
		defer h.Close()

		stoppedCh := make(chan struct{})
		var vh *ViewerHandle
		var err error
		vh, err = h.AddViewer(cam, newRecordingSink(8), nil, func(st TalkState) {
			switch st.Reason {
			case TalkReasonStarted:
				vh.StopTalk()
			case TalkReasonStopped:
				close(stoppedCh)
			}
		})
		if err != nil {
			t.Fatalf("AddViewer: %v", err)
		}
		defer vh.Close()

		if err := vh.StartTalk(context.Background()); err != nil {
			t.Fatalf("StartTalk: %v", err)
		}
		waitClosed(t, stoppedCh, "re-entrant StopTalk from onTalkState(Started)")
	})

	t.Run("re-entrant Close from onSlowEvict", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Unix(1_700_000_000, 0))
		src := newFakeSourceHarness()
		cam := config.CameraName("cam_reent_evict")

		h := New(
			map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, true, true)},
			WithClock(fc),
			WithSourceFactory(src.factory()),
			WithViewerQueueSize(2),
		)
		defer h.Close()

		sink := newRecordingSink(16)
		sink.blockVideo = make(chan struct{})
		sink.enteredBlk = make(chan struct{}, 1)

		evictDone := make(chan struct{})
		var vh *ViewerHandle
		var err error
		vh, err = h.AddViewer(cam, sink, func() {
			close(sink.blockVideo)
			vh.Close()
			close(evictDone)
		}, nil)
		if err != nil {
			t.Fatalf("AddViewer: %v", err)
		}

		run := waitSourceStart(t, src)
		run.handler.OnVideo(makeSampleIDR(1000))
		waitClosed(t, sink.enteredBlk, "sink blocked")
		for i := uint32(2); i <= 5; i++ {
			run.handler.OnVideo(makeSamplePFrame(i * 1000))
		}
		waitClosed(t, evictDone, "re-entrant Close from onSlowEvict")
	})
}

func TestSlowEvictedActiveTalkerReleasesTalkSession(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam_evict_talker")

	sess := newFakeTalkSession("evicted-talker", nil, nil)
	var openCalls atomic.Int32
	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithViewerQueueSize(2),
		WithTalkOpener(func(context.Context, config.CameraConfig) (TalkSession, error) {
			openCalls.Add(1)
			return sess, nil
		}),
	)
	defer h.Close()

	slowSink := newRecordingSink(16)
	slowSink.blockVideo = make(chan struct{})
	slowSink.enteredBlk = make(chan struct{}, 1)

	stateCh := make(chan TalkState, 8)
	// Deliberately pass onSlowEvict == nil to prove hub still releases activeTalker!
	vh, err := h.AddViewer(cam, slowSink, nil, func(st TalkState) { stateCh <- st })
	if err != nil {
		t.Fatalf("AddViewer: %v", err)
	}

	run := waitSourceStart(t, src)

	if err := vh.StartTalk(context.Background()); err != nil {
		t.Fatalf("StartTalk: %v", err)
	}
	if st := <-stateCh; !st.Active || st.Reason != TalkReasonStarted {
		t.Fatalf("state #1 = %+v, want started", st)
	}

	// Block viewer on first IDR and overflow queue cap=2 to trigger slow eviction.
	run.handler.OnVideo(makeSampleIDR(1000))
	waitClosed(t, slowSink.enteredBlk, "slowSink blocked")
	for i := uint32(2); i <= 5; i++ {
		run.handler.OnVideo(makeSamplePFrame(i * 1000))
	}

	// Active talk session MUST be closed automatically even with onSlowEvict == nil!
	waitClosed(t, sess.Done(), "active talk session closed on slow eviction")
	select {
	case st := <-stateCh:
		if st.Active || st.Reason != TalkReasonStopped {
			t.Fatalf("state #2 = %+v, want stopped", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TalkReasonStopped after slow eviction")
	}

	// Subsequent StartTalk on the evicted handle MUST fail with ErrViewerClosed without dialing.
	if err := vh.StartTalk(context.Background()); !errors.Is(err, ErrViewerClosed) {
		t.Fatalf("StartTalk after slow eviction: got %v, want ErrViewerClosed", err)
	}
	if got := openCalls.Load(); got != 1 {
		t.Fatalf("expected no redial after eviction, openCalls = %d", got)
	}

	// Unblocking slowSink must let v.run exit immediately without writing the queued P-frames.
	close(slowSink.blockVideo)
	vh.Close()
	if got := len(slowSink.videoCh); got != 1 {
		t.Fatalf("expected evicted viewer to stop draining after in-flight frame (got %d frames, want 1)", got)
	}
}

func TestNoReconnectWhenLastViewerLeavesDuringBackoff(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam_backoff_leave")

	// IdleGrace (5s) > Backoff (500ms).
	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithBackoff(500*time.Millisecond, 5*time.Second),
	)
	defer h.Close()

	vh, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
	if err != nil {
		t.Fatalf("AddViewer: %v", err)
	}
	run1 := waitSourceStart(t, src)

	// RTSP #1 fails -> hub arms 500ms backoff timer.
	run1.failCh <- errors.New("camera offline")
	waitTimer(t, fc, 500*time.Millisecond)

	// Last viewer leaves DURING backoff -> hub enters Draining and arms 5s grace timer.
	vh.Close()
	waitTimer(t, fc, 5*time.Second)

	// Advance 500ms so backoff wakes up while 0 viewers remain -> MUST NOT dial RTSP #2!
	fc.Advance(500 * time.Millisecond)
	fc.Advance(10 * time.Second)
	if got := src.starts.Load(); got != 1 {
		t.Fatalf("RTSP redialed after last viewer left during backoff: starts = %d, want 1", got)
	}

	// When a new viewer joins later, RTSP #2 starts cleanly.
	vh2, err := h.AddViewer(cam, newRecordingSink(8), nil, nil)
	if err != nil {
		t.Fatalf("AddViewer 2: %v", err)
	}
	defer vh2.Close()
	_ = waitSourceStart(t, src)
	if got := src.starts.Load(); got != 2 {
		t.Fatalf("expected 2nd RTSP start on rejoin, got %d", got)
	}
}

func TestHubConcurrentStressRace(t *testing.T) {
	t.Parallel()

	src := newFakeSourceHarness()
	cam := config.CameraName("cam_stress")

	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, true, true)},
		WithSourceFactory(src.factory()),
		WithTalkOpener(func(ctx context.Context, _ config.CameraConfig) (TalkSession, error) {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return newFakeTalkSession("stress", nil, nil), nil
		}),
	)

	// Background feeder pushing video/audio frames into whichever RTSP run is active.
	stopFeed := make(chan struct{})
	var feedWG sync.WaitGroup
	feedWG.Add(1)
	go func() {
		defer feedWG.Done()
		var ts uint32 = 1000
		for {
			select {
			case <-stopFeed:
				return
			case run := <-src.startedCh:
				for range 6 {
					run.handler.OnVideo(makeSampleIDR(ts))
					run.handler.OnAudio(bytes.Repeat([]byte{0x33}, audio.Opus16kFrameSize))
					ts += 3000
				}
			}
		}
	}()

	const workers = 8
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 10 {
				sink := newRecordingSink(256)
				stopDrain := make(chan struct{})
				doneDrain := make(chan struct{})
				go func() {
					defer close(doneDrain)
					for {
						select {
						case <-sink.videoCh:
						case <-sink.audioCh:
						case <-stopDrain:
							return
						}
					}
				}()

				var vhPtr atomic.Pointer[ViewerHandle]
				vh, err := h.AddViewer(cam, sink, nil, func(st TalkState) {
					if st.Reason == TalkReasonPreempted && iter%3 == 0 {
						if cur := vhPtr.Load(); cur != nil {
							cur.StopTalk()
						}
					}
				})
				if err != nil {
					close(stopDrain)
					<-doneDrain
					continue
				}
				vhPtr.Store(vh)

				if (id+iter)%2 == 0 {
					_ = vh.StartTalk(context.Background())
					vh.WriteTalkOpus([]byte{0xF8, byte(id), byte(iter)})
				}
				if (id+iter)%3 == 0 {
					vh.StopTalk()
				}
				vh.Close()
				close(stopDrain)
				<-doneDrain
			}
		}(i)
	}

	wg.Wait()
	close(stopFeed)
	if err := h.Close(); err != nil {
		t.Fatalf("Hub.Close: %v", err)
	}
	feedWG.Wait()
}

type fakeRawMediaSink struct {
	mu       sync.Mutex
	videos   []h265.AccessUnit
	audios   [][]byte
	disconts int

	videoCh   chan h265.AccessUnit
	audioCh   chan []byte
	discontCh chan struct{}

	onVideo func(au h265.AccessUnit)
	onAudio func(ulaw16k []byte)
}

func newFakeRawMediaSink() *fakeRawMediaSink {
	return &fakeRawMediaSink{
		videoCh:   make(chan h265.AccessUnit, 64),
		audioCh:   make(chan []byte, 64),
		discontCh: make(chan struct{}, 16),
	}
}

func (s *fakeRawMediaSink) PushVideo(au h265.AccessUnit) {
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

func (s *fakeRawMediaSink) PushAudio(ulaw16k []byte) {
	s.mu.Lock()
	// Store directly without cloning to verify Hub cloned away from caller buffer.
	s.audios = append(s.audios, ulaw16k)
	fn := s.onAudio
	s.mu.Unlock()
	if fn != nil {
		fn(ulaw16k)
	}
	select {
	case s.audioCh <- ulaw16k:
	default:
	}
}

func (s *fakeRawMediaSink) MarkDiscontinuity() {
	s.mu.Lock()
	s.disconts++
	s.mu.Unlock()
	select {
	case s.discontCh <- struct{}{}:
	default:
	}
}

func (s *fakeRawMediaSink) counts() (videos, audios, disconts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.videos), len(s.audios), s.disconts
}

func TestHubAddRecorderValidation(t *testing.T) {
	t.Parallel()

	cam := config.CameraName("cam1")
	h := New(map[config.CameraName]config.CameraConfig{
		cam: sampleCameraConfig(5*time.Second, true, true),
	})

	if _, err := h.AddRecorder(cam, nil); err == nil {
		t.Fatal("AddRecorder(cam, nil) succeeded, want error")
	}
	if _, err := h.AddRecorder("unknown", newFakeRawMediaSink()); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("AddRecorder(unknown) err = %v, want ErrCameraNotFound", err)
	}
	var nilHandle *RecorderHandle
	nilHandle.Close() // must not panic

	if err := h.Close(); err != nil {
		t.Fatalf("Hub.Close: %v", err)
	}
	if _, err := h.AddRecorder(cam, newFakeRawMediaSink()); !errors.Is(err, ErrHubClosed) {
		t.Fatalf("AddRecorder after Close err = %v, want ErrHubClosed", err)
	}
}

func TestHubRecorderLifecycleRefcountingAndRawTap(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam1")

	var opusEncodes atomic.Int64
	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(5*time.Second, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithOpusEncoderFactory(func() (audio.OpusEncoder, error) {
			return &fakeHubOpusEncoder{encodeCalls: &opusEncodes}, nil
		}),
	)
	defer h.Close()

	// 1. Recorder alone starts RTSP on-demand and receives raw H265 + raw 16k μ-law.
	rec1 := newFakeRawMediaSink()
	rh1, err := h.AddRecorder(cam, rec1)
	if err != nil {
		t.Fatalf("AddRecorder 1: %v", err)
	}
	run1 := waitSourceStart(t, src)
	if got := src.starts.Load(); got != 1 {
		t.Fatalf("source starts = %d, want 1", got)
	}

	// Send raw 16 kHz μ-law chunk smaller than 1 Opus frame (100 bytes) + mutate caller slice:
	// recorder receives raw 100 bytes immediately without Opus framing/transcoding!
	rawAudio := bytes.Repeat([]byte{0x5A}, 100)
	wantRawAudio := bytes.Clone(rawAudio)
	run1.handler.OnVideo(makeSampleIDR(1000))
	run1.handler.OnAudio(rawAudio)
	clear(rawAudio)

	gotAU := <-rec1.videoCh
	if !gotAU.IsKeyframe || gotAU.Timestamp != 1000 {
		t.Fatalf("recorder got unexpected AU: keyframe=%v ts=%d", gotAU.IsKeyframe, gotAU.Timestamp)
	}
	gotAud := <-rec1.audioCh
	if !bytes.Equal(gotAud, wantRawAudio) {
		t.Fatalf("recorder raw audio mismatch: got len=%d, want 100 bytes of 0x5A", len(gotAud))
	}

	// Closing last recorder (idempotent) triggers 5s idle grace, then cancels RTSP.
	rh1.Close()
	rh1.Close()
	waitTimer(t, fc, 5*time.Second)
	fc.Advance(5 * time.Second)
	select {
	case <-run1.exited:
	case <-time.After(2 * time.Second):
		t.Fatal("RTSP was not cancelled after last recorder closed and idle grace expired")
	}

	// 2. Viewer starts RTSP, leaves (entering rtspDraining), then recorder joins
	// before grace expires -> must cancel drain and share the same RTSP run!
	sink := newRecordingSink(32)
	vh, err := h.AddViewer(cam, sink, nil, nil)
	if err != nil {
		t.Fatalf("AddViewer: %v", err)
	}
	run2 := waitSourceStart(t, src)
	if got := src.starts.Load(); got != 2 {
		t.Fatalf("source starts = %d, want 2", got)
	}
	vh.Close()
	waitTimer(t, fc, 5*time.Second)

	rec2 := newFakeRawMediaSink()
	rh2, err := h.AddRecorder(cam, rec2)
	if err != nil {
		t.Fatalf("AddRecorder during drain: %v", err)
	}

	// Advancing clock past original 5s grace must NOT cancel run2 because rec2 is active.
	fc.Advance(6 * time.Second)
	select {
	case <-run2.ctx.Done():
		t.Fatal("RTSP cancelled despite recorder joining during idle grace")
	default:
	}

	// 3. Viewer joins alongside active recorder -> shares run2 (starts stays 2).
	sink2 := newRecordingSink(32)
	vh2, err := h.AddViewer(cam, sink2, nil, nil)
	if err != nil {
		t.Fatalf("AddViewer alongside recorder: %v", err)
	}
	if got := src.starts.Load(); got != 2 {
		t.Fatalf("source starts = %d, want 2 (shared with recorder)", got)
	}

	fullAudio := bytes.Repeat([]byte{0x6B}, audio.Opus16kFrameSize)
	run2.handler.OnAudio(fullAudio)
	gotRecAud := <-rec2.audioCh
	gotViewAud := <-sink2.audioCh
	if !bytes.Equal(gotRecAud, fullAudio) {
		t.Fatal("recorder did not receive exact raw 16k μ-law alongside viewer")
	}
	if gotViewAud.PayloadType != audio.DefaultOpusPayloadType {
		t.Fatalf("viewer audio PT = %d, want %d", gotViewAud.PayloadType, audio.DefaultOpusPayloadType)
	}

	// Viewer leaves -> RTSP MUST stay alive because rec2 is still active!
	vh2.Close()
	fc.Advance(10 * time.Second)
	select {
	case <-run2.ctx.Done():
		t.Fatal("RTSP cancelled while recorder was still active after viewer left")
	default:
	}

	// Recorder leaves -> grace timer starts -> RTSP cancels after 5s!
	rh2.Close()
	waitTimer(t, fc, 5*time.Second)
	fc.Advance(5 * time.Second)
	select {
	case <-run2.exited:
	case <-time.After(2 * time.Second):
		t.Fatal("RTSP did not cancel after both viewer and recorder left")
	}
}

func TestHubRecorderDiscontinuityAndReentrantClose(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Unix(1_700_000_000, 0))
	src := newFakeSourceHarness()
	cam := config.CameraName("cam1")

	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, true, true)},
		WithClock(fc),
		WithSourceFactory(src.factory()),
		WithBackoff(500*time.Millisecond, 1*time.Second),
	)
	defer h.Close()

	rec := newFakeRawMediaSink()
	rh, err := h.AddRecorder(cam, rec)
	if err != nil {
		t.Fatalf("AddRecorder: %v", err)
	}
	defer rh.Close()

	// Trigger reconnect and assert MarkDiscontinuity is delivered to recorder.
	run1 := waitSourceStart(t, src)
	run1.failCh <- errors.New("upstream drop")
	select {
	case <-rec.discontCh:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder did not receive MarkDiscontinuity on RTSP reconnect")
	}

	waitTimer(t, fc, 500*time.Millisecond)
	fc.Advance(500 * time.Millisecond)
	run2 := waitSourceStart(t, src)

	// Re-entrant RecorderHandle.Close() from inside PushVideo must NOT deadlock.
	var videoSelfHandle atomic.Pointer[RecorderHandle]
	videoSelfSink := newFakeRawMediaSink()
	videoSelfSink.onVideo = func(h265.AccessUnit) {
		videoSelfHandle.Load().Close()
	}
	rhVid, err := h.AddRecorder(cam, videoSelfSink)
	if err != nil {
		t.Fatalf("AddRecorder videoSelf: %v", err)
	}
	videoSelfHandle.Store(rhVid)

	// Re-entrant RecorderHandle.Close() from inside PushAudio must NOT deadlock.
	var audioSelfHandle atomic.Pointer[RecorderHandle]
	audioSelfSink := newFakeRawMediaSink()
	audioSelfSink.onAudio = func([]byte) {
		audioSelfHandle.Load().Close()
	}
	rhAud, err := h.AddRecorder(cam, audioSelfSink)
	if err != nil {
		t.Fatalf("AddRecorder audioSelf: %v", err)
	}
	audioSelfHandle.Store(rhAud)

	run2.handler.OnVideo(makeSampleIDR(1000))
	run2.handler.OnVideo(makeSampleIDR(4000)) // must not be delivered to closed videoSelfSink
	run2.handler.OnAudio(bytes.Repeat([]byte{0x12}, 64))
	run2.handler.OnAudio(bytes.Repeat([]byte{0x34}, 64)) // must not be delivered to closed audioSelfSink

	if vCount, _, _ := videoSelfSink.counts(); vCount != 1 {
		t.Fatalf("videoSelfSink received %d videos after re-entrant Close, want 1", vCount)
	}
	if _, aCount, _ := audioSelfSink.counts(); aCount != 1 {
		t.Fatalf("audioSelfSink received %d audios after re-entrant Close, want 1", aCount)
	}
}

func TestHubConcurrentViewerAndRecorderStress(t *testing.T) {
	t.Parallel()

	src := newFakeSourceHarness()
	cam := config.CameraName("cam_rec_stress")

	h := New(
		map[config.CameraName]config.CameraConfig{cam: sampleCameraConfig(0, true, true)},
		WithSourceFactory(src.factory()),
		WithOpusEncoderFactory(func() (audio.OpusEncoder, error) {
			return &fakeHubOpusEncoder{}, nil
		}),
	)

	stopFeed := make(chan struct{})
	var feedWG sync.WaitGroup
	feedWG.Add(1)
	go func() {
		defer feedWG.Done()
		var ts uint32 = 1000
		for {
			select {
			case <-stopFeed:
				return
			case run := <-src.startedCh:
				for range 8 {
					run.handler.OnVideo(makeSampleIDR(ts))
					run.handler.OnAudio(bytes.Repeat([]byte{0x44}, audio.Opus16kFrameSize))
					ts += 3000
				}
			}
		}
	}()

	const workers = 8
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 15 {
				if (id+iter)%2 == 0 {
					sink := newFakeRawMediaSink()
					rh, err := h.AddRecorder(cam, sink)
					if err == nil {
						rh.Close()
					}
				} else {
					sink := newRecordingSink(64)
					vh, err := h.AddViewer(cam, sink, nil, nil)
					if err == nil {
						vh.Close()
					}
				}
			}
		}(i)
	}

	wg.Wait()
	close(stopFeed)
	if err := h.Close(); err != nil {
		t.Fatalf("Hub.Close: %v", err)
	}
	feedWG.Wait()
}
