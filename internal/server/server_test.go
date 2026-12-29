package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/netheril96/tplink-rtc/internal/auth"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/hub"
	"github.com/netheril96/tplink-rtc/internal/playback"
	"github.com/netheril96/tplink-rtc/internal/ptz"
	"github.com/netheril96/tplink-rtc/internal/rtc"
	"github.com/netheril96/tplink-rtc/internal/rtsp"
	"github.com/netheril96/tplink-rtc/internal/server/www"
	"github.com/netheril96/tplink-rtc/internal/tplinkhttp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

const (
	testEventTimeout  = 15 * time.Second
	testWebRTCTimeout = 20 * time.Second
)

// --- Test Fakes ---

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{
		clk:      c,
		ch:       make(chan time.Time, 1),
		resetCh:  make(chan struct{}, 1),
		deadline: c.now.Add(d),
		active:   true,
	}
	if d <= 0 {
		t.active = false
		t.ch <- c.now
	}
	c.timers = append(c.timers, t)
	return t
}

func (c *fakeClock) NewTicker(time.Duration) clock.Ticker {
	panic("fakeClock.NewTicker not implemented")
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	for _, t := range c.timers {
		if t.active && !now.Before(t.deadline) {
			t.active = false
			select {
			case t.ch <- now:
			default:
			}
		}
	}
	c.mu.Unlock()
}

type fakeTimer struct {
	clk      *fakeClock
	ch       chan time.Time
	resetCh  chan struct{}
	deadline time.Time
	active   bool
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	was := t.active
	t.active = false
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	was := t.active
	t.deadline = t.clk.now.Add(d)
	if d <= 0 {
		t.active = false
		select {
		case t.ch <- t.clk.now:
		default:
		}
	} else {
		t.active = true
	}
	select {
	case t.resetCh <- struct{}{}:
	default:
	}
	return was
}

type fakeDiscoverer struct {
	mu            sync.Mutex
	dateCalls     []fakeDateCall
	eventCalls    []fakeEventCall
	searchDatesFn func(ctx context.Context, cam config.CameraName, dates tplinkhttp.DateRange, tz tplinkhttp.TimezoneOffset, bypassCache bool) ([]string, error)
	getEventsFn   func(ctx context.Context, cam config.CameraName, window tplinkhttp.TimeRange, bypassCache bool) ([]tplinkhttp.Event, error)
}

type fakeDateCall struct {
	cam         config.CameraName
	dates       tplinkhttp.DateRange
	tz          tplinkhttp.TimezoneOffset
	bypassCache bool
}

type fakeEventCall struct {
	cam         config.CameraName
	window      tplinkhttp.TimeRange
	bypassCache bool
}

func (f *fakeDiscoverer) SearchDates(ctx context.Context, cam config.CameraName, dates tplinkhttp.DateRange, tz tplinkhttp.TimezoneOffset, bypassCache bool) ([]string, error) {
	f.mu.Lock()
	f.dateCalls = append(f.dateCalls, fakeDateCall{cam: cam, dates: dates, tz: tz, bypassCache: bypassCache})
	fn := f.searchDatesFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cam, dates, tz, bypassCache)
	}
	return []string{"20261224", "20261225"}, nil
}

func (f *fakeDiscoverer) GetEvents(ctx context.Context, cam config.CameraName, window tplinkhttp.TimeRange, bypassCache bool) ([]tplinkhttp.Event, error) {
	f.mu.Lock()
	f.eventCalls = append(f.eventCalls, fakeEventCall{cam: cam, window: window, bypassCache: bypassCache})
	fn := f.getEventsFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cam, window, bypassCache)
	}
	return []tplinkhttp.Event{{Start: window.Start(), End: window.Start() + 60, Type: tplinkhttp.EventPerson}}, nil
}

type fakePlaybackService struct {
	mu       sync.Mutex
	openFn   func(cam config.CameraName, sink playback.MediaSink, cb playback.SessionCallbacks) (playback.Session, error)
	sessions []*fakePlaybackSession
	opened   chan *fakePlaybackSession
}

func newFakePlaybackService() *fakePlaybackService {
	return &fakePlaybackService{
		opened: make(chan *fakePlaybackSession, 16),
	}
}

func (f *fakePlaybackService) Open(cam config.CameraName, sink playback.MediaSink, cb playback.SessionCallbacks) (playback.Session, error) {
	f.mu.Lock()
	fn := f.openFn
	f.mu.Unlock()
	if fn != nil {
		return fn(cam, sink, cb)
	}
	s := newFakePlaybackSession(cam, sink, cb)
	f.mu.Lock()
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	select {
	case f.opened <- s:
	default:
	}
	return s, nil
}

func (f *fakePlaybackService) Close() error { return nil }

type fakePlaybackSession struct {
	cam  config.CameraName
	sink playback.MediaSink
	cb   playback.SessionCallbacks

	mu        sync.Mutex
	playFn    func(ctx context.Context, req playback.PlayRequest) error
	pauseFn   func(ctx context.Context, gen uint64) error
	plays     []playback.PlayRequest
	pauses    []uint64
	liveState playback.State
	lastTime  int64
	lastSc    playback.Scale
	rawSink   playback.RawMediaSink

	closed    atomic.Bool
	closedCh  chan struct{}
	closeOnce sync.Once
}

func newFakePlaybackSession(cam config.CameraName, sink playback.MediaSink, cb playback.SessionCallbacks) *fakePlaybackSession {
	return &fakePlaybackSession{
		cam:       cam,
		sink:      sink,
		cb:        cb,
		liveState: playback.StateIdle,
		closedCh:  make(chan struct{}),
	}
}

func (s *fakePlaybackSession) Play(ctx context.Context, req playback.PlayRequest) error {
	s.mu.Lock()
	s.plays = append(s.plays, req)
	s.liveState = playback.StatePlaying
	s.lastTime = req.Start
	s.lastSc = req.Scale
	fn := s.playFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	if s.cb.OnStateChange != nil {
		s.cb.OnStateChange(playback.StateUpdate{
			State: playback.StatePlaying,
			Time:  req.Start,
			Scale: req.Scale,
			Gen:   req.Gen,
		})
	}
	return nil
}

func (s *fakePlaybackSession) Pause(ctx context.Context, gen uint64) error {
	s.mu.Lock()
	s.pauses = append(s.pauses, gen)
	s.liveState = playback.StatePaused
	lt := s.lastTime
	ls := s.lastSc
	fn := s.pauseFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, gen)
	}
	if s.cb.OnStateChange != nil {
		s.cb.OnStateChange(playback.StateUpdate{
			State: playback.StatePaused,
			Time:  lt,
			Scale: ls,
			Gen:   gen,
		})
	}
	return nil
}

func (s *fakePlaybackSession) SetRawMediaSink(sink playback.RawMediaSink) {
	s.mu.Lock()
	s.rawSink = sink
	s.mu.Unlock()
}

func (s *fakePlaybackSession) CurrentPlaybackInfo() (playback.State, playback.Scale, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveState, s.lastSc, s.lastTime
}

func (s *fakePlaybackSession) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.mu.Lock()
		s.liveState = playback.StateIdle
		s.rawSink = nil
		s.mu.Unlock()
		close(s.closedCh)
	})
	return nil
}

type fakePTZ struct {
	mu              sync.Mutex
	moves           []ptzMoveCall
	zoomGets        []config.CameraName
	zoomSteps       []ptzZoomStepCall
	handler         func(ctx context.Context, cam config.CameraName, pan, tilt, zoom float64) error
	getZoomHandler  func(ctx context.Context, cam config.CameraName) (ptz.ZoomStatus, error)
	stepZoomHandler func(ctx context.Context, cam config.CameraName, dir ptz.ZoomDirection) (ptz.ZoomStatus, error)
}

var _ ptz.Controller = (*fakePTZ)(nil)

type ptzMoveCall struct {
	cam             config.CameraName
	pan, tilt, zoom float64
}

type ptzZoomStepCall struct {
	cam config.CameraName
	dir ptz.ZoomDirection
}

func (f *fakePTZ) Move(ctx context.Context, cam config.CameraName, pan, tilt, zoom float64) error {
	f.mu.Lock()
	f.moves = append(f.moves, ptzMoveCall{cam: cam, pan: pan, tilt: tilt, zoom: zoom})
	fn := f.handler
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cam, pan, tilt, zoom)
	}
	return nil
}

func (f *fakePTZ) GetZoom(ctx context.Context, cam config.CameraName) (ptz.ZoomStatus, error) {
	f.mu.Lock()
	f.zoomGets = append(f.zoomGets, cam)
	fn := f.getZoomHandler
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cam)
	}
	return ptz.ZoomStatus{Zoom: 0, Level: 0, MaxLevel: 11}, nil
}

func (f *fakePTZ) StepZoom(ctx context.Context, cam config.CameraName, dir ptz.ZoomDirection) (ptz.ZoomStatus, error) {
	f.mu.Lock()
	f.zoomSteps = append(f.zoomSteps, ptzZoomStepCall{cam: cam, dir: dir})
	fn := f.stepZoomHandler
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cam, dir)
	}
	return ptz.ZoomStatus{Zoom: 0.0775, Level: 1, MaxLevel: 11}, nil
}

type noopSource struct{}

func (noopSource) Run(ctx context.Context, _ rtsp.Handler) error {
	<-ctx.Done()
	return ctx.Err()
}

type stubTalkSession struct {
	done      chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
}

func newStubTalkSession() *stubTalkSession {
	return &stubTalkSession{done: make(chan struct{})}
}

func (s *stubTalkSession) WriteOpus([]byte) error { return nil }
func (s *stubTalkSession) Done() <-chan struct{}  { return s.done }
func (s *stubTalkSession) Err() error             { return nil }
func (s *stubTalkSession) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.done)
	})
	return nil
}

func testConfig(tcpListen, unixListen string, unixMode config.UnixMode, withAuth bool) *config.Config {
	cfg := &config.Config{
		HTTP: config.HTTPConfig{
			Listen:     tcpListen,
			UnixListen: unixListen,
			UnixMode:   unixMode,
		},
		WebRTC: config.WebRTCConfig{
			Listen: "",
			ICEServers: []config.ICEServer{
				{URLs: []string{"stun:stun.cloudflare.com:3478"}},
			},
		},
		Cameras: map[config.CameraName]config.CameraConfig{
			"living_room": {
				Host:      "10.88.40.31",
				RTSPPort:  554,
				RTSPPath:  "/stream1",
				User:      "admin",
				Password:  config.NewSecretString("SuperSecretCam!1"),
				IdleGrace: 0,
				Talk:      config.TalkConfig{Enabled: true, Port: 554, SampleRate: 32},
				PTZ:       config.PTZConfig{Enabled: true, Port: 2020},
			},
			"porch": {
				Host:      "10.88.40.32",
				RTSPPort:  554,
				RTSPPath:  "/stream1",
				User:      "admin",
				Password:  config.NewSecretString("SuperSecretCam!2"),
				IdleGrace: 0,
				Talk:      config.TalkConfig{Enabled: false, Port: 554, SampleRate: 32},
				PTZ:       config.PTZConfig{Enabled: false, Port: 2020},
			},
		},
	}
	if withAuth {
		cfg.Auth = &config.AuthConfig{
			Users: []config.AuthUser{
				{
					Username:    "admin",
					Password:    config.NewSecretString("topsecret-login"),
					Permissions: config.PermAll,
				},
			},
			CookieSecret: config.NewSecretBytes(bytes.Repeat([]byte("k"), 32)),
			CookieSecure: config.CookieSecureAuto,
			CookieTTL:    24 * time.Hour,
		}
	}
	return cfg
}

func newTestServerBundle(t *testing.T, cfg *config.Config, ptzCtrl ptz.Controller) (*Server, *hub.Hub, *rtc.Engine) {
	t.Helper()
	guard, err := auth.New(cfg.Auth, cfg.HTTP, clock.Real(), auth.WithLoginTemplate(www.LoginTemplate()))
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	h := hub.New(
		cfg.Cameras,
		hub.WithSourceFactory(func(config.CameraConfig, clock.Clock) (hub.Source, error) {
			return noopSource{}, nil
		}),
		hub.WithTalkOpener(func(context.Context, config.CameraConfig) (hub.TalkSession, error) {
			return newStubTalkSession(), nil
		}),
	)
	eng, err := rtc.NewEngine(cfg.WebRTC, rtc.WithIncludeLoopback(true))
	if err != nil {
		_ = h.Close()
		t.Fatalf("rtc.NewEngine: %v", err)
	}
	if ptzCtrl == nil {
		ptzCtrl = &fakePTZ{}
	}
	srv, err := New(cfg, guard, h, eng, ptzCtrl, &fakeDiscoverer{}, newFakePlaybackService())
	if err != nil {
		_ = eng.Close()
		_ = h.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testEventTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = eng.Close()
		_ = h.Close()
	})
	return srv, h, eng
}

func unixHTTPClient(sockPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newClientWebRTCAPI(t *testing.T) *webrtc.API {
	t.Helper()
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000},
		PayloadType:        100,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatalf("register H265: %v", err)
	}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatalf("register Opus: %v", err)
	}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000},
		PayloadType:        0,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatalf("register PCMU: %v", err)
	}
	s := webrtc.SettingEngine{}
	s.SetDTLSInsecureSkipHelloVerify(true)
	s.SetIncludeLoopbackCandidate(true)
	return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(s))
}

// --- UDS Safety, Permissions & SameFile Shutdown Tests ---

func TestUnixSocketSafetyModesAndSameFileShutdown(t *testing.T) {
	t.Parallel()

	t.Run("spaces_mode_stale_cleanup", func(t *testing.T) {
		t.Parallel()
		base, err := os.MkdirTemp("", "rtc sock ")
		if err != nil {
			t.Fatalf("mkdirtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		sockPath := filepath.Join(base, "my rtc.sock")

		// Pre-create a stale Unix socket to verify Start cleanly replaces stale sockets.
		staleLn, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("create stale socket: %v", err)
		}
		staleLn.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = staleLn.Close()

		cfg := testConfig("", sockPath, config.UnixMode(0o660), false)
		srv, _, _ := newTestServerBundle(t, cfg, nil)
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}

		info, err := os.Lstat(sockPath)
		if err != nil {
			t.Fatalf("lstat socket: %v", err)
		}
		if info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("expected socket mode, got %s", info.Mode())
		}
		if gotPerm := info.Mode().Perm(); gotPerm != 0o660 {
			t.Fatalf("socket perm = %04o, want 0660", gotPerm)
		}

		ctx, cancel := context.WithTimeout(context.Background(), testEventTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected socket to be unlinked on shutdown, got err=%v", err)
		}
	})

	t.Run("default unix_mode 0770 applied and refuses to unlink non-socket files or symlinks", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()

		// Regular file must NOT be unlinked.
		regPath := filepath.Join(dir, "regular.file")
		if err := os.WriteFile(regPath, []byte("keep-me"), 0o600); err != nil {
			t.Fatalf("write regular file: %v", err)
		}
		cfgReg := testConfig("127.0.0.1:0", regPath, config.DefaultUnixMode, false)
		srvReg, _, _ := newTestServerBundle(t, cfgReg, nil)
		if err := srvReg.Start(); err == nil {
			t.Fatal("expected Start to refuse overwriting a regular file")
		}
		data, err := os.ReadFile(regPath)
		if err != nil || string(data) != "keep-me" {
			t.Fatalf("regular file was altered or removed: data=%q err=%v", data, err)
		}

		// Symlink must NOT be unlinked.
		symPath := filepath.Join(dir, "link.sock")
		if err := os.Symlink(regPath, symPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		cfgSym := testConfig("", symPath, config.DefaultUnixMode, false)
		srvSym, _, _ := newTestServerBundle(t, cfgSym, nil)
		if err := srvSym.Start(); err == nil {
			t.Fatal("expected Start to refuse overwriting a symlink")
		}
		if _, err := os.Lstat(symPath); err != nil {
			t.Fatalf("symlink should remain untouched: %v", err)
		}

		// Valid default mode 0770 socket.
		sockPath := filepath.Join(dir, "default.sock")
		cfgOK := testConfig("", sockPath, config.DefaultUnixMode, false)
		srvOK, _, _ := newTestServerBundle(t, cfgOK, nil)
		if err := srvOK.Start(); err != nil {
			t.Fatalf("Start default 0770: %v", err)
		}
		info, err := os.Lstat(sockPath)
		if err != nil {
			t.Fatalf("lstat: %v", err)
		}
		if gotPerm := info.Mode().Perm(); gotPerm != 0o770 {
			t.Fatalf("socket perm = %04o, want 0770", gotPerm)
		}
	})

	t.Run("Shutdown does NOT unlink replacement socket when os.SameFile is false", func(t *testing.T) {
		t.Parallel()
		sockPath := filepath.Join(t.TempDir(), "replaced.sock")
		cfg := testConfig("", sockPath, config.DefaultUnixMode, false)
		srv, _, _ := newTestServerBundle(t, cfg, nil)
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Simulate replacement instance taking over sockPath before old instance shuts down.
		if err := os.Remove(sockPath); err != nil {
			t.Fatalf("remove original socket: %v", err)
		}
		replacementLn, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("create replacement socket: %v", err)
		}
		defer replacementLn.Close()

		ctx, cancel := context.WithTimeout(context.Background(), testEventTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if _, err := os.Lstat(sockPath); err != nil {
			t.Fatalf("replacement socket was mistakenly unlinked by old instance: %v", err)
		}
	})
}

// --- Full UDS + TCP Auth, Login/Logout, REST & Real WebSocket/WebRTC Signaling ---

