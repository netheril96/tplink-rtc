package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/netheril96/tplink-rtc/internal/auth"
	"github.com/netheril96/tplink-rtc/internal/h265"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "tplink-rtc-test")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build cmd/tplink-rtc failed: %v\n%s", err, out)
	}
	return binPath
}

func TestCLIFailFastCases(t *testing.T) {
	t.Parallel()

	bin := buildTestBinary(t)

	badCfgPath := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(badCfgPath, []byte("unknown_top_key: true\n"), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"missing_config", []string{"-config", filepath.Join(t.TempDir(), "does-not-exist.yaml")}},
		{"invalid_config", []string{"-config", badCfgPath}},
		{"unknown_flag", []string{"-nonexistent-flag"}},
		{"unexpected_positional", []string{"extra-positional"}},
		{"invalid_log_level", []string{"-config", badCfgPath, "-log-level", "verbose"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, bin, tc.args...)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected non-zero exit for %v, got exit 0 (output=%q)", tc.args, out)
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
				t.Fatalf("expected non-zero ExitError, got %v", err)
			}
		})
	}

	t.Run("help_flag_exits_zero", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, bin, "-h")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("expected exit 0 for -h, got %v (output=%q)", err, out)
		}
		if !strings.Contains(string(out), "-config") {
			t.Fatalf("expected usage output mentioning -config, got %q", out)
		}
	})
}

// --- In-process Fake TP-Link RTSP + MULTITRANS Camera Server ---

type fakeTPLinkCamera struct {
	ln   net.Listener
	port int

	rtspPlayed     chan struct{}
	rtspTeardown   chan struct{}
	talkStarted    chan struct{}
	talkTeardown   chan struct{}
	playedOnce     sync.Once
	teardownOnce   sync.Once
	talkStartOnce  sync.Once
	talkStopOnce   sync.Once
	rtspPlayCount  atomic.Int32
	talkStartCount atomic.Int32

	wg sync.WaitGroup
}

func startFakeTPLinkCamera(t *testing.T) *fakeTPLinkCamera {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake camera: %v", err)
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	cam := &fakeTPLinkCamera{
		ln:           ln,
		port:         port,
		rtspPlayed:   make(chan struct{}),
		rtspTeardown: make(chan struct{}),
		talkStarted:  make(chan struct{}),
		talkTeardown: make(chan struct{}),
	}

	cam.wg.Add(1)
	go func() {
		defer cam.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			cam.wg.Add(1)
			go func(c net.Conn) {
				defer cam.wg.Done()
				defer c.Close()
				cam.serveConn(c)
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		cam.wg.Wait()
	})
	return cam
}

func (cam *fakeTPLinkCamera) serveConn(conn net.Conn) {
	br := bufio.NewReader(conn)
	bw := bufio.NewWriter(conn)

	// Peek first request line to distinguish RTSP vs MULTITRANS.
	firstLine, err := br.ReadString('\n')
	if err != nil {
		return
	}
	parts := strings.Fields(strings.TrimSpace(firstLine))
	if len(parts) < 3 {
		return
	}
	if parts[0] == "MULTITRANS" {
		cam.serveMultitrans(conn, br, bw, firstLine)
		return
	}
	cam.serveRTSP(conn, br, bw, firstLine)
}

func readRTSPRequest(br *bufio.Reader, preReadFirstLine string) (method, uri string, headers textproto.MIMEHeader, body []byte, err error) {
	line := preReadFirstLine
	if line == "" {
		line, err = br.ReadString('\n')
		if err != nil {
			return "", "", nil, nil, err
		}
	}
	parts := strings.Fields(strings.TrimSpace(line))
	if len(parts) < 3 {
		return "", "", nil, nil, fmt.Errorf("malformed request line %q", line)
	}
	method, uri = parts[0], parts[1]

	headers = make(textproto.MIMEHeader)
	for {
		hl, err := br.ReadString('\n')
		if err != nil {
			return "", "", nil, nil, err
		}
		hl = strings.TrimRight(hl, "\r\n")
		if hl == "" {
			break
		}
		k, v, ok := strings.Cut(hl, ":")
		if ok {
			headers.Add(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}

	if clStr := headers.Get("Content-Length"); clStr != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(clStr)); err == nil && n > 0 {
			body = make([]byte, n)
			if _, err := io.ReadFull(br, body); err != nil {
				return "", "", nil, nil, err
			}
		}
	}
	return method, uri, headers, body, nil
}

