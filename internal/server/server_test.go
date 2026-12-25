package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/netheril96/tplink-rtc/internal/ptz"
	"github.com/netheril96/tplink-rtc/internal/rtc"
	"github.com/netheril96/tplink-rtc/internal/rtsp"
	"github.com/netheril96/tplink-rtc/internal/server/www"
	"github.com/pion/webrtc/v4"
)

// --- Test Fakes ---

type fakePTZ struct {
	mu      sync.Mutex
	moves   []ptzMoveCall
	handler func(ctx context.Context, cam config.CameraName, pan, tilt, zoom float64) error
}

type ptzMoveCall struct {
	cam             config.CameraName
	pan, tilt, zoom float64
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
	srv, err := New(cfg, guard, h, eng, ptzCtrl)
	if err != nil {
		_ = eng.Close()
		_ = h.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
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
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000},
		PayloadType:        0,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatalf("register PCMU: %v", err)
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

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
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

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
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
	req, _ := http.NewRequest(http.MethodGet, "http://"+host+"/stream.html?src=living_room", nil)
	req.Header.Set("Accept", "text/html")
	resp, err := uClient.Do(req)
	if err != nil {
		t.Fatalf("GET /stream.html unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unauth HTML status = %d, want 303", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "login?next=stream.html%3Fsrc%3Dliving_room" {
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
	form := url.Values{"username": {"admin"}, "password": {"topsecret-login"}, "next": {"stream.html?src=living_room"}}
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
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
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
	if sdpStr, _ := ans1["sdp"].(string); !strings.Contains(sdpStr, "H265/90000") || !strings.Contains(sdpStr, "PCMU/8000") {
		t.Fatalf("ws1 answer missing expected codecs: %s", sdpStr)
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
		"stream.html",
		"login.html",
		"player.js",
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
		"/stream.html":          "text/html; charset=utf-8",
		"/player.js":            "text/javascript; charset=utf-8",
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

	for _, blocked := range []string{"/login.html", "/embed.go", "/does-not-exist"} {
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
	srv, err := New(cfg, guard, h, eng, &fakePTZ{})
	if err != nil {
		_ = eng.Close()
		_ = h.Close()
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = eng.Close()
		_ = h.Close()
	})
	return srv
}

func makeClientOffer(t *testing.T, withMic bool) (*webrtc.PeerConnection, string) {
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
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with active WS/talk failed: %v", err)
	}

	if !sess.closed.Load() {
		t.Fatal("expected active TalkSession.Close() to have run during Server.Shutdown")
	}

	// Client WS read must fail (connection closed by server).
	_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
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
	if sdpStr, _ := ans["sdp"].(string); !strings.Contains(sdpStr, "H265/90000") || !strings.Contains(sdpStr, "PCMU/8000") {
		t.Fatalf("answer missing downlink codecs: %s", sdpStr)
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
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for StartTalk dial to start")
	}

	// Send talk/stop mid-dial AND immediately send a follow-up offer to prove
	// the WS read loop is NOT blocked waiting for the dial to finish!
	if err := ws.WriteJSON(map[string]any{"type": "talk/stop"}); err != nil {
		t.Fatalf("write talk/stop: %v", err)
	}

	select {
	case <-dialAborted:
	case <-time.After(3 * time.Second):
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
