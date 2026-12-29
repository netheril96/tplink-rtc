package recorder

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/h265"
)

// --- Deterministic Fake Clock (Timer + Ticker) ---

type fakeClock struct {
	mu            sync.Mutex
	now           time.Time
	timers        []*fakeTimer
	tickers       []*fakeTicker
	timerCreated  chan time.Duration
	tickerCreated chan time.Duration
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{
		now:           start,
		timerCreated:  make(chan time.Duration, 32),
		tickerCreated: make(chan time.Duration, 8),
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
	fc.mu.Lock()
	tk := &fakeTicker{
		clk:      fc,
		interval: d,
		next:     fc.now.Add(d),
		ch:       make(chan time.Time, 1),
	}
	fc.tickers = append(fc.tickers, tk)
	fc.mu.Unlock()

	select {
	case fc.tickerCreated <- d:
	default:
	}
	return tk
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
	for _, tk := range fc.tickers {
		if !tk.stopped && !tk.next.After(now) {
			for !tk.next.After(now) {
				tk.next = tk.next.Add(tk.interval)
			}
			select {
			case tk.ch <- now:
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
	if d <= 0 {
		ft.fired = true
		select {
		case ft.ch <- ft.clk.now:
		default:
		}
	}
	return wasActive
}

type fakeTicker struct {
	clk      *fakeClock
	interval time.Duration
	next     time.Time
	ch       chan time.Time
	stopped  bool
}

func (tk *fakeTicker) C() <-chan time.Time { return tk.ch }

func (tk *fakeTicker) Stop() {
	tk.clk.mu.Lock()
	defer tk.clk.mu.Unlock()
	tk.stopped = true
}

func (tk *fakeTicker) Reset(d time.Duration) {
	tk.clk.mu.Lock()
	defer tk.clk.mu.Unlock()
	tk.interval = d
	tk.stopped = false
	tk.next = tk.clk.now.Add(d)
}

// --- Fake FFmpeg Runner / Process ---

type fakeFFmpegRunner struct {
	checkErr   error
	startCalls atomic.Int32
	onStart    func(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error)
}

func (r *fakeFFmpegRunner) Check() error {
	return r.checkErr
}

func (r *fakeFFmpegRunner) Start(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error) {
	r.startCalls.Add(1)
	if r.onStart != nil {
		return r.onStart(ctx, mode, partPath)
	}
	return newMemoryFFmpegProcess(partPath, []byte("fake-mp4-output"), nil), nil
}

type memoryFFmpegProcess struct {
	partPath  string
	output    []byte
	waitErr   error
	stderr    string
	mu        sync.Mutex
	written   bytes.Buffer
	closedCh  chan struct{}
	closeOnce sync.Once
}

func newMemoryFFmpegProcess(partPath string, output []byte, waitErr error) *memoryFFmpegProcess {
	return &memoryFFmpegProcess{
		partPath: partPath,
		output:   output,
		waitErr:  waitErr,
		closedCh: make(chan struct{}),
	}
}

func (p *memoryFFmpegProcess) Stdin() io.WriteCloser { return &memoryStdin{proc: p} }

func (p *memoryFFmpegProcess) Wait() error {
	<-p.closedCh
	if p.output != nil {
		_ = os.WriteFile(p.partPath, p.output, 0o600)
	}
	return p.waitErr
}

func (p *memoryFFmpegProcess) StderrTail() string { return p.stderr }

func (p *memoryFFmpegProcess) WrittenBytes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return bytes.Clone(p.written.Bytes())
}

type memoryStdin struct {
	proc *memoryFFmpegProcess
}

func (s *memoryStdin) Write(b []byte) (int, error) {
	s.proc.mu.Lock()
	defer s.proc.mu.Unlock()
	return s.proc.written.Write(b)
}

func (s *memoryStdin) Close() error {
	s.proc.closeOnce.Do(func() { close(s.proc.closedCh) })
	return nil
}

// --- Test Helpers ---

func makeTestKeyframe(ps h265.ParameterSets, ts uint32, payloadSeed byte) h265.AccessUnit {
	idr := []byte{h265.NALUTypeIDR_W_RADL << 1, 0x01, payloadSeed, payloadSeed + 1, payloadSeed + 2}
	return h265.AccessUnit{
		NALUs:         [][]byte{ps.VPS, ps.SPS, ps.PPS, idr},
		ParameterSets: ps.Clone(),
		Timestamp:     ts,
		IsKeyframe:    true,
	}
}

func makeTestPFrame(ts uint32, payloadSeed byte) h265.AccessUnit {
	p := []byte{h265.NALUTypePFrame << 1, 0x01, payloadSeed, payloadSeed + 1}
	return h265.AccessUnit{
		NALUs:      [][]byte{p},
		Timestamp:  ts,
		IsKeyframe: false,
	}
}

func waitForState(t *testing.T, ch <-chan StatusUpdate, want State) StatusUpdate {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u := <-ch:
			if u.State == want {
				return u
			}
		case <-deadline:
			t.Fatalf("timed out waiting for state %q", want)
		}
	}
}

// --- Unit Tests ---

func TestParseID(t *testing.T) {
	t.Parallel()

	valid := "0123456789abcdef0123456789abcdef"
	got, err := ParseID(valid)
	if err != nil || string(got) != valid {
		t.Fatalf("ParseID(%q) = (%q, %v), want valid", valid, got, err)
	}

	for _, bad := range []string{
		"",
		"0123456789abcdef",
		"0123456789abcdef0123456789abcdef0",
		"0123456789ABCDEF0123456789abcdef", // uppercase rejected
		"../0123456789abcdef0123456789ab",
		"0123456789abcdef0123456789abcdeg", // non-hex 'g'
		"0123456789abcdef 123456789abcdef",
	} {
		if _, err := ParseID(bad); !errors.Is(err, ErrInvalidID) {
			t.Fatalf("ParseID(%q) err = %v, want ErrInvalidID", bad, err)
		}
	}
}

func TestParseModeAndBuildFFmpegArgs(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw      string
		wantMode Mode
		wantMIME string
		wantExt  string
	}{
		{"", ModeBoth, "video/mp4", ".mp4"},
		{"both", ModeBoth, "video/mp4", ".mp4"},
		{"video_only", ModeVideoOnly, "video/mp4", ".mp4"},
		{"audio_only", ModeAudioOnly, "audio/aac", ".aac"},
	} {
		m, err := ParseMode(tc.raw)
		if err != nil {
			t.Fatalf("ParseMode(%q) failed: %v", tc.raw, err)
		}
		if m != tc.wantMode || !m.Valid() || m.ContentType() != tc.wantMIME || m.FileExt() != tc.wantExt {
			t.Fatalf("ParseMode(%q) = %q (%s, %s)", tc.raw, m, m.ContentType(), m.FileExt())
		}
		args, err := BuildFFmpegArgs(m, "/tmp/test.part")
		if err != nil || len(args) == 0 {
			t.Fatalf("BuildFFmpegArgs(%q) = (%v, %v)", m, args, err)
		}
		if args[len(args)-1] != "/tmp/test.part" {
			t.Fatalf("BuildFFmpegArgs(%q) last arg = %q, want /tmp/test.part", m, args[len(args)-1])
		}
	}

	for _, bad := range []string{"video", "audio", "BOTH", "mp4", "both "} {
		if _, err := ParseMode(bad); !errors.Is(err, ErrInvalidMode) {
			t.Fatalf("ParseMode(%q) err = %v, want ErrInvalidMode", bad, err)
		}
	}
	if _, err := BuildFFmpegArgs(Mode("bogus"), "/tmp/x"); !errors.Is(err, ErrInvalidMode) {
		t.Fatalf("BuildFFmpegArgs(bogus) err = %v, want ErrInvalidMode", err)
	}
}