func TestUDSAndTCPFullStackWithAuthLoginLogoutAndWebSocket(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "uds space dir")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sockPath := filepath.Join(dir, "srv.sock")
	cfg := testConfig("127.0.0.1:0", sockPath, config.DefaultUnixMode, true)
	ptzFake := &fakePTZ{}
	srv, _, _ := newTestServerBundle(t, cfg, ptzFake)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	uClient := unixHTTPClient(sockPath)
	const host = "cam.example"

	// 1. Unauthenticated HTML navigation redirects to relative login.
	req, _ := http.NewRequest(http.MethodGet, "http://"+host+"/index.html", nil)
	req.Header.Set("Accept", "text/html")
	resp, err := uClient.Do(req)
	if err != nil {
		t.Fatalf("GET /index.html unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unauth HTML status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "login?next=index.html" {
		t.Fatalf("unauth HTML Location = %q, want relative login redirect", loc)
	}

	// 2. Unauthenticated API request receives 401 without WWW-Authenticate.
	resp, err = uClient.Get("http://" + host + "/api/streams")
	if err != nil {
		t.Fatalf("GET /api/streams unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth API status = %d, want 401", resp.StatusCode)
	}
	if wwwAuth := resp.Header.Get("WWW-Authenticate"); wwwAuth != "" {
		t.Fatalf("unexpected WWW-Authenticate header: %q", wwwAuth)
	}

	// 3. Unauthenticated PWA boot assets are exempted.
	for _, path := range []string{"/manifest.webmanifest", "/icon-180.png", "/icon-192.png", "/icon-512.png", "/icon.svg"} {
		r, err := uClient.Get("http://" + host + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("PWA asset %s unauth status = %d, want 200", path, r.StatusCode)
		}
	}

	// 4. POST /login over UDS with X-Forwarded-Proto: https sets Secure cookie (cookie_secure: auto).
	form := url.Values{"username": {"admin"}, "password": {"topsecret-login"}, "next": {"index.html"}}
	loginReq, _ := http.NewRequest(http.MethodPost, "http://"+host+"/login", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.Header.Set("Origin", "https://"+host)
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	loginResp, err := uClient.Do(loginReq)
	if err != nil {
		t.Fatalf("POST /login over UDS: %v", err)
	}
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /login status = %d, want 303", loginResp.StatusCode)
	}
	var authCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == auth.CookieName {
			authCookie = c
		}
	}
	if authCookie == nil || !authCookie.HttpOnly || !authCookie.Secure {
		t.Fatalf("expected HttpOnly+Secure cookie over UDS with X-Forwarded-Proto:https, got %+v", authCookie)
	}

	// 5. Verify spoofed X-Forwarded-Proto: https over TCP does NOT set Secure!
	tcpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	tcpAddr := srv.TCPAddr()
	tcpLoginReq, _ := http.NewRequest(http.MethodPost, "http://"+tcpAddr+"/login", strings.NewReader(form.Encode()))
	tcpLoginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tcpLoginReq.Header.Set("Origin", "http://"+tcpAddr)
	tcpLoginReq.Header.Set("X-Forwarded-Proto", "https")
	tcpLoginResp, err := tcpClient.Do(tcpLoginReq)
	if err != nil {
		t.Fatalf("POST /login over TCP: %v", err)
	}
	_ = tcpLoginResp.Body.Close()
	var tcpCookie *http.Cookie
	for _, c := range tcpLoginResp.Cookies() {
		if c.Name == auth.CookieName {
			tcpCookie = c
		}
	}
	if tcpCookie == nil || tcpCookie.Secure {
		t.Fatalf("TCP login with spoofed X-Forwarded-Proto must NOT set Secure cookie: %+v", tcpCookie)
	}

	// 6. Authenticated GET /api/streams & GET /api/webrtc/ice over UDS.
	streamsReq, _ := http.NewRequest(http.MethodGet, "http://"+host+"/api/streams", nil)
	streamsReq.AddCookie(authCookie)
	streamsResp, err := uClient.Do(streamsReq)
	if err != nil {
		t.Fatalf("GET /api/streams: %v", err)
	}
	streamsBody, _ := io.ReadAll(streamsResp.Body)
	_ = streamsResp.Body.Close()
	if streamsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/streams status = %d", streamsResp.StatusCode)
	}
	if bytes.Contains(streamsBody, []byte("SuperSecretCam")) || bytes.Contains(streamsBody, []byte("10.88.40.31")) {
		t.Fatalf("/api/streams leaked credentials or IP: %s", streamsBody)
	}
	var streamsParsed streamsResponse
	if err := json.Unmarshal(streamsBody, &streamsParsed); err != nil {
		t.Fatalf("decode /api/streams: %v", err)
	}
	if !streamsParsed.AuthEnabled || !streamsParsed.Cameras["living_room"].PTZ || !streamsParsed.Cameras["living_room"].Talk {
		t.Fatalf("unexpected /api/streams payload: %+v", streamsParsed)
	}

	iceReq, _ := http.NewRequest(http.MethodGet, "http://"+host+"/api/webrtc/ice", nil)
	iceReq.AddCookie(authCookie)
	iceResp, err := uClient.Do(iceReq)
	if err != nil {
		t.Fatalf("GET /api/webrtc/ice: %v", err)
	}
	iceBody, _ := io.ReadAll(iceResp.Body)
	_ = iceResp.Body.Close()
	if iceResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/webrtc/ice status = %d", iceResp.StatusCode)
	}
	if cc := iceResp.Header.Get("Cache-Control"); cc != "private, max-age=3600" {
		t.Fatalf("ICE Cache-Control = %q, want private, max-age=3600", cc)
	}
	var iceList []map[string]any
	if err := json.Unmarshal(iceBody, &iceList); err != nil || len(iceList) != 1 {
		t.Fatalf("unexpected ICE JSON %s (err=%v)", iceBody, err)
	}
	if _, ok := iceList[0]["urls"]; !ok {
		t.Fatalf("ICE JSON missing lowercase 'urls' key: %s", iceBody)
	}

	// 7. Authenticated POST /api/ptz over UDS.
	ptzReq, _ := http.NewRequest(http.MethodPost, "http://"+host+"/api/ptz", strings.NewReader(`{"name":"living_room","p":0.05,"t":-0.1,"z":0}`))
	ptzReq.Header.Set("Content-Type", "application/json")
	ptzReq.Header.Set("Origin", "https://"+host)
	ptzReq.AddCookie(authCookie)
	ptzResp, err := uClient.Do(ptzReq)
	if err != nil {
		t.Fatalf("POST /api/ptz: %v", err)
	}
	_ = ptzResp.Body.Close()
	if ptzResp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /api/ptz status = %d, want 204", ptzResp.StatusCode)
	}

	// 8. Real WebSocket signaling + WebRTC offer/answer + Talk preemption over UDS!
	dialer := websocket.Dialer{
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	wsHeaders := http.Header{
		"Origin": {"https://" + host},
		"Cookie": {authCookie.Name + "=" + authCookie.Value},
	}

	// Unknown camera returns 404 before WS upgrade.
	if _, resp404, err := dialer.Dial("ws://"+host+"/api/ws?src=unknown_cam", wsHeaders); err == nil || resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown WS camera: err=%v resp=%v, want 404", err, resp404)
	}

	ws1, _, err := dialer.Dial("ws://"+host+"/api/ws?src=living_room", wsHeaders)
	if err != nil {
		t.Fatalf("dial WS 1 over UDS: %v", err)
	}
	defer ws1.Close()

	clientAPI := newClientWebRTCAPI(t)
	makeMicOffer := func() string {
		pc, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("client PC: %v", err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
		_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		return offer.SDP
	}

	readUntilType := func(conn *websocket.Conn, wantType string) map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(testEventTimeout))
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("WS read waiting for %q: %v", wantType, err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal WS msg: %v", err)
			}
			if m["type"] == wantType {
				return m
			}
		}
	}

	// Viewer 1 sends offer with active mic -> gets answer + talk/state(started).
	if err := ws1.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": makeMicOffer()}); err != nil {
		t.Fatalf("ws1 write offer: %v", err)
	}
	ans1 := readUntilType(ws1, "webrtc/answer")
	if sdpStr, _ := ans1["sdp"].(string); !strings.Contains(sdpStr, "H265/90000") || !strings.Contains(sdpStr, "opus/48000") || strings.Contains(sdpStr, "PCMU/8000") {
		t.Fatalf("ws1 answer missing expected H265/Opus codecs or leaked PCMU: %s", sdpStr)
	}
	st1 := readUntilType(ws1, "talk/state")
	if st1["active"] != true || st1["reason"] != string(hub.TalkReasonStarted) {
		t.Fatalf("ws1 talk/state = %+v, want active=true started", st1)
	}

	// Viewer 2 connects and preempts Viewer 1!
	ws2, _, err := dialer.Dial("ws://"+host+"/api/ws?src=living_room", wsHeaders)
	if err != nil {
		t.Fatalf("dial WS 2 over UDS: %v", err)
	}
	defer ws2.Close()

	if err := ws2.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": makeMicOffer()}); err != nil {
		t.Fatalf("ws2 write offer: %v", err)
	}
	_ = readUntilType(ws2, "webrtc/answer")
	st2 := readUntilType(ws2, "talk/state")
	if st2["active"] != true || st2["reason"] != string(hub.TalkReasonStarted) {
		t.Fatalf("ws2 talk/state = %+v, want active=true started", st2)
	}
	st1Preempt := readUntilType(ws1, "talk/state")
	if st1Preempt["active"] != false || st1Preempt["reason"] != string(hub.TalkReasonPreempted) {
		t.Fatalf("ws1 preempted talk/state = %+v, want active=false preempted", st1Preempt)
	}

	// Viewer 2 sends explicit talk/stop -> receives talk/state(stopped).
	if err := ws2.WriteJSON(map[string]any{"type": "talk/stop"}); err != nil {
		t.Fatalf("ws2 write talk/stop: %v", err)
	}
	st2Stopped := readUntilType(ws2, "talk/state")
	if st2Stopped["active"] != false || st2Stopped["reason"] != string(hub.TalkReasonStopped) {
		t.Fatalf("ws2 stopped talk/state = %+v, want active=false stopped", st2Stopped)
	}

	// 9. Malformed JSON and unknown WS message type return structured error and close cleanly.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"malformed_json", "{not-json"},
		{"unknown_type", `{"type":"bogus/msg"}`},
		{"bad_initial_offer", `{"type":"webrtc/offer","sdp":"not-an-sdp"}`},
	} {
		wBad, _, err := dialer.Dial("ws://"+host+"/api/ws?src=living_room", wsHeaders)
		if err != nil {
			t.Fatalf("dial WS for %s: %v", tc.name, err)
		}
		if err := wBad.WriteMessage(websocket.TextMessage, []byte(tc.raw)); err != nil {
			_ = wBad.Close()
			t.Fatalf("write %s: %v", tc.name, err)
		}
		errMsg := readUntilType(wBad, "error")
		if msgStr, _ := errMsg["message"].(string); msgStr == "" {
			_ = wBad.Close()
			t.Fatalf("%s: expected non-empty error message, got %+v", tc.name, errMsg)
		}
		_ = wBad.Close()
	}

	// 10. POST /logout clears cookie and redirects to login.
	logoutReq, _ := http.NewRequest(http.MethodPost, "http://"+host+"/logout", nil)
	logoutReq.Header.Set("Origin", "https://"+host)
	logoutReq.AddCookie(authCookie)
	logoutResp, err := uClient.Do(logoutReq)
	if err != nil {
		t.Fatalf("POST /logout: %v", err)
	}
	_ = logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusSeeOther || logoutResp.Header.Get("Location") != "login" {
		t.Fatalf("POST /logout status=%d loc=%q, want 303 login", logoutResp.StatusCode, logoutResp.Header.Get("Location"))
	}
}

// --- Always-On Origin/CSRF Protection With Built-In Auth Disabled ---

func TestOriginCSRFEnforcedWhenAuthDisabled(t *testing.T) {
	t.Parallel()

	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	cfg.HTTP.AllowedOrigins = []string{"https://allowed.example"}
	srv, _, _ := newTestServerBundle(t, cfg, nil)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	addr := srv.TCPAddr()
	client := &http.Client{}

	// Auth disabled -> /login and /logout return 404.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/login"},
		{http.MethodPost, "/login"},
		{http.MethodPost, "/logout"},
	} {
		req, _ := http.NewRequest(tc.method, "http://"+addr+tc.path, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s with auth disabled = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}

	// GET /api/streams reports auth_enabled: false.
	resp, err := client.Get("http://" + addr + "/api/streams")
	if err != nil {
		t.Fatalf("GET /api/streams: %v", err)
	}
	var st streamsResponse
	_ = json.NewDecoder(resp.Body).Decode(&st)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || st.AuthEnabled {
		t.Fatalf("GET /api/streams = %d auth_enabled=%v, want 200 false", resp.StatusCode, st.AuthEnabled)
	}

	// POST /api/ptz CSRF checks with auth disabled.
	ptzBody := `{"name":"living_room","p":0.05,"t":0,"z":0}`
	for _, tc := range []struct {
		name       string
		origin     string
		secFetch   string
		withCookie bool
		wantStatus int
	}{
		{"cross_site_origin", "https://evil.example", "", false, http.StatusForbidden},
		{"sec_fetch_cross_site_no_origin", "", "cross-site", false, http.StatusForbidden},
		{"missing_origin_with_cookie", "", "", true, http.StatusForbidden},
		{"same_origin", "http://" + addr, "same-origin", false, http.StatusNoContent},
		{"allowlisted_origin", "https://allowed.example", "cross-site", false, http.StatusNoContent},
	} {
		t.Run("PTZ_"+tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/api/ptz", strings.NewReader(ptzBody))
			req.Header.Set("Content-Type", "application/json")
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.secFetch != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetch)
			}
			if tc.withCookie {
				req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: "v1.x.y"})
			}
			r, err := client.Do(req)
			if err != nil {
				t.Fatalf("POST /api/ptz: %v", err)
			}
			_ = r.Body.Close()
			if r.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", r.StatusCode, tc.wantStatus)
			}
		})
	}

	// GET /api/ws CSWSH checks with auth disabled.
	for _, tc := range []struct {
		name      string
		origin    string
		wantAllow bool
	}{
		{"missing_origin_rejected", "", false},
		{"cross_site_origin_rejected", "https://evil.example", false},
		{"same_origin_allowed", "http://" + addr, true},
		{"allowlisted_origin_allowed", "https://allowed.example", true},
	} {
		t.Run("WS_"+tc.name, func(t *testing.T) {
			hdr := http.Header{}
			if tc.origin != "" {
				hdr.Set("Origin", tc.origin)
			}
			conn, wsResp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", hdr)
			if tc.wantAllow {
				if err != nil {
					t.Fatalf("expected WS upgrade to succeed, got err=%v resp=%v", err, wsResp)
				}
				_ = conn.Close()
			} else {
				if err == nil {
					_ = conn.Close()
					t.Fatal("expected WS upgrade to be rejected")
				}
				if wsResp == nil || wsResp.StatusCode != http.StatusForbidden {
					t.Fatalf("expected 403 Forbidden on rejected WS origin, got %v", wsResp)
				}
			}
		})
	}
}

// --- PTZ Endpoint Error Mapping & Limits ---

func TestPTZEndpointErrorMappingAndLimits(t *testing.T) {
	t.Parallel()

	ptzFake := &fakePTZ{
		handler: func(_ context.Context, cam config.CameraName, pan, tilt, zoom float64) error {
			switch cam {
			case "unknown":
				return ptz.ErrCameraNotFound
			case "porch":
				return ptz.ErrPTZDisabled
			case "upstream_fail":
				return errors.New("onvif camera down")
			default:
				if pan < -1 || pan > 1 || tilt < -1 || tilt > 1 || zoom < -1 || zoom > 1 {
					return ptz.ErrInvalidMove
				}
				return nil
			}
		},
	}

	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	srv, _, _ := newTestServerBundle(t, cfg, ptzFake)
	h := srv.Handler()

	send := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://cam.local/api/ptz", strings.NewReader(body))
		req.Header.Set("Origin", "http://cam.local")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	cases := []struct {
		name       string
		method     string
		body       string
		wantStatus int
	}{
		{"wrong_method", http.MethodGet, "", http.StatusMethodNotAllowed},
		{"unknown_camera_404", http.MethodPost, `{"name":"unknown","p":0,"t":0,"z":0}`, http.StatusNotFound},
		{"disabled_ptz_400", http.MethodPost, `{"name":"porch","p":0,"t":0,"z":0}`, http.StatusBadRequest},
		{"invalid_bounds_400", http.MethodPost, `{"name":"living_room","p":1.5,"t":0,"z":0}`, http.StatusBadRequest},
		{"malformed_json_400", http.MethodPost, `{bad json`, http.StatusBadRequest},
		{"unknown_field_400", http.MethodPost, `{"name":"living_room","p":0,"t":0,"z":0,"extra":1}`, http.StatusBadRequest},
		{"trailing_tokens_400", http.MethodPost, `{"name":"living_room","p":0,"t":0,"z":0}{"a":1}`, http.StatusBadRequest},
		{"invalid_camera_name_400", http.MethodPost, `{"name":"../bad","p":0,"t":0,"z":0}`, http.StatusBadRequest},
		{"oversized_body_413", http.MethodPost, `{"name":"` + strings.Repeat("a", maxPTZBodyBytes+10) + `"}`, http.StatusRequestEntityTooLarge},
		{"upstream_error_502", http.MethodPost, `{"name":"upstream_fail","p":0,"t":0,"z":0}`, http.StatusBadGateway},
		{"valid_move_204", http.MethodPost, `{"name":"living_room","p":0.05,"t":-0.1,"z":0}`, http.StatusNoContent},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := send(tc.method, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("%s: status = %d (body=%q), want %d", tc.name, rec.Code, rec.Body.String(), tc.wantStatus)
			}
		})
	}
}