func (cam *fakeTPLinkCamera) serveRTSP(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, firstLine string) {
	// Probed TP-Link SDP fixture with Annex-B-prefixed sprop-*, PCMU/16000 on PT 0,
	// and malformed application/TP-LINK metadata track.
	rawVPS, _ := base64.StdEncoding.DecodeString("QAEMAf//IUAAAAMAkAAAAwAAAwCWJQJA")
	rawSPS, _ := base64.StdEncoding.DecodeString("QgEBIUAAAAMAkAAAAwAAAwCWoAPAgBDlnruRKFzUBAQEEAAAAwAQAAADAUCA")
	rawPPS, _ := base64.StdEncoding.DecodeString("RAHA88Dm2Q==")
	annexB := []byte{0x00, 0x00, 0x00, 0x01}
	spropVPS := base64.StdEncoding.EncodeToString(append(append([]byte(nil), annexB...), rawVPS...))
	spropSPS := base64.StdEncoding.EncodeToString(append(append([]byte(nil), annexB...), rawSPS...))
	spropPPS := base64.StdEncoding.EncodeToString(append(append([]byte(nil), annexB...), rawPPS...))

	sdpBody := strings.Join([]string{
		"v=0",
		"o=- 1 1 IN IP4 127.0.0.1",
		"s=TP-Link IPC",
		"t=0 0",
		"m=video 0 RTP/AVP 96",
		"a=rtpmap:96 H265/90000",
		fmt.Sprintf("a=fmtp:96 sprop-vps=%s; sprop-sps=%s; sprop-pps=%s", spropVPS, spropSPS, spropPPS),
		"a=control:track1",
		"m=audio 0 RTP/AVP 0",
		"a=rtpmap:0 PCMU/16000",
		"a=control:track2",
		"m=application/TP-LINK 0 RTP/AVP smart/1/90000",
		"a=control:track3",
		"",
	}, "\r\n")

	var writeMu sync.Mutex
	stopMedia := make(chan struct{})
	defer close(stopMedia)

	pre := firstLine
	for {
		method, uri, hdrs, _, err := readRTSPRequest(br, pre)
		pre = ""
		if err != nil {
			return
		}
		cseq := hdrs.Get("CSeq")

		switch method {
		case "DESCRIBE":
			if hdrs.Get("Authorization") == "" {
				writeMu.Lock()
				_, _ = fmt.Fprintf(bw, "RTSP/1.0 401 Unauthorized\r\nCSeq: %s\r\nWWW-Authenticate: Digest realm=\"TP-Link\", nonce=\"abc123\"\r\n\r\n", cseq)
				_ = bw.Flush()
				writeMu.Unlock()
				continue
			}
			writeMu.Lock()
			_, _ = fmt.Fprintf(bw,
				"RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Base: %s/\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
				cseq, strings.TrimSuffix(uri, "/"), len(sdpBody), sdpBody,
			)
			_ = bw.Flush()
			writeMu.Unlock()

		case "SETUP":
			chPair := "0-1"
			if strings.Contains(uri, "track2") {
				chPair = "2-3"
			}
			writeMu.Lock()
			_, _ = fmt.Fprintf(bw,
				"RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: 987654;timeout=60\r\nTransport: RTP/AVP/TCP;unicast;interleaved=%s\r\n\r\n",
				cseq, chPair,
			)
			_ = bw.Flush()
			writeMu.Unlock()

		case "PLAY":
			writeMu.Lock()
			_, _ = fmt.Fprintf(bw, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: 987654\r\n\r\n", cseq)
			_ = bw.Flush()
			writeMu.Unlock()

			cam.rtspPlayCount.Add(1)
			cam.playedOnce.Do(func() { close(cam.rtspPlayed) })

			// Stream interleaved H.265 IDR + PCMU/16000 RTP packets until TEARDOWN.
			go func() {
				var vSeq, aSeq uint16 = 1, 1
				var vTS, aTS uint32 = 9000, 320
				idrPayload := []byte{byte(h265.NALUTypeIDR_W_RADL << 1), 0x01, 0x11, 0x22, 0x33, 0x44}
				audioPayload := bytes.Repeat([]byte{0x7F}, 320) // 20 ms at 16 kHz -> 160 B at 8 kHz
				ticker := time.NewTicker(20 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-stopMedia:
						return
					case <-ticker.C:
						vPkt, _ := (&rtp.Packet{
							Header:  rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: vSeq, Timestamp: vTS, Marker: true, SSRC: 1},
							Payload: idrPayload,
						}).Marshal()
						aPkt, _ := (&rtp.Packet{
							Header:  rtp.Header{Version: 2, PayloadType: 0, SequenceNumber: aSeq, Timestamp: aTS, SSRC: 2},
							Payload: audioPayload,
						}).Marshal()
						vSeq++
						vTS += 3000
						aSeq++
						aTS += 320

						writeMu.Lock()
						writeInterleaved(bw, 0, vPkt)
						writeInterleaved(bw, 2, aPkt)
						err := bw.Flush()
						writeMu.Unlock()
						if err != nil {
							return
						}
					}
				}
			}()

		case "OPTIONS":
			writeMu.Lock()
			_, _ = fmt.Fprintf(bw, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: 987654\r\n\r\n", cseq)
			_ = bw.Flush()
			writeMu.Unlock()

		case "TEARDOWN":
			writeMu.Lock()
			_, _ = fmt.Fprintf(bw, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: 987654\r\n\r\n", cseq)
			_ = bw.Flush()
			writeMu.Unlock()
			cam.teardownOnce.Do(func() { close(cam.rtspTeardown) })
			return
		}
	}
}

func (cam *fakeTPLinkCamera) serveMultitrans(conn net.Conn, br *bufio.Reader, bw *bufio.Writer, firstLine string) {
	pre := firstLine
	for {
		// Handle both RTSP-framed MULTITRANS/TEARDOWN requests and `$` interleaved RTP frames.
		if pre == "" {
			b, err := br.Peek(1)
			if err != nil {
				return
			}
			if b[0] == '$' {
				var hdr [4]byte
				if _, err := io.ReadFull(br, hdr[:]); err != nil {
					return
				}
				n := int(binary.BigEndian.Uint16(hdr[2:4]))
				if _, err := io.CopyN(io.Discard, br, int64(n)); err != nil {
					return
				}
				continue
			}
		}

		method, _, hdrs, body, err := readRTSPRequest(br, pre)
		pre = ""
		if err != nil {
			return
		}
		cseq := hdrs.Get("CSeq")

		switch method {
		case "MULTITRANS":
			if hdrs.Get("Authorization") == "" && len(body) == 0 {
				_, _ = fmt.Fprintf(bw, "RTSP/1.0 401 Unauthorized\r\nCSeq: %s\r\nWWW-Authenticate: Digest realm=\"TP-Link\", nonce=\"mt123\"\r\n\r\n", cseq)
				_ = bw.Flush()
				continue
			}
			if len(body) == 0 {
				_, _ = fmt.Fprintf(bw, "RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", cseq)
				_ = bw.Flush()
				continue
			}
			if bytes.Contains(body, []byte(`"stop"`)) {
				_, _ = fmt.Fprintf(bw, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Length: 15\r\n\r\n{\"error_code\":0}", cseq)
				_ = bw.Flush()
				cam.talkStopOnce.Do(func() { close(cam.talkTeardown) })
				continue
			}
			_, _ = fmt.Fprintf(bw, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nX-Session-Id: 42\r\nContent-Length: 15\r\n\r\n{\"error_code\":0}", cseq)
			_ = bw.Flush()
			cam.talkStartCount.Add(1)
			cam.talkStartOnce.Do(func() { close(cam.talkStarted) })

		case "TEARDOWN":
			_, _ = fmt.Fprintf(bw, "RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", cseq)
			_ = bw.Flush()
			cam.talkStopOnce.Do(func() { close(cam.talkTeardown) })
			return
		}
	}
}

func writeInterleaved(bw *bufio.Writer, ch byte, pkt []byte) {
	var hdr [4]byte
	hdr[0] = '$'
	hdr[1] = ch
	binary.BigEndian.PutUint16(hdr[2:4], uint16(len(pkt)))
	_, _ = bw.Write(hdr[:])
	_, _ = bw.Write(pkt)
}

func TestCompiledBinaryEndToEndUDS(t *testing.T) {
	t.Parallel()

	const (
		loginSecret  = "LoginSecret!1234"
		cookieSecret = "0123456789abcdef0123456789abcdef"
		camSecret    = "CamSecret!5678"
	)

	bin := buildTestBinary(t)
	cam := startFakeTPLinkCamera(t)

	// Short temp dir containing spaces so the UDS socket stays within Linux's 108-byte sun_path limit.
	tmpDir, err := os.MkdirTemp("", "tplink rtc ")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	sockPath := filepath.Join(tmpDir, "tplink rtc.sock")
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	yamlCfg := fmt.Sprintf(`http:
  unix_listen: %q
  unix_mode: "0770"

auth:
  users:
    - username: "admin"
      password: %q
      permissions: ["live", "talk", "ptz", "playback"]
  cookie_secret: "raw:%s"
  cookie_secure: "auto"
  cookie_ttl: "24h"

webrtc:
  listen: ""
  ice_servers:
    - urls: ["stun:stun.cloudflare.com:3478"]

cameras:
  living_room:
    host: "127.0.0.1"
    rtsp_port: %d
    rtsp_path: "/stream1"
    user: "admin"
    password: %q
    idle_grace: "0s"
    talk:
      enabled: true
      port: %d
      sample_rate: 32
    ptz:
      enabled: true
      port: 2020
`, sockPath, loginSecret, cookieSecret, cam.port, camSecret, cam.port)

	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write config.yaml: %v", err)
	}

	var stderrBuf lockedBuffer
	cmd := exec.Command(bin, "-config", cfgPath, "-log-level", "info")
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start binary: %v", err)
	}
	var (
		procErr    error
		procExited = make(chan struct{})
	)
	go func() {
		procErr = cmd.Wait()
		close(procExited)
	}()
	t.Cleanup(func() {
		select {
		case <-procExited:
		default:
			_ = cmd.Process.Kill()
			<-procExited
		}
	})

	// Wait for UDS socket to appear (failing fast if process exits early).
	deadline := time.Now().Add(5 * time.Second)
	for {
		if info, err := os.Lstat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			if perm := info.Mode().Perm(); perm != 0o770 {
				t.Fatalf("UDS socket mode = %04o, want 0770", perm)
			}
			break
		}
		select {
		case <-procExited:
			t.Fatalf("binary exited prematurely: %v\nstderr:\n%s", procErr, stderrBuf.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for UDS socket %q\nstderr:\n%s", sockPath, stderrBuf.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	uClient := &http.Client{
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
	const host = "cam.local"

	// 1. Unauthenticated checks: manifest 200, API 401, HTML 303 -> login.
	rMan, err := uClient.Get("http://" + host + "/manifest.webmanifest")
	if err != nil {
		t.Fatalf("GET manifest: %v", err)
	}
	_ = rMan.Body.Close()
	if rMan.StatusCode != http.StatusOK || rMan.Header.Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("manifest status=%d ct=%q, want 200 application/manifest+json", rMan.StatusCode, rMan.Header.Get("Content-Type"))
	}

	rUnauthAPI, err := uClient.Get("http://" + host + "/api/streams")
	if err != nil {
		t.Fatalf("GET /api/streams unauth: %v", err)
	}
	_ = rUnauthAPI.Body.Close()
	if rUnauthAPI.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /api/streams status = %d, want 401", rUnauthAPI.StatusCode)
	}

	reqHTML, _ := http.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	reqHTML.Header.Set("Accept", "text/html")
	rHTML, err := uClient.Do(reqHTML)
	if err != nil {
		t.Fatalf("GET / unauth: %v", err)
	}
	_ = rHTML.Body.Close()
	if rHTML.StatusCode != http.StatusSeeOther || rHTML.Header.Get("Location") != "login" {
		t.Fatalf("unauth / status=%d loc=%q, want 303 login", rHTML.StatusCode, rHTML.Header.Get("Location"))
	}

	// 2. POST /login over UDS with X-Forwarded-Proto: https sets Secure HMAC cookie without password.
	form := url.Values{"username": {"admin"}, "password": {loginSecret}}
	reqLogin, _ := http.NewRequest(http.MethodPost, "http://"+host+"/login", strings.NewReader(form.Encode()))
	reqLogin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqLogin.Header.Set("Origin", "https://"+host)
	reqLogin.Header.Set("X-Forwarded-Proto", "https")
	rLogin, err := uClient.Do(reqLogin)
	if err != nil {
		t.Fatalf("POST /login: %v", err)
	}
	_ = rLogin.Body.Close()
	if rLogin.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /login status = %d, want 303", rLogin.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range rLogin.Cookies() {
		if c.Name == auth.CookieName {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || !cookie.Secure {
		t.Fatalf("expected HttpOnly+Secure cookie over UDS https, got %+v", cookie)
	}
	if strings.Contains(cookie.Value, loginSecret) {
		t.Fatal("cookie value must never contain plaintext password")
	}

	// 3. Authenticated GET /api/streams & GET /api/webrtc/ice.
	reqStreams, _ := http.NewRequest(http.MethodGet, "http://"+host+"/api/streams", nil)
	reqStreams.AddCookie(cookie)
	rStreams, err := uClient.Do(reqStreams)
	if err != nil {
		t.Fatalf("GET /api/streams: %v", err)
	}
	streamsBody, _ := io.ReadAll(rStreams.Body)
	_ = rStreams.Body.Close()
	if rStreams.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/streams status = %d", rStreams.StatusCode)
	}
	if bytes.Contains(streamsBody, []byte(camSecret)) || bytes.Contains(streamsBody, []byte("127.0.0.1")) {
		t.Fatalf("/api/streams leaked secret or host: %s", streamsBody)
	}
	var streamsParsed struct {
		AuthEnabled bool   `json:"auth_enabled"`
		Username    string `json:"username"`
		Permissions struct {
			Live     bool `json:"live"`
			Talk     bool `json:"talk"`
			PTZ      bool `json:"ptz"`
			Playback bool `json:"playback"`
		} `json:"permissions"`
		Cameras map[string]struct {
			PTZ      bool `json:"ptz"`
			Talk     bool `json:"talk"`
			Playback bool `json:"playback"`
		} `json:"cameras"`
	}
	if err := json.Unmarshal(streamsBody, &streamsParsed); err != nil {
		t.Fatalf("decode /api/streams: %v", err)
	}
	if !streamsParsed.AuthEnabled ||
		streamsParsed.Username != "admin" ||
		!streamsParsed.Permissions.Live ||
		!streamsParsed.Permissions.Talk ||
		!streamsParsed.Permissions.PTZ ||
		!streamsParsed.Permissions.Playback ||
		!streamsParsed.Cameras["living_room"].PTZ ||
		!streamsParsed.Cameras["living_room"].Talk ||
		!streamsParsed.Cameras["living_room"].Playback {
		t.Fatalf("unexpected /api/streams: %+v", streamsParsed)
	}

	reqICE, _ := http.NewRequest(http.MethodGet, "http://"+host+"/api/webrtc/ice", nil)
	reqICE.AddCookie(cookie)
	rICE, err := uClient.Do(reqICE)
	if err != nil {
		t.Fatalf("GET /api/webrtc/ice: %v", err)
	}
	iceBody, _ := io.ReadAll(rICE.Body)
	_ = rICE.Body.Close()
	if rICE.StatusCode != http.StatusOK || !bytes.Contains(iceBody, []byte("stun:stun.cloudflare.com:3478")) {
		t.Fatalf("unexpected /api/webrtc/ice: status=%d body=%s", rICE.StatusCode, iceBody)
	}

	// 4. WebSocket signaling over UDS: real WebRTC offer/answer + RTSP PLAY + MULTITRANS talk start!
	wsDialer := websocket.Dialer{
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	ws, _, err := wsDialer.Dial("ws://"+host+"/api/ws?src=living_room", http.Header{
		"Origin": {"https://" + host},
		"Cookie": {cookie.Name + "=" + cookie.Value},
	})
	if err != nil {
		t.Fatalf("dial WS over UDS: %v", err)
	}
	defer ws.Close()

	// Build real Pion client 3-transceiver offer (H265 + Opus downlink + Opus mic,
	// advertising PCMU too like browsers to verify server negotiates Opus only).
	m := &webrtc.MediaEngine{}
	_ = m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH265, ClockRate: 90000},
		PayloadType:        100,
	}, webrtc.RTPCodecTypeVideo)
	_ = m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000},
		PayloadType:        0,
	}, webrtc.RTPCodecTypeAudio)
	_ = m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"},
		PayloadType:        111,
	}, webrtc.RTPCodecTypeAudio)
	s := webrtc.SettingEngine{}
	s.SetDTLSInsecureSkipHelloVerify(true)
	clientAPI := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(s))
	pc, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client PC: %v", err)
	}
	defer pc.Close()
	_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	_, _ = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly})
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}

	if err := ws.WriteJSON(map[string]any{"type": "webrtc/offer", "sdp": offer.SDP}); err != nil {
		t.Fatalf("write offer: %v", err)
	}

	var gotAnswer, gotTalkStarted bool
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !gotAnswer || !gotTalkStarted {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("WS read: %v", err)
		}
		var msg map[string]any
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("unmarshal WS msg: %v", err)
		}
		switch msg["type"] {
		case "webrtc/answer":
			sdpStr, _ := msg["sdp"].(string)
			if !strings.Contains(sdpStr, "H265/90000") || !strings.Contains(sdpStr, "opus/48000") || strings.Contains(sdpStr, "PCMU/8000") {
				t.Fatalf("answer missing expected H265/Opus codecs or leaked PCMU: %s", sdpStr)
			}
			gotAnswer = true
		case "talk/state":
			if msg["active"] == true && msg["reason"] == "started" {
				gotTalkStarted = true
			} else {
				t.Fatalf("unexpected talk/state: %+v", msg)
			}
		}
	}

	// Verify real camera RTSP PLAY and MULTITRANS Start both ran!
	select {
	case <-cam.rtspPlayed:
	case <-time.After(3 * time.Second):
		t.Fatal("fake camera never received RTSP PLAY")
	}
	select {
	case <-cam.talkStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("fake camera never received MULTITRANS talk start")
	}

	// 5. Send SIGTERM to child process -> verify clean exit 0, TEARDOWNs, and UDS cleanup!
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}

	select {
	case <-procExited:
		if procErr != nil {
			t.Fatalf("expected clean exit 0 on SIGTERM, got %v\nstderr:\n%s", procErr, stderrBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("binary hung on SIGTERM\nstderr:\n%s", stderrBuf.String())
	}

	select {
	case <-cam.rtspTeardown:
	case <-time.After(2 * time.Second):
		t.Fatal("fake camera never received RTSP TEARDOWN on shutdown")
	}
	select {
	case <-cam.talkTeardown:
	case <-time.After(2 * time.Second):
		t.Fatal("fake camera never received MULTITRANS stop/TEARDOWN on shutdown")
	}

	if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("UDS socket %q was not removed on shutdown: err=%v", sockPath, err)
	}

	// 6. Verify stderr never leaked any secret!
	stderrStr := stderrBuf.String()
	for _, secret := range []string{loginSecret, cookieSecret, camSecret} {
		if strings.Contains(stderrStr, secret) {
			t.Fatalf("secret leaked in process stderr: %s", stderrStr)
		}
	}
}