func TestComputeAutoSweepInterval(t *testing.T) {
	t.Parallel()

	if got := computeAutoSweepInterval(30 * time.Minute); got != time.Minute {
		t.Fatalf("30m -> %v, want 1m", got)
	}
	if got := computeAutoSweepInterval(10 * time.Second); got != 5*time.Second {
		t.Fatalf("10s -> %v, want 5s", got)
	}
	if got := computeAutoSweepInterval(500 * time.Millisecond); got != time.Second {
		t.Fatalf("500ms -> %v, want 1s floor", got)
	}
}

func TestFormatContentDisposition(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		filename string
		want     string
	}{
		{
			name:     "plain ASCII mp4",
			filename: "front_live_20260401_120000.mp4",
			want:     `attachment; filename="front_live_20260401_120000.mp4"; filename*=UTF-8''front_live_20260401_120000.mp4`,
		},
		{
			name:     "ASCII with spaces",
			filename: "Front Door_live_20260401_120000.mp4",
			want:     `attachment; filename="Front_Door_live_20260401_120000.mp4"; filename*=UTF-8''Front%20Door_live_20260401_120000.mp4`,
		},
		{
			name:     "Chinese camera mp4 preserves suffix and defaults stem",
			filename: "厨房_live_20260401_120000.mp4",
			want:     `attachment; filename="recording_live_20260401_120000.mp4"; filename*=UTF-8''%E5%8E%A8%E6%88%BF_live_20260401_120000.mp4`,
		},
		{
			name:     "Chinese camera aac preserves extension",
			filename: "厨房_playback_20260401_120000.aac",
			want:     `attachment; filename="recording_playback_20260401_120000.aac"; filename*=UTF-8''%E5%8E%A8%E6%88%BF_playback_20260401_120000.aac`,
		},
		{
			name:     "pure Chinese stem defaults to recording.mp4",
			filename: "厨房.mp4",
			want:     `attachment; filename="recording.mp4"; filename*=UTF-8''%E5%8E%A8%E6%88%BF.mp4`,
		},
		{
			name:     "quotes slashes and CRLF injection stripped",
			filename: "cam\"1/2\\3\r\nX-Inject: yes.mp4",
			want:     `attachment; filename="cam_1_2_3X-Inject_yes.mp4"; filename*=UTF-8''cam_1_2_3X-Inject%3A%20yes.mp4`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FormatContentDisposition(tc.filename)
			if got != tc.want {
				t.Fatalf("FormatContentDisposition(%q)\ngot:  %s\nwant: %s", tc.filename, got, tc.want)
			}
			if strings.ContainsAny(got, "\r\n") {
				t.Fatalf("header contains CR/LF: %q", got)
			}
		})
	}
}

func TestLimitedTailBuffer(t *testing.T) {
	t.Parallel()

	b := newLimitedTailBuffer(8)
	_, _ = b.Write([]byte("12345"))
	_, _ = b.Write([]byte("67890"))
	if got := b.String(); got != "34567890" {
		t.Fatalf("tail = %q, want 34567890", got)
	}
	_, _ = b.Write([]byte("abcdefghijkl"))
	if got := b.String(); got != "efghijkl" {
		t.Fatalf("tail after large write = %q, want efghijkl", got)
	}
}

func TestManagerWithDirFailFastAndSiblingPreservation(t *testing.T) {
	t.Parallel()

	// Non-existent configured dir must fail fast (never fall back to /tmp).
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := NewManager(WithDir(missingDir)); err == nil {
		t.Fatal("NewManager(WithDir(missing)) succeeded, want fail-fast error")
	}

	// Regular file path passed as dir must fail fast (even when running as root).
	regularFile := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	if _, err := NewManager(WithDir(regularFile)); err == nil {
		t.Fatal("NewManager(WithDir(regularFile)) succeeded, want fail-fast error")
	}

	// Valid configured dir creates 0700 subdir and preserves sibling files on Close.
	parentDir := t.TempDir()
	siblingFile := filepath.Join(parentDir, "keep-me.txt")
	if err := os.WriteFile(siblingFile, []byte("important"), 0o600); err != nil {
		t.Fatalf("write sibling: %v", err)
	}

	mgr, err := NewManager(WithDir(parentDir), WithFFmpegRunner(&fakeFFmpegRunner{}))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	recDir := mgr.recDir
	if filepath.Dir(recDir) != parentDir {
		t.Fatalf("recDir %q not inside parentDir %q", recDir, parentDir)
	}
	fi, err := os.Stat(recDir)
	if err != nil {
		t.Fatalf("stat recDir: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Fatalf("recDir perm = %o, want 0700", perm)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close is idempotent.
	if err := mgr.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if _, err := os.Stat(recDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recDir still exists after Close: %v", err)
	}
	if data, err := os.ReadFile(siblingFile); err != nil || string(data) != "important" {
		t.Fatalf("sibling file damaged after Close: data=%q err=%v", data, err)
	}

	// Concurrent Close callers must all wait until recDir removal completes.
	mgr2, err := NewManager(WithDir(parentDir), WithFFmpegRunner(&fakeFFmpegRunner{}))
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	recDir2 := mgr2.recDir
	var closeWG sync.WaitGroup
	for range 8 {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			if err := mgr2.Close(); err != nil {
				t.Errorf("concurrent Close: %v", err)
				return
			}
			if _, err := os.Stat(recDir2); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("concurrent Close returned while recDir %q still exists: %v", recDir2, err)
			}
		}()
	}
	closeWG.Wait()
}