func TestHandlePTZZoomContract(t *testing.T) {
	t.Parallel()

	ptzFake := &fakePTZ{
		handler: func(_ context.Context, cam config.CameraName, pan, tilt, zoom float64) error {
			if pan < -1 || pan > 1 || tilt < -1 || tilt > 1 || zoom < -1 || zoom > 1 {
				return ptz.ErrInvalidMove
			}
			switch cam {
			case "porch":
				return ptz.ErrPTZDisabled
			case "upstream_fail":
				return errors.New("onvif SOAP fault")
			default:
				return nil
			}
		},
	}

	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	cfg.Auth = &config.AuthConfig{
		Users: []config.AuthUser{
			{
				Username:    "ptz_user",
				Password:    config.NewSecretString("ptz-pass"),
				Permissions: config.PermLive | config.PermPTZ,
			},
			{
				Username:    "no_ptz_user",
				Password:    config.NewSecretString("no-ptz-pass"),
				Permissions: config.PermLive | config.PermTalk | config.PermPlayback,
			},
		},
		CookieSecret: config.NewSecretBytes(bytes.Repeat([]byte("z"), 32)),
		CookieSecure: config.CookieSecureFalse,
		CookieTTL:    24 * time.Hour,
	}

	srv, _, _ := newTestServerBundle(t, cfg, ptzFake)
	h := srv.Handler()

	send := func(user, pass, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://cam.local/api/ptz", strings.NewReader(body))
		req.SetBasicAuth(user, pass)
		req.Header.Set("Origin", "http://cam.local")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	movesSnapshot := func() []ptzMoveCall {
		ptzFake.mu.Lock()
		defer ptzFake.mu.Unlock()
		out := make([]ptzMoveCall, len(ptzFake.moves))
		copy(out, ptzFake.moves)
		return out
	}

	// 1. Valid zoom-in (+0.1) and zoom-out (-0.1) return 204 No Content with Cache-Control: no-store
	//    and forward exact (0, 0, ±0.1) to ptz.Controller.Move.
	for _, tc := range []struct {
		name     string
		body     string
		wantZoom float64
	}{
		{"zoom_in_204", `{"name":"living_room","p":0,"t":0,"z":0.1}`, 0.1},
		{"zoom_out_204", `{"name":"living_room","p":0,"t":0,"z":-0.1}`, -0.1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(movesSnapshot())
			rec := send("ptz_user", "ptz-pass", tc.body)
			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d (body=%q), want 204", rec.Code, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", cc)
			}
			moves := movesSnapshot()
			if len(moves) != before+1 {
				t.Fatalf("expected 1 new Move call, got %d", len(moves)-before)
			}
			got := moves[len(moves)-1]
			want := ptzMoveCall{cam: "living_room", pan: 0, tilt: 0, zoom: tc.wantZoom}
			if got != want {
				t.Fatalf("forwarded move = %+v, want %+v", got, want)
			}
		})
	}

	// 2. Out-of-range zoom (z: 1.5, z: -1.5) returns 400 Bad Request via ptz.ErrInvalidMove.
	for _, tc := range []struct {
		name     string
		body     string
		wantZoom float64
	}{
		{"zoom_above_max_400", `{"name":"living_room","p":0,"t":0,"z":1.5}`, 1.5},
		{"zoom_below_min_400", `{"name":"living_room","p":0,"t":0,"z":-1.5}`, -1.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(movesSnapshot())
			rec := send("ptz_user", "ptz-pass", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d (body=%q), want 400", rec.Code, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", cc)
			}
			moves := movesSnapshot()
			if len(moves) != before+1 {
				t.Fatalf("expected controller to receive move for validation, got delta=%d", len(moves)-before)
			}
			if got := moves[len(moves)-1]; got.zoom != tc.wantZoom {
				t.Fatalf("forwarded zoom = %v, want %v", got.zoom, tc.wantZoom)
			}
		})
	}

	// 3. Disabled PTZ camera returns 400 Bad Request via ptz.ErrPTZDisabled.
	t.Run("disabled_ptz_camera_400", func(t *testing.T) {
		rec := send("ptz_user", "ptz-pass", `{"name":"porch","p":0,"t":0,"z":0.1}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d (body=%q), want 400", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
	})

	// 4. User without PermPTZ returns 403 Forbidden (Cache-Control: no-store) without calling controller.
	t.Run("missing_perm_ptz_403", func(t *testing.T) {
		before := len(movesSnapshot())
		rec := send("no_ptz_user", "no-ptz-pass", `{"name":"living_room","p":0,"t":0,"z":0.1}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d (body=%q), want 403", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		if after := len(movesSnapshot()); after != before {
			t.Fatalf("ptzCtrl.Move invoked despite 403 Forbidden (calls delta=%d)", after-before)
		}
	})

	// 5. Upstream ONVIF failure returns 502 Bad Gateway.
	t.Run("upstream_onvif_failure_502", func(t *testing.T) {
		rec := send("ptz_user", "ptz-pass", `{"name":"upstream_fail","p":0,"t":0,"z":0.1}`)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d (body=%q), want 502", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
	})
}

func TestHandlePTZZoomEndpoint(t *testing.T) {
	t.Parallel()

	ptzFake := &fakePTZ{
		getZoomHandler: func(_ context.Context, cam config.CameraName) (ptz.ZoomStatus, error) {
			switch cam {
			case "unknown":
				return ptz.ZoomStatus{}, ptz.ErrCameraNotFound
			case "porch":
				return ptz.ZoomStatus{}, ptz.ErrPTZDisabled
			case "upstream_fail":
				return ptz.ZoomStatus{}, errors.New("onvif GetStatus SOAP fault")
			default:
				return ptz.ZoomStatus{Zoom: 0.24, Level: 3, MaxLevel: 11}, nil
			}
		},
		stepZoomHandler: func(_ context.Context, cam config.CameraName, dir ptz.ZoomDirection) (ptz.ZoomStatus, error) {
			switch cam {
			case "unknown":
				return ptz.ZoomStatus{}, ptz.ErrCameraNotFound
			case "porch":
				return ptz.ZoomStatus{}, ptz.ErrPTZDisabled
			case "upstream_fail":
				return ptz.ZoomStatus{}, errors.New("onvif AbsoluteMove SOAP fault")
			}
			switch dir {
			case ptz.ZoomIn:
				return ptz.ZoomStatus{Zoom: 0.325, Level: 4, MaxLevel: 11}, nil
			case ptz.ZoomOut:
				return ptz.ZoomStatus{Zoom: 0.1575, Level: 2, MaxLevel: 11}, nil
			default:
				return ptz.ZoomStatus{}, ptz.ErrInvalidZoomDirection
			}
		},
	}

	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	cfg.Auth = &config.AuthConfig{
		Users: []config.AuthUser{
			{
				Username:    "ptz_user",
				Password:    config.NewSecretString("ptz-pass"),
				Permissions: config.PermLive | config.PermPTZ,
			},
			{
				Username:    "no_ptz_user",
				Password:    config.NewSecretString("no-ptz-pass"),
				Permissions: config.PermLive | config.PermTalk | config.PermPlayback,
			},
		},
		CookieSecret: config.NewSecretBytes(bytes.Repeat([]byte("q"), 32)),
		CookieSecure: config.CookieSecureFalse,
		CookieTTL:    24 * time.Hour,
	}

	srv, _, _ := newTestServerBundle(t, cfg, ptzFake)
	h := srv.Handler()

	// Obtain a valid session cookie for cookie-based CSRF tests.
	loginForm := url.Values{"username": {"ptz_user"}, "password": {"ptz-pass"}, "next": {"index.html"}}
	loginReq := httptest.NewRequest(http.MethodPost, "http://cam.local/login", strings.NewReader(loginForm.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.Header.Set("Origin", "http://cam.local")
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, loginReq)
	var sessionCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == auth.CookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("failed to mint session cookie for ptz_user")
	}

	assertNoStore := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store (status=%d)", cc, rec.Code)
		}
	}

	zoomCounts := func() (gets, steps int) {
		ptzFake.mu.Lock()
		defer ptzFake.mu.Unlock()
		return len(ptzFake.zoomGets), len(ptzFake.zoomSteps)
	}

	// 1. GET happy path.
	t.Run("get_happy_path_200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://cam.local/api/ptz/zoom?src=living_room", nil)
		req.SetBasicAuth("ptz_user", "ptz-pass")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assertNoStore(t, rec)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (body=%q), want 200", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("Content-Type = %q, want application/json; charset=utf-8", ct)
		}
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode JSON: %v (raw=%q)", err, rec.Body.String())
		}
		if len(got) != 3 || got["zoom"] != 0.24 || got["level"] != float64(3) || got["max_level"] != float64(11) {
			t.Fatalf("GET JSON = %#v, want zoom=0.24 level=3 max_level=11", got)
		}
		ptzFake.mu.Lock()
		lastGet := ptzFake.zoomGets[len(ptzFake.zoomGets)-1]
		ptzFake.mu.Unlock()
		if lastGet != "living_room" {
			t.Fatalf("last GetZoom camera = %q, want living_room", lastGet)
		}
	})

	// 2. POST happy paths ("in" and "out").
	for _, tc := range []struct {
		name      string
		dir       string
		wantDir   ptz.ZoomDirection
		wantZoom  float64
		wantLevel int
	}{
		{"post_zoom_in_200", "in", ptz.ZoomIn, 0.325, 4},
		{"post_zoom_out_200", "out", ptz.ZoomOut, 0.1575, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"name":"living_room","direction":%q}`, tc.dir)
			req := httptest.NewRequest(http.MethodPost, "http://cam.local/api/ptz/zoom", strings.NewReader(body))
			req.SetBasicAuth("ptz_user", "ptz-pass")
			req.Header.Set("Origin", "http://cam.local")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			assertNoStore(t, rec)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (body=%q), want 200", rec.Code, rec.Body.String())
			}
			var got map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode JSON: %v", err)
			}
			if len(got) != 3 || got["zoom"] != tc.wantZoom || got["level"] != float64(tc.wantLevel) || got["max_level"] != float64(11) {
				t.Fatalf("POST JSON = %#v, want zoom=%v level=%d max_level=11", got, tc.wantZoom, tc.wantLevel)
			}
			ptzFake.mu.Lock()
			lastStep := ptzFake.zoomSteps[len(ptzFake.zoomSteps)-1]
			ptzFake.mu.Unlock()
			if lastStep != (ptzZoomStepCall{cam: "living_room", dir: tc.wantDir}) {
				t.Fatalf("last StepZoom call = %+v, want living_room %q", lastStep, tc.wantDir)
			}
		})
	}

	// 3. Method Not Allowed (405) with Allow: GET, POST.
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead} {
		t.Run("method_not_allowed_"+method, func(t *testing.T) {
			req := httptest.NewRequest(method, "http://cam.local/api/ptz/zoom?src=living_room", nil)
			req.SetBasicAuth("ptz_user", "ptz-pass")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			assertNoStore(t, rec)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want 405", rec.Code)
			}
			if allow := rec.Header().Get("Allow"); allow != "GET, POST" {
				t.Fatalf("Allow = %q, want %q", allow, "GET, POST")
			}
		})
	}

	// 4. GET validation & error mapping (400, 404, 502).
	for _, tc := range []struct {
		name       string
		query      string
		wantStatus int
	}{
		{"get_missing_src_400", "", http.StatusBadRequest},
		{"get_invalid_src_traversal_400", "?src=../bad", http.StatusBadRequest},
		{"get_invalid_src_slash_400", "?src=a/b", http.StatusBadRequest},
		{"get_disabled_ptz_400", "?src=porch", http.StatusBadRequest},
		{"get_unknown_camera_404", "?src=unknown", http.StatusNotFound},
		{"get_upstream_onvif_fail_502", "?src=upstream_fail", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://cam.local/api/ptz/zoom"+tc.query, nil)
			req.SetBasicAuth("ptz_user", "ptz-pass")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			assertNoStore(t, rec)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d (body=%q), want %d", rec.Code, rec.Body.String(), tc.wantStatus)
			}
		})
	}

	// 5. POST validation, size limit & error mapping (400, 413, 404, 502).
	for _, tc := range []struct {
		name       string
		body       string
		wantStatus int
	}{
		{"post_missing_name_400", `{"direction":"in"}`, http.StatusBadRequest},
		{"post_invalid_name_400", `{"name":"../bad","direction":"in"}`, http.StatusBadRequest},
		{"post_missing_direction_400", `{"name":"living_room"}`, http.StatusBadRequest},
		{"post_invalid_direction_upper_400", `{"name":"living_room","direction":"IN"}`, http.StatusBadRequest},
		{"post_invalid_direction_bogus_400", `{"name":"living_room","direction":"up"}`, http.StatusBadRequest},
		{"post_malformed_json_400", `{bad json`, http.StatusBadRequest},
		{"post_unknown_field_400", `{"name":"living_room","direction":"in","extra":true}`, http.StatusBadRequest},
		{"post_trailing_token_400", `{"name":"living_room","direction":"in"}{"a":1}`, http.StatusBadRequest},
		{"post_oversized_body_413", `{"name":"` + strings.Repeat("a", maxPTZBodyBytes+10) + `","direction":"in"}`, http.StatusRequestEntityTooLarge},
		{"post_oversized_trailing_413", `{"name":"living_room","direction":"in"}` + strings.Repeat(" ", maxPTZBodyBytes+10) + `{}`, http.StatusRequestEntityTooLarge},
		{"post_disabled_ptz_400", `{"name":"porch","direction":"in"}`, http.StatusBadRequest},
		{"post_unknown_camera_404", `{"name":"unknown","direction":"in"}`, http.StatusNotFound},
		{"post_upstream_onvif_fail_502", `{"name":"upstream_fail","direction":"in"}`, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://cam.local/api/ptz/zoom", strings.NewReader(tc.body))
			req.SetBasicAuth("ptz_user", "ptz-pass")
			req.Header.Set("Origin", "http://cam.local")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			assertNoStore(t, rec)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d (body=%q), want %d", rec.Code, rec.Body.String(), tc.wantStatus)
			}
		})
	}

	// 6. CSRF (403) on POST: missing Origin with cookie, mismatched Origin, Sec-Fetch-Site: cross-site.
	t.Run("post_csrf_missing_origin_with_cookie_403", func(t *testing.T) {
		_, beforeSteps := zoomCounts()
		req := httptest.NewRequest(http.MethodPost, "http://cam.local/api/ptz/zoom", strings.NewReader(`{"name":"living_room","direction":"in"}`))
		req.AddCookie(sessionCookie)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assertNoStore(t, rec)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if _, afterSteps := zoomCounts(); afterSteps != beforeSteps {
			t.Fatal("StepZoom called despite missing Origin on cookie-authenticated POST")
		}
	})

	t.Run("post_csrf_cross_site_origin_403", func(t *testing.T) {
		_, beforeSteps := zoomCounts()
		req := httptest.NewRequest(http.MethodPost, "http://cam.local/api/ptz/zoom", strings.NewReader(`{"name":"living_room","direction":"in"}`))
		req.SetBasicAuth("ptz_user", "ptz-pass")
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assertNoStore(t, rec)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if _, afterSteps := zoomCounts(); afterSteps != beforeSteps {
			t.Fatal("StepZoom called despite cross-site Origin")
		}
	})

	// 7. Missing PermPTZ (403) on GET and POST without invoking controller.
	t.Run("missing_perm_ptz_403", func(t *testing.T) {
		beforeGets, beforeSteps := zoomCounts()

		getReq := httptest.NewRequest(http.MethodGet, "http://cam.local/api/ptz/zoom?src=living_room", nil)
		getReq.SetBasicAuth("no_ptz_user", "no-ptz-pass")
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, getReq)
		assertNoStore(t, getRec)
		if getRec.Code != http.StatusForbidden {
			t.Fatalf("GET status = %d, want 403", getRec.Code)
		}

		postReq := httptest.NewRequest(http.MethodPost, "http://cam.local/api/ptz/zoom", strings.NewReader(`{"name":"living_room","direction":"in"}`))
		postReq.SetBasicAuth("no_ptz_user", "no-ptz-pass")
		postReq.Header.Set("Origin", "http://cam.local")
		postReq.Header.Set("Content-Type", "application/json")
		postRec := httptest.NewRecorder()
		h.ServeHTTP(postRec, postReq)
		assertNoStore(t, postRec)
		if postRec.Code != http.StatusForbidden {
			t.Fatalf("POST status = %d, want 403", postRec.Code)
		}

		afterGets, afterSteps := zoomCounts()
		if afterGets != beforeGets || afterSteps != beforeSteps {
			t.Fatalf("controller invoked despite missing PermPTZ: gets=%d->%d steps=%d->%d", beforeGets, afterGets, beforeSteps, afterSteps)
		}
	})

	// 8. Unauthenticated (401) on GET and POST without invoking controller.
	t.Run("unauthenticated_401", func(t *testing.T) {
		beforeGets, beforeSteps := zoomCounts()

		getReq := httptest.NewRequest(http.MethodGet, "http://cam.local/api/ptz/zoom?src=living_room", nil)
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, getReq)
		assertNoStore(t, getRec)
		if getRec.Code != http.StatusUnauthorized {
			t.Fatalf("GET status = %d, want 401", getRec.Code)
		}

		postReq := httptest.NewRequest(http.MethodPost, "http://cam.local/api/ptz/zoom", strings.NewReader(`{"name":"living_room","direction":"in"}`))
		postReq.Header.Set("Origin", "http://cam.local")
		postReq.Header.Set("Content-Type", "application/json")
		postRec := httptest.NewRecorder()
		h.ServeHTTP(postRec, postReq)
		assertNoStore(t, postRec)
		if postRec.Code != http.StatusUnauthorized {
			t.Fatalf("POST status = %d, want 401", postRec.Code)
		}

		afterGets, afterSteps := zoomCounts()
		if afterGets != beforeGets || afterSteps != beforeSteps {
			t.Fatalf("controller invoked despite 401: gets=%d->%d steps=%d->%d", beforeGets, afterGets, beforeSteps, afterSteps)
		}
	})
}

// --- Static Embedded WWW Bundle Validation ---

func TestEmbeddedWWWStaticBundleValidation(t *testing.T) {
	t.Parallel()

	// 1. embed.go must NOT be embedded.
	if _, err := fs.Stat(www.FS, "embed.go"); err == nil {
		t.Fatal("embed.go must not be embedded in www.FS")
	}

	// 2. All text assets must be valid UTF-8, have no BOM, and use LF line endings.
	textFiles := []string{
		"index.html",
		"app.css",
		"app.js",
		"live_view.js",
		"playback_view.js",
		"login.html",
		"manifest.webmanifest",
		"icon.svg",
	}
	for _, name := range textFiles {
		data, err := fs.ReadFile(www.FS, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if !utf8.Valid(data) {
			t.Errorf("%s is not valid UTF-8", name)
		}
		if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("%s contains UTF-8 BOM", name)
		}
		if bytes.Contains(data, []byte("\r\n")) {
			t.Errorf("%s contains CRLF line endings", name)
		}
	}

	// 3. Validate manifest.webmanifest schema & referenced icons.
	manifestRaw, err := fs.ReadFile(www.FS, "manifest.webmanifest")
	if err != nil {
		t.Fatalf("read manifest.webmanifest: %v", err)
	}
	var manifest struct {
		Name            string `json:"name"`
		ShortName       string `json:"short_name"`
		Display         string `json:"display"`
		StartURL        string `json:"start_url"`
		Scope           string `json:"scope"`
		BackgroundColor string `json:"background_color"`
		ThemeColor      string `json:"theme_color"`
		Icons           []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
			Type  string `json:"type"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("manifest.webmanifest invalid JSON: %v", err)
	}
	if manifest.Display != "standalone" {
		t.Errorf("manifest display = %q, want standalone", manifest.Display)
	}
	if manifest.StartURL != "./" || manifest.Scope != "./" {
		t.Errorf("manifest start_url=%q scope=%q, want relative './'", manifest.StartURL, manifest.Scope)
	}
	if len(manifest.Icons) == 0 {
		t.Fatal("manifest has no icons")
	}
	for _, icon := range manifest.Icons {
		if strings.HasPrefix(icon.Src, "/") {
			t.Errorf("manifest icon src %q must be relative", icon.Src)
		}
		if _, err := fs.Stat(www.FS, icon.Src); err != nil {
			t.Errorf("manifest icon %q missing from www.FS: %v", icon.Src, err)
		}
	}

	// 4. Validate PNG icon decoding and exact dimensions.
	for _, spec := range []struct {
		file string
		size int
	}{
		{"icon-180.png", 180},
		{"icon-192.png", 192},
		{"icon-512.png", 512},
	} {
		data, err := fs.ReadFile(www.FS, spec.file)
		if err != nil {
			t.Fatalf("read %s: %v", spec.file, err)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode PNG %s: %v", spec.file, err)
		}
		if cfg.Width != spec.size || cfg.Height != spec.size {
			t.Errorf("%s dimensions = %dx%d, want %dx%d", spec.file, cfg.Width, cfg.Height, spec.size, spec.size)
		}
	}

	// 5. Verify HTTP static routes, Content-Types, and blocked direct login.html access.
	srv, _, _ := newTestServerBundle(t, testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false), nil)
	h := srv.Handler()

	for path, wantCT := range map[string]string{
		"/":                     "text/html; charset=utf-8",
		"/index.html":           "text/html; charset=utf-8",
		"/app.css":              "text/css; charset=utf-8",
		"/app.js":               "text/javascript; charset=utf-8",
		"/live_view.js":         "text/javascript; charset=utf-8",
		"/playback_view.js":     "text/javascript; charset=utf-8",
		"/manifest.webmanifest": "application/manifest+json",
		"/icon.svg":             "image/svg+xml",
		"/icon-180.png":         "image/png",
		"/icon-192.png":         "image/png",
		"/icon-512.png":         "image/png",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://cam.local"+path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", path, rec.Code)
		}
		if gotCT := rec.Header().Get("Content-Type"); gotCT != wantCT {
			t.Errorf("GET %s Content-Type = %q, want %q", path, gotCT, wantCT)
		}
	}

	for _, blocked := range []string{
		"/login.html",
		"/embed.go",
		"/app_test.mjs",
		"/stream.html",
		"/player.js",
		"/playback.html",
		"/playback.js",
		"/does-not-exist",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://cam.local"+blocked, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", blocked, rec.Code)
		}
	}
}

