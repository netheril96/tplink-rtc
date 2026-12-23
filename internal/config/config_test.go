package config

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestParseMinimalAndDefaults(t *testing.T) {
	t.Parallel()

	const input = `
http:
  listen: "127.0.0.1:8080"
cameras:
  living_room:
    host: "10.88.40.31"
    user: "admin"
    password: "camera-password"
`
	cfg, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse minimal config failed: %v", err)
	}

	if cfg.HTTP.Listen != "127.0.0.1:8080" {
		t.Errorf("HTTP.Listen = %q, want 127.0.0.1:8080", cfg.HTTP.Listen)
	}
	if cfg.HTTP.UnixListen != "" {
		t.Errorf("HTTP.UnixListen = %q, want empty", cfg.HTTP.UnixListen)
	}
	if cfg.HTTP.UnixMode != DefaultUnixMode {
		t.Errorf("HTTP.UnixMode = %v, want %v", cfg.HTTP.UnixMode, DefaultUnixMode)
	}
	if cfg.HTTP.AllowMissingWSOrigin {
		t.Error("HTTP.AllowMissingWSOrigin = true, want false")
	}
	if cfg.Auth != nil {
		t.Errorf("Auth = %+v, want nil when omitted", cfg.Auth)
	}
	if cfg.WebRTC.Listen != DefaultWebRTCListen {
		t.Errorf("WebRTC.Listen = %q, want %q", cfg.WebRTC.Listen, DefaultWebRTCListen)
	}
	wantICE := DefaultICEServers()
	if len(cfg.WebRTC.ICEServers) != len(wantICE) || len(cfg.WebRTC.ICEServers[0].URLs) != 2 {
		t.Fatalf("WebRTC.ICEServers = %+v, want %+v", cfg.WebRTC.ICEServers, wantICE)
	}
	for i, u := range wantICE[0].URLs {
		if cfg.WebRTC.ICEServers[0].URLs[i] != u {
			t.Errorf("WebRTC.ICEServers[0].URLs[%d] = %q, want %q", i, cfg.WebRTC.ICEServers[0].URLs[i], u)
		}
	}

	cam, ok := cfg.Cameras[CameraName("living_room")]
	if !ok {
		t.Fatalf("missing camera living_room in %+v", cfg.Cameras)
	}
	if cam.Host != "10.88.40.31" || cam.User != "admin" || cam.Password.Value() != "camera-password" {
		t.Errorf("unexpected camera credentials/host: host=%q user=%q passLen=%d", cam.Host, cam.User, cam.Password.Len())
	}
	if cam.RTSPPort != DefaultRTSPPort {
		t.Errorf("RTSPPort = %d, want %d", cam.RTSPPort, DefaultRTSPPort)
	}
	if cam.RTSPPath != DefaultRTSPPath {
		t.Errorf("RTSPPath = %q, want %q", cam.RTSPPath, DefaultRTSPPath)
	}
	if cam.IdleGrace != DefaultIdleGrace {
		t.Errorf("IdleGrace = %v, want %v", cam.IdleGrace, DefaultIdleGrace)
	}
	if !cam.Talk.Enabled {
		t.Error("Talk.Enabled = false, want default true")
	}
	if cam.Talk.Port != DefaultRTSPPort {
		t.Errorf("Talk.Port = %d, want %d", cam.Talk.Port, DefaultRTSPPort)
	}
	if cam.Talk.SampleRate != DefaultTalkSampleRate {
		t.Errorf("Talk.SampleRate = %d, want %d", cam.Talk.SampleRate, DefaultTalkSampleRate)
	}
	if cam.Talk.SampleRate.ChunkSize() != 500 {
		t.Errorf("Talk.SampleRate.ChunkSize() = %d, want 500", cam.Talk.SampleRate.ChunkSize())
	}
	if cam.Talk.SampleRate.TickInterval() != 31250*time.Microsecond {
		t.Errorf("Talk.SampleRate.TickInterval() = %v, want 31.25ms", cam.Talk.SampleRate.TickInterval())
	}
	if !cam.PTZ.Enabled {
		t.Error("PTZ.Enabled = false, want default true")
	}
	if cam.PTZ.Port != DefaultPTZPort {
		t.Errorf("PTZ.Port = %d, want %d", cam.PTZ.Port, DefaultPTZPort)
	}
	if cam.PTZ.Profile != "" {
		t.Errorf("PTZ.Profile = %q, want empty", cam.PTZ.Profile)
	}
}