func TestManagerUpfrontFFmpegCheckFailFast(t *testing.T) {
	t.Parallel()

	// Missing binary via real execFFmpegRunner.
	mgrMissing, err := NewManager(
		WithDir(t.TempDir()),
		WithFFmpegPath("definitely-missing-ffmpeg-binary-tplink-rtc-test"),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgrMissing.Close()

	if _, err := mgrMissing.Start(StartOptions{Camera: "cam1", Mode: ModeBoth}); !errors.Is(err, ErrFFmpegMissing) {
		t.Fatalf("Start with missing binary err = %v, want ErrFFmpegMissing", err)
	}

	// Custom runner Check() error fails before entering waiting_keyframe or consuming slots.
	runner := &fakeFFmpegRunner{checkErr: ErrFFmpegMissing}
	mgr, err := NewManager(
		WithDir(t.TempDir()),
		WithFFmpegRunner(runner),
		WithMaxConcurrentActive(1),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	var stateCalled atomic.Bool
	_, err = mgr.Start(StartOptions{
		Camera: "cam1",
		Mode:   ModeBoth,
		OnState: func(StatusUpdate) {
			stateCalled.Store(true)
		},
	})
	if !errors.Is(err, ErrFFmpegMissing) {
		t.Fatalf("Start err = %v, want ErrFFmpegMissing", err)
	}
	if stateCalled.Load() {
		t.Fatal("OnState called despite upfront Check() failure")
	}
	if runner.startCalls.Load() != 0 {
		t.Fatalf("runner.Start calls = %d, want 0", runner.startCalls.Load())
	}
}

func TestManagerFirstMediaTimeout(t *testing.T) {
	t.Parallel()

	for _, mode := range []Mode{ModeBoth, ModeVideoOnly, ModeAudioOnly} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			fc := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
			runner := &fakeFFmpegRunner{}
			mgr, err := NewManager(
				WithDir(t.TempDir()),
				WithClock(fc),
				WithFirstMediaTimeout(20*time.Second),
				WithMaxConcurrentActive(1),
				WithFFmpegRunner(runner),
			)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.Close()

			states := make(chan StatusUpdate, 8)
			sess, err := mgr.Start(StartOptions{
				Camera:  "cam1",
				Mode:    mode,
				OnState: func(u StatusUpdate) { states <- u },
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			waitForState(t, states, StateWaitingKeyframe)
			<-fc.timerCreated // firstMediaTimeout timer armed

			// Non-keyframe in video modes should not satisfy first media.
			if mode != ModeAudioOnly {
				sess.PushVideo(makeTestPFrame(90000, 1))
			}

			fc.Advance(20 * time.Second)
			u := waitForState(t, states, StateError)
			if !strings.Contains(u.Error, "timed out") {
				t.Fatalf("error = %q, want timeout message", u.Error)
			}
			<-sess.Done()

			if runner.startCalls.Load() != 0 {
				t.Fatalf("runner.Start called %d times on firstMediaTimeout, want 0", runner.startCalls.Load())
			}

			// Slot must be released immediately so a new recording succeeds.
			sess2, err := mgr.Start(StartOptions{Camera: "cam1", Mode: mode})
			if err != nil {
				t.Fatalf("second Start failed (slot leaked): %v", err)
			}
			sess2.Cancel()
			<-sess2.Done()
		})
	}
}

func TestManagerStopAndCancelDuringWaitingKeyframe(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
	runner := &fakeFFmpegRunner{}
	mgr, err := NewManager(
		WithDir(t.TempDir()),
		WithClock(fc),
		WithMaxConcurrentActive(1),
		WithFFmpegRunner(runner),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	states := make(chan StatusUpdate, 8)
	sess, err := mgr.Start(StartOptions{
		Camera:  "cam1",
		Mode:    ModeBoth,
		OnState: func(u StatusUpdate) { states <- u },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitForState(t, states, StateWaitingKeyframe)
	sess.Stop()
	u := waitForState(t, states, StateCancelled)
	if u.Mode != ModeBoth {
		t.Fatalf("cancelled update mode = %q, want both", u.Mode)
	}
	<-sess.Done()

	if runner.startCalls.Load() != 0 {
		t.Fatalf("runner.Start called %d times, want 0", runner.startCalls.Load())
	}

	// Cancel in waiting_keyframe exits cleanly without emitting StateReady/StateError.
	states2 := make(chan StatusUpdate, 8)
	sess2, err := mgr.Start(StartOptions{
		Camera:  "cam1",
		Mode:    ModeVideoOnly,
		OnState: func(u StatusUpdate) { states2 <- u },
	})
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	waitForState(t, states2, StateWaitingKeyframe)
	sess2.Cancel()
	<-sess2.Done()

	select {
	case extra := <-states2:
		t.Fatalf("unexpected state after Cancel in waiting_keyframe: %+v", extra)
	default:
	}
	if runner.startCalls.Load() != 0 {
		t.Fatalf("runner.Start called %d times, want 0", runner.startCalls.Load())
	}
}

func TestManagerInvalidSPSFailsBeforeFFmpegStart(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
	runner := &fakeFFmpegRunner{}
	mgr, err := NewManager(WithDir(t.TempDir()), WithClock(fc), WithFFmpegRunner(runner))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	ps := tpLinkParameterSets(t)
	badPS := ps.Clone()
	badPS.SPS = []byte{h265.NALUTypeSPS << 1, 0x01, 0x00, 0x00} // Valid() == true, ParseSPS fails!

	states := make(chan StatusUpdate, 8)
	sess, err := mgr.Start(StartOptions{
		Camera:  "cam1",
		Mode:    ModeBoth,
		OnState: func(u StatusUpdate) { states <- u },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitForState(t, states, StateWaitingKeyframe)
	sess.PushVideo(makeTestKeyframe(badPS, 90000, 1))
	waitForState(t, states, StateError)
	<-sess.Done()

	if runner.startCalls.Load() != 0 {
		t.Fatalf("runner.Start called %d times despite invalid SPS, want 0", runner.startCalls.Load())
	}
}

func TestManagerMaxDurationCapAndTTLSweep(t *testing.T) {
	t.Parallel()

	startTS := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	fc := newFakeClock(startTS)
	runner := &fakeFFmpegRunner{}
	mgr, err := NewManager(
		WithDir(t.TempDir()),
		WithClock(fc),
		WithMaxDuration(5*time.Minute),
		WithFileTTL(10*time.Second),
		WithFFmpegRunner(runner),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// Auto sweep interval should be clamped to fileTTL/2 = 5s.
	sweepDur := <-fc.tickerCreated
	if sweepDur != 5*time.Second {
		t.Fatalf("auto sweep interval = %v, want 5s", sweepDur)
	}

	states := make(chan StatusUpdate, 8)
	sess, err := mgr.Start(StartOptions{
		Camera:       "front",
		SourceKind:   "live",
		Owner:        "alice",
		RequiredPerm: config.PermLive,
		Mode:         ModeBoth,
		OnState:      func(u StatusUpdate) { states <- u },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitForState(t, states, StateWaitingKeyframe)
	<-fc.timerCreated // firstMediaTimeout

	ps := tpLinkParameterSets(t)
	sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
	waitForState(t, states, StateRecording)
	maxDur := <-fc.timerCreated // maxDuration
	if maxDur != 5*time.Minute {
		t.Fatalf("maxDuration timer = %v, want 5m", maxDur)
	}

	// Advance clock to maxDuration cap -> auto finalize.
	fc.Advance(5 * time.Minute)
	waitForState(t, states, StateFinalizing)
	ready := waitForState(t, states, StateReady)
	<-sess.Done()

	wantExpires := startTS.Add(5*time.Minute + 10*time.Second)
	if ready.ExpiresAt != wantExpires.Unix() {
		t.Fatalf("ExpiresAt = %d, want %d", ready.ExpiresAt, wantExpires.Unix())
	}
	if ready.MimeType != "video/mp4" || !strings.HasSuffix(ready.Filename, ".mp4") {
		t.Fatalf("unexpected ready meta: %+v", ready)
	}

	// Open artifact before TTL expiry succeeds.
	f, meta, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermLive)
	if err != nil {
		t.Fatalf("OpenArtifact before expiry: %v", err)
	}
	_ = f.Close()
	if meta.Filename != ready.Filename || meta.ContentType != "video/mp4" || meta.Mode != ModeBoth {
		t.Fatalf("unexpected ArtifactMeta: %+v", meta)
	}

	finalPath := filepath.Join(mgr.recDir, string(ready.ID)+".mp4")
	if _, err := os.Stat(finalPath); err != nil {
		t.Fatalf("expected artifact file on disk: %v", err)
	}

	// Advance past TTL so sweeper deletes file.
	fc.Advance(10 * time.Second)

	// Poll briefly for background sweeper goroutine to process the tick.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(finalPath); errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sweeper did not delete expired artifact %s", finalPath)
		}
		time.Sleep(5 * time.Millisecond)
	}

	if _, _, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermLive); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenArtifact after expiry err = %v, want ErrNotFound", err)
	}
}

func TestManagerOwnerPermissionAndLazyExpiryIsolation(t *testing.T) {
	t.Parallel()

	fc := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
	mgr, err := NewManager(
		WithDir(t.TempDir()),
		WithClock(fc),
		WithFileTTL(30*time.Minute),
		WithSweepInterval(24*time.Hour), // disable background sweep to test lazy OpenArtifact expiry too
		WithFFmpegRunner(&fakeFFmpegRunner{}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	states := make(chan StatusUpdate, 8)
	sess, err := mgr.Start(StartOptions{
		Camera:       "cam1",
		SourceKind:   "playback",
		Owner:        "alice",
		RequiredPerm: config.PermPlayback,
		Mode:         ModeAudioOnly,
		OnState:      func(u StatusUpdate) { states <- u },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitForState(t, states, StateWaitingKeyframe)
	sess.PushAudio(bytes.Repeat([]byte{audio.ULawSilence}, 320))
	waitForState(t, states, StateRecording)
	sess.Stop()
	ready := waitForState(t, states, StateReady)
	<-sess.Done()

	// Owner + matching perm -> OK.
	f, meta, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermPlayback)
	if err != nil {
		t.Fatalf("owner OpenArtifact: %v", err)
	}
	_ = f.Close()
	if meta.ContentType != "audio/aac" || meta.Mode != ModeAudioOnly {
		t.Fatalf("meta = %+v", meta)
	}

	// Non-owner -> ErrNotFound (404), even when lacking permission (no existence oracle!).
	if _, _, err := mgr.OpenArtifact(ready.ID, true, "bob", config.PermAll); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner with PermAll err = %v, want ErrNotFound", err)
	}
	if _, _, err := mgr.OpenArtifact(ready.ID, true, "bob", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner with 0 perms err = %v, want ErrNotFound", err)
	}

	// Owner with revoked PermPlayback -> ErrForbidden (403).
	if _, _, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermLive); !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked perm err = %v, want ErrForbidden", err)
	}

	// Auth disabled -> ignores owner mismatch, still enforces RequiredPerm.
	f2, _, err := mgr.OpenArtifact(ready.ID, false, "", config.PermAll)
	if err != nil {
		t.Fatalf("auth-disabled OpenArtifact: %v", err)
	}
	_ = f2.Close()

	// Path traversal / malformed ID -> ErrNotFound.
	if _, _, err := mgr.OpenArtifact(ID("../etc/passwd"), false, "", config.PermAll); !errors.Is(err, ErrNotFound) {
		t.Fatalf("traversal ID err = %v, want ErrNotFound", err)
	}

	// Lazy TTL expiry inside OpenArtifact before sweeper fires.
	fc.Advance(30 * time.Minute)
	if _, _, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermPlayback); !errors.Is(err, ErrNotFound) {
		t.Fatalf("lazy expired OpenArtifact err = %v, want ErrNotFound", err)
	}
}

func TestManagerConcurrentActiveCap(t *testing.T) {
	t.Parallel()

	mgr, err := NewManager(
		WithDir(t.TempDir()),
		WithMaxConcurrentActive(2),
		WithFFmpegRunner(&fakeFFmpegRunner{}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	s1, err := mgr.Start(StartOptions{Camera: "c1", Mode: ModeBoth})
	if err != nil {
		t.Fatalf("start 1: %v", err)
	}
	s2, err := mgr.Start(StartOptions{Camera: "c2", Mode: ModeBoth})
	if err != nil {
		t.Fatalf("start 2: %v", err)
	}
	if _, err := mgr.Start(StartOptions{Camera: "c3", Mode: ModeBoth}); !errors.Is(err, ErrTooManyActive) {
		t.Fatalf("start 3 err = %v, want ErrTooManyActive", err)
	}

	s1.Cancel()
	<-s1.Done()

	s3, err := mgr.Start(StartOptions{Camera: "c3", Mode: ModeBoth})
	if err != nil {
		t.Fatalf("start 3 after s1 cancel: %v", err)
	}
	s2.Cancel()
	s3.Cancel()
	<-s2.Done()
	<-s3.Done()
}

type blockingFFmpegProcess struct {
	ctx       context.Context
	partPath  string
	writeHit  chan struct{}
	unblockCh chan struct{}
	closeOnce sync.Once
	hitOnce   sync.Once
}

func (p *blockingFFmpegProcess) Stdin() io.WriteCloser { return &blockingStdin{p: p} }
func (p *blockingFFmpegProcess) Wait() error {
	<-p.ctx.Done()
	return p.ctx.Err()
}
func (p *blockingFFmpegProcess) StderrTail() string { return "stalled" }

type blockingStdin struct {
	p *blockingFFmpegProcess
}

func (s *blockingStdin) Write(b []byte) (int, error) {
	// Allow initial header + first keyframe (or first audio), then block on subsequent write!
	if s.p.unblockCh != nil {
		select {
		case <-s.p.unblockCh:
		default:
			return len(b), nil
		}
	}
	s.p.hitOnce.Do(func() { close(s.p.writeHit) })
	<-s.p.ctx.Done()
	return 0, s.p.ctx.Err()
}

func (s *blockingStdin) Close() error {
	s.p.closeOnce.Do(func() {})
	return nil
}

func TestManagerBackpressureOverflowAndModeNoOps(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)

	t.Run("overflow evicts stalled recorder without blocking caller", func(t *testing.T) {
		t.Parallel()

		blockNow := make(chan struct{})
		writeBlocked := make(chan struct{})
		runner := &fakeFFmpegRunner{
			onStart: func(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error) {
				_ = os.WriteFile(partPath, []byte("partial"), 0o600)
				return &blockingFFmpegProcess{
					ctx:       ctx,
					partPath:  partPath,
					writeHit:  writeBlocked,
					unblockCh: blockNow,
				}, nil
			},
		}

		mgr, err := NewManager(
			WithDir(t.TempDir()),
			WithPacketQueueCap(4),
			WithFFmpegRunner(runner),
		)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeVideoOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		waitForState(t, states, StateWaitingKeyframe)
		sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
		waitForState(t, states, StateRecording)

		// Arm blocking on next stdin write, push one frame to block run() inside Write.
		close(blockNow)
		sess.PushVideo(makeTestPFrame(4600, 2))
		<-writeBlocked

		// PushAudio in ModeVideoOnly must be a zero-cost no-op (never fills pktCh!).
		for range 32 {
			sess.PushAudio([]byte{audio.ULawSilence, audio.ULawSilence})
		}

		// Now overflow pktCh (cap 4) with video frames: calls must return immediately.
		for i := range 10 {
			sess.PushVideo(makeTestPFrame(uint32(9000+i*3600), byte(i)))
		}

		u := waitForState(t, states, StateError)
		if u.Error != "recording writer too slow" {
			t.Fatalf("overflow error = %q, want %q", u.Error, "recording writer too slow")
		}
		<-sess.Done()
	})

	t.Run("PushVideo is zero-cost no-op in ModeAudioOnly", func(t *testing.T) {
		t.Parallel()
		mgr, err := NewManager(
			WithDir(t.TempDir()),
			WithPacketQueueCap(2),
			WithFFmpegRunner(&fakeFFmpegRunner{}),
		)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeAudioOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)

		// Flooding video frames in ModeAudioOnly must never overflow the 2-slot queue!
		for i := range 50 {
			sess.PushVideo(makeTestKeyframe(ps, uint32(i*3600), byte(i)))
		}
		sess.PushAudio(bytes.Repeat([]byte{audio.ULawSilence}, 320))
		waitForState(t, states, StateRecording)
		sess.Stop()
		waitForState(t, states, StateReady)
		<-sess.Done()
	})

	t.Run("overflow before ffmpeg start never spawns ffmpeg", func(t *testing.T) {
		t.Parallel()
		runner := &fakeFFmpegRunner{}
		mgr, err := NewManager(
			WithDir(t.TempDir()),
			WithPacketQueueCap(1),
			WithFFmpegRunner(runner),
		)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		inWaiting := make(chan struct{})
		releaseWaiting := make(chan struct{})
		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera: "cam1",
			Mode:   ModeVideoOnly,
			OnState: func(u StatusUpdate) {
				states <- u
				if u.State == StateWaitingKeyframe {
					close(inWaiting)
					<-releaseWaiting
				}
			},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		<-inWaiting
		// Queue capacity is 1: first push fills pktCh, second triggers overflow before Phase 2.
		sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
		sess.PushVideo(makeTestPFrame(4600, 2))
		close(releaseWaiting)

		u := waitForState(t, states, StateError)
		<-sess.Done()
		if u.Error != "recording writer too slow" {
			t.Fatalf("error = %q, want %q", u.Error, "recording writer too slow")
		}
		if runner.startCalls.Load() != 0 {
			t.Fatalf("runner.Start called %d times after pre-start overflow, want 0", runner.startCalls.Load())
		}

		// Also verify Phase 2 registerFFmpegCancel directly rejects an already-overflowed session.
		rawSess := sess.(*recordingSession)
		if reason := rawSess.registerFFmpegCancel(func() {}); reason != abortOverflowed {
			t.Fatalf("registerFFmpegCancel after overflow = %v, want abortOverflowed", reason)
		}
	})

	t.Run("concurrent overflow and Stop/maxDuration never produces spurious encoder failed", func(t *testing.T) {
		t.Parallel()

		for _, trigger := range []string{"stop", "maxDuration"} {
			t.Run(trigger, func(t *testing.T) {
				t.Parallel()
				for iter := range 40 {
					fc := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
					runner := &fakeFFmpegRunner{
						onStart: func(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error) {
							return &ctxAwareProcess{
								ctx:                 ctx,
								memoryFFmpegProcess: newMemoryFFmpegProcess(partPath, []byte("ok-mp4"), nil),
							}, nil
						},
					}
					mgr, err := NewManager(
						WithDir(t.TempDir()),
						WithClock(fc),
						WithMaxDuration(1*time.Minute),
						WithPacketQueueCap(2),
						WithFFmpegRunner(runner),
					)
					if err != nil {
						t.Fatalf("NewManager: %v", err)
					}

					var mu sync.Mutex
					var got []StatusUpdate
					recReady := make(chan struct{})
					var recOnce sync.Once
					sess, err := mgr.Start(StartOptions{
						Camera: "cam1",
						Mode:   ModeVideoOnly,
						OnState: func(u StatusUpdate) {
							mu.Lock()
							got = append(got, u)
							mu.Unlock()
							if u.State == StateRecording {
								recOnce.Do(func() { close(recReady) })
							}
						},
					})
					if err != nil {
						_ = mgr.Close()
						t.Fatalf("Start: %v", err)
					}
					sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
					<-recReady

					startBarrier := make(chan struct{})
					var raceWG sync.WaitGroup
					raceWG.Add(2)
					go func() {
						defer raceWG.Done()
						<-startBarrier
						for i := range 32 {
							sess.PushVideo(makeTestPFrame(uint32(5000+i*4500), byte(i)))
						}
					}()
					go func() {
						defer raceWG.Done()
						<-startBarrier
						if trigger == "stop" {
							sess.Stop()
						} else {
							fc.Advance(1 * time.Minute)
						}
					}()
					close(startBarrier)
					raceWG.Wait()
					<-sess.Done()
					_ = mgr.Close()

					mu.Lock()
					updates := slices.Clone(got)
					mu.Unlock()
					if len(updates) == 0 {
						t.Fatalf("iter %d: no status updates emitted", iter)
					}
					last := updates[len(updates)-1]
					switch last.State {
					case StateReady:
						// Clean finalize won.
					case StateError:
						if last.Error != "recording writer too slow" {
							t.Fatalf("iter %d: got unexpected error %q after states %+v", iter, last.Error, updates)
						}
						for _, u := range updates {
							if u.State == StateFinalizing {
								t.Fatalf("iter %d: entered StateFinalizing before overflow error: %+v", iter, updates)
							}
						}
					default:
						t.Fatalf("iter %d: unexpected terminal state %+v (all=%+v)", iter, last, updates)
					}
				}
			})
		}
	})
}

type ctxAwareProcess struct {
	ctx context.Context
	*memoryFFmpegProcess
}

func (p *ctxAwareProcess) Wait() error {
	select {
	case <-p.closedCh:
	case <-p.ctx.Done():
		return p.ctx.Err()
	}
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if p.output != nil {
		_ = os.WriteFile(p.partPath, p.output, 0o600)
	}
	return p.waitErr
}

func TestManagerDiscontinuityAndMidClipPSChange(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)

	t.Run("MarkDiscontinuity re-arms keyframe gate pauses audio and steps 4500 ticks", func(t *testing.T) {
		t.Parallel()
		var proc *memoryFFmpegProcess
		runner := &fakeFFmpegRunner{
			onStart: func(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error) {
				proc = newMemoryFFmpegProcess(partPath, []byte("ok"), nil)
				return proc, nil
			},
		}
		mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(runner))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeBoth,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		waitForState(t, states, StateWaitingKeyframe)
		// Initial keyframe at RTP TS 10000 -> ptsMs = 0
		sess.PushVideo(makeTestKeyframe(ps, 10000, 1))
		waitForState(t, states, StateRecording)

		// Normal P-frame at +4500 ticks -> ptsMs = 50
		sess.PushVideo(makeTestPFrame(14500, 2))
		// 1 audio chunk (320 samples = 20 ms) -> ptsMs = 0
		sess.PushAudio(bytes.Repeat([]byte{audio.ULawSilence}, 320))

		// Discontinuity: orphaned P-frames AND audio must be dropped until next IDR!
		sess.MarkDiscontinuity()
		sess.PushVideo(makeTestPFrame(999999, 3))
		sess.PushAudio(bytes.Repeat([]byte{0x7F}, 320)) // must be dropped!

		// Post-reconnect IDR with completely reset RTP TS = 500 -> advances contiguously by 4500 ticks -> ptsMs = 100
		sess.PushVideo(makeTestKeyframe(ps, 500, 4))
		// Audio resumes -> ptsMs = 20 (320 samples after first chunk)
		sess.PushAudio(bytes.Repeat([]byte{audio.ULawSilence}, 320))

		sess.Stop()
		waitForState(t, states, StateReady)
		<-sess.Done()

		clusters := parseClusters(t, proc.WrittenBytes())
		// Expect 2 clusters: Cluster(0) [video 0, video +50, audio 0], Cluster(100) [video 0, audio -80]
		if len(clusters) != 2 {
			t.Fatalf("cluster count = %d, want 2", len(clusters))
		}
		if clusters[0].ts != 0 || len(clusters[0].blocks) != 3 {
			t.Fatalf("cluster[0] = (ts=%d blocks=%d), want (0, 3)", clusters[0].ts, len(clusters[0].blocks))
		}
		if clusters[1].ts != 100 || len(clusters[1].blocks) != 2 {
			t.Fatalf("cluster[1] = (ts=%d blocks=%d), want (100, 2)", clusters[1].ts, len(clusters[1].blocks))
		}
		if clusters[1].blocks[1].track != 2 || clusters[1].blocks[1].relTS != -80 {
			t.Fatalf("resumed audio block = (track=%d rel=%d), want (2, -80)", clusters[1].blocks[1].track, clusters[1].blocks[1].relTS)
		}
	})

	t.Run("MarkDiscontinuity keeps ModeAudioOnly continuous", func(t *testing.T) {
		t.Parallel()
		var proc *memoryFFmpegProcess
		runner := &fakeFFmpegRunner{
			onStart: func(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error) {
				proc = newMemoryFFmpegProcess(partPath, []byte("aac"), nil)
				return proc, nil
			},
		}
		mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(runner))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeAudioOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)
		sess.PushAudio(bytes.Repeat([]byte{audio.ULawSilence}, 320))
		waitForState(t, states, StateRecording)
		sess.MarkDiscontinuity()
		sess.PushAudio(bytes.Repeat([]byte{audio.ULawSilence}, 320))
		sess.Stop()
		ready := waitForState(t, states, StateReady)
		<-sess.Done()

		if ready.DurationMS != 40 {
			t.Fatalf("audio_only duration = %d ms, want 40 ms", ready.DurationMS)
		}
		if got := len(proc.WrittenBytes()); got != 640*2 {
			t.Fatalf("written PCM bytes = %d, want %d", got, 640*2)
		}
	})

	t.Run("mid-clip parameter-set change triggers clean finalize", func(t *testing.T) {
		t.Parallel()
		mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(&fakeFFmpegRunner{}))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeVideoOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)
		sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
		waitForState(t, states, StateRecording)
		sess.PushVideo(makeTestPFrame(5500, 2))

		changedPS := ps.Clone()
		changedPS.PPS = append(changedPS.PPS, 0x00) // different PPS bytes
		sess.PushVideo(makeTestKeyframe(changedPS, 10000, 3))

		waitForState(t, states, StateFinalizing)
		ready := waitForState(t, states, StateReady)
		<-sess.Done()
		if ready.DurationMS != 50 {
			t.Fatalf("finalized duration = %d ms, want 50 ms (frames before PS change)", ready.DurationMS)
		}
	})
}