// --- Active WS Shutdown, Talk-Disabled Offer, and Mid-Dial talk/stop Tests ---

func newTestServerWithTalkOpener(t *testing.T, cfg *config.Config, opener hub.TalkOpener) *Server {
	t.Helper()
	guard, err := auth.New(cfg.Auth, cfg.HTTP, clock.Real(), auth.WithLoginTemplate(www.LoginTemplate()))
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	h := hub.New(
		cfg.Cameras,
		hub.WithSourceFactory(func(config.CameraConfig, clock.Clock) (hub.Source, error) {
			return noopSource{}, nil
		}),
		hub.WithTalkOpener(opener),
	)
	eng, err := rtc.NewEngine(cfg.WebRTC, rtc.WithIncludeLoopback(true))
	if err != nil {
		_ = h.Close()
		t.Fatalf("rtc.NewEngine: %v", err)
	}
	srv, err := New(cfg, guard, h, eng, &fakePTZ{}, &fakeDiscoverer{}, newFakePlaybackService())
	if err != nil {
		_ = eng.Close()
		_ = h.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testEventTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = eng.Close()
		_ = h.Close()
	})
	return srv
}

func makeClientOffer(t *testing.T, withMic bool) (*webrtc.PeerConnection, string) {
	t.Helper()
	return makeClientOfferWithCandidates(t, withMic, nil)
}

func makeClientOfferWithCandidates(t *testing.T, withMic bool, onCandidate func(*webrtc.ICECandidate)) (*webrtc.PeerConnection, string) {
	t.Helper()
	api := newClientWebRTCAPI(t)
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client PC: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add video: %v", err)
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add audio: %v", err)
	}
	if withMic {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		}); err != nil {
			t.Fatalf("add mic: %v", err)
		}
	}
	if onCandidate != nil {
		pc.OnICECandidate(onCandidate)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatalf("SetLocalDescription: %v", err)
	}
	return pc, offer.SDP
}

func readWSUntilType(t *testing.T, conn *websocket.Conn, wantType string) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(testEventTimeout))
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("WS read waiting for %q: %v", wantType, err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal WS msg: %v", err)
		}
		if m["type"] == wantType {
			return m
		}
	}
}

func TestServerShutdownWithActiveWSAndTalkSession(t *testing.T) {
	t.Parallel()

	sess := newStubTalkSession()
	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	srv := newTestServerWithTalkOpener(t, cfg, func(context.Context, config.CameraConfig) (hub.TalkSession, error) {
		return sess, nil
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	addr := srv.TCPAddr()
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", http.Header{
		"Origin": {"http://" + addr},
	})
	if err != nil {
		t.Fatalf("dial WS: %v", err)
	}
	defer ws.Close()

	_, offerSDP := makeClientOffer(t, true)
	if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
		t.Fatalf("write offer: %v", err)
	}
	_ = readWSUntilType(t, ws, "webrtc/answer")
	st := readWSUntilType(t, ws, "talk/state")
	if st["active"] != true || st["reason"] != string(hub.TalkReasonStarted) {
		t.Fatalf("expected talk started, got %+v", st)
	}

	// Shutdown while WS + Peer + TalkSession are active must finish promptly and clean up everything.
	ctx, cancel := context.WithTimeout(context.Background(), testEventTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with active WS/talk failed: %v", err)
	}

	if !sess.closed.Load() {
		t.Fatal("expected active TalkSession.Close() to have run during Server.Shutdown")
	}

	// Client WS read must fail (connection closed by server).
	_ = ws.SetReadDeadline(time.Now().Add(testEventTimeout))
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			break
		}
	}

	// Calling Start() after Shutdown() must be rejected explicitly.
	if err := srv.Start(); err == nil {
		t.Fatal("expected Start() after Shutdown() to fail")
	}
}

func TestWSActiveMicOnTalkDisabledCamera(t *testing.T) {
	t.Parallel()

	var dialCalls atomic.Int32
	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	srv := newTestServerWithTalkOpener(t, cfg, func(context.Context, config.CameraConfig) (hub.TalkSession, error) {
		dialCalls.Add(1)
		return newStubTalkSession(), nil
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	addr := srv.TCPAddr()
	// "porch" has talk.enabled = false.
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=porch", http.Header{
		"Origin": {"http://" + addr},
	})
	if err != nil {
		t.Fatalf("dial WS porch: %v", err)
	}
	defer ws.Close()

	_, offerSDP := makeClientOffer(t, true)
	if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
		t.Fatalf("write offer: %v", err)
	}

	// Downlink WebRTC answer succeeds cleanly.
	ans := readWSUntilType(t, ws, "webrtc/answer")
	if sdpStr, _ := ans["sdp"].(string); !strings.Contains(sdpStr, "H265/90000") || !strings.Contains(sdpStr, "opus/48000") || strings.Contains(sdpStr, "PCMU/8000") {
		t.Fatalf("answer missing downlink H265/Opus codecs or leaked PCMU: %s", sdpStr)
	}

	// Canonical talk/state error is emitted without dialing MULTITRANS.
	st := readWSUntilType(t, ws, "talk/state")
	if st["active"] != false || st["reason"] != string(hub.TalkReasonError) {
		t.Fatalf("expected talk/state error on talk-disabled camera, got %+v", st)
	}
	if dialCalls.Load() != 0 {
		t.Fatalf("TalkOpener called %d times on talk-disabled camera", dialCalls.Load())
	}

	// WS remains alive for subsequent downlink signaling (e.g., talk/stop or candidate).
	if err := ws.WriteJSON(map[string]any{"type": "talk/stop"}); err != nil {
		t.Fatalf("WS unexpectedly closed after talk-disabled error: %v", err)
	}
}

func TestWSTalkStopAbortsInFlightDialWithoutBlockingReadLoop(t *testing.T) {
	t.Parallel()

	dialEntered := make(chan struct{}, 1)
	dialAborted := make(chan struct{}, 1)
	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	srv := newTestServerWithTalkOpener(t, cfg, func(ctx context.Context, _ config.CameraConfig) (hub.TalkSession, error) {
		dialEntered <- struct{}{}
		<-ctx.Done()
		dialAborted <- struct{}{}
		return nil, ctx.Err()
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	addr := srv.TCPAddr()
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", http.Header{
		"Origin": {"http://" + addr},
	})
	if err != nil {
		t.Fatalf("dial WS: %v", err)
	}
	defer ws.Close()

	pc, offerSDP := makeClientOffer(t, true)
	if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
		t.Fatalf("write offer: %v", err)
	}
	ans := readWSUntilType(t, ws, "webrtc/answer")
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  ans["sdp"].(string),
	}); err != nil {
		t.Fatalf("client SetRemoteDescription: %v", err)
	}

	select {
	case <-dialEntered:
	case <-time.After(testEventTimeout):
		t.Fatal("timed out waiting for StartTalk dial to start")
	}

	// Send talk/stop mid-dial AND immediately send a follow-up offer to prove
	// the WS read loop is NOT blocked waiting for the dial to finish!
	if err := ws.WriteJSON(map[string]any{"type": "talk/stop"}); err != nil {
		t.Fatalf("write talk/stop: %v", err)
	}

	select {
	case <-dialAborted:
	case <-time.After(testEventTimeout):
		t.Fatal("in-flight StartTalk dial did not abort promptly after talk/stop")
	}

	st := readWSUntilType(t, ws, "talk/state")
	if st["active"] != false || st["reason"] != string(hub.TalkReasonStopped) {
		t.Fatalf("expected clean talk/state stopped after mid-dial talk/stop, got %+v", st)
	}

	// Verify WS read loop processes follow-up messages cleanly.
	offer2, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer 2: %v", err)
	}
	if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offer2.SDP}); err != nil {
		t.Fatalf("write follow-up offer: %v", err)
	}
	_ = readWSUntilType(t, ws, "webrtc/answer")
}

func TestWSTalkPermissionEnforcement(t *testing.T) {
	t.Parallel()

	var dialCalls atomic.Int32
	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	cfg.Auth = &config.AuthConfig{
		Users: []config.AuthUser{
			{
				Username:    "live_only",
				Password:    config.NewSecretString("live-pass"),
				Permissions: config.PermLive,
			},
			{
				Username:    "talker",
				Password:    config.NewSecretString("talk-pass"),
				Permissions: config.PermLive | config.PermTalk,
			},
		},
		CookieSecret: config.NewSecretBytes(bytes.Repeat([]byte("s"), 32)),
		CookieSecure: config.CookieSecureFalse,
		CookieTTL:    24 * time.Hour,
	}

	srv := newTestServerWithTalkOpener(t, cfg, func(context.Context, config.CameraConfig) (hub.TalkSession, error) {
		dialCalls.Add(1)
		return newStubTalkSession(), nil
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := srv.TCPAddr()

	basicAuthHeader := func(user, pass string) http.Header {
		req := httptest.NewRequest(http.MethodGet, "http://"+addr+"/api/ws", nil)
		req.SetBasicAuth(user, pass)
		return http.Header{
			"Origin":        {"http://" + addr},
			"Authorization": {req.Header.Get("Authorization")},
		}
	}

	t.Run("user without PermTalk rejected on initial mic offer and never dials talk", func(t *testing.T) {
		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", basicAuthHeader("live_only", "live-pass"))
		if err != nil {
			t.Fatalf("dial WS as live_only: %v", err)
		}
		defer ws.Close()

		_, offerSDP := makeClientOffer(t, true)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write mic offer: %v", err)
		}

		errMsg := readWSUntilType(t, ws, "error")
		msgStr, _ := errMsg["message"].(string)
		if !strings.Contains(msgStr, rtc.ErrTalkForbidden.Error()) {
			t.Fatalf("error message = %q, want to contain %q", msgStr, rtc.ErrTalkForbidden.Error())
		}
		if dialCalls.Load() != 0 {
			t.Fatalf("TalkOpener called %d times for user lacking PermTalk", dialCalls.Load())
		}
	})

	t.Run("user without PermTalk can watch downlink, send talk/stop without panic, and is rejected on mic renegotiation", func(t *testing.T) {
		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", basicAuthHeader("live_only", "live-pass"))
		if err != nil {
			t.Fatalf("dial WS as live_only: %v", err)
		}
		defer ws.Close()

		pc, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write downlink offer: %v", err)
		}
		ans := readWSUntilType(t, ws, "webrtc/answer")
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  ans["sdp"].(string),
		}); err != nil {
			t.Fatalf("SetRemoteDescription: %v", err)
		}

		// talk/stop must be a safe no-op (no nil talkCoord panic) and keep WS open.
		if err := ws.WriteJSON(map[string]any{"type": "talk/stop"}); err != nil {
			t.Fatalf("write talk/stop: %v", err)
		}

		// Attempt to renegotiate with a microphone track -> rejected with ErrTalkForbidden.
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		}); err != nil {
			t.Fatalf("add mic transceiver: %v", err)
		}
		renegOffer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer renegotiation: %v", err)
		}
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": renegOffer.SDP}); err != nil {
			t.Fatalf("write renegotiation offer: %v", err)
		}

		errMsg := readWSUntilType(t, ws, "error")
		msgStr, _ := errMsg["message"].(string)
		if !strings.Contains(msgStr, rtc.ErrTalkForbidden.Error()) {
			t.Fatalf("renegotiation error = %q, want to contain %q", msgStr, rtc.ErrTalkForbidden.Error())
		}
		if dialCalls.Load() != 0 {
			t.Fatalf("TalkOpener called %d times for user lacking PermTalk", dialCalls.Load())
		}
	})

	t.Run("user with PermLive|PermTalk can negotiate and start talk", func(t *testing.T) {
		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", basicAuthHeader("talker", "talk-pass"))
		if err != nil {
			t.Fatalf("dial WS as talker: %v", err)
		}
		defer ws.Close()

		_, offerSDP := makeClientOffer(t, true)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write mic offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")
		st := readWSUntilType(t, ws, "talk/state")
		if st["active"] != true || st["reason"] != string(hub.TalkReasonStarted) {
			t.Fatalf("expected talk started for talker, got %+v", st)
		}
		if dialCalls.Load() != 1 {
			t.Fatalf("TalkOpener calls = %d, want 1", dialCalls.Load())
		}
	})
}

// --- Commit 6: Server Constructor, Permission Matrix, Playback Discovery & Playback WS Tests ---

func newTestServerWithPlayback(
	t *testing.T,
	cfg *config.Config,
	ptzCtrl ptz.Controller,
	disc tplinkhttp.Discoverer,
	pbSvc playback.Service,
	opts ...Option,
) *Server {
	t.Helper()
	guard, err := auth.New(cfg.Auth, cfg.HTTP, clock.Real(), auth.WithLoginTemplate(www.LoginTemplate()))
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	h := hub.New(
		cfg.Cameras,
		hub.WithSourceFactory(func(config.CameraConfig, clock.Clock) (hub.Source, error) {
			return noopSource{}, nil
		}),
		hub.WithTalkOpener(func(context.Context, config.CameraConfig) (hub.TalkSession, error) {
			return newStubTalkSession(), nil
		}),
	)
	eng, err := rtc.NewEngine(cfg.WebRTC, rtc.WithIncludeLoopback(true))
	if err != nil {
		_ = h.Close()
		t.Fatalf("rtc.NewEngine: %v", err)
	}
	if ptzCtrl == nil {
		ptzCtrl = &fakePTZ{}
	}
	if disc == nil {
		disc = &fakeDiscoverer{}
	}
	if pbSvc == nil {
		pbSvc = newFakePlaybackService()
	}
	srv, err := New(cfg, guard, h, eng, ptzCtrl, disc, pbSvc, opts...)
	if err != nil {
		_ = eng.Close()
		_ = h.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testEventTimeout)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = eng.Close()
		_ = h.Close()
	})
	return srv
}