func TestParseFullExplicitOverrides(t *testing.T) {
	t.Parallel()

	rawSecret := bytes.Repeat([]byte{0xab}, 32)
	hexSecret := "hex:" + hex.EncodeToString(rawSecret)

	input := fmt.Sprintf(`
http:
  unix_listen: "/tmp/path with spaces/tplink-rtc.sock"
  unix_mode: "0660"
  allowed_origins:
    - "https://cam.example.com"
    - "http://[::1]:8080"
  allow_missing_ws_origin: true

auth:
  username: "operator"
  password: "s3cr3t-password"
  cookie_secret: %q
  cookie_secure: "true"
  cookie_ttl: "24h"

webrtc:
  listen: ""
  ice_servers:
    - urls:
        - "stun:stun.example.com"
        - "stuns:stun.example.com:5349"
        - "turn:[2001:db8::1]:3478?transport=tcp"
        - "turns:turn.example.com:5349?transport=udp"
      username: "turnuser"
      credential: "turn-secret"

cameras:
  cam-ipv6:
    host: "2001:db8::31"
    rtsp_port: 1554
    rtsp_path: "/stream2"
    user: "admin"
    password: "cam-secret-value"
    idle_grace: "0s"
    talk:
      enabled: false
      sample_rate: 50
    ptz:
      enabled: false
      port: 8020
      profile: "profile_1"
`, hexSecret)

	cfg, err := Parse(strings.NewReader(input))
	if err != nil {
		t.Fatalf("Parse full config failed: %v", err)
	}

	if cfg.HTTP.Listen != "" || cfg.HTTP.UnixListen != "/tmp/path with spaces/tplink-rtc.sock" {
		t.Errorf("unexpected HTTP listeners: %+v", cfg.HTTP)
	}
	if cfg.HTTP.UnixMode != UnixMode(0o660) || cfg.HTTP.UnixMode.FileMode() != 0o660 || cfg.HTTP.UnixMode.String() != "0660" {
		t.Errorf("unexpected HTTP.UnixMode: %v", cfg.HTTP.UnixMode)
	}
	if !cfg.HTTP.AllowMissingWSOrigin {
		t.Error("expected AllowMissingWSOrigin=true")
	}
	if len(cfg.HTTP.AllowedOrigins) != 2 {
		t.Fatalf("AllowedOrigins len = %d, want 2", len(cfg.HTTP.AllowedOrigins))
	}

	if cfg.Auth == nil {
		t.Fatal("expected non-nil Auth")
	}
	if cfg.Auth.Username != "operator" || cfg.Auth.Password.Value() != "s3cr3t-password" {
		t.Error("unexpected auth credentials")
	}
	if !bytes.Equal(cfg.Auth.CookieSecret.Bytes(), rawSecret) {
		t.Error("cookie secret mismatch")
	}
	if cfg.Auth.CookieSecure != CookieSecureTrue {
		t.Errorf("CookieSecure = %q, want true", cfg.Auth.CookieSecure)
	}
	if cfg.Auth.CookieTTL != 24*time.Hour {
		t.Errorf("CookieTTL = %v, want 24h", cfg.Auth.CookieTTL)
	}

	if cfg.WebRTC.Listen != "" {
		t.Errorf("WebRTC.Listen = %q, want empty (mux disabled)", cfg.WebRTC.Listen)
	}
	if len(cfg.WebRTC.ICEServers) != 1 || cfg.WebRTC.ICEServers[0].Username != "turnuser" || cfg.WebRTC.ICEServers[0].Credential.Value() != "turn-secret" {
		t.Errorf("unexpected ICE servers: %+v", cfg.WebRTC.ICEServers)
	}

	cam := cfg.Cameras[CameraName("cam-ipv6")]
	if cam.RTSPPort != 1554 || cam.RTSPPath != "/stream2" || cam.IdleGrace != 0 {
		t.Errorf("unexpected camera overrides: port=%d path=%q idle=%v", cam.RTSPPort, cam.RTSPPath, cam.IdleGrace)
	}
	if cam.Talk.Enabled {
		t.Error("expected Talk.Enabled=false")
	}
	if cam.Talk.Port != 1554 {
		t.Errorf("Talk.Port = %d, want inherited rtsp_port 1554", cam.Talk.Port)
	}
	if cam.Talk.SampleRate != 50 || cam.Talk.SampleRate.ChunkSize() != 320 || cam.Talk.SampleRate.TickInterval() != 20*time.Millisecond {
		t.Errorf("unexpected Talk.SampleRate: %d", cam.Talk.SampleRate)
	}
	if cam.PTZ.Enabled || cam.PTZ.Port != 8020 || cam.PTZ.Profile != "profile_1" {
		t.Errorf("unexpected PTZ overrides: %+v", cam.PTZ)
	}
}