type finalizingCancelProc struct {
	ctx      context.Context
	partPath string
	inWait   chan struct{}
	closedCh chan struct{}
	once     sync.Once
}

func (p *finalizingCancelProc) Stdin() io.WriteCloser { return &noopWriteCloser{ch: p.closedCh, once: &p.once} }
func (p *finalizingCancelProc) Wait() error {
	<-p.closedCh
	_ = os.WriteFile(p.partPath, []byte("unfinished-part"), 0o600)
	close(p.inWait)
	<-p.ctx.Done()
	return p.ctx.Err()
}
func (p *finalizingCancelProc) StderrTail() string { return "" }

type noopWriteCloser struct {
	ch   chan struct{}
	once *sync.Once
}

func (n *noopWriteCloser) Write(b []byte) (int, error) { return len(b), nil }
func (n *noopWriteCloser) Close() error {
	n.once.Do(func() { close(n.ch) })
	return nil
}

func TestManagerCancelDuringFinalizing(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)
	inWait := make(chan struct{})
	var partPath string
	runner := &fakeFFmpegRunner{
		onStart: func(ctx context.Context, mode Mode, pp string) (FFmpegProcess, error) {
			partPath = pp
			return &finalizingCancelProc{
				ctx:      ctx,
				partPath: pp,
				inWait:   inWait,
				closedCh: make(chan struct{}),
			}, nil
		},
	}

	mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(runner))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	states := make(chan StatusUpdate, 8)
	sess, err := mgr.Start(StartOptions{
		Camera:  "cam1",
		Mode:    ModeVideoOnly,
		OnState: func(u StatusUpdate) { states <- u },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitForState(t, states, StateWaitingKeyframe)
	sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
	waitForState(t, states, StateRecording)

	sess.Stop()
	fin := waitForState(t, states, StateFinalizing)
	<-inWait

	// Cancel while blocked in ffmpeg Wait() during StateFinalizing!
	sess.Cancel()
	<-sess.Done()

	// .part file must be deleted and no artifact registered.
	if _, err := os.Stat(partPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".part file still exists after Cancel during finalizing: %v", err)
	}
	if _, _, err := mgr.OpenArtifact(fin.ID, false, "", config.PermAll); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenArtifact after Cancel err = %v, want ErrNotFound", err)
	}
	select {
	case extra := <-states:
		t.Fatalf("unexpected state after Cancel during finalizing: %+v", extra)
	default:
	}
}