func TestServerNewRequiresDiscovererAndPlaybackService(t *testing.T) {
	t.Parallel()

	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	guard, err := auth.New(cfg.Auth, cfg.HTTP, clock.Real())
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	h := hub.New(cfg.Cameras)
	defer h.Close()
	eng, err := rtc.NewEngine(cfg.WebRTC, rtc.WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("rtc.NewEngine: %v", err)
	}
	defer eng.Close()

	if _, err := New(cfg, guard, h, eng, &fakePTZ{}, nil, newFakePlaybackService()); err == nil {
		t.Fatal("expected New to fail when discoverer is nil")
	}
	if _, err := New(cfg, guard, h, eng, &fakePTZ{}, &fakeDiscoverer{}, nil); err == nil {
		t.Fatal("expected New to fail when playbackSvc is nil")
	}
}

func TestPermissionEnforcementMatrix(t *testing.T) {
	t.Parallel()

	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	cfg.Auth = &config.AuthConfig{
		Users: []config.AuthUser{
			{Username: "live_only", Password: config.NewSecretString("pass1"), Permissions: config.PermLive},
			{Username: "live_talk", Password: config.NewSecretString("pass2"), Permissions: config.PermLive | config.PermTalk},
			{Username: "live_ptz", Password: config.NewSecretString("pass3"), Permissions: config.PermLive | config.PermPTZ},
			{Username: "playback_only", Password: config.NewSecretString("pass4"), Permissions: config.PermPlayback},
			{Username: "admin", Password: config.NewSecretString("pass5"), Permissions: config.PermAll},
		},
		CookieSecret: config.NewSecretBytes(bytes.Repeat([]byte("p"), 32)),
		CookieSecure: config.CookieSecureFalse,
		CookieTTL:    24 * time.Hour,
	}

	ptzFake := &fakePTZ{}
	srv := newTestServerWithPlayback(t, cfg, ptzFake, &fakeDiscoverer{}, newFakePlaybackService())
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := srv.TCPAddr()
	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	type userCase struct {
		user         string
		pass         string
		wantLive     bool
		wantTalk     bool
		wantPTZ      bool
		wantPlayback bool
	}

	users := []userCase{
		{"live_only", "pass1", true, false, false, false},
		{"live_talk", "pass2", true, true, false, false},
		{"live_ptz", "pass3", true, false, true, false},
		{"playback_only", "pass4", false, false, false, true},
		{"admin", "pass5", true, true, true, true},
	}

	const (
		datesPath  = "/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00"
		eventsPath = "/api/playback/events?src=living_room&start=1798041600&end=1798127999"
	)

	statusFor := func(allowed bool, okCode int) int {
		if allowed {
			return okCode
		}
		return http.StatusForbidden
	}

	for _, u := range users {
		t.Run(u.user, func(t *testing.T) {
			doReq := func(method, path string, body io.Reader) (*http.Response, []byte) {
				t.Helper()
				req, err := http.NewRequest(method, "http://"+addr+path, body)
				if err != nil {
					t.Fatalf("NewRequest %s %s: %v", method, path, err)
				}
				req.SetBasicAuth(u.user, u.pass)
				req.Header.Set("Origin", "http://"+addr)
				if body != nil {
					req.Header.Set("Content-Type", "application/json")
				}
				resp, err := httpClient.Do(req)
				if err != nil {
					t.Fatalf("%s %s: %v", method, path, err)
				}
				raw, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				return resp, raw
			}

			// 1. /, /index.html, /app.css, and /app.js allowed for every authenticated user.
			for _, p := range []string{"/", "/index.html", "/app.css", "/app.js"} {
				resp, _ := doReq(http.MethodGet, p, nil)
				if resp.StatusCode != http.StatusOK {
					t.Errorf("GET %s = %d, want 200", p, resp.StatusCode)
				}
			}

			// 2. /live_view.js gated by PermLive.
			for _, p := range []string{"/live_view.js"} {
				resp, _ := doReq(http.MethodGet, p, nil)
				want := statusFor(u.wantLive, http.StatusOK)
				if resp.StatusCode != want {
					t.Errorf("GET %s = %d, want %d", p, resp.StatusCode, want)
				}
				if want == http.StatusForbidden && resp.Header.Get("Cache-Control") != "no-store" {
					t.Errorf("403 on %s missing Cache-Control: no-store (got %q)", p, resp.Header.Get("Cache-Control"))
				}
			}

			// 3. /api/streams returns username, permissions, and masked camera flags.
			respStreams, rawStreams := doReq(http.MethodGet, "/api/streams", nil)
			if respStreams.StatusCode != http.StatusOK {
				t.Fatalf("GET /api/streams = %d, want 200", respStreams.StatusCode)
			}
			var st streamsResponse
			if err := json.Unmarshal(rawStreams, &st); err != nil {
				t.Fatalf("decode /api/streams: %v", err)
			}
			if !st.AuthEnabled || st.Username != u.user {
				t.Errorf("/api/streams auth_enabled=%v username=%q, want true %q", st.AuthEnabled, st.Username, u.user)
			}
			wantPerms := permissionsResponse{
				Live:     u.wantLive,
				Talk:     u.wantTalk,
				PTZ:      u.wantPTZ,
				Playback: u.wantPlayback,
			}
			if st.Permissions != wantPerms {
				t.Errorf("/api/streams permissions = %+v, want %+v", st.Permissions, wantPerms)
			}
			lr := st.Cameras["living_room"]
			if lr.Talk != u.wantTalk || lr.PTZ != u.wantPTZ || lr.Playback != u.wantPlayback {
				t.Errorf("living_room flags = %+v, want talk=%v ptz=%v playback=%v", lr, u.wantTalk, u.wantPTZ, u.wantPlayback)
			}
			porch := st.Cameras["porch"]
			if porch.Talk || porch.PTZ || porch.Playback != u.wantPlayback {
				t.Errorf("porch flags = %+v, want talk=false ptz=false playback=%v", porch, u.wantPlayback)
			}

			// 4. /api/webrtc/ice allowed for PermLive || PermPlayback.
			respICE, _ := doReq(http.MethodGet, "/api/webrtc/ice", nil)
			wantICE := statusFor(u.wantLive || u.wantPlayback, http.StatusOK)
			if respICE.StatusCode != wantICE {
				t.Errorf("GET /api/webrtc/ice = %d, want %d", respICE.StatusCode, wantICE)
			}

			// 5. /api/ptz gated by PermPTZ.
			ptzFake.mu.Lock()
			movesBefore := len(ptzFake.moves)
			ptzFake.mu.Unlock()
			respPTZ, _ := doReq(http.MethodPost, "/api/ptz", strings.NewReader(`{"name":"living_room","p":0.05,"t":0,"z":0}`))
			wantPTZ := statusFor(u.wantPTZ, http.StatusNoContent)
			if respPTZ.StatusCode != wantPTZ {
				t.Errorf("POST /api/ptz = %d, want %d", respPTZ.StatusCode, wantPTZ)
			}
			if wantPTZ == http.StatusForbidden {
				if respPTZ.Header.Get("Cache-Control") != "no-store" {
					t.Errorf("403 on /api/ptz missing Cache-Control: no-store")
				}
				ptzFake.mu.Lock()
				movesAfter := len(ptzFake.moves)
				ptzFake.mu.Unlock()
				if movesAfter != movesBefore {
					t.Errorf("ptzCtrl.Move invoked despite 403 Forbidden")
				}
			}

			// 6. /playback_view.js, /api/playback/dates, and /api/playback/events gated by PermPlayback.
			for _, p := range []string{"/playback_view.js", datesPath, eventsPath} {
				resp, _ := doReq(http.MethodGet, p, nil)
				want := statusFor(u.wantPlayback, http.StatusOK)
				if resp.StatusCode != want {
					t.Errorf("GET %s = %d, want %d", p, resp.StatusCode, want)
				}
				if want == http.StatusForbidden && resp.Header.Get("Cache-Control") != "no-store" {
					t.Errorf("403 on %s missing Cache-Control: no-store", p)
				}
			}

			// 7. /api/ws gated by PermLive; /api/playback/ws gated by PermPlayback.
			authReq := httptest.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
			authReq.SetBasicAuth(u.user, u.pass)
			wsHdr := http.Header{
				"Origin":        {"http://" + addr},
				"Authorization": {authReq.Header.Get("Authorization")},
			}

			wsLive, wsLiveResp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", wsHdr)
			if u.wantLive {
				if err != nil {
					t.Errorf("dial /api/ws failed: err=%v resp=%v", err, wsLiveResp)
				} else {
					_ = wsLive.Close()
				}
			} else {
				if err == nil {
					_ = wsLive.Close()
					t.Errorf("expected /api/ws to fail with 403 for %s", u.user)
				} else if wsLiveResp == nil || wsLiveResp.StatusCode != http.StatusForbidden {
					t.Errorf("/api/ws status = %v, want 403", wsLiveResp)
				}
			}

			wsPB, wsPBResp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", wsHdr)
			if u.wantPlayback {
				if err != nil {
					t.Errorf("dial /api/playback/ws failed: err=%v resp=%v", err, wsPBResp)
				} else {
					_ = wsPB.Close()
				}
			} else {
				if err == nil {
					_ = wsPB.Close()
					t.Errorf("expected /api/playback/ws to fail with 403 for %s", u.user)
				} else if wsPBResp == nil || wsPBResp.StatusCode != http.StatusForbidden {
					t.Errorf("/api/playback/ws status = %v, want 403", wsPBResp)
				}
			}

			// 8. Retired legacy multi-page routes return 404 Not Found.
			for _, p := range []string{"/stream.html", "/player.js", "/playback.html", "/playback.js"} {
				resp, _ := doReq(http.MethodGet, p, nil)
				if resp.StatusCode != http.StatusNotFound {
					t.Errorf("retired GET %s = %d, want 404", p, resp.StatusCode)
				}
			}
		})
	}

	t.Run("unauthenticated_spa_assets_return_401_no_store", func(t *testing.T) {
		for _, p := range []string{"/app.css", "/app.js", "/live_view.js", "/playback_view.js"} {
			req, err := http.NewRequest(http.MethodGet, "http://"+addr+p, nil)
			if err != nil {
				t.Fatalf("NewRequest GET %s: %v", p, err)
			}
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("GET %s: %v", p, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("unauth GET %s = %d, want 401", p, resp.StatusCode)
			}
			if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
				t.Errorf("unauth GET %s Cache-Control = %q, want no-store", p, cc)
			}
			if wwwAuth := resp.Header.Get("WWW-Authenticate"); wwwAuth != "" {
				t.Errorf("unauth GET %s unexpected WWW-Authenticate = %q", p, wwwAuth)
			}
		}
	})

	t.Run("auth_disabled_grants_all_and_omits_username", func(t *testing.T) {
		noAuthCfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		noAuthSrv := newTestServerWithPlayback(t, noAuthCfg, nil, &fakeDiscoverer{}, newFakePlaybackService())
		rec := httptest.NewRecorder()
		noAuthSrv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://cam.local/api/streams", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var rawMap map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &rawMap); err != nil {
			t.Fatalf("unmarshal raw /api/streams: %v", err)
		}
		if _, hasUsername := rawMap["username"]; hasUsername {
			t.Fatalf("expected username key omitted when auth disabled, got %s", rec.Body.String())
		}
		var parsed streamsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal streamsResponse: %v", err)
		}
		if parsed.AuthEnabled || !parsed.Permissions.Live || !parsed.Permissions.Talk || !parsed.Permissions.PTZ || !parsed.Permissions.Playback {
			t.Fatalf("unexpected permissions when auth disabled: %+v", parsed)
		}
		if !parsed.Cameras["living_room"].Playback || !parsed.Cameras["porch"].Playback {
			t.Fatalf("expected playback=true on all cameras when auth disabled: %+v", parsed.Cameras)
		}
	})

	t.Run("requireAnyPermission_fails_closed_without_identity", func(t *testing.T) {
		// Calling the inner handler directly without Guard.Middleware leaves zero Identity.
		rec := httptest.NewRecorder()
		h := srv.requireAnyPermission(config.PermLive|config.PermPlayback, http.HandlerFunc(srv.handleWebRTCICE))
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://cam.local/api/webrtc/ice", nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
	})
}

func TestPlaybackDiscoveryEndpoints(t *testing.T) {
	t.Parallel()

	t.Run("dates_validation_refresh_empty_and_errors", func(t *testing.T) {
		t.Parallel()
		var (
			retDates []string
			retErr   error
			mu       sync.Mutex
		)
		disc := &fakeDiscoverer{
			searchDatesFn: func(_ context.Context, _ config.CameraName, _ tplinkhttp.DateRange, _ tplinkhttp.TimezoneOffset, _ bool) ([]string, error) {
				mu.Lock()
				defer mu.Unlock()
				return retDates, retErr
			},
		}
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, disc, nil)
		h := srv.Handler()

		get := func(method, target string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, "http://cam.local"+target, nil))
			return rec
		}

		// Method validation.
		rec := get(http.MethodPost, "/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST dates = %d allow=%q, want 405 GET, HEAD", rec.Code, rec.Header().Get("Allow"))
		}

		// Invalid params -> 400.
		badQueries := []string{
			"/api/playback/dates?start=20261201&end=20261225&tz=GMT%2B08:00",
			"/api/playback/dates?src=../evil&start=20261201&end=20261225&tz=GMT%2B08:00",
			"/api/playback/dates?src=living_room&start=20261301&end=20261225&tz=GMT%2B08:00",
			"/api/playback/dates?src=living_room&start=20261225&end=20261201&tz=GMT%2B08:00",
			"/api/playback/dates?src=living_room&start=20250101&end=20261225&tz=GMT%2B08:00",
			"/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=UTC",
			"/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00&refresh=yes",
			"/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00&refresh=TRUE",
		}
		for _, q := range badQueries {
			r := get(http.MethodGet, q)
			if r.Code != http.StatusBadRequest {
				t.Errorf("GET %s = %d, want 400", q, r.Code)
			}
			if r.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("GET %s missing Cache-Control: no-store", q)
			}
		}

		// Unknown camera -> 404 without calling discoverer.
		r404 := get(http.MethodGet, "/api/playback/dates?src=ghost&start=20261201&end=20261225&tz=GMT%2B08:00")
		if r404.Code != http.StatusNotFound {
			t.Fatalf("unknown camera status = %d, want 404", r404.Code)
		}
		disc.mu.Lock()
		if len(disc.dateCalls) != 0 {
			t.Fatalf("discoverer called %d times on invalid/unknown camera", len(disc.dateCalls))
		}
		disc.mu.Unlock()

		// Nil slice -> JSON {"dates":[]} (never null) + HEAD support.
		mu.Lock()
		retDates, retErr = nil, nil
		mu.Unlock()
		rEmpty := get(http.MethodGet, "/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00")
		if rEmpty.Code != http.StatusOK || rEmpty.Body.String() != `{"dates":[]}` {
			t.Fatalf("empty dates = %d %q, want 200 {\"dates\":[]}", rEmpty.Code, rEmpty.Body.String())
		}
		rHead := get(http.MethodHead, "/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00")
		if rHead.Code != http.StatusOK || rHead.Body.Len() != 0 || rHead.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("HEAD dates = %d len=%d cc=%q", rHead.Code, rHead.Body.Len(), rHead.Header().Get("Cache-Control"))
		}

		// Refresh flag parsing: "", "0", "false" -> false; "1", "true" -> true.
		mu.Lock()
		retDates, retErr = []string{"20261224", "20261225"}, nil
		mu.Unlock()
		for _, tc := range []struct {
			raw  string
			want bool
		}{
			{"", false},
			{"0", false},
			{"false", false},
			{"1", true},
			{"true", true},
		} {
			q := "/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00"
			if tc.raw != "" {
				q += "&refresh=" + tc.raw
			}
			r := get(http.MethodGet, q)
			if r.Code != http.StatusOK {
				t.Fatalf("refresh=%q status = %d, want 200", tc.raw, r.Code)
			}
			disc.mu.Lock()
			last := disc.dateCalls[len(disc.dateCalls)-1]
			disc.mu.Unlock()
			if last.bypassCache != tc.want {
				t.Errorf("refresh=%q bypassCache = %v, want %v", tc.raw, last.bypassCache, tc.want)
			}
		}

		// Error mapping: ErrCameraNotFound -> 404, ErrAuthCooldown -> 503, upstream error -> 502 without leaking secrets.
		for _, tc := range []struct {
			name       string
			err        error
			wantStatus int
		}{
			{"camera_not_found", tplinkhttp.ErrCameraNotFound, http.StatusNotFound},
			{"auth_cooldown", tplinkhttp.ErrAuthCooldown, http.StatusServiceUnavailable},
			{"upstream_secret", errors.New("upstream failed stok=SUPER_SECRET_STOK pwd=MY_CAM_PWD"), http.StatusBadGateway},
		} {
			mu.Lock()
			retDates, retErr = nil, tc.err
			mu.Unlock()
			r := get(http.MethodGet, "/api/playback/dates?src=living_room&start=20261201&end=20261225&tz=GMT%2B08:00")
			if r.Code != tc.wantStatus {
				t.Errorf("%s: status = %d, want %d", tc.name, r.Code, tc.wantStatus)
			}
			if strings.Contains(r.Body.String(), "SUPER_SECRET_STOK") || strings.Contains(r.Body.String(), "MY_CAM_PWD") {
				t.Errorf("%s: response leaked internal error details: %q", tc.name, r.Body.String())
			}
		}
	})

	t.Run("events_validation_refresh_empty_and_errors", func(t *testing.T) {
		t.Parallel()
		var (
			retEvents []tplinkhttp.Event
			retErr    error
			mu        sync.Mutex
		)
		disc := &fakeDiscoverer{
			getEventsFn: func(_ context.Context, _ config.CameraName, _ tplinkhttp.TimeRange, _ bool) ([]tplinkhttp.Event, error) {
				mu.Lock()
				defer mu.Unlock()
				return retEvents, retErr
			},
		}
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, disc, nil)
		h := srv.Handler()

		get := func(method, target string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, "http://cam.local"+target, nil))
			return rec
		}

		// Method validation.
		rec := get(http.MethodPost, "/api/playback/events?src=living_room&start=1798041600&end=1798127999")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST events = %d allow=%q, want 405 GET, HEAD", rec.Code, rec.Header().Get("Allow"))
		}

		// Invalid params -> 400.
		badQueries := []string{
			"/api/playback/events?start=1798041600&end=1798127999",
			"/api/playback/events?src=living_room&start=abc&end=1798127999",
			"/api/playback/events?src=living_room&start=1798041600&end=xyz",
			"/api/playback/events?src=living_room&start=0&end=1798127999",
			"/api/playback/events?src=living_room&start=1798127999&end=1798041600",
			"/api/playback/events?src=living_room&start=1798041600&end=1798300000", // > 48h
			"/api/playback/events?src=living_room&start=1798041600&end=1798127999&refresh=2",
		}
		for _, q := range badQueries {
			r := get(http.MethodGet, q)
			if r.Code != http.StatusBadRequest {
				t.Errorf("GET %s = %d, want 400", q, r.Code)
			}
		}

		// Unknown camera -> 404.
		r404 := get(http.MethodGet, "/api/playback/events?src=ghost&start=1798041600&end=1798127999")
		if r404.Code != http.StatusNotFound {
			t.Fatalf("unknown camera status = %d, want 404", r404.Code)
		}

		// Nil slice -> JSON {"events":[]}.
		mu.Lock()
		retEvents, retErr = nil, nil
		mu.Unlock()
		rEmpty := get(http.MethodGet, "/api/playback/events?src=living_room&start=1798041600&end=1798127999")
		if rEmpty.Code != http.StatusOK || rEmpty.Body.String() != `{"events":[]}` {
			t.Fatalf("empty events = %d %q, want 200 {\"events\":[]}", rEmpty.Code, rEmpty.Body.String())
		}

		// Non-empty events + refresh=1.
		mu.Lock()
		retEvents = []tplinkhttp.Event{
			{Start: 1798041600, End: 1798042570, Type: tplinkhttp.EventContinuous},
			{Start: 1798042000, End: 1798042045, Type: tplinkhttp.EventPerson},
		}
		mu.Unlock()
		rOK := get(http.MethodGet, "/api/playback/events?src=living_room&start=1798041600&end=1798127999&refresh=1")
		if rOK.Code != http.StatusOK {
			t.Fatalf("GET events = %d, want 200", rOK.Code)
		}
		var parsed playbackEventsResponse
		if err := json.Unmarshal(rOK.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal events: %v", err)
		}
		if len(parsed.Events) != 2 || parsed.Events[1].Type != tplinkhttp.EventPerson {
			t.Fatalf("unexpected events payload: %+v", parsed.Events)
		}
		disc.mu.Lock()
		lastEvCall := disc.eventCalls[len(disc.eventCalls)-1]
		disc.mu.Unlock()
		if !lastEvCall.bypassCache {
			t.Fatal("expected bypassCache=true for refresh=1")
		}

		// Cooldown -> 503, upstream error -> 502 without leaking secrets.
		mu.Lock()
		retEvents, retErr = nil, tplinkhttp.ErrAuthCooldown
		mu.Unlock()
		if r := get(http.MethodGet, "/api/playback/events?src=living_room&start=1798041600&end=1798127999"); r.Code != http.StatusServiceUnavailable {
			t.Fatalf("cooldown status = %d, want 503", r.Code)
		}

		mu.Lock()
		retEvents, retErr = nil, errors.New("camera error stok=TOP_SECRET_123")
		mu.Unlock()
		r502 := get(http.MethodGet, "/api/playback/events?src=living_room&start=1798041600&end=1798127999")
		if r502.Code != http.StatusBadGateway {
			t.Fatalf("upstream err status = %d, want 502", r502.Code)
		}
		if strings.Contains(r502.Body.String(), "TOP_SECRET_123") {
			t.Fatalf("events 502 leaked internal error: %q", r502.Body.String())
		}
	})
}