func TestConfigExampleFileLoadsCleanly(t *testing.T) {
	t.Parallel()

	examplePath := filepath.Join("..", "..", "config.example.yaml")
	cfg, err := LoadFile(examplePath)
	if err != nil {
		t.Fatalf("LoadFile(%q) failed: %v", examplePath, err)
	}
	if cfg.Auth == nil || cfg.Auth.CookieSecret.Len() != MinCookieSecretLen {
		t.Fatalf("expected generated 32-byte cookie secret for config.example.yaml")
	}
	if _, ok := cfg.Cameras[CameraName("living_room")]; !ok {
		t.Fatal("expected living_room camera in config.example.yaml")
	}
}

func TestParseAuthCookieSecretEncodingsAndCSPRNG(t *testing.T) {
	t.Parallel()

	secret32 := bytes.Repeat([]byte{0x5a}, 32)

	t.Run("empty auth block disables auth", func(t *testing.T) {
		t.Parallel()
		const y = `
http:
  listen: ":8080"
auth: {}
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`
		cfg, err := Parse(strings.NewReader(y))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if cfg.Auth != nil {
			t.Fatalf("expected Auth == nil for empty auth block, got %+v", cfg.Auth)
		}
	})

	t.Run("ephemeral CSPRNG secret when empty", func(t *testing.T) {
		t.Parallel()
		const y = `
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "pw"
  cookie_secret: ""
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`
		cfg1, err := Parse(strings.NewReader(y))
		if err != nil {
			t.Fatalf("Parse 1 failed: %v", err)
		}
		cfg2, err := Parse(strings.NewReader(y))
		if err != nil {
			t.Fatalf("Parse 2 failed: %v", err)
		}
		if cfg1.Auth.CookieSecret.Len() != 32 || cfg2.Auth.CookieSecret.Len() != 32 {
			t.Fatalf("expected 32-byte generated secrets")
		}
		if cfg1.Auth.CookieSecret.Equal(cfg2.Auth.CookieSecret) {
			t.Fatal("expected distinct CSPRNG secrets across calls")
		}
		if cfg1.Auth.CookieTTL != DefaultCookieTTL || cfg1.Auth.CookieSecure != CookieSecureAuto {
			t.Fatalf("unexpected auth defaults: ttl=%v secure=%q", cfg1.Auth.CookieTTL, cfg1.Auth.CookieSecure)
		}
	})

	t.Run("CSPRNG failure propagates error", func(t *testing.T) {
		t.Parallel()
		const y = `
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "pw"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`
		_, err := parseWithRand(strings.NewReader(y), failingReader{err: errors.New("entropy exhausted")})
		if err == nil {
			t.Fatal("expected error when CSPRNG fails")
		}
	})

	encodings := []struct {
		name   string
		prefix string
		want   []byte
	}{
		{name: "hex", prefix: "hex:" + hex.EncodeToString(secret32), want: secret32},
		{name: "base64 std padded", prefix: "base64:" + base64.StdEncoding.EncodeToString(secret32), want: secret32},
		{name: "base64 std raw", prefix: "base64:" + base64.RawStdEncoding.EncodeToString(secret32), want: secret32},
		{name: "base64 url padded", prefix: "base64:" + base64.URLEncoding.EncodeToString([]byte("0123456789abcdef\xfb\xff\xfe\xfd0123456789ab")), want: []byte("0123456789abcdef\xfb\xff\xfe\xfd0123456789ab")},
		{name: "base64 url raw", prefix: "base64:" + base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef\xfb\xff\xfe\xfd0123456789ab")), want: []byte("0123456789abcdef\xfb\xff\xfe\xfd0123456789ab")},
		{name: "raw 32 bytes", prefix: "raw:" + strings.Repeat("k", 32), want: []byte(strings.Repeat("k", 32))},
	}

	for _, tc := range encodings {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			y := fmt.Sprintf(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "pw"
  cookie_secret: %q
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`, tc.prefix)
			cfg, err := Parse(strings.NewReader(y))
			if err != nil {
				t.Fatalf("Parse(%s) failed: %v", tc.name, err)
			}
			if !bytes.Equal(cfg.Auth.CookieSecret.Bytes(), tc.want) {
				t.Fatalf("decoded secret mismatch")
			}
		})
	}
}

func TestSecretRedaction(t *testing.T) {
	t.Parallel()

	const (
		authPass     = "SUPER-SECRET-AUTH-PASSWORD-12345"
		camPass      = "SUPER-SECRET-CAM-PASSWORD-67890"
		turnCred     = "SUPER-SECRET-TURN-CREDENTIAL-XYZ"
		cookieRaw    = "SUPER-SECRET-COOKIE-KEY-32-BYTES!"
		cookieSecret = "raw:" + cookieRaw
	)

	y := fmt.Sprintf(`
http:
  listen: "127.0.0.1:8080"
auth:
  username: "admin"
  password: %q
  cookie_secret: %q
webrtc:
  ice_servers:
    - urls: ["turn:turn.example.com:3478"]
      username: "u"
      credential: %q
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: %q
`, authPass, cookieSecret, turnCred, camPass)

	cfg, err := Parse(strings.NewReader(y))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	// Ensure defensive copy on SecretBytes.Bytes() and zero/empty helpers.
	b := cfg.Auth.CookieSecret.Bytes()
	b[0] ^= 0xff
	if bytes.Equal(b, cfg.Auth.CookieSecret.Bytes()) {
		t.Fatal("mutating returned SecretBytes.Bytes() mutated internal bytes")
	}
	if cfg.Auth.CookieSecret.IsZero() || !NewSecretBytes(nil).IsZero() {
		t.Fatal("unexpected SecretBytes.IsZero() result")
	}
	if !cfg.Auth.CookieSecret.Equal(NewSecretBytes([]byte(cookieRaw))) {
		t.Fatal("expected SecretBytes.Equal to return true for matching bytes")
	}
	if cfg.Auth.Password.IsEmpty() || !NewSecretString("").IsEmpty() {
		t.Fatal("unexpected SecretString.IsEmpty() result")
	}

	var jsonLogBuf, textLogBuf, fullJSONLogBuf, fullTextLogBuf bytes.Buffer
	slog.New(slog.NewJSONHandler(&jsonLogBuf, nil)).Info("loaded config",
		"auth_pass", cfg.Auth.Password,
		"cookie_secret", cfg.Auth.CookieSecret,
		"cam_pass", cfg.Cameras["cam1"].Password,
		"turn_cred", cfg.WebRTC.ICEServers[0].Credential,
	)
	slog.New(slog.NewTextHandler(&textLogBuf, nil)).Info("loaded config",
		"auth_pass", cfg.Auth.Password,
		"cookie_secret", cfg.Auth.CookieSecret,
		"cam_pass", cfg.Cameras["cam1"].Password,
		"turn_cred", cfg.WebRTC.ICEServers[0].Credential,
	)
	slog.New(slog.NewJSONHandler(&fullJSONLogBuf, nil)).Info("loaded full config", "config", cfg)
	slog.New(slog.NewTextHandler(&fullTextLogBuf, nil)).Info("loaded full config", "config", cfg)

	jsonBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal(cfg) failed: %v", err)
	}
	yamlBytes, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("yaml.Marshal(cfg) failed: %v", err)
	}

	outputs := map[string]string{
		"fmt %v":           fmt.Sprintf("%v", cfg),
		"fmt %+v":          fmt.Sprintf("%+v", cfg),
		"fmt %#v":          fmt.Sprintf("%#v", cfg),
		"json.Marshal":     string(jsonBytes),
		"yaml.Marshal":     string(yamlBytes),
		"slog JSON fields": jsonLogBuf.String(),
		"slog Text fields": textLogBuf.String(),
		"slog JSON full":   fullJSONLogBuf.String(),
		"slog Text full":   fullTextLogBuf.String(),
	}

	secrets := []string{authPass, camPass, turnCred, cookieRaw}
	for label, out := range outputs {
		for _, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("%s leaked secret %q in output:\n%s", label, secret, out)
			}
		}
		if !strings.Contains(out, redactedPlaceholder) {
			t.Errorf("%s did not contain %q placeholder:\n%s", label, redactedPlaceholder, out)
		}
	}
}

func TestParseValidEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("explicit empty ice_servers disables STUN", func(t *testing.T) {
		t.Parallel()
		const y = `
http:
  listen: ":8080"
webrtc:
  ice_servers: []
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`
		cfg, err := Parse(strings.NewReader(y))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}
		if len(cfg.WebRTC.ICEServers) != 0 {
			t.Fatalf("expected 0 ICE servers, got %+v", cfg.WebRTC.ICEServers)
		}
	})

	t.Run("CRLF line endings and UTF-8 BOM", func(t *testing.T) {
		t.Parallel()
		y := "\xef\xbb\xbfhttp:\r\n  listen: \":8080\"\r\ncameras:\r\n  cam_1:\r\n    host: \"10.0.0.1\"\r\n    user: \"admin\"\r\n    password: \"pw\"\r\n"
		cfg, err := Parse(strings.NewReader(y))
		if err != nil {
			t.Fatalf("Parse CRLF+BOM failed: %v", err)
		}
		if _, ok := cfg.Cameras[CameraName("cam_1")]; !ok {
			t.Fatal("missing cam_1")
		}
	})

	t.Run("boundary unix_mode 0001 and 0777 and sample_rate 16 and 1000", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			mode string
			want UnixMode
			sr   int
		}{
			{mode: "0001", want: 0o001, sr: 16},
			{mode: "0777", want: 0o777, sr: 1000},
			{mode: "700", want: 0o700, sr: 100},
		} {
			y := fmt.Sprintf(`
http:
  unix_listen: "/tmp/test.sock"
  unix_mode: %q
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    rtsp_port: 1
    talk:
      port: 65535
      sample_rate: %d
    ptz:
      port: 65535
`, tc.mode, tc.sr)
			cfg, err := Parse(strings.NewReader(y))
			if err != nil {
				t.Fatalf("Parse(mode=%s, sr=%d) failed: %v", tc.mode, tc.sr, err)
			}
			if cfg.HTTP.UnixMode != tc.want {
				t.Errorf("UnixMode = %v, want %v", cfg.HTTP.UnixMode, tc.want)
			}
			if int(cfg.Cameras["cam1"].Talk.SampleRate) != tc.sr {
				t.Errorf("SampleRate = %d, want %d", cfg.Cameras["cam1"].Talk.SampleRate, tc.sr)
			}
		}
	})

	t.Run("unicode camera name", func(t *testing.T) {
		t.Parallel()
		const y = `
http:
  listen: ":8080"
cameras:
  客厅摄像头:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`
		cfg, err := Parse(strings.NewReader(y))
		if err != nil {
			t.Fatalf("Parse unicode camera name failed: %v", err)
		}
		if _, ok := cfg.Cameras[CameraName("客厅摄像头")]; !ok {
			t.Fatal("missing unicode camera")
		}
	})

	t.Run("cookie_secure false and auto", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []CookieSecureMode{CookieSecureFalse, CookieSecureAuto, CookieSecureTrue} {
			y := fmt.Sprintf(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "pw"
  cookie_secure: %q
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`, string(mode))
			cfg, err := Parse(strings.NewReader(y))
			if err != nil {
				t.Fatalf("Parse(cookie_secure=%q) failed: %v", mode, err)
			}
			if cfg.Auth.CookieSecure != mode {
				t.Errorf("CookieSecure = %q, want %q", cfg.Auth.CookieSecure, mode)
			}
		}
	})
}