func TestManagerFFmpegFailureAndEmptyFileCleanup(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)

	for _, tc := range []struct {
		name      string
		output    []byte
		waitErr   error
		wantError string
	}{
		{"ffmpeg non-zero exit", []byte("partial"), errors.New("exit status 1"), "recording encoder failed"},
		{"empty output file", []byte{}, nil, "recording produced empty file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var partPath string
			runner := &fakeFFmpegRunner{
				onStart: func(ctx context.Context, mode Mode, pp string) (FFmpegProcess, error) {
					partPath = pp
					p := newMemoryFFmpegProcess(pp, tc.output, tc.waitErr)
					p.stderr = "ffmpeg error details"
					return p, nil
				},
			}
			mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(runner))
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.Close()

			states := make(chan StatusUpdate, 8)
			sess, err := mgr.Start(StartOptions{
				Camera:  "cam1",
				Mode:    ModeVideoOnly,
				OnState: func(u StatusUpdate) { states <- u },
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitForState(t, states, StateWaitingKeyframe)
			sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
			waitForState(t, states, StateRecording)
			sess.Stop()
			u := waitForState(t, states, StateError)
			<-sess.Done()

			if u.Error != tc.wantError {
				t.Fatalf("error = %q, want %q", u.Error, tc.wantError)
			}
			if _, err := os.Stat(partPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf(".part file leaked: %v", err)
			}
		})
	}
}