func TestPlaybackWebSocketLoopbackAndControls(t *testing.T) {
	t.Parallel()

	pbSvc := newFakePlaybackService()
	cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
	srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc)
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := srv.TCPAddr()
	originHdr := http.Header{"Origin": {"http://" + addr}}

	// 1. CSWSH origin rejection, 404 unknown camera, 405 wrong method.
	if _, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing origin: err=%v resp=%v, want 403", err, resp)
	}
	if _, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=unknown_cam", originHdr); err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown camera: err=%v resp=%v, want 404", err, resp)
	}
	rec405 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec405, httptest.NewRequest(http.MethodPost, "http://"+addr+"/api/playback/ws?src=living_room", nil))
	if rec405.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/playback/ws = %d, want 405", rec405.Code)
	}

	// 2. AllowTalk: false must reject any mic offer with ErrTalkForbidden.
	t.Run("mic_offer_rejected_fail_closed", func(t *testing.T) {
		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", originHdr)
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-pbSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for playbackSvc.Open")
		}

		_, micOffer := makeClientOffer(t, true)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": micOffer}); err != nil {
			t.Fatalf("write mic offer: %v", err)
		}
		errMsg := readWSUntilType(t, ws, "error")
		if msgStr, _ := errMsg["message"].(string); !strings.Contains(msgStr, rtc.ErrTalkForbidden.Error()) {
			t.Fatalf("error message = %q, want to contain %q", msgStr, rtc.ErrTalkForbidden.Error())
		}
		select {
		case <-sess.closedCh:
		case <-time.After(testEventTimeout):
			t.Fatal("expected playback session to close after rejected initial mic offer")
		}
	})

	// 3. Full Pion loopback WebRTC + RTP delivery + gen correlation + Pause + invalid play.
	t.Run("loopback_webrtc_rtp_play_pause", func(t *testing.T) {
		t.Parallel()
		subPBSvc := newFakePlaybackService()
		subSrv := newTestServerWithPlayback(t, testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false), nil, nil, subPBSvc)
		if err := subSrv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		subAddr := subSrv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+subAddr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + subAddr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-subPBSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for playbackSvc.Open")
		}

		// playback/play before offer must return error without invoking sess.Play.
		if err := ws.WriteJSON(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 1,
		}); err != nil {
			t.Fatalf("write pre-offer play: %v", err)
		}
		_ = readWSUntilType(t, ws, "error")
		sess.mu.Lock()
		if len(sess.plays) != 0 {
			t.Fatalf("expected 0 Play calls before offer, got %d", len(sess.plays))
		}
		sess.mu.Unlock()

		var (
			wsWriteMu         sync.Mutex
			wsClosed          bool
			offerSent         bool
			pendingLocalCands []map[string]any
		)
		writeWS := func(v any) error {
			wsWriteMu.Lock()
			defer wsWriteMu.Unlock()
			if wsClosed {
				return net.ErrClosed
			}
			return ws.WriteJSON(v)
		}
		closeWS := func() {
			wsWriteMu.Lock()
			wsClosed = true
			wsWriteMu.Unlock()
			_ = ws.Close()
		}

		// Establish full loopback Pion PeerConnection (recvonly H265 + recvonly Opus),
		// registering OnICECandidate strictly before SetLocalDescription and buffering
		// local candidates until webrtc/offer is written on the WebSocket.
		pc, offerSDP := makeClientOfferWithCandidates(t, false, func(c *webrtc.ICECandidate) {
			if c == nil {
				return
			}
			init := c.ToJSON()
			msg := map[string]any{
				"type":          "webrtc/candidate",
				"candidate":     init.Candidate,
				"sdpMid":        init.SDPMid,
				"sdpMLineIndex": init.SDPMLineIndex,
			}
			wsWriteMu.Lock()
			if wsClosed {
				wsWriteMu.Unlock()
				return
			}
			if !offerSent {
				pendingLocalCands = append(pendingLocalCands, msg)
				wsWriteMu.Unlock()
				return
			}
			_ = ws.WriteJSON(msg)
			wsWriteMu.Unlock()
		})

		videoReceived := make(chan struct{}, 1)
		audioReceived := make(chan struct{}, 1)
		pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			buf := make([]byte, 1500)
			if _, _, err := track.Read(buf); err == nil {
				switch track.Kind() {
				case webrtc.RTPCodecTypeVideo:
					select {
					case videoReceived <- struct{}{}:
					default:
					}
				case webrtc.RTPCodecTypeAudio:
					select {
					case audioReceived <- struct{}{}:
					default:
					}
				}
			}
		})

		connected := make(chan struct{})
		var connOnce sync.Once
		pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
			if st == webrtc.PeerConnectionStateConnected {
				connOnce.Do(func() { close(connected) })
			}
		})

		// Wire fake session Play to pump real H265 + Opus RTP packets once called.
		stopMedia := make(chan struct{})
		var stopMediaOnce sync.Once
		t.Cleanup(func() { stopMediaOnce.Do(func() { close(stopMedia) }) })
		sess.mu.Lock()
		sess.playFn = func(_ context.Context, req playback.PlayRequest) error {
			sess.cb.OnStateChange(playback.StateUpdate{
				State: playback.StatePlaying,
				Time:  req.Start,
				Scale: req.Scale,
				Gen:   req.Gen,
			})
			go func() {
				ticker := time.NewTicker(15 * time.Millisecond)
				defer ticker.Stop()
				var seq uint16 = 1
				var vTS, aTS uint32 = 9000, 960
				for {
					select {
					case <-stopMedia:
						return
					case <-sess.closedCh:
						return
					case <-ticker.C:
						_ = sess.sink.WriteVideoRTP(&rtp.Packet{
							Header:  rtp.Header{Version: 2, PayloadType: 100, SequenceNumber: seq, Timestamp: vTS, Marker: true, SSRC: 111},
							Payload: []byte{0x26, 0x01, 0xAA, 0xBB, 0xCC},
						})
						_ = sess.sink.WriteAudioRTP(&rtp.Packet{
							Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: seq, Timestamp: aTS, SSRC: 222},
							Payload: []byte{0xF8, 0xFF, 0xFE, 0x11, 0x22},
						})
						seq++
						vTS += 3000
						aTS += 960
					}
				}
			}()
			return nil
		}
		sess.mu.Unlock()

		// Background WS reader enforces webrtc/answer-before-webrtc/candidate wire
		// ordering, applies SetRemoteDescription/AddICECandidate synchronously
		// (single-owner), and forwards playback/state & error messages.
		stateCh := make(chan map[string]any, 16)
		errCh := make(chan map[string]any, 16)
		sigErrCh := make(chan error, 8)
		reportSigErr := func(err error) {
			select {
			case sigErrCh <- err:
			default:
			}
		}
		answerDone := make(chan struct{})
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			remoteDescSet := false
			for {
				_, raw, err := ws.ReadMessage()
				if err != nil {
					return
				}
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					reportSigErr(fmt.Errorf("unmarshal WS message: %w", err))
					return
				}
				switch m["type"] {
				case "webrtc/answer":
					if remoteDescSet {
						reportSigErr(errors.New("received duplicate webrtc/answer"))
						return
					}
					sdpStr, _ := m["sdp"].(string)
					if err := pc.SetRemoteDescription(webrtc.SessionDescription{
						Type: webrtc.SDPTypeAnswer,
						SDP:  sdpStr,
					}); err != nil {
						reportSigErr(fmt.Errorf("SetRemoteDescription: %w", err))
						return
					}
					remoteDescSet = true
					close(answerDone)
				case "webrtc/candidate":
					if !remoteDescSet {
						reportSigErr(fmt.Errorf("received server webrtc/candidate before webrtc/answer: %+v", m))
						return
					}
					candStr, _ := m["candidate"].(string)
					var mid *string
					if v, ok := m["sdpMid"].(string); ok {
						mid = &v
					}
					var idx *uint16
					if v, ok := m["sdpMLineIndex"].(float64); ok {
						u := uint16(v)
						idx = &u
					}
					if err := pc.AddICECandidate(webrtc.ICECandidateInit{
						Candidate:     candStr,
						SDPMid:        mid,
						SDPMLineIndex: idx,
					}); err != nil {
						reportSigErr(fmt.Errorf("AddICECandidate: %w", err))
						return
					}
				case "playback/state":
					stateCh <- m
				case "error":
					errCh <- m
				}
			}
		}()
		// Registered after pc t.Cleanup so LIFO closes WS and joins <-readDone
		// strictly before pc.Close() runs.
		defer func() {
			closeWS()
			<-readDone
		}()

		wsWriteMu.Lock()
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			wsWriteMu.Unlock()
			t.Fatalf("write offer: %v", err)
		}
		for _, candMsg := range pendingLocalCands {
			if err := ws.WriteJSON(candMsg); err != nil {
				wsWriteMu.Unlock()
				t.Fatalf("flush local candidate: %v", err)
			}
		}
		pendingLocalCands = nil
		offerSent = true
		wsWriteMu.Unlock()

		select {
		case <-answerDone:
		case err := <-sigErrCh:
			t.Fatalf("signaling error waiting for webrtc/answer: %v", err)
		case <-time.After(testWebRTCTimeout):
			t.Fatal("timed out waiting for webrtc/answer")
		}

		select {
		case <-connected:
		case err := <-sigErrCh:
			t.Fatalf("signaling error waiting for Connected: %v", err)
		case <-time.After(testWebRTCTimeout):
			t.Fatal("loopback WebRTC PeerConnection did not reach Connected")
		}

		// Invalid scale -> error without tearing down WS.
		if err := writeWS(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "8/1", "gen": 1,
		}); err != nil {
			t.Fatalf("write invalid play: %v", err)
		}
		select {
		case m := <-errCh:
			if msg, _ := m["message"].(string); msg == "" {
				t.Fatalf("expected non-empty error for invalid scale, got %+v", m)
			}
		case err := <-sigErrCh:
			t.Fatalf("signaling error waiting for invalid-scale error: %v", err)
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for error on invalid scale")
		}

		// Valid playback/play (gen=7) -> receives state=playing gen=7 + real RTP video & audio!
		if err := writeWS(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 7,
		}); err != nil {
			t.Fatalf("write play: %v", err)
		}
		select {
		case st := <-stateCh:
			if st["state"] != string(playback.StatePlaying) || st["scale"] != "1/1" || st["gen"] != float64(7) || st["time"] != float64(1798049400) {
				t.Fatalf("unexpected playback/state: %+v", st)
			}
		case err := <-sigErrCh:
			t.Fatalf("signaling error waiting for playing state: %v", err)
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for playback/state playing")
		}

		select {
		case <-videoReceived:
		case err := <-sigErrCh:
			t.Fatalf("signaling error waiting for video RTP: %v", err)
		case <-time.After(testWebRTCTimeout):
			t.Fatal("client never received H.265 video RTP over playback WebRTC")
		}
		select {
		case <-audioReceived:
		case err := <-sigErrCh:
			t.Fatalf("signaling error waiting for audio RTP: %v", err)
		case <-time.After(testWebRTCTimeout):
			t.Fatal("client never received Opus audio RTP over playback WebRTC")
		}

		// Pause (gen=8) -> receives state=paused gen=8.
		stopMediaOnce.Do(func() { close(stopMedia) })
		if err := writeWS(map[string]any{"type": "playback/pause", "gen": 8}); err != nil {
			t.Fatalf("write pause: %v", err)
		}
		select {
		case st := <-stateCh:
			if st["state"] != string(playback.StatePaused) || st["gen"] != float64(8) {
				t.Fatalf("unexpected pause state: %+v", st)
			}
		case err := <-sigErrCh:
			t.Fatalf("signaling error waiting for paused state: %v", err)
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for playback/state paused")
		}

		closeWS()
		<-readDone
		select {
		case err := <-sigErrCh:
			t.Fatalf("signaling error observed before teardown: %v", err)
		default:
		}
		select {
		case <-sess.closedCh:
		case <-time.After(testEventTimeout):
			t.Fatal("playback session was not closed after WS close")
		}
	})

	// 4. ErrTooManySessions maps to playback/state error with exact safe message and gen.
	t.Run("too_many_sessions_state_error", func(t *testing.T) {
		t.Parallel()
		subPBSvc := newFakePlaybackService()
		subSrv := newTestServerWithPlayback(t, testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false), nil, nil, subPBSvc)
		if err := subSrv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		subAddr := subSrv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+subAddr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + subAddr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-subPBSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for playbackSvc.Open")
		}
		sess.mu.Lock()
		sess.playFn = func(context.Context, playback.PlayRequest) error {
			return playback.ErrTooManySessions
		}
		sess.mu.Unlock()

		_, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")

		if err := ws.WriteJSON(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 42,
		}); err != nil {
			t.Fatalf("write play: %v", err)
		}
		st := readWSUntilType(t, ws, "playback/state")
		if st["state"] != string(playback.StateError) || st["gen"] != float64(42) || st["error"] != "too many playback sessions" {
			t.Fatalf("unexpected ErrTooManySessions state: %+v", st)
		}
	})

	// 5. Malformed JSON, unknown type, and binary frame return error and close WS.
	for _, tc := range []struct {
		name    string
		msgType int
		payload []byte
	}{
		{"malformed_json", websocket.TextMessage, []byte("{bad")},
		{"unknown_type", websocket.TextMessage, []byte(`{"type":"playback/unknown"}`)},
		{"binary_frame", websocket.BinaryMessage, []byte{0x01, 0x02}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", originHdr)
			if err != nil {
				t.Fatalf("dial playback WS: %v", err)
			}
			defer ws.Close()
			if err := ws.WriteMessage(tc.msgType, tc.payload); err != nil {
				t.Fatalf("write %s: %v", tc.name, err)
			}
			errMsg := readWSUntilType(t, ws, "error")
			if msgStr, _ := errMsg["message"].(string); msgStr == "" {
				t.Fatalf("%s: expected non-empty error message", tc.name)
			}
			_ = ws.SetReadDeadline(time.Now().Add(testEventTimeout))
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					break
				}
			}
		})
	}
}