func TestRecordingDirWiringAndShutdownCleanup(t *testing.T) {
	t.Parallel()

	t.Run("explicit_nonexistent_recording_dir_fails_startup_fast", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		sockPath := filepath.Join(tmpDir, "fail.sock")
		missingRecDir := filepath.Join(tmpDir, "does-not-exist", "nested")
		cfgPath := filepath.Join(tmpDir, "config.yaml")
		yamlCfg := fmt.Sprintf(`http:
  unix_listen: %q
  unix_mode: "0600"
webrtc:
  listen: ""
recording:
  dir: %q
  max_duration: "5m"
  file_ttl: "10m"
cameras:
  living_room:
    host: "127.0.0.1"
    rtsp_port: 554
    rtsp_path: "/stream1"
    user: "admin"
    password: "secret"
`, sockPath, missingRecDir)
		if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var stderrBuf lockedBuffer
		err := run(ctx, nil, []string{"-config", cfgPath}, io.Discard, &stderrBuf)
		if err == nil {
			t.Fatal("expected run() to fail fast when explicit recording.dir does not exist")
		}
		if !strings.Contains(err.Error(), "recorder:") {
			t.Fatalf("expected recorder error, got: %v", err)
		}
	})

	t.Run("startup_creates_rec_subdir_and_shutdown_cleans_only_rec_subdir", func(t *testing.T) {
		t.Parallel()
		tmpDir := t.TempDir()
		recBaseDir := filepath.Join(tmpDir, "recordings")
		if err := os.Mkdir(recBaseDir, 0o700); err != nil {
			t.Fatalf("mkdir recBaseDir: %v", err)
		}
		siblingFile := filepath.Join(recBaseDir, "keep-me.txt")
		if err := os.WriteFile(siblingFile, []byte("precious"), 0o600); err != nil {
			t.Fatalf("write sibling file: %v", err)
		}

		sockPath := filepath.Join(tmpDir, "app.sock")
		cfgPath := filepath.Join(tmpDir, "config.yaml")
		yamlCfg := fmt.Sprintf(`http:
  unix_listen: %q
  unix_mode: "0600"
webrtc:
  listen: ""
recording:
  dir: %q
  max_duration: "5m"
  file_ttl: "10m"
cameras:
  living_room:
    host: "127.0.0.1"
    rtsp_port: 554
    rtsp_path: "/stream1"
    user: "admin"
    password: "secret"
`, sockPath, recBaseDir)
		if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var stderrBuf lockedBuffer
		runDone := make(chan error, 1)
		go func() {
			runDone <- run(ctx, nil, []string{"-config", cfgPath, "-log-level", "info"}, io.Discard, &stderrBuf)
		}()

		// Wait until server is up (UDS socket exists) or run() exits early.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if info, err := os.Lstat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
				break
			}
			select {
			case err := <-runDone:
				t.Fatalf("run() exited prematurely: %v\nstderr:\n%s", err, stderrBuf.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for server startup\nstderr:\n%s", stderrBuf.String())
			}
			time.Sleep(15 * time.Millisecond)
		}

		// Verify a per-process tplink-rtc-rec-* subdir exists inside recBaseDir.
		entries, err := os.ReadDir(recBaseDir)
		if err != nil {
			t.Fatalf("ReadDir(recBaseDir): %v", err)
		}
		var recSubdir string
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), "tplink-rtc-rec-") {
				recSubdir = filepath.Join(recBaseDir, e.Name())
				break
			}
		}
		if recSubdir == "" {
			t.Fatalf("expected tplink-rtc-rec-* subdir inside %q, entries=%v", recBaseDir, entries)
		}

		// Trigger graceful shutdown.
		cancel()
		select {
		case err := <-runDone:
			if err != nil {
				t.Fatalf("run() shutdown error: %v\nstderr:\n%s", err, stderrBuf.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("run() hung during shutdown\nstderr:\n%s", stderrBuf.String())
		}

		// Verify per-process recSubdir was deleted and sibling file is intact.
		if _, err := os.Lstat(recSubdir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected recSubdir %q to be deleted on shutdown, err=%v", recSubdir, err)
		}
		gotSibling, err := os.ReadFile(siblingFile)
		if err != nil || string(gotSibling) != "precious" {
			t.Fatalf("sibling file damaged after shutdown: data=%q err=%v", gotSibling, err)
		}
	})
}