func TestManagerFinalizeTimeoutAndCloseShutdown(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)

	t.Run("ffmpeg finalize timeout cancels process cleans part and emits error", func(t *testing.T) {
		t.Parallel()
		fc := newFakeClock(time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC))
		inWait := make(chan struct{})
		var partPath string
		runner := &fakeFFmpegRunner{
			onStart: func(ctx context.Context, mode Mode, pp string) (FFmpegProcess, error) {
				partPath = pp
				return &finalizingCancelProc{
					ctx:      ctx,
					partPath: pp,
					inWait:   inWait,
					closedCh: make(chan struct{}),
				}, nil
			},
		}

		mgr, err := NewManager(
			WithDir(t.TempDir()),
			WithClock(fc),
			WithFFmpegFinalizeTimeout(30*time.Second),
			WithFFmpegRunner(runner),
		)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeVideoOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)
		<-fc.timerCreated // firstMediaTimeout
		sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
		waitForState(t, states, StateRecording)
		<-fc.timerCreated // maxDuration

		sess.Stop()
		waitForState(t, states, StateFinalizing)
		<-inWait
		finDur := <-fc.timerCreated // ffmpegFinalizeTimeout
		if finDur != 30*time.Second {
			t.Fatalf("finalize timeout timer = %v, want 30s", finDur)
		}

		fc.Advance(30 * time.Second)
		u := waitForState(t, states, StateError)
		<-sess.Done()
		if u.Error != "recording finalization timed out" {
			t.Fatalf("error = %q, want finalize timeout", u.Error)
		}
		if _, err := os.Stat(partPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf(".part file leaked after finalize timeout: %v", err)
		}
	})

	t.Run("Close cancels active recording cleans recDir and rejects Start", func(t *testing.T) {
		t.Parallel()
		mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(&fakeFFmpegRunner{}))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		recDir := mgr.recDir

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeVideoOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)
		sess.PushVideo(makeTestKeyframe(ps, 1000, 1))
		waitForState(t, states, StateRecording)

		if err := mgr.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		<-sess.Done()

		if _, err := os.Stat(recDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recDir still exists after Close: %v", err)
		}
		if _, err := mgr.Start(StartOptions{Camera: "cam1", Mode: ModeBoth}); !errors.Is(err, ErrManagerClosed) {
			t.Fatalf("Start after Close err = %v, want ErrManagerClosed", err)
		}
	})

	t.Run("32-bit RTP timestamp wraparound stays continuous", func(t *testing.T) {
		t.Parallel()
		var proc *memoryFFmpegProcess
		runner := &fakeFFmpegRunner{
			onStart: func(ctx context.Context, mode Mode, pp string) (FFmpegProcess, error) {
				proc = newMemoryFFmpegProcess(pp, []byte("ok"), nil)
				return proc, nil
			},
		}
		mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(runner))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeVideoOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)
		baseTS := uint32(0xFFFF_F000)
		sess.PushVideo(makeTestKeyframe(ps, baseTS, 1))
		waitForState(t, states, StateRecording)
		// Wrap around 2^32 by +4500 ticks (50 ms) twice.
		sess.PushVideo(makeTestPFrame(baseTS+4500, 2))
		sess.PushVideo(makeTestPFrame(baseTS+9000, 3))
		sess.Stop()
		ready := waitForState(t, states, StateReady)
		<-sess.Done()

		if ready.DurationMS != 100 {
			t.Fatalf("duration across uint32 wrap = %d ms, want 100 ms", ready.DurationMS)
		}
		clusters := parseClusters(t, proc.WrittenBytes())
		if len(clusters) != 1 || len(clusters[0].blocks) != 3 {
			t.Fatalf("unexpected clusters across wrap: %+v", clusters)
		}
		if clusters[0].blocks[1].relTS != 50 || clusters[0].blocks[2].relTS != 100 {
			t.Fatalf("relTS across wrap = %d, %d; want 50, 100", clusters[0].blocks[1].relTS, clusters[0].blocks[2].relTS)
		}
	})

	t.Run("implicit abnormal RTP jumps duplicate TS clamping and empty PS-only AU", func(t *testing.T) {
		t.Parallel()
		var proc *memoryFFmpegProcess
		runner := &fakeFFmpegRunner{
			onStart: func(ctx context.Context, mode Mode, pp string) (FFmpegProcess, error) {
				proc = newMemoryFFmpegProcess(pp, []byte("ok"), nil)
				return proc, nil
			},
		}
		mgr, err := NewManager(WithDir(t.TempDir()), WithFFmpegRunner(runner))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:  "cam1",
			Mode:    ModeVideoOnly,
			OnState: func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)

		// Frame 0: keyframe at TS=10000 -> ptsMs=0
		sess.PushVideo(makeTestKeyframe(ps, 10000, 1))
		waitForState(t, states, StateRecording)

		// Duplicate TS (delta == 0) repeated 90 times -> +90 ticks = +1 ms!
		for i := range 90 {
			sess.PushVideo(makeTestPFrame(10000, byte(i)))
		}

		// Abnormal jump (> 5s = 450000 ticks) on a P-frame -> re-arms keyframe gate & drops frame!
		sess.PushVideo(makeTestPFrame(10000+maxNormalDeltaTicks+9000, 10))
		// Subsequent orphaned P-frame must also be dropped.
		sess.PushVideo(makeTestPFrame(10000+maxNormalDeltaTicks+13500, 11))
		// PS-only keyframe AU (PackHVCCSample == nil) while rearmKeyframeGate==true must NOT clear gate or advance ticks!
		sess.PushVideo(h265.AccessUnit{
			NALUs:         [][]byte{ps.VPS, ps.SPS, ps.PPS},
			ParameterSets: ps.Clone(),
			Timestamp:     500000,
			IsKeyframe:    true,
		})
		// Still armed -> orphaned P-frame still dropped!
		sess.PushVideo(makeTestPFrame(504500, 12))

		// Valid post-jump IDR -> clears gate, advances +4500 ticks (90 + 4500 = 4590 ticks = 51 ms).
		sess.PushVideo(makeTestKeyframe(ps, 600000, 13))

		// Abnormal jump (> 5s) directly on a valid keyframe -> steps +4500 ticks without dropping (4590 + 4500 = 9090 ticks = 101 ms).
		sess.PushVideo(makeTestKeyframe(ps, 600000+maxNormalDeltaTicks+9000, 14))

		sess.Stop()
		ready := waitForState(t, states, StateReady)
		<-sess.Done()

		if ready.DurationMS != 101 {
			t.Fatalf("duration = %d ms, want 101 ms", ready.DurationMS)
		}
		clusters := parseClusters(t, proc.WrittenBytes())
		if len(clusters) != 3 {
			t.Fatalf("cluster count = %d, want 3 (Cluster 0, Cluster 51, Cluster 101)", len(clusters))
		}
		if clusters[0].ts != 0 || clusters[1].ts != 51 || clusters[2].ts != 101 {
			t.Fatalf("cluster timestamps = [%d, %d, %d], want [0, 51, 101]", clusters[0].ts, clusters[1].ts, clusters[2].ts)
		}
		// Cluster 0 has initial keyframe (rel=0) + 90 duplicate-TS P-frames (last one at rel=1).
		if got := len(clusters[0].blocks); got != 91 {
			t.Fatalf("cluster[0] blocks = %d, want 91", got)
		}
		if got := clusters[0].blocks[90].relTS; got != 1 {
			t.Fatalf("90th duplicate-TS block relTS = %d, want 1", got)
		}
	})
}