func TestPlaybackWebSocketIdleTimeoutAndShutdown(t *testing.T) {
	t.Parallel()

	const idleTimeout = 30 * time.Minute

	waitClosed := func(t *testing.T, ws *websocket.Conn, sess *fakePlaybackSession) {
		t.Helper()
		_ = ws.SetReadDeadline(time.Now().Add(testEventTimeout))
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				break
			}
		}
		select {
		case <-sess.closedCh:
		case <-time.After(testEventTimeout):
			t.Fatal("expected playback session to close")
		}
	}

	t.Run("fires_in_idle_and_resets_on_inbound_message", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		pbSvc := newFakePlaybackService()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc, WithClock(clk), WithPlaybackIdleTimeout(idleTimeout))
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + addr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-pbSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for Open")
		}

		// Advance 20m (< 30m), then send webrtc/offer to reset idle timer.
		clk.Advance(20 * time.Minute)
		_, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")

		// Advance another 20m (total 40m since connect, only 20m since offer) ->
		// verify WS is genuinely still alive via an actual round-trip command!
		clk.Advance(20 * time.Minute)
		if err := ws.WriteJSON(map[string]any{"type": "playback/pause", "gen": 9}); err != nil {
			t.Fatalf("write round-trip pause at 40m: %v", err)
		}
		stAlive := readWSUntilType(t, ws, "playback/state")
		if stAlive["state"] != string(playback.StatePaused) || stAlive["gen"] != float64(9) {
			t.Fatalf("round-trip pause state = %+v, want paused gen=9", stAlive)
		}

		// Inbound pause reset the idle timer for another full idleTimeout;
		// advancing idleTimeout closes WS cleanly.
		clk.Advance(idleTimeout)
		waitClosed(t, ws, sess)
	})

	t.Run("suspended_during_playing_and_rearmed_on_pause", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		pbSvc := newFakePlaybackService()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc, WithClock(clk), WithPlaybackIdleTimeout(idleTimeout))
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + addr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-pbSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for Open")
		}

		_, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")

		if err := ws.WriteJSON(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 1,
		}); err != nil {
			t.Fatalf("write play: %v", err)
		}
		stPlay := readWSUntilType(t, ws, "playback/state")
		if stPlay["state"] != string(playback.StatePlaying) {
			t.Fatalf("state = %+v, want playing", stPlay)
		}

		// Advance 5 * idleTimeout (2.5 hours) while Playing -> MUST stay open!
		clk.Advance(5 * idleTimeout)
		if sess.closed.Load() {
			t.Fatal("idle timer fired while state == Playing")
		}

		// Prove WS is still alive by sending Pause -> transitions to Paused and re-arms timer.
		if err := ws.WriteJSON(map[string]any{"type": "playback/pause", "gen": 2}); err != nil {
			t.Fatalf("write pause after 2.5h playback: %v", err)
		}
		stPause := readWSUntilType(t, ws, "playback/state")
		if stPause["state"] != string(playback.StatePaused) || stPause["gen"] != float64(2) {
			t.Fatalf("pause state = %+v, want paused gen=2", stPause)
		}

		// Advance idleTimeout while Paused -> closes cleanly!
		clk.Advance(idleTimeout)
		waitClosed(t, ws, sess)
	})

	t.Run("finished_rearms_idle_timer", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		pbSvc := newFakePlaybackService()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc, WithClock(clk), WithPlaybackIdleTimeout(idleTimeout))
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + addr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-pbSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for Open")
		}

		_, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")

		if err := ws.WriteJSON(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 1,
		}); err != nil {
			t.Fatalf("write play: %v", err)
		}
		stPlay := readWSUntilType(t, ws, "playback/state")
		if stPlay["state"] != string(playback.StatePlaying) {
			t.Fatalf("state = %+v, want playing", stPlay)
		}

		// Long playback does not expire.
		clk.Advance(3 * idleTimeout)

		// Camera emits StateFinished -> transitions out of Playing and re-arms timer.
		sess.cb.OnStateChange(playback.StateUpdate{
			State: playback.StateFinished,
			Time:  1798127999,
			Scale: playback.Scale1x,
			Gen:   1,
		})
		stFin := readWSUntilType(t, ws, "playback/state")
		if stFin["state"] != string(playback.StateFinished) || stFin["gen"] != float64(1) {
			t.Fatalf("finished state = %+v, want finished gen=1", stFin)
		}

		// Advance idleTimeout after StateFinished -> closes cleanly!
		clk.Advance(idleTimeout)
		waitClosed(t, ws, sess)
	})

	t.Run("stale_playing_after_newer_gen_failure_does_not_suspend_idle_timer", func(t *testing.T) {
		t.Parallel()
		clk := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		pbSvc := newFakePlaybackService()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc, WithClock(clk), WithPlaybackIdleTimeout(idleTimeout))
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + addr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-pbSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for Open")
		}

		sess.mu.Lock()
		sess.playFn = func(_ context.Context, req playback.PlayRequest) error {
			if req.Gen == 2 {
				return playback.ErrTooManySessions
			}
			return nil
		}
		sess.mu.Unlock()

		_, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")

		// Play(gen=2) fails -> server records failedGen=2, arms idle timer, emits StateError(gen=2).
		if err := ws.WriteJSON(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 2,
		}); err != nil {
			t.Fatalf("write play gen=2: %v", err)
		}
		stErr := readWSUntilType(t, ws, "playback/state")
		if stErr["state"] != string(playback.StateError) || stErr["gen"] != float64(2) {
			t.Fatalf("state = %+v, want error gen=2", stErr)
		}

		// Late/stale StatePlaying(gen=1) arrives from prior async notify queue ->
		// MUST be suppressed (not written to WS, and MUST NOT suspend the idle timer).
		sess.cb.OnStateChange(playback.StateUpdate{
			State: playback.StatePlaying,
			Time:  1798049400,
			Scale: playback.Scale1x,
			Gen:   1,
		})

		// Advance idleTimeout -> WS must close WITHOUT ever delivering StatePlaying(gen=1)!
		clk.Advance(idleTimeout)
		_ = ws.SetReadDeadline(time.Now().Add(testEventTimeout))
		for {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				break
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && m["type"] == "playback/state" {
				t.Fatalf("unexpected stale playback/state delivered after gen=2 failure: %+v", m)
			}
		}
		select {
		case <-sess.closedCh:
		case <-time.After(testEventTimeout):
			t.Fatal("expected playback session to close on idle timeout")
		}
	})

	t.Run("supersede_inflight_play_with_newer_play_and_pause", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			followUp  map[string]any
			wantState playback.State
		}{
			{
				name:      "superseded_by_play_gen2",
				followUp:  map[string]any{"type": "playback/play", "start": 1798049500, "end": 1798127999, "scale": "2/1", "gen": 2},
				wantState: playback.StatePlaying,
			},
			{
				name:      "superseded_by_pause_gen2",
				followUp:  map[string]any{"type": "playback/pause", "gen": 2},
				wantState: playback.StatePaused,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				pbSvc := newFakePlaybackService()
				cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
				srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc)
				if err := srv.Start(); err != nil {
					t.Fatalf("Start: %v", err)
				}
				addr := srv.TCPAddr()

				ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + addr}})
				if err != nil {
					t.Fatalf("dial playback WS: %v", err)
				}
				defer ws.Close()

				var sess *fakePlaybackSession
				select {
				case sess = <-pbSvc.opened:
				case <-time.After(testEventTimeout):
					t.Fatal("timed out waiting for Open")
				}

				play1Entered := make(chan struct{}, 1)
				play1Cancelled := make(chan struct{}, 1)
				sess.mu.Lock()
				sess.playFn = func(ctx context.Context, req playback.PlayRequest) error {
					if req.Gen == 1 {
						play1Entered <- struct{}{}
						<-ctx.Done()
						play1Cancelled <- struct{}{}
						return ctx.Err()
					}
					sess.cb.OnStateChange(playback.StateUpdate{
						State: playback.StatePlaying,
						Time:  req.Start,
						Scale: req.Scale,
						Gen:   req.Gen,
					})
					return nil
				}
				sess.mu.Unlock()

				_, offerSDP := makeClientOffer(t, false)
				if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
					t.Fatalf("write offer: %v", err)
				}
				_ = readWSUntilType(t, ws, "webrtc/answer")

				if err := ws.WriteJSON(map[string]any{
					"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 1,
				}); err != nil {
					t.Fatalf("write play gen=1: %v", err)
				}
				select {
				case <-play1Entered:
				case <-time.After(testEventTimeout):
					t.Fatal("timed out waiting for gen=1 Play to enter")
				}

				// Supersede in-flight gen=1 with gen=2 command.
				if err := ws.WriteJSON(tc.followUp); err != nil {
					t.Fatalf("write followUp gen=2: %v", err)
				}
				select {
				case <-play1Cancelled:
				case <-time.After(testEventTimeout):
					t.Fatal("in-flight gen=1 Play ctx was not cancelled by gen=2")
				}

				// First playback/state emitted MUST be gen=2 (no StateError for gen=1).
				st := readWSUntilType(t, ws, "playback/state")
				if st["state"] != string(tc.wantState) || st["gen"] != float64(2) {
					t.Fatalf("first playback/state = %+v, want state=%s gen=2 (no gen=1 error)", st, tc.wantState)
				}
			})
		}
	})

	t.Run("error_redaction_on_play_and_async_state_error", func(t *testing.T) {
		t.Parallel()
		pbSvc := newFakePlaybackService()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc)
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + addr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-pbSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for Open")
		}

		sess.mu.Lock()
		sess.playFn = func(_ context.Context, req playback.PlayRequest) error {
			if req.Gen == 1 {
				return errors.New("dial tcp 10.88.40.31:554: secret=CAM_SECRET_XYZ")
			}
			return nil
		}
		sess.mu.Unlock()

		_, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")

		// 1. Synchronous Play() error must be redacted to generic "playback failed".
		if err := ws.WriteJSON(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 1,
		}); err != nil {
			t.Fatalf("write play gen=1: %v", err)
		}
		st1 := readWSUntilType(t, ws, "playback/state")
		if st1["state"] != string(playback.StateError) || st1["gen"] != float64(1) || st1["error"] != "playback failed" {
			t.Fatalf("sync Play error state = %+v, want safe 'playback failed' gen=1", st1)
		}

		// 2. Async OnStateChange(StateError) must also be redacted to generic "playback failed".
		sess.cb.OnStateChange(playback.StateUpdate{
			State: playback.StateError,
			Time:  1798049410,
			Scale: playback.Scale1x,
			Gen:   2,
			Error: "read tcp 10.88.40.31:554: broken pipe stok=STOK_XYZ",
		})
		st2 := readWSUntilType(t, ws, "playback/state")
		if st2["state"] != string(playback.StateError) || st2["gen"] != float64(2) || st2["error"] != "playback failed" {
			t.Fatalf("async StateError state = %+v, want safe 'playback failed' gen=2", st2)
		}
		for _, msg := range []map[string]any{st1, st2} {
			errStr, _ := msg["error"].(string)
			if strings.Contains(errStr, "10.88.40.31") || strings.Contains(errStr, "CAM_SECRET_XYZ") || strings.Contains(errStr, "STOK_XYZ") {
				t.Fatalf("WS error leaked internal details: %q", errStr)
			}
		}
	})

	t.Run("shutdown_aborts_inflight_play_and_closes_cleanly", func(t *testing.T) {
		t.Parallel()
		pbSvc := newFakePlaybackService()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc)
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()

		ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", http.Header{"Origin": {"http://" + addr}})
		if err != nil {
			t.Fatalf("dial playback WS: %v", err)
		}
		defer ws.Close()

		var sess *fakePlaybackSession
		select {
		case sess = <-pbSvc.opened:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for Open")
		}

		playEntered := make(chan struct{}, 1)
		playCancelled := make(chan struct{}, 1)
		sess.mu.Lock()
		sess.playFn = func(ctx context.Context, _ playback.PlayRequest) error {
			playEntered <- struct{}{}
			<-ctx.Done()
			playCancelled <- struct{}{}
			return ctx.Err()
		}
		sess.mu.Unlock()

		_, offerSDP := makeClientOffer(t, false)
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write offer: %v", err)
		}
		_ = readWSUntilType(t, ws, "webrtc/answer")

		if err := ws.WriteJSON(map[string]any{
			"type": "playback/play", "start": 1798049400, "end": 1798127999, "scale": "1/1", "gen": 1,
		}); err != nil {
			t.Fatalf("write play: %v", err)
		}
		select {
		case <-playEntered:
		case <-time.After(testEventTimeout):
			t.Fatal("timed out waiting for Play to start")
		}

		shutdownCtx, cancel := context.WithTimeout(context.Background(), testEventTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}

		select {
		case <-playCancelled:
		case <-time.After(testEventTimeout):
			t.Fatal("in-flight Play ctx was not cancelled on Server.Shutdown")
		}
		if !sess.closed.Load() {
			t.Fatal("expected playback session Close() to run during Server.Shutdown")
		}
	})
}

func TestPlaybackIdleWatcherRearmsOnEarlyWakeup(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	fired := make(chan struct{}, 1)
	w := newPlaybackIdleWatcher(clk, 30*time.Minute, func() {
		fired <- struct{}{}
	})
	defer w.close()

	// Simulate an early timer wakeup 10 minutes before the deadline.
	clk.Advance(20 * time.Minute)
	clk.mu.Lock()
	ft := clk.timers[0]
	ft.active = false
	ft.ch <- clk.now
	clk.mu.Unlock()

	// Wait until run() processes the early tick and re-arms ft for the remaining 10 minutes.
	select {
	case <-ft.resetCh:
	case <-time.After(testEventTimeout):
		t.Fatal("expected playbackIdleWatcher to re-arm timer after early wakeup")
	}
	clk.mu.Lock()
	rearmed := ft.active && ft.deadline.Equal(clk.now.Add(10*time.Minute))
	clk.mu.Unlock()
	if !rearmed {
		t.Fatal("expected playbackIdleWatcher timer to be re-armed for remaining 10m")
	}

	select {
	case <-fired:
		t.Fatal("idle watcher fired prematurely on early wakeup")
	default:
	}

	// Advancing the remaining 10 minutes must now fire onIdle cleanly.
	clk.Advance(10 * time.Minute)
	select {
	case <-fired:
	case <-time.After(testEventTimeout):
		t.Fatal("idle watcher failed to fire after re-armed remaining duration elapsed")
	}
}

// --- Server-Side WebRTC Candidate Gate Unit & Wire-Order Tests ---

type fakeWSJSONWriter struct {
	mu        sync.Mutex
	attempted []any
	written   []any
	onWrite   func(v any) error
}

func (f *fakeWSJSONWriter) writeJSON(v any) error {
	f.mu.Lock()
	f.attempted = append(f.attempted, v)
	fn := f.onWrite
	f.mu.Unlock()

	if fn != nil {
		if err := fn(v); err != nil {
			return err
		}
	}

	f.mu.Lock()
	f.written = append(f.written, v)
	f.mu.Unlock()
	return nil
}

func (f *fakeWSJSONWriter) attemptedSnapshot() []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]any, len(f.attempted))
	copy(out, f.attempted)
	return out
}

func (f *fakeWSJSONWriter) writtenSnapshot() []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]any, len(f.written))
	copy(out, f.written)
	return out
}

func testCandidateMsg(name string) wsCandidateMsg {
	return wsCandidateMsg{
		Type:      "webrtc/candidate",
		Candidate: name,
	}
}