func TestParseInvalidConfigs(t *testing.T) {
	t.Parallel()

	base := func(extra string) string {
		return extra
	}

	tests := []struct {
		name  string
		input string
	}{
		{name: "empty input", input: ""},
		{name: "comments only", input: "# just a comment\n"},
		{name: "invalid UTF-8", input: "http:\n  listen: \":8080\"\n# \xff\xfe\n"},
		{
			name: "unknown top-level YAML field",
			input: base(`
http:
  listen: ":8080"
unknown_top: true
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "unknown nested camera field",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    extra_flag: 1
`),
		},
		{
			name: "trailing second YAML document",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
---
extra: true
`),
		},
		{
			name: "trailing garbage",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
---
:::not-yaml
`),
		},
		{
			name: "duplicate camera key",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
  cam1:
    host: "10.0.0.2"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "no HTTP listeners configured",
			input: base(`
http: {}
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "invalid http.listen missing port",
			input: base(`
http:
  listen: "127.0.0.1"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "invalid http.listen port 0",
			input: base(`
http:
  listen: "127.0.0.1:0"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "invalid http.listen port 65536",
			input: base(`
http:
  listen: ":65536"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "invalid http.listen service name port",
			input: base(`
http:
  listen: "127.0.0.1:http"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "whitespace-only unix_listen",
			input: base(`
http:
  unix_listen: "   "
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "control char in unix_listen",
			input: base(`
http:
  unix_listen: "/tmp/a\nb.sock"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "unix_mode zero",
			input: base(`
http:
  unix_listen: "/tmp/a.sock"
  unix_mode: "0000"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "unix_mode empty string",
			input: base(`
http:
  unix_listen: "/tmp/a.sock"
  unix_mode: ""
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "unix_mode non-octal digit",
			input: base(`
http:
  unix_listen: "/tmp/a.sock"
  unix_mode: "0888"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "unix_mode above 0777",
			input: base(`
http:
  unix_listen: "/tmp/a.sock"
  unix_mode: "1000"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "unix_mode negative",
			input: base(`
http:
  unix_listen: "/tmp/a.sock"
  unix_mode: "-0770"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins with trailing slash",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://cam.example.com/"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins with path",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://cam.example.com/app"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins with query",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://cam.example.com?a=1"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins with fragment",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://cam.example.com#top"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins with empty port",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://cam.example.com:"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins with ws scheme",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["ws://cam.example.com"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins with userinfo",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://user:pass@cam.example.com"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "partial auth only username",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "partial auth only password",
			input: base(`
http:
  listen: ":8080"
auth:
  password: "secret"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "partial auth only cookie_ttl without credentials",
			input: base(`
http:
  listen: ":8080"
auth:
  cookie_ttl: "1h"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth username with colon",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "ad:min"
  password: "secret"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_ttl zero",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_ttl: "0s"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_ttl negative",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_ttl: "-1h"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_secure invalid enum",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_secure: "always"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_secret unprefixed hex trap",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_secret: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_secret hex too short (31 bytes)",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_secret: "hex:0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_secret invalid hex",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_secret: "hex:zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_secret raw too short",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_secret: "raw:short-secret"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_secret invalid base64",
			input: base(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_secret: "base64:not!valid!base64!"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth cookie_secret base64 too short (31 bytes)",
			input: fmt.Sprintf(`
http:
  listen: ":8080"
auth:
  username: "admin"
  password: "secret"
  cookie_secret: "base64:%s"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, 31))),
		},
		{
			name: "webrtc.ice_servers invalid IPv6 literal",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:[not-an-ip]"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers non-numeric port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:stun.example.com:abc"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera ptz.profile with control char",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    ptz:
      profile: "prof\n1"
`),
		},
		{
			name: "auth explicit empty username and password fails closed",
			input: base(`
http:
  listen: ":8080"
auth:
  username: ""
  password: ""
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "auth explicit empty username only fails closed",
			input: base(`
http:
  listen: ":8080"
auth:
  username: ""
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers invalid bracketed host with port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:[not-an-ip]:3478"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers bracketed IPv4 with port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:[127.0.0.1]:3478"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers IPv6 zone ID with port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:[fe80::1%eth0]:3478"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers IPv6 zone ID without port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:[fe80::1%eth0]"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers at-sign in host with port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:user@host:3478"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers at-sign in host without port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["turn:user@host"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers backslash in host",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:host\\evil:3478"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers turn empty query",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["turn:turn.example.com:3478?"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers turn empty ampersand query segments",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["turn:turn.example.com:3478?&&"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers turn trailing ampersand",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["turn:turn.example.com:3478?transport=tcp&"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers turn duplicate transport param",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["turn:turn.example.com:3478?transport=tcp&transport=udp"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers turn extra query param",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["turn:turn.example.com:3478?transport=tcp&foo=bar"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera host with at-sign",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "user@10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera host with backslash",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1\\evil"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera host IPv6 with zone ID",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "fe80::1%eth0"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "http.listen empty bracketed host",
			input: base(`
http:
  listen: "[]:8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "http.listen invalid bracketed host",
			input: base(`
http:
  listen: "[not-an-ip]:8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "http.listen bracketed IPv4",
			input: base(`
http:
  listen: "[127.0.0.1]:8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "http.listen at-sign in host",
			input: base(`
http:
  listen: "user@127.0.0.1:8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.listen backslash in host",
			input: base(`
http:
  listen: ":8080"
webrtc:
  listen: "host\\bad:8555"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins invalid bracketed host",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://[not-an-ip]:8443"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins bracketed IPv4",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://[127.0.0.1]:8443"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins IPv6 zone ID",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://[fe80::1%eth0]:8443"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "allowed_origins backslash in host",
			input: base(`
http:
  listen: ":8080"
  allowed_origins: ["https://cam\\evil.example.com"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.listen invalid port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  listen: ":0"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.listen missing port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  listen: "8555"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers empty urls",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: []
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers wrong scheme",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["http://stun.example.com:3478"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers double slash",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun://stun.example.com:3478"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers empty host",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers invalid port",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:stun.example.com:70000"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers stun with query",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["stun:stun.example.com:3478?transport=tcp"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "webrtc.ice_servers turn with invalid transport",
			input: base(`
http:
  listen: ":8080"
webrtc:
  ice_servers:
    - urls: ["turn:turn.example.com:3478?transport=sctp"]
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "empty cameras map",
			input: base(`
http:
  listen: ":8080"
cameras: {}
`),
		},
		{
			name: "missing cameras section",
			input: base(`
http:
  listen: ":8080"
`),
		},
		{
			name: "null camera entry",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
`),
		},
		{
			name: "camera name empty",
			input: base(`
http:
  listen: ":8080"
cameras:
  "":
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera name with space",
			input: base(`
http:
  listen: ":8080"
cameras:
  "living room":
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera name path traversal",
			input: base(`
http:
  listen: ":8080"
cameras:
  "../etc":
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera name with slash",
			input: base(`
http:
  listen: ":8080"
cameras:
  "a/b":
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera name with backslash",
			input: base(`
http:
  listen: ":8080"
cameras:
  "a\\b":
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera name dot",
			input: base(`
http:
  listen: ":8080"
cameras:
  ".":
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera name too long",
			input: fmt.Sprintf(`
http:
  listen: ":8080"
cameras:
  %s:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`, strings.Repeat("a", MaxCameraNameLen+1)),
		},
		{
			name: "camera missing host",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera host with port",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1:554"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera host with URL scheme",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "rtsp://10.0.0.1"
    user: "admin"
    password: "pw"
`),
		},
		{
			name: "camera missing user",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    password: "pw"
`),
		},
		{
			name: "camera missing password",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
`),
		},
		{
			name: "camera rtsp_port zero",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    rtsp_port: 0
`),
		},
		{
			name: "camera rtsp_port 65536",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    rtsp_port: 65536
`),
		},
		{
			name: "camera rtsp_path missing leading slash",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    rtsp_path: "stream1"
`),
		},
		{
			name: "camera rtsp_path empty",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    rtsp_path: ""
`),
		},
		{
			name: "camera rtsp_path with space",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    rtsp_path: "/stream 1"
`),
		},
		{
			name: "camera idle_grace negative",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    idle_grace: "-1s"
`),
		},
		{
			name: "camera idle_grace malformed",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    idle_grace: "forever"
`),
		},
		{
			name: "camera talk.port invalid even when talk disabled",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    talk:
      enabled: false
      port: 70000
`),
		},
		{
			name: "camera talk.sample_rate 0",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    talk:
      sample_rate: 0
`),
		},
		{
			name: "camera talk.sample_rate 10 (below min 16)",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    talk:
      sample_rate: 10
`),
		},
		{
			name: "camera talk.sample_rate 30 (does not divide 16000)",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    talk:
      sample_rate: 30
`),
		},
		{
			name: "camera talk.sample_rate 48 (does not divide 16000)",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    talk:
      sample_rate: 48
`),
		},
		{
			name: "camera talk.sample_rate 16000 (above max 1000)",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    talk:
      sample_rate: 16000
`),
		},
		{
			name: "camera ptz.port invalid",
			input: base(`
http:
  listen: ":8080"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
    ptz:
      port: 0
`),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := Parse(strings.NewReader(tc.input))
			if err == nil {
				t.Fatalf("Parse(%s) unexpectedly succeeded: %+v", tc.name, got)
			}
		})
	}
}

func TestParseOversizedConfig(t *testing.T) {
	t.Parallel()

	oversized := bytes.NewReader(bytes.Repeat([]byte("a"), maxConfigBytes+1))
	if _, err := Parse(oversized); err == nil {
		t.Fatal("expected error for oversized config")
	}
}

func TestLoadFileErrorsAndSpacesInPath(t *testing.T) {
	t.Parallel()

	t.Run("missing file returns error", func(t *testing.T) {
		t.Parallel()
		_, err := LoadFile(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
		if err == nil {
			t.Fatal("expected error for missing file")
		}
	})

	t.Run("directory with spaces", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "dir with spaces")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll failed: %v", err)
		}
		path := filepath.Join(dir, "my config.yaml")
		const content = `
http:
  listen: "127.0.0.1:8080"
cameras:
  front:
    host: "10.0.0.10"
    user: "admin"
    password: "pw"
`
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
		cfg, err := LoadFile(path)
		if err != nil {
			t.Fatalf("LoadFile(%q) failed: %v", path, err)
		}
		if _, ok := cfg.Cameras[CameraName("front")]; !ok {
			t.Fatal("missing camera front")
		}
	})
}

type failingReader struct {
	err error
}

func (f failingReader) Read([]byte) (int, error) {
	return 0, f.err
}

var _ io.Reader = failingReader{}

func TestCameraDefaultsInheritanceOverrideAndFailFast(t *testing.T) {
	t.Parallel()

	t.Run("multiple cameras inherit shared credentials and allow per-camera overrides", func(t *testing.T) {
		t.Parallel()
		const input = `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "shared-user"
  password: "shared-password"
cameras:
  living_room:
    host: "10.88.40.31"
  kitchen:
    host: "10.88.40.32"
    user: "kitchen-user"
  porch:
    host: "10.88.40.33"
    password: "porch-password"
  garage:
    host: "10.88.40.34"
    user: "garage-user"
    password: "garage-password"
`
		cfg, err := Parse(strings.NewReader(input))
		if err != nil {
			t.Fatalf("Parse failed: %v", err)
		}

		want := map[CameraName]struct{ user, pass string }{
			"living_room": {"shared-user", "shared-password"},
			"kitchen":     {"kitchen-user", "shared-password"},
			"porch":       {"shared-user", "porch-password"},
			"garage":      {"garage-user", "garage-password"},
		}
		for name, exp := range want {
			cam, ok := cfg.Cameras[name]
			if !ok {
				t.Fatalf("missing camera %q", name)
			}
			if cam.User != exp.user || cam.Password.Value() != exp.pass {
				t.Fatalf("camera %q creds = (%q, %q), want (%q, %q)", name, cam.User, cam.Password.Value(), exp.user, exp.pass)
			}
		}

		// Inherited shared password must remain redacted in formatted/JSON output.
		if strings.Contains(fmt.Sprintf("%+v", cfg), "shared-password") {
			t.Fatal("shared camera password leaked in formatted Config")
		}
	})

	t.Run("partial camera_defaults with only user or only password", func(t *testing.T) {
		t.Parallel()
		const userOnly = `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "admin"
cameras:
  cam1:
    host: "10.0.0.1"
    password: "pw1"
`
		cfg, err := Parse(strings.NewReader(userOnly))
		if err != nil {
			t.Fatalf("user-only camera_defaults failed: %v", err)
		}
		if got := cfg.Cameras["cam1"]; got.User != "admin" || got.Password.Value() != "pw1" {
			t.Fatalf("unexpected cam1 creds: %q / %q", got.User, got.Password.Value())
		}

		const passOnly = `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  password: "shared-pw"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
`
		cfg2, err := Parse(strings.NewReader(passOnly))
		if err != nil {
			t.Fatalf("password-only camera_defaults failed: %v", err)
		}
		if got := cfg2.Cameras["cam1"]; got.User != "admin" || got.Password.Value() != "shared-pw" {
			t.Fatalf("unexpected cam1 creds: %q / %q", got.User, got.Password.Value())
		}
	})

	failCases := []struct {
		name  string
		input string
	}{
		{
			name: "camera_defaults explicit empty user",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: ""
  password: "pw"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
`,
		},
		{
			name: "camera_defaults explicit empty password",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "admin"
  password: ""
cameras:
  cam1:
    host: "10.0.0.1"
    password: "pw"
`,
		},
		{
			name: "camera_defaults control char in user even when overridden",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "bad\nuser"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`,
		},
		{
			name: "camera_defaults control char in password even when overridden",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  password: "bad\x00pw"
cameras:
  cam1:
    host: "10.0.0.1"
    user: "admin"
    password: "pw"
`,
		},
		{
			name: "camera explicit empty user does not silently inherit default",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "admin"
  password: "pw"
cameras:
  cam1:
    host: "10.0.0.1"
    user: ""
`,
		},
		{
			name: "camera explicit empty password does not silently inherit default",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "admin"
  password: "pw"
cameras:
  cam1:
    host: "10.0.0.1"
    password: ""
`,
		},
		{
			name: "camera omits password when defaults only sets user",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "admin"
cameras:
  cam1:
    host: "10.0.0.1"
`,
		},
		{
			name: "unknown key inside camera_defaults rejected",
			input: `
http:
  listen: "127.0.0.1:8080"
camera_defaults:
  user: "admin"
  password: "pw"
  extra: true
cameras:
  cam1:
    host: "10.0.0.1"
`,
		},
	}

	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(strings.NewReader(tc.input)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