// --- Real /usr/bin/ffmpeg + ffprobe Integration Tests ---

func generateRealHEVCAccessUnits(t *testing.T, fps int, durationSec string) []h265.AccessUnit {
	t.Helper()

	cmd := exec.Command(
		"ffmpeg",
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x120:rate=20",
		"-t", durationSec,
		"-c:v", "libx265",
		"-preset", "ultrafast",
		"-x265-params", "keyint=10:min-keyint=10:bframes=0:repeat-headers=1:log-level=error",
		"-f", "hevc", "pipe:1",
	)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("generate HEVC fixture failed: %v (stderr: %s)", err, stderr.String())
	}

	nalus := splitAnnexBNALUs(out.Bytes())
	if len(nalus) == 0 {
		t.Fatal("no NALUs generated by libx265")
	}

	var (
		aus       []h265.AccessUnit
		ps        h265.ParameterSets
		curNALUs  [][]byte
		hasVCL    bool
		isKey     bool
		frameIdx  uint32
		frameStep = uint32(videoClockRate / fps)
	)

	flush := func() {
		if !hasVCL {
			return
		}
		aus = append(aus, h265.AccessUnit{
			NALUs:         slices.Clone(curNALUs),
			ParameterSets: ps.Clone(),
			Timestamp:     100000 + frameIdx*frameStep,
			IsKeyframe:    isKey,
		})
		frameIdx++
		curNALUs = nil
		hasVCL = false
		isKey = false
	}

	for _, nalu := range nalus {
		typ := h265.NALUType(nalu)
		if h265.IsVCL(typ) && hasVCL {
			flush()
		}
		switch typ {
		case h265.NALUTypeVPS:
			if hasVCL {
				flush()
			}
			ps.VPS = bytes.Clone(nalu)
		case h265.NALUTypeSPS:
			ps.SPS = bytes.Clone(nalu)
		case h265.NALUTypePPS:
			ps.PPS = bytes.Clone(nalu)
		default:
			if h265.IsVCL(typ) {
				hasVCL = true
				if h265.IsIRAP(typ) {
					isKey = true
				}
			}
		}
		curNALUs = append(curNALUs, bytes.Clone(nalu))
	}
	flush()

	if len(aus) < 4 || !aus[0].IsKeyframe || !aus[0].ParameterSets.Valid() {
		t.Fatalf("unexpected generated AUs: count=%d firstKey=%v validPS=%v", len(aus), len(aus) > 0 && aus[0].IsKeyframe, len(aus) > 0 && aus[0].ParameterSets.Valid())
	}
	return aus
}

func splitAnnexBNALUs(data []byte) [][]byte {
	var starts []int
	for i := 0; i+3 <= len(data); i++ {
		if data[i] == 0 && data[i+1] == 0 && data[i+2] == 1 {
			if i > 0 && data[i-1] == 0 {
				starts = append(starts, i-1)
			} else {
				starts = append(starts, i)
			}
			i += 2
		}
	}
	var nalus [][]byte
	for idx, s := range starts {
		end := len(data)
		if idx+1 < len(starts) {
			end = starts[idx+1]
		}
		nalu := h265.StripAnnexBStartCode(data[s:end])
		if len(nalu) >= 2 {
			nalus = append(nalus, nalu)
		}
	}
	return nalus
}

func generateULaw16kChunks(numChunks, samplesPerChunk int) [][]byte {
	chunks := make([][]byte, numChunks)
	sampleIdx := 0
	for c := range numChunks {
		pcm := make([]int16, samplesPerChunk)
		for i := range samplesPerChunk {
			t := float64(sampleIdx) / 16000.0
			pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*t))
			sampleIdx++
		}
		chunks[c] = audio.EncodeULaw(pcm)
	}
	return chunks
}

type ffprobeOutput struct {
	Streams []struct {
		CodecType      string `json:"codec_type"`
		CodecName      string `json:"codec_name"`
		CodecTagString string `json:"codec_tag_string"`
		Width          int    `json:"width"`
		Height         int    `json:"height"`
		SampleRate     string `json:"sample_rate"`
		Channels       int    `json:"channels"`
	} `json:"streams"`
	Format struct {
		FormatName string `json:"format_name"`
	} `json:"format"`
}

func runFFprobe(t *testing.T, filePath string) ffprobeOutput {
	t.Helper()
	cmd := exec.Command(
		"ffprobe",
		"-v", "error",
		"-show_streams", "-show_format",
		"-of", "json",
		filePath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s failed: %v\noutput: %s", filePath, err, string(out))
	}
	var parsed ffprobeOutput
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal ffprobe output: %v\nraw: %s", err, string(out))
	}
	return parsed
}

func assertFFmpegDecodesCleanly(t *testing.T, filePath string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-hide_banner", "-v", "error", "-i", filePath, "-f", "null", "-")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg decode verification failed for %s: %v\noutput: %s", filePath, err, string(out))
	}
}