func TestWSCandidateGate(t *testing.T) {
	t.Parallel()

	t.Run("buffers_before_answer_and_flushes_fifo_then_passes_through", func(t *testing.T) {
		t.Parallel()
		w := &fakeWSJSONWriter{}
		gate := newWSCandidateGate(w)

		c1 := testCandidateMsg("cand-1")
		c2 := testCandidateMsg("cand-2")
		c3 := testCandidateMsg("cand-3")
		gate.emit(c1)
		gate.emit(c2)
		gate.emit(c3)

		if got := len(w.attemptedSnapshot()); got != 0 {
			t.Fatalf("expected 0 writes while buffering, got %d", got)
		}

		ans1 := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-init"}
		if err := gate.sendAnswerAndFlush(ans1); err != nil {
			t.Fatalf("sendAnswerAndFlush(ans1): %v", err)
		}

		c4 := testCandidateMsg("cand-4")
		gate.emit(c4)

		ans2 := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-reneg"}
		if err := gate.sendAnswerAndFlush(ans2); err != nil {
			t.Fatalf("sendAnswerAndFlush(ans2): %v", err)
		}

		c5 := testCandidateMsg("cand-5")
		gate.emit(c5)

		want := []any{ans1, c1, c2, c3, c4, ans2, c5}
		got := w.writtenSnapshot()
		if len(got) != len(want) {
			t.Fatalf("written count = %d, want %d: %#v", len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("written[%d] = %#v, want %#v", i, got[i], want[i])
			}
		}
		if gate.isClosed() {
			t.Fatal("expected gate to remain open")
		}
	})

	t.Run("concurrent_emit_during_answer_and_flush_drains_fifo_before_open", func(t *testing.T) {
		t.Parallel()
		inAnswer := make(chan struct{})
		releaseAnswer := make(chan struct{})
		inCand1 := make(chan struct{})
		releaseCand1 := make(chan struct{})

		c1 := testCandidateMsg("cand-1")
		c2 := testCandidateMsg("cand-2")
		c3 := testCandidateMsg("cand-3")
		c4 := testCandidateMsg("cand-4")
		c5 := testCandidateMsg("cand-5")
		ans := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}

		w := &fakeWSJSONWriter{
			onWrite: func(v any) error {
				switch msg := v.(type) {
				case wsAnswerMsg:
					close(inAnswer)
					<-releaseAnswer
				case wsCandidateMsg:
					if msg.Candidate == "cand-1" {
						close(inCand1)
						<-releaseCand1
					}
				}
				return nil
			},
		}
		gate := newWSCandidateGate(w)
		gate.emit(c1)
		gate.emit(c2)

		errCh := make(chan error, 1)
		go func() {
			errCh <- gate.sendAnswerAndFlush(ans)
		}()

		// Emit c3 while writeJSON(answer) is blocked (proves g.mu is not held across writeJSON).
		<-inAnswer
		gate.emit(c3)
		close(releaseAnswer)

		// Emit c4 while flushing c1 (queued for subsequent drain iteration).
		<-inCand1
		gate.emit(c4)
		close(releaseCand1)

		if err := <-errCh; err != nil {
			t.Fatalf("sendAnswerAndFlush: %v", err)
		}

		// Gate is now open; c5 writes directly.
		gate.emit(c5)

		want := []any{ans, c1, c2, c3, c4, c5}
		got := w.writtenSnapshot()
		if len(got) != len(want) {
			t.Fatalf("written count = %d, want %d: %#v", len(got), len(want), got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("written[%d] = %#v, want %#v", i, got[i], want[i])
			}
		}
	})

	t.Run("concurrent_close_mid_answer_never_resurrects_open", func(t *testing.T) {
		t.Parallel()
		inAnswer := make(chan struct{})
		releaseAnswer := make(chan struct{})

		w := &fakeWSJSONWriter{
			onWrite: func(v any) error {
				if _, ok := v.(wsAnswerMsg); ok {
					close(inAnswer)
					<-releaseAnswer
				}
				return nil
			},
		}
		gate := newWSCandidateGate(w)
		gate.emit(testCandidateMsg("cand-1"))

		ans := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}
		errCh := make(chan error, 1)
		go func() {
			errCh <- gate.sendAnswerAndFlush(ans)
		}()

		<-inAnswer
		gate.close()
		close(releaseAnswer)

		if err := <-errCh; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("sendAnswerAndFlush err = %v, want net.ErrClosed", err)
		}
		if !gate.isClosed() {
			t.Fatal("expected gate to stay permanently closed after mid-answer close")
		}

		// Buffered candidate must never be attempted, and subsequent calls must stay closed.
		gate.emit(testCandidateMsg("cand-after-close"))
		if err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-2"}); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("post-close sendAnswerAndFlush err = %v, want net.ErrClosed", err)
		}
		attempted := w.attemptedSnapshot()
		if len(attempted) != 1 || attempted[0] != ans {
			t.Fatalf("attempted = %#v, want only initial answer", attempted)
		}
	})

	t.Run("concurrent_close_mid_flush_stops_batch_and_stays_closed", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name      string
			cands     []wsCandidateMsg
			wantCount int
		}{
			{
				name:      "non_last_candidate_in_batch",
				cands:     []wsCandidateMsg{testCandidateMsg("cand-1"), testCandidateMsg("cand-2"), testCandidateMsg("cand-3")},
				wantCount: 2, // answer + cand-1 only
			},
			{
				name:      "last_candidate_in_batch",
				cands:     []wsCandidateMsg{testCandidateMsg("cand-1")},
				wantCount: 2, // answer + cand-1, then outer drain loop must observe closed before empty-buf open
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				inCand1 := make(chan struct{})
				releaseCand1 := make(chan struct{})

				w := &fakeWSJSONWriter{
					onWrite: func(v any) error {
						if msg, ok := v.(wsCandidateMsg); ok && msg.Candidate == "cand-1" {
							close(inCand1)
							<-releaseCand1
						}
						return nil
					},
				}
				gate := newWSCandidateGate(w)
				for _, c := range tc.cands {
					gate.emit(c)
				}

				ans := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}
				errCh := make(chan error, 1)
				go func() {
					errCh <- gate.sendAnswerAndFlush(ans)
				}()

				<-inCand1
				gate.close()
				close(releaseCand1)

				if err := <-errCh; !errors.Is(err, net.ErrClosed) {
					t.Fatalf("sendAnswerAndFlush err = %v, want net.ErrClosed", err)
				}
				if !gate.isClosed() {
					t.Fatal("expected gate to remain permanently closed after mid-flush close")
				}

				gate.emit(testCandidateMsg("cand-after-close"))
				if err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-2"}); !errors.Is(err, net.ErrClosed) {
					t.Fatalf("post-close sendAnswerAndFlush err = %v, want net.ErrClosed", err)
				}

				attempted := w.attemptedSnapshot()
				if len(attempted) != tc.wantCount {
					t.Fatalf("attempted len = %d (%#v), want %d", len(attempted), attempted, tc.wantCount)
				}
				if attempted[0] != ans || attempted[1] != tc.cands[0] {
					t.Fatalf("attempted = %#v, want [ans, cand-1]", attempted)
				}
			})
		}
	})

	t.Run("enforces_max_pending_server_candidates_cap", func(t *testing.T) {
		t.Parallel()
		w := &fakeWSJSONWriter{}
		gate := newWSCandidateGate(w)

		for i := 0; i < maxPendingServerCandidates+30; i++ {
			gate.emit(testCandidateMsg(fmt.Sprintf("cand-%d", i)))
		}

		ans := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}
		if err := gate.sendAnswerAndFlush(ans); err != nil {
			t.Fatalf("sendAnswerAndFlush: %v", err)
		}

		got := w.writtenSnapshot()
		wantLen := 1 + maxPendingServerCandidates
		if len(got) != wantLen {
			t.Fatalf("written len = %d, want %d", len(got), wantLen)
		}
		if got[0] != ans {
			t.Fatalf("written[0] = %#v, want %#v", got[0], ans)
		}
		for i := 0; i < maxPendingServerCandidates; i++ {
			wantCand := testCandidateMsg(fmt.Sprintf("cand-%d", i))
			if got[i+1] != wantCand {
				t.Fatalf("written[%d] = %#v, want %#v", i+1, got[i+1], wantCand)
			}
		}
	})

	t.Run("write_errors_close_gate_permanently", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("broken pipe")

		t.Run("initial_answer_write_error", func(t *testing.T) {
			t.Parallel()
			w := &fakeWSJSONWriter{
				onWrite: func(any) error { return boom },
			}
			gate := newWSCandidateGate(w)
			gate.emit(testCandidateMsg("cand-1"))

			err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"})
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v", err, boom)
			}
			if !gate.isClosed() {
				t.Fatal("expected gate closed after initial answer write error")
			}

			gate.emit(testCandidateMsg("cand-after"))
			if err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-2"}); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("subsequent sendAnswerAndFlush err = %v, want net.ErrClosed", err)
			}
			if got := len(w.attemptedSnapshot()); got != 1 {
				t.Fatalf("attempted count = %d, want 1", got)
			}
		})

		t.Run("flush_candidate_write_error", func(t *testing.T) {
			t.Parallel()
			w := &fakeWSJSONWriter{
				onWrite: func(v any) error {
					if msg, ok := v.(wsCandidateMsg); ok && msg.Candidate == "cand-2" {
						return boom
					}
					return nil
				},
			}
			gate := newWSCandidateGate(w)
			gate.emit(testCandidateMsg("cand-1"))
			gate.emit(testCandidateMsg("cand-2"))
			gate.emit(testCandidateMsg("cand-3"))

			ans := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}
			err := gate.sendAnswerAndFlush(ans)
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v", err, boom)
			}
			if !gate.isClosed() {
				t.Fatal("expected gate closed after flush write error")
			}

			gate.emit(testCandidateMsg("cand-after"))
			if err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-2"}); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("subsequent sendAnswerAndFlush err = %v, want net.ErrClosed", err)
			}

			attempted := w.attemptedSnapshot()
			if len(attempted) != 3 {
				t.Fatalf("attempted = %#v, want [ans, cand-1, cand-2] without cand-3", attempted)
			}
			written := w.writtenSnapshot()
			if len(written) != 2 || written[0] != ans || written[1] != testCandidateMsg("cand-1") {
				t.Fatalf("written = %#v, want [ans, cand-1]", written)
			}
		})

		t.Run("renegotiation_answer_write_error_when_open", func(t *testing.T) {
			t.Parallel()
			var failNext atomic.Bool
			w := &fakeWSJSONWriter{
				onWrite: func(any) error {
					if failNext.Load() {
						return boom
					}
					return nil
				},
			}
			gate := newWSCandidateGate(w)
			ans1 := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-1"}
			if err := gate.sendAnswerAndFlush(ans1); err != nil {
				t.Fatalf("initial sendAnswerAndFlush: %v", err)
			}

			failNext.Store(true)
			ans2 := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-2"}
			if err := gate.sendAnswerAndFlush(ans2); !errors.Is(err, boom) {
				t.Fatalf("renegotiation err = %v, want %v", err, boom)
			}
			if !gate.isClosed() {
				t.Fatal("expected gate closed after renegotiation answer write error")
			}

			failNext.Store(false)
			gate.emit(testCandidateMsg("cand-after-reneg-err"))
			if err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-3"}); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("post-error sendAnswerAndFlush err = %v, want net.ErrClosed", err)
			}
			if got := len(w.attemptedSnapshot()); got != 2 {
				t.Fatalf("attempted count = %d, want 2 (ans1 + ans2)", got)
			}
		})
	})

	t.Run("reentrant_send_answer_while_flushing_fails_fast", func(t *testing.T) {
		t.Parallel()
		inAnswer := make(chan struct{})
		releaseAnswer := make(chan struct{})

		w := &fakeWSJSONWriter{
			onWrite: func(v any) error {
				if msg, ok := v.(wsAnswerMsg); ok && msg.SDP == "v=0-first" {
					close(inAnswer)
					<-releaseAnswer
				}
				return nil
			},
		}
		gate := newWSCandidateGate(w)
		c1 := testCandidateMsg("cand-1")
		gate.emit(c1)

		ans1 := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-first"}
		errCh := make(chan error, 1)
		go func() {
			errCh <- gate.sendAnswerAndFlush(ans1)
		}()

		<-inAnswer
		if err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0-reentrant"}); err == nil {
			t.Fatal("expected re-entrant sendAnswerAndFlush while flushing to fail fast")
		}
		close(releaseAnswer)

		if err := <-errCh; err != nil {
			t.Fatalf("first sendAnswerAndFlush: %v", err)
		}
		c2 := testCandidateMsg("cand-2")
		gate.emit(c2)

		want := []any{ans1, c1, c2}
		got := w.writtenSnapshot()
		if len(got) != len(want) {
			t.Fatalf("written = %#v, want %#v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("written[%d] = %#v, want %#v", i, got[i], want[i])
			}
		}
	})

	t.Run("close_before_answer_rejects_offer_and_drops_candidates", func(t *testing.T) {
		t.Parallel()
		w := &fakeWSJSONWriter{}
		gate := newWSCandidateGate(w)
		gate.emit(testCandidateMsg("cand-1"))
		gate.close()
		gate.emit(testCandidateMsg("cand-2"))

		if err := gate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("sendAnswerAndFlush after close err = %v, want net.ErrClosed", err)
		}
		if got := len(w.attemptedSnapshot()); got != 0 {
			t.Fatalf("attempted count = %d, want 0", got)
		}
	})

	t.Run("concurrent_race_stress", func(t *testing.T) {
		t.Parallel()

		t.Run("emit_and_flush", func(t *testing.T) {
			t.Parallel()
			w := &fakeWSJSONWriter{}
			gate := newWSCandidateGate(w)
			ans := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}

			var wg sync.WaitGroup
			start := make(chan struct{})
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					<-start
					for i := 0; i < 64; i++ {
						gate.emit(testCandidateMsg(fmt.Sprintf("g%d-c%d", id, i)))
					}
				}(g)
			}

			errCh := make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errCh <- gate.sendAnswerAndFlush(ans)
			}()

			close(start)
			wg.Wait()

			if err := <-errCh; err != nil {
				t.Fatalf("sendAnswerAndFlush: %v", err)
			}
			written := w.writtenSnapshot()
			if len(written) == 0 {
				t.Fatal("expected at least the answer to be written")
			}
			if written[0] != ans {
				t.Fatalf("first frame written = %#v, want %#v", written[0], ans)
			}
			for i := 1; i < len(written); i++ {
				if _, ok := written[i].(wsCandidateMsg); !ok {
					t.Fatalf("written[%d] = %#v, want wsCandidateMsg", i, written[i])
				}
			}
		})

		t.Run("emit_flush_and_close", func(t *testing.T) {
			t.Parallel()
			for round := 0; round < 16; round++ {
				w := &fakeWSJSONWriter{}
				gate := newWSCandidateGate(w)
				ans := wsAnswerMsg{Type: "webrtc/answer", SDP: "v=0"}

				var wg sync.WaitGroup
				start := make(chan struct{})
				for g := 0; g < 4; g++ {
					wg.Add(1)
					go func(id int) {
						defer wg.Done()
						<-start
						for i := 0; i < 32; i++ {
							gate.emit(testCandidateMsg(fmt.Sprintf("r%d-g%d-c%d", round, id, i)))
						}
					}(g)
				}
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					_ = gate.sendAnswerAndFlush(ans)
				}()
				go func() {
					defer wg.Done()
					<-start
					gate.close()
				}()

				close(start)
				wg.Wait()

				if !gate.isClosed() {
					t.Fatalf("round %d: expected gate to be closed", round)
				}
				if written := w.writtenSnapshot(); len(written) > 0 && written[0] != ans {
					t.Fatalf("round %d: first frame written = %#v, want %#v", round, written[0], ans)
				}
			}
		})
	})
}

func TestWSWebRTCAnswerPrecedesServerCandidates(t *testing.T) {
	t.Parallel()

	assertFirstWebRTCFrameIsAnswer := func(t *testing.T, ws *websocket.Conn, offerSDP string) string {
		t.Helper()
		if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offerSDP}); err != nil {
			t.Fatalf("write webrtc/offer: %v", err)
		}

		_ = ws.SetReadDeadline(time.Now().Add(testEventTimeout))
		var (
			answerSDP      string
			sawAnswer      bool
			candidateCount int
		)
		for !sawAnswer || candidateCount == 0 {
			_, raw, err := ws.ReadMessage()
			if err != nil {
				t.Fatalf("read WS (sawAnswer=%v candidateCount=%d): %v", sawAnswer, candidateCount, err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal WS msg: %v", err)
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "webrtc/candidate":
				if !sawAnswer {
					t.Fatalf("received server webrtc/candidate before webrtc/answer: %+v", m)
				}
				candidateCount++
			case "webrtc/answer":
				if sawAnswer {
					t.Fatalf("unexpected duplicate webrtc/answer: %+v", m)
				}
				sawAnswer = true
				answerSDP, _ = m["sdp"].(string)
				if answerSDP == "" {
					t.Fatalf("empty SDP in webrtc/answer: %+v", m)
				}
			default:
				// Ignore non-WebRTC frames such as concurrent talk/state or playback/state.
			}
		}
		return answerSDP
	}

	t.Run("live_ws_with_talk_enabled", func(t *testing.T) {
		t.Parallel()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv, _, _ := newTestServerBundle(t, cfg, nil)
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()
		originHdr := http.Header{"Origin": {"http://" + addr}}

		for i := 0; i < 5; i++ {
			ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/ws?src=living_room", originHdr)
			if err != nil {
				t.Fatalf("iter %d dial /api/ws: %v", i, err)
			}

			pc, offerSDP := makeClientOffer(t, true)
			answerSDP := assertFirstWebRTCFrameIsAnswer(t, ws, offerSDP)

			// Verify renegotiation while gate is open also succeeds cleanly.
			if i == 0 {
				if err := pc.SetRemoteDescription(webrtc.SessionDescription{
					Type: webrtc.SDPTypeAnswer,
					SDP:  answerSDP,
				}); err != nil {
					_ = ws.Close()
					t.Fatalf("SetRemoteDescription: %v", err)
				}
				offer2, err := pc.CreateOffer(nil)
				if err != nil {
					_ = ws.Close()
					t.Fatalf("CreateOffer 2: %v", err)
				}
				if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offer2.SDP}); err != nil {
					_ = ws.Close()
					t.Fatalf("write renegotiation offer: %v", err)
				}
				_ = readWSUntilType(t, ws, "webrtc/answer")
			}

			_ = ws.Close()
		}
	})

	t.Run("playback_ws", func(t *testing.T) {
		t.Parallel()
		pbSvc := newFakePlaybackService()
		cfg := testConfig("127.0.0.1:0", "", config.DefaultUnixMode, false)
		srv := newTestServerWithPlayback(t, cfg, nil, nil, pbSvc)
		if err := srv.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		addr := srv.TCPAddr()
		originHdr := http.Header{"Origin": {"http://" + addr}}

		for i := 0; i < 5; i++ {
			ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/api/playback/ws?src=living_room", originHdr)
			if err != nil {
				t.Fatalf("iter %d dial /api/playback/ws: %v", i, err)
			}

			_, offerSDP := makeClientOffer(t, false)
			_ = assertFirstWebRTCFrameIsAnswer(t, ws, offerSDP)
			_ = ws.Close()
		}
	})
}