func assertMoovBeforeMdat(t *testing.T, mp4Bytes []byte) {
	t.Helper()
	moovPos := -1
	mdatPos := -1
	for off := 0; off+8 <= len(mp4Bytes); {
		size := int64(binary.BigEndian.Uint32(mp4Bytes[off : off+4]))
		boxType := string(mp4Bytes[off+4 : off+8])
		if size == 1 {
			if off+16 > len(mp4Bytes) {
				t.Fatalf("truncated 64-bit box header at %d", off)
			}
			size = int64(binary.BigEndian.Uint64(mp4Bytes[off+8 : off+16]))
		} else if size == 0 {
			size = int64(len(mp4Bytes) - off)
		}
		if size < 8 || int64(off)+size > int64(len(mp4Bytes)) {
			t.Fatalf("invalid MP4 box %q size %d at offset %d", boxType, size, off)
		}
		switch boxType {
		case "moov":
			if moovPos < 0 {
				moovPos = off
			}
		case "mdat":
			if mdatPos < 0 {
				mdatPos = off
			}
		}
		off += int(size)
	}
	if moovPos < 0 || mdatPos < 0 {
		t.Fatalf("missing MP4 boxes: moovPos=%d mdatPos=%d", moovPos, mdatPos)
	}
	if moovPos >= mdatPos {
		t.Fatalf("MP4 is not faststart: moov (%d) >= mdat (%d)", moovPos, mdatPos)
	}
}

func TestRealFFmpegAllThreeModes(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	videoAUs := generateRealHEVCAccessUnits(t, 20, "0.6")
	audioChunks := generateULaw16kChunks(30, 320) // 30 * 20 ms = 600 ms @ 16 kHz

	mgr, err := NewManager(WithDir(t.TempDir()))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	t.Run("ModeBoth produces faststart hvc1+aac MP4", func(t *testing.T) {
		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:       "厨房",
			SourceKind:   "live",
			Owner:        "alice",
			RequiredPerm: config.PermLive,
			Mode:         ModeBoth,
			OnState:      func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start(ModeBoth): %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)

		// Push first keyframe, wait for StateRecording, then interleave video + audio.
		sess.PushVideo(videoAUs[0])
		waitForState(t, states, StateRecording)

		vIdx := 1
		aIdx := 0
		for vIdx < len(videoAUs) || aIdx < len(audioChunks) {
			if vIdx < len(videoAUs) {
				sess.PushVideo(videoAUs[vIdx])
				vIdx++
			}
			for range 2 {
				if aIdx < len(audioChunks) {
					sess.PushAudio(audioChunks[aIdx])
					aIdx++
				}
			}
		}

		sess.Stop()
		waitForState(t, states, StateFinalizing)
		ready := waitForState(t, states, StateReady)
		<-sess.Done()

		if ready.MimeType != "video/mp4" || ready.Bytes <= 0 {
			t.Fatalf("unexpected ready update: %+v", ready)
		}
		f, meta, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermLive)
		if err != nil {
			t.Fatalf("OpenArtifact: %v", err)
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("read artifact: %v", err)
		}
		if meta.ContentType != "video/mp4" {
			t.Fatalf("ContentType = %q, want video/mp4", meta.ContentType)
		}

		assertMoovBeforeMdat(t, data)
		filePath := filepath.Join(mgr.recDir, string(ready.ID)+".mp4")
		probe := runFFprobe(t, filePath)
		assertFFmpegDecodesCleanly(t, filePath)

		if len(probe.Streams) != 2 {
			t.Fatalf("ModeBoth stream count = %d, want 2: %+v", len(probe.Streams), probe.Streams)
		}
		v := probe.Streams[0]
		a := probe.Streams[1]
		if v.CodecType != "video" || v.CodecName != "hevc" || v.CodecTagString != "hvc1" || v.Width != 160 || v.Height != 120 {
			t.Fatalf("unexpected video stream: %+v", v)
		}
		if a.CodecType != "audio" || a.CodecName != "aac" || a.SampleRate != "16000" || a.Channels != 1 {
			t.Fatalf("unexpected audio stream: %+v", a)
		}
	})

	t.Run("ModeVideoOnly produces faststart hvc1 video-only MP4", func(t *testing.T) {
		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:       "front",
			SourceKind:   "playback",
			Owner:        "alice",
			RequiredPerm: config.PermPlayback,
			Mode:         ModeVideoOnly,
			OnState:      func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start(ModeVideoOnly): %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)

		sess.PushVideo(videoAUs[0])
		waitForState(t, states, StateRecording)
		for _, au := range videoAUs[1:] {
			sess.PushVideo(au)
		}
		// Audio pushed in ModeVideoOnly must be ignored cleanly.
		sess.PushAudio(audioChunks[0])

		sess.Stop()
		ready := waitForState(t, states, StateReady)
		<-sess.Done()

		f, meta, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermPlayback)
		if err != nil {
			t.Fatalf("OpenArtifact: %v", err)
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("read artifact: %v", err)
		}
		if meta.ContentType != "video/mp4" {
			t.Fatalf("ContentType = %q, want video/mp4", meta.ContentType)
		}

		assertMoovBeforeMdat(t, data)
		filePath := filepath.Join(mgr.recDir, string(ready.ID)+".mp4")
		probe := runFFprobe(t, filePath)
		assertFFmpegDecodesCleanly(t, filePath)

		if len(probe.Streams) != 1 {
			t.Fatalf("ModeVideoOnly stream count = %d, want 1: %+v", len(probe.Streams), probe.Streams)
		}
		v := probe.Streams[0]
		if v.CodecType != "video" || v.CodecName != "hevc" || v.CodecTagString != "hvc1" || v.Width != 160 || v.Height != 120 {
			t.Fatalf("unexpected video stream: %+v", v)
		}
	})

	t.Run("ModeAudioOnly produces ADTS 16 kHz mono AAC", func(t *testing.T) {
		states := make(chan StatusUpdate, 8)
		sess, err := mgr.Start(StartOptions{
			Camera:       "front",
			SourceKind:   "live",
			Owner:        "alice",
			RequiredPerm: config.PermLive,
			Mode:         ModeAudioOnly,
			OnState:      func(u StatusUpdate) { states <- u },
		})
		if err != nil {
			t.Fatalf("Start(ModeAudioOnly): %v", err)
		}
		waitForState(t, states, StateWaitingKeyframe)

		// Video ignored; first audio immediately enters StateRecording.
		sess.PushVideo(videoAUs[0])
		sess.PushAudio(audioChunks[0])
		waitForState(t, states, StateRecording)
		for _, chunk := range audioChunks[1:] {
			sess.PushAudio(chunk)
		}

		sess.Stop()
		ready := waitForState(t, states, StateReady)
		<-sess.Done()

		if ready.MimeType != "audio/aac" || !strings.HasSuffix(ready.Filename, ".aac") {
			t.Fatalf("unexpected ready update: %+v", ready)
		}
		f, meta, err := mgr.OpenArtifact(ready.ID, true, "alice", config.PermLive)
		if err != nil {
			t.Fatalf("OpenArtifact: %v", err)
		}
		data, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("read artifact: %v", err)
		}
		if meta.ContentType != "audio/aac" {
			t.Fatalf("ContentType = %q, want audio/aac", meta.ContentType)
		}
		// ADTS syncword is 12 bits of 1s: 0xFF 0xF*.
		if len(data) < 7 || data[0] != 0xFF || (data[1]&0xF0) != 0xF0 {
			t.Fatalf("missing ADTS syncword in .aac output (first bytes: %x)", data[:min(8, len(data))])
		}

		filePath := filepath.Join(mgr.recDir, string(ready.ID)+".aac")
		probe := runFFprobe(t, filePath)
		assertFFmpegDecodesCleanly(t, filePath)

		if probe.Format.FormatName != "aac" {
			t.Fatalf("format_name = %q, want aac", probe.Format.FormatName)
		}
		if len(probe.Streams) != 1 {
			t.Fatalf("ModeAudioOnly stream count = %d, want 1: %+v", len(probe.Streams), probe.Streams)
		}
		a := probe.Streams[0]
		if a.CodecType != "audio" || a.CodecName != "aac" || a.SampleRate != "16000" || a.Channels != 1 {
			t.Fatalf("unexpected audio stream: %+v", a)
		}
	})
}
