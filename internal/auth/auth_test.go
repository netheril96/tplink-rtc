package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) NewTimer(time.Duration) clock.Timer   { panic("unused in auth tests") }
func (c *fakeClock) NewTicker(time.Duration) clock.Ticker { panic("unused in auth tests") }

func testAuthConfig(t *testing.T, secure config.CookieSecureMode, ttl time.Duration) *config.AuthConfig {
	t.Helper()
	return &config.AuthConfig{
		Username:     "admin",
		Password:     config.NewSecretString("super-secret-pass-98765"),
		CookieSecret: config.NewSecretBytes(bytes.Repeat([]byte{0x42}, 32)),
		CookieSecure: secure,
		CookieTTL:    ttl,
	}
}

func newTestGuard(t *testing.T, authCfg *config.AuthConfig, httpCfg config.HTTPConfig, clk clock.Clock, opts ...Option) *Guard {
	t.Helper()
	g, err := New(authCfg, httpCfg, clk, opts...)
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	return g
}

func postLoginForm(t *testing.T, g *Guard, host, remoteAddr string, form url.Values, modify func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://"+host+"/login", strings.NewReader(form.Encode()))
	req.Host = host
	req.RemoteAddr = remoteAddr
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://"+host)
	if modify != nil {
		modify(req)
	}
	rr := httptest.NewRecorder()
	g.HandleLogin(rr, req)
	return rr
}

func findAuthCookie(t *testing.T, rr *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rr.Result().Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	return nil
}

func TestDisabledAuthPassthroughAnd404(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	g := newTestGuard(t, nil, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

	if g.Enabled() {
		t.Fatal("expected Enabled() == false when authCfg == nil")
	}

	called := false
	handler := g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil))
	if !called || rr.Code != http.StatusOK {
		t.Fatalf("expected passthrough 200, got called=%v code=%d", called, rr.Code)
	}

	for _, tc := range []struct {
		method string
		path   string
		fn     http.HandlerFunc
	}{
		{http.MethodGet, "/login", g.HandleLogin},
		{http.MethodPost, "/login", g.HandleLogin},
		{http.MethodPost, "/logout", g.HandleLogout},
	} {
		rr := httptest.NewRecorder()
		tc.fn(rr, httptest.NewRequest(tc.method, "http://127.0.0.1:8080"+tc.path, nil))
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s %s with auth disabled = %d, want 404", tc.method, tc.path, rr.Code)
		}
	}
}

func TestLoginLogoutFlowAndValidation(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	cfg := testAuthConfig(t, config.CookieSecureFalse, 24*time.Hour)
	g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

	t.Run("GET /login renders form with no-store and sanitized next", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/login?next=stream.html%3Fsrc%3Dcam1", nil)
		rr := httptest.NewRecorder()
		g.HandleLogin(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("GET /login status = %d, want 200", rr.Code)
		}
		if got := rr.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if !strings.Contains(rr.Body.String(), `value="stream.html?src=cam1"`) {
			t.Errorf("login page missing sanitized next input:\n%s", rr.Body.String())
		}
	})

	t.Run("GET /login sanitizes malicious next", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/login?next=https://evil.example", nil)
		rr := httptest.NewRecorder()
		g.HandleLogin(rr, req)

		if strings.Contains(rr.Body.String(), "evil.example") {
			t.Errorf("malicious next leaked into login HTML:\n%s", rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), `value="./"`) {
			t.Errorf("expected fallback ./ in login HTML:\n%s", rr.Body.String())
		}
	})

	t.Run("POST /login rejects wrong content type with 415", func(t *testing.T) {
		rr := postLoginForm(t, g, "127.0.0.1:8080", "192.0.2.10:1234", url.Values{
			"username": {"admin"},
			"password": {cfg.Password.Value()},
		}, func(r *http.Request) {
			r.Header.Set("Content-Type", "application/json")
		})
		if rr.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("status = %d, want 415", rr.Code)
		}
	})

	t.Run("POST /login enforces 4 KiB body limit", func(t *testing.T) {
		// Exactly 4096 bytes should NOT trigger 413.
		prefix := "username=admin&password="
		exactBody := prefix + strings.Repeat("x", maxLoginBodyBytes-len(prefix))
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/login", strings.NewReader(exactBody))
		req.Host = "127.0.0.1:8080"
		req.RemoteAddr = "192.0.2.11:1234"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		rr := httptest.NewRecorder()
		g.HandleLogin(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("exact 4096-byte body status = %d, want 401 (not 413)", rr.Code)
		}

		// 4097 bytes MUST return 413.
		overBody := exactBody + "y"
		req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/login", strings.NewReader(overBody))
		req2.Host = "127.0.0.1:8080"
		req2.RemoteAddr = "192.0.2.11:1234"
		req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req2.Header.Set("Origin", "http://127.0.0.1:8080")
		rr2 := httptest.NewRecorder()
		g.HandleLogin(rr2, req2)
		if rr2.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("4097-byte body status = %d, want 413", rr2.Code)
		}
	})

	t.Run("POST /login rejects query-string credentials", func(t *testing.T) {
		req := httptest.NewRequest(
			http.MethodPost,
			"http://127.0.0.1:8080/login?username=admin&password="+url.QueryEscape(cfg.Password.Value()),
			strings.NewReader(""),
		)
		req.Host = "127.0.0.1:8080"
		req.RemoteAddr = "192.0.2.12:1234"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "http://127.0.0.1:8080")
		rr := httptest.NewRecorder()
		g.HandleLogin(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("query-param creds status = %d, want 401", rr.Code)
		}
	})

	t.Run("POST /login invalid creds returns 401 generic error", func(t *testing.T) {
		rr := postLoginForm(t, g, "127.0.0.1:8080", "192.0.2.13:1234", url.Values{
			"username": {"admin"},
			"password": {"wrong-password"},
		}, nil)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rr.Code)
		}
		if rr.Header().Get("WWW-Authenticate") != "" {
			t.Error("expected no WWW-Authenticate header on invalid login")
		}
		if rr.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", rr.Header().Get("Cache-Control"))
		}
		if findAuthCookie(t, rr) != nil {
			t.Error("unexpected auth cookie on failed login")
		}
		if !strings.Contains(rr.Body.String(), invalidCredentialsMsg) {
			t.Errorf("missing generic error message in body:\n%s", rr.Body.String())
		}
	})

	t.Run("POST /login valid creds mints HMAC cookie without password and redirects relatively, then GET /login redirects and POST /logout clears cookie", func(t *testing.T) {
		rr := postLoginForm(t, g, "127.0.0.1:8080", "192.0.2.14:1234", url.Values{
			"username": {"admin"},
			"password": {cfg.Password.Value()},
			"next":     {"stream.html?src=living_room"},
		}, nil)

		if rr.Code != http.StatusSeeOther {
			t.Fatalf("status = %d, want 303", rr.Code)
		}
		if loc := rr.Header().Get("Location"); loc != "stream.html?src=living_room" {
			t.Fatalf("Location = %q, want relative %q", loc, "stream.html?src=living_room")
		}

		c := findAuthCookie(t, rr)
		if c == nil {
			t.Fatal("expected tplink-rtc-auth cookie")
		}
		if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Secure {
			t.Errorf("unexpected cookie flags: %+v", c)
		}
		if strings.Contains(c.Value, cfg.Password.Value()) {
			t.Fatal("cookie value contains plaintext password")
		}

		parts := strings.Split(c.Value, ".")
		if len(parts) != 3 || parts[0] != "v1" {
			t.Fatalf("unexpected cookie format %q", c.Value)
		}
		decodedPayload, err := base64.RawURLEncoding.Strict().DecodeString(parts[1])
		if err != nil {
			t.Fatalf("decode cookie payload: %v", err)
		}
		if strings.Contains(string(decodedPayload), cfg.Password.Value()) {
			t.Fatal("decoded cookie payload contains plaintext password")
		}
		var payload cookiePayload
		if err := json.Unmarshal(decodedPayload, &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if payload.User != "admin" || payload.IAT != clk.Now().Unix() || payload.EXP != clk.Now().Add(24*time.Hour).Unix() {
			t.Fatalf("unexpected cookie payload: %+v", payload)
		}

		// Already authenticated GET /login redirects to next.
		reqGet := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/login?next=index.html", nil)
		reqGet.AddCookie(c)
		rrGet := httptest.NewRecorder()
		g.HandleLogin(rrGet, reqGet)
		if rrGet.Code != http.StatusSeeOther || rrGet.Header().Get("Location") != "index.html" {
			t.Fatalf("authenticated GET /login = %d loc=%q, want 303 index.html", rrGet.Code, rrGet.Header().Get("Location"))
		}

		// POST /logout clears cookie and redirects to relative "login".
		reqOut := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/logout", nil)
		reqOut.Host = "127.0.0.1:8080"
		reqOut.Header.Set("Origin", "http://127.0.0.1:8080")
		reqOut.AddCookie(c)
		rrOut := httptest.NewRecorder()
		g.HandleLogout(rrOut, reqOut)
		if rrOut.Code != http.StatusSeeOther || rrOut.Header().Get("Location") != "login" {
			t.Fatalf("POST /logout = %d loc=%q, want 303 login", rrOut.Code, rrOut.Header().Get("Location"))
		}
		cleared := findAuthCookie(t, rrOut)
		if cleared == nil || cleared.MaxAge >= 0 || cleared.Value != "" {
			t.Fatalf("expected cleared cookie with MaxAge<0, got %+v", cleared)
		}
	})

	t.Run("disallowed methods return 405", func(t *testing.T) {
		rr1 := httptest.NewRecorder()
		g.HandleLogin(rr1, httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:8080/login", nil))
		if rr1.Code != http.StatusMethodNotAllowed {
			t.Errorf("DELETE /login = %d, want 405", rr1.Code)
		}
		rr2 := httptest.NewRecorder()
		g.HandleLogout(rr2, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/logout", nil))
		if rr2.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET /logout = %d, want 405", rr2.Code)
		}
	})
}

func TestSanitizeNextOpenRedirectProtection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw  string
		want string
	}{
		{raw: "", want: "./"},
		{raw: "./", want: "./"},
		{raw: "index.html", want: "index.html"},
		{raw: "stream.html?src=living_room", want: "stream.html?src=living_room"},
		{raw: "./stream.html?src=living_room&microphone=true", want: "./stream.html?src=living_room&microphone=true"},
		{raw: "/", want: "./"},
		{raw: "/stream.html", want: "./"},
		{raw: "//evil.com", want: "./"},
		{raw: "//evil.com/stream.html", want: "./"},
		{raw: "///evil.com", want: "./"},
		{raw: "https://evil.com", want: "./"},
		{raw: "http://evil.com/path", want: "./"},
		{raw: "javascript:alert(1)", want: "./"},
		{raw: "javascript%3aalert(1)", want: "./"},
		{raw: "/\\evil.com", want: "./"},
		{raw: "\\evil.com", want: "./"},
		{raw: "stream.html\\evil", want: "./"},
		{raw: "%5cevil.com", want: "./"},
		{raw: "%2f%2fevil.com", want: "./"},
		{raw: "../secret", want: "./"},
		{raw: "a/../b", want: "./"},
		{raw: "%2e%2e/secret", want: "./"},
		{raw: "stream.html\r\nLocation: https://evil.com", want: "./"},
		{raw: "stream.html\x00", want: "./"},
		{raw: " stream.html", want: "./"},
		{raw: "stream.html#frag", want: "./"},
	}

	for _, tc := range tests {
		if got := SanitizeNext(tc.raw); got != tc.want {
			t.Errorf("SanitizeNext(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestLoginRateLimiterDeterministicClockAndBounds(t *testing.T) {
	t.Parallel()

	t.Run("TCP per-IP limit, window reset, backward clock jump, and success reset", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
		cfg := testAuthConfig(t, config.CookieSecureFalse, time.Hour)
		g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

		badForm := url.Values{"username": {"admin"}, "password": {"bad"}}
		goodForm := url.Values{"username": {"admin"}, "password": {cfg.Password.Value()}}

		// 10 failures from IP A -> all 401.
		for i := 1; i <= 10; i++ {
			rr := postLoginForm(t, g, "127.0.0.1:8080", "203.0.113.10:5000", badForm, nil)
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("attempt %d status = %d, want 401", i, rr.Code)
			}
		}

		// 11th attempt (even with valid password) -> 429 + no-store.
		rrBlocked := postLoginForm(t, g, "127.0.0.1:8080", "203.0.113.10:5001", goodForm, nil)
		if rrBlocked.Code != http.StatusTooManyRequests {
			t.Fatalf("11th attempt status = %d, want 429", rrBlocked.Code)
		}
		if rrBlocked.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("429 Cache-Control = %q, want no-store", rrBlocked.Header().Get("Cache-Control"))
		}

		// Different TCP IP B is unaffected.
		rrOtherIP := postLoginForm(t, g, "127.0.0.1:8080", "203.0.113.11:5000", goodForm, nil)
		if rrOtherIP.Code != http.StatusSeeOther {
			t.Fatalf("other TCP IP status = %d, want 303", rrOtherIP.Code)
		}

		// Advance 59s: IP A is still blocked.
		clk.Advance(59 * time.Second)
		if rr := postLoginForm(t, g, "127.0.0.1:8080", "203.0.113.10:5002", goodForm, nil); rr.Code != http.StatusTooManyRequests {
			t.Fatalf("after 59s status = %d, want 429", rr.Code)
		}

		// Advance 1s more (total 60s): window expires, login succeeds and resets bucket.
		clk.Advance(1 * time.Second)
		if rr := postLoginForm(t, g, "127.0.0.1:8080", "203.0.113.10:5003", goodForm, nil); rr.Code != http.StatusSeeOther {
			t.Fatalf("after 60s status = %d, want 303", rr.Code)
		}

		// Backward wall-clock jump does not leave stale future failures stuck.
		for i := 0; i < 10; i++ {
			postLoginForm(t, g, "127.0.0.1:8080", "203.0.113.20:5000", badForm, nil)
		}
		clk.Advance(-5 * time.Second)
		if rr := postLoginForm(t, g, "127.0.0.1:8080", "203.0.113.20:5000", goodForm, nil); rr.Code != http.StatusSeeOther {
			t.Fatalf("after backward clock jump status = %d, want 303", rr.Code)
		}
	})

	t.Run("UDS uses single global bucket ignoring spoofed X-Forwarded-For", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
		cfg := testAuthConfig(t, config.CookieSecureAuto, time.Hour)
		g := newTestGuard(t, cfg, config.HTTPConfig{UnixListen: "/tmp/test.sock"}, clk)

		badForm := url.Values{"username": {"admin"}, "password": {"bad"}}
		for i := 0; i < 10; i++ {
			rr := postLoginForm(t, g, "cam.example.com", "@", badForm, func(r *http.Request) {
				*r = *r.WithContext(ContextWithUnixTransport(r.Context()))
				r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", i+1))
			})
			if rr.Code != http.StatusUnauthorized {
				t.Fatalf("UDS attempt %d status = %d, want 401", i+1, rr.Code)
			}
		}

		// 11th attempt with yet another spoofed X-Forwarded-For is blocked.
		rr := postLoginForm(t, g, "cam.example.com", "@", badForm, func(r *http.Request) {
			*r = *r.WithContext(ContextWithUnixTransport(r.Context()))
			r.Header.Set("X-Forwarded-For", "198.51.100.250")
		})
		if rr.Code != http.StatusTooManyRequests {
			t.Fatalf("11th UDS attempt status = %d, want 429", rr.Code)
		}
	})

	t.Run("bounded IP map caps memory under IP flood", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
		cfg := testAuthConfig(t, config.CookieSecureFalse, time.Hour)
		g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk, withMaxRateLimitKeys(5))

		badForm := url.Values{"username": {"admin"}, "password": {"bad"}}
		for i := 0; i < 50; i++ {
			clk.Advance(time.Millisecond)
			postLoginForm(t, g, "127.0.0.1:8080", fmt.Sprintf("198.51.100.%d:1000", i+1), badForm, nil)
		}
		if got := g.limiter.Len(); got > 5 {
			t.Fatalf("rate limiter bucket count = %d, want <= 5", got)
		}
	})
}

func TestCookieSecurityExpiryTamperingAndSlidingRefresh(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	cfg := testAuthConfig(t, config.CookieSecureFalse, 30*24*time.Hour)
	g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

	okHandler := g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	validVal, err := g.mintCookieValue()
	if err != nil {
		t.Fatalf("mintCookieValue: %v", err)
	}

	// Immediately valid, no sliding refresh yet.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
	req.AddCookie(&http.Cookie{Name: CookieName, Value: validVal})
	rr := httptest.NewRecorder()
	okHandler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("valid cookie status = %d, want 200", rr.Code)
	}
	if findAuthCookie(t, rr) != nil {
		t.Fatal("cookie should not refresh before 24 hours")
	}

	// Just before 24 hours: still no refresh.
	clk.Advance(24*time.Hour - time.Second)
	reqPre := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
	reqPre.AddCookie(&http.Cookie{Name: CookieName, Value: validVal})
	rrPre := httptest.NewRecorder()
	okHandler.ServeHTTP(rrPre, reqPre)
	if rrPre.Code != http.StatusOK {
		t.Fatalf("pre-refresh cookie status = %d, want 200", rrPre.Code)
	}
	if findAuthCookie(t, rrPre) != nil {
		t.Fatal("cookie should not refresh at 24h - 1s")
	}

	// At 24 hours: sliding refresh re-issues cookie with new IAT/EXP.
	clk.Advance(time.Second)
	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
	req2.AddCookie(&http.Cookie{Name: CookieName, Value: validVal})
	rr2 := httptest.NewRecorder()
	okHandler.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("sliding refresh status = %d, want 200", rr2.Code)
	}
	refreshed := findAuthCookie(t, rr2)
	if refreshed == nil || refreshed.Value == validVal {
		t.Fatalf("expected refreshed cookie value, got %+v", refreshed)
	}

	// Original cookie expires after 30 days total.
	clk.Advance(29 * 24 * time.Hour)
	reqExp := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
	reqExp.AddCookie(&http.Cookie{Name: CookieName, Value: validVal})
	rrExp := httptest.NewRecorder()
	okHandler.ServeHTTP(rrExp, reqExp)
	if rrExp.Code != http.StatusUnauthorized {
		t.Fatalf("expired cookie status = %d, want 401", rrExp.Code)
	}

	// Refreshed cookie is still valid at day 30!
	reqRef := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
	reqRef.AddCookie(refreshed)
	rrRef := httptest.NewRecorder()
	okHandler.ServeHTTP(rrRef, reqRef)
	if rrRef.Code != http.StatusOK {
		t.Fatalf("refreshed cookie at day 30 status = %d, want 200", rrRef.Code)
	}

	// Tampered variants must all fail closed.
	parts := strings.Split(refreshed.Value, ".")
	sign := func(prefix, payloadJSON string) string {
		pB64 := base64.RawURLEncoding.EncodeToString([]byte(payloadJSON))
		si := prefix + "." + pB64
		mac := hmac.New(sha256.New, cfg.CookieSecret.Bytes())
		_, _ = mac.Write([]byte(si))
		return si + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}

	nowUnix := clk.Now().Unix()
	tampered := []struct {
		name string
		val  string
	}{
		{name: "empty", val: ""},
		{name: "wrong version", val: sign("v2", fmt.Sprintf(`{"user":"admin","iat":%d,"exp":%d}`, nowUnix, nowUnix+3600))},
		{name: "tampered signature", val: parts[0] + "." + parts[1] + "." + strings.Repeat("A", len(parts[2]))},
		{name: "tampered payload", val: parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"user":"root","iat":1,"exp":9999999999}`)) + "." + parts[2]},
		{name: "extra dot segment", val: refreshed.Value + ".extra"},
		{name: "wrong username with valid signature", val: sign("v1", fmt.Sprintf(`{"user":"other","iat":%d,"exp":%d}`, nowUnix, nowUnix+3600))},
		{name: "unknown JSON field with valid signature", val: sign("v1", fmt.Sprintf(`{"user":"admin","iat":%d,"exp":%d,"role":"root"}`, nowUnix, nowUnix+3600))},
		{name: "exp <= iat", val: sign("v1", fmt.Sprintf(`{"user":"admin","iat":%d,"exp":%d}`, nowUnix, nowUnix))},
		{name: "far-future iat", val: sign("v1", fmt.Sprintf(`{"user":"admin","iat":%d,"exp":%d}`, nowUnix+3600, nowUnix+7200))},
	}

	for _, tc := range tampered {
		t.Run("reject "+tc.name, func(t *testing.T) {
			reqT := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
			reqT.AddCookie(&http.Cookie{Name: CookieName, Value: tc.val})
			rrT := httptest.NewRecorder()
			okHandler.ServeHTTP(rrT, reqT)
			if rrT.Code != http.StatusUnauthorized {
				t.Fatalf("%s status = %d, want 401", tc.name, rrT.Code)
			}
		})
	}
}

func TestCookieSecureModesAndUDSTransportTrust(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	tests := []struct {
		name       string
		mode       config.CookieSecureMode
		unix       bool
		xfp        string
		wantSecure bool
	}{
		{name: "true on TCP plain", mode: config.CookieSecureTrue, unix: false, xfp: "", wantSecure: true},
		{name: "false on UDS https", mode: config.CookieSecureFalse, unix: true, xfp: "https", wantSecure: false},
		{name: "auto on UDS with X-Forwarded-Proto https", mode: config.CookieSecureAuto, unix: true, xfp: "https", wantSecure: true},
		{name: "auto on UDS with X-Forwarded-Proto HTTPS, http", mode: config.CookieSecureAuto, unix: true, xfp: "HTTPS, http", wantSecure: true},
		{name: "auto on UDS with X-Forwarded-Proto http", mode: config.CookieSecureAuto, unix: true, xfp: "http", wantSecure: false},
		{name: "auto on UDS without header", mode: config.CookieSecureAuto, unix: true, xfp: "", wantSecure: false},
		{name: "auto on TCP ignores spoofed X-Forwarded-Proto https", mode: config.CookieSecureAuto, unix: false, xfp: "https", wantSecure: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := testAuthConfig(t, tc.mode, time.Hour)
			g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080", UnixListen: "/tmp/test.sock"}, clk)

			rr := postLoginForm(t, g, "cam.example.com", "192.0.2.50:1234", url.Values{
				"username": {"admin"},
				"password": {cfg.Password.Value()},
			}, func(r *http.Request) {
				if tc.unix {
					*r = *r.WithContext(ContextWithUnixTransport(r.Context()))
				}
				if tc.xfp != "" {
					r.Header.Set("X-Forwarded-Proto", tc.xfp)
				}
			})

			c := findAuthCookie(t, rr)
			if c == nil {
				t.Fatalf("expected auth cookie, status=%d", rr.Code)
			}
			if c.Secure != tc.wantSecure {
				t.Fatalf("cookie.Secure = %v, want %v", c.Secure, tc.wantSecure)
			}
		})
	}
}

func TestBasicAuthHTMLRedirectAPI401AndPWAExemptions(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	cfg := testAuthConfig(t, config.CookieSecureFalse, time.Hour)
	g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

	handler := g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("Basic Auth valid succeeds without setting cookie; invalid returns 401 without WWW-Authenticate", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
		req.SetBasicAuth("admin", cfg.Password.Value())
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("valid Basic Auth = %d, want 200", rr.Code)
		}
		if findAuthCookie(t, rr) != nil {
			t.Error("Basic Auth should not mint session cookie")
		}

		reqBad := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
		reqBad.SetBasicAuth("admin", "wrong")
		rrBad := httptest.NewRecorder()
		handler.ServeHTTP(rrBad, reqBad)
		if rrBad.Code != http.StatusUnauthorized {
			t.Fatalf("invalid Basic Auth = %d, want 401", rrBad.Code)
		}
		if rrBad.Header().Get("WWW-Authenticate") != "" {
			t.Error("must not emit WWW-Authenticate header")
		}
	})

	t.Run("HTML navigation redirects relatively while API and WS return 401 without WWW-Authenticate", func(t *testing.T) {
		reqRoot := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
		reqRoot.Header.Set("Accept", "text/html,application/xhtml+xml")
		rrRoot := httptest.NewRecorder()
		handler.ServeHTTP(rrRoot, reqRoot)
		if rrRoot.Code != http.StatusSeeOther || rrRoot.Header().Get("Location") != "login" {
			t.Fatalf("GET / HTML = %d loc=%q, want 303 login", rrRoot.Code, rrRoot.Header().Get("Location"))
		}

		reqStream := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/stream.html?src=living_room", nil)
		reqStream.Header.Set("Accept", "text/html")
		rrStream := httptest.NewRecorder()
		handler.ServeHTTP(rrStream, reqStream)
		wantLoc := "login?next=" + url.QueryEscape("stream.html?src=living_room")
		if rrStream.Code != http.StatusSeeOther || rrStream.Header().Get("Location") != wantLoc {
			t.Fatalf("GET /stream.html HTML = %d loc=%q, want 303 %q", rrStream.Code, rrStream.Header().Get("Location"), wantLoc)
		}
		if strings.HasPrefix(rrStream.Header().Get("Location"), "/") {
			t.Fatal("redirect Location must be relative, not root-absolute")
		}

		// API endpoint even with Accept: text/html must return 401 without WWW-Authenticate.
		reqAPI := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
		reqAPI.Header.Set("Accept", "text/html")
		rrAPI := httptest.NewRecorder()
		handler.ServeHTTP(rrAPI, reqAPI)
		if rrAPI.Code != http.StatusUnauthorized || rrAPI.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("GET /api/streams = %d www-auth=%q, want 401 empty", rrAPI.Code, rrAPI.Header().Get("WWW-Authenticate"))
		}

		// WebSocket upgrade returns 401.
		reqWS := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ws?src=cam1", nil)
		reqWS.Header.Set("Upgrade", "websocket")
		rrWS := httptest.NewRecorder()
		handler.ServeHTTP(rrWS, reqWS)
		if rrWS.Code != http.StatusUnauthorized || rrWS.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("GET /api/ws = %d, want 401", rrWS.Code)
		}
	})

	t.Run("PWA boot assets and /login are exempt; traversal and other routes are protected", func(t *testing.T) {
		exempt := []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/login"},
			{http.MethodPost, "/login"},
			{http.MethodGet, "/manifest.webmanifest"},
			{http.MethodHead, "/manifest.webmanifest"},
			{http.MethodGet, "/icon.svg"},
			{http.MethodGet, "/icon-180.png"},
			{http.MethodGet, "/icon-192.png"},
			{http.MethodGet, "/icon-512.png"},
		}
		for _, tc := range exempt {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(tc.method, "http://127.0.0.1:8080"+tc.path, nil))
			if rr.Code != http.StatusOK {
				t.Errorf("exempt %s %s = %d, want 200", tc.method, tc.path, rr.Code)
			}
		}

		protected := []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/"},
			{http.MethodGet, "/index.html"},
			{http.MethodGet, "/stream.html"},
			{http.MethodGet, "/player.js"},
			{http.MethodGet, "/api/streams"},
			{http.MethodPost, "/api/ptz"},
			{http.MethodPost, "/manifest.webmanifest"},
			{http.MethodGet, "/api/../icon.svg"},
			{http.MethodGet, "//icon.svg"},
			{http.MethodGet, "/%69con.svg"},
			{http.MethodDelete, "/login"},
		}
		for _, tc := range protected {
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(tc.method, "http://127.0.0.1:8080"+tc.path, nil))
			if rr.Code != http.StatusUnauthorized {
				t.Errorf("protected %s %s = %d, want 401", tc.method, tc.path, rr.Code)
			}
		}
	})
}

func TestAlwaysOnOriginAndCSRFEnforcement(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	// Run full Origin/CSRF matrix in BOTH auth-disabled and auth-enabled modes!
	modes := []struct {
		name    string
		authCfg *config.AuthConfig
	}{
		{name: "auth_disabled", authCfg: nil},
		{name: "auth_enabled", authCfg: testAuthConfig(t, config.CookieSecureFalse, time.Hour)},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()

			g := newTestGuard(t, mode.authCfg, config.HTTPConfig{
				Listen:               "127.0.0.1:8080",
				AllowedOrigins:       []string{"https://trusted.example.com:443", "http://[::1]:9000"},
				AllowMissingWSOrigin: false,
			}, clk)

			wsCases := []struct {
				name      string
				host      string
				origins   []string
				fetchSite string
				wantErr   bool
			}{
				{name: "same origin http", host: "127.0.0.1:8080", origins: []string{"http://127.0.0.1:8080"}, wantErr: false},
				{name: "same origin case-insensitive and default port 443", host: "Cam.Example.COM:443", origins: []string{"https://cam.example.com"}, wantErr: false},
				{name: "same origin default port 80", host: "cam.example.com", origins: []string{"http://cam.example.com:80"}, wantErr: false},
				{name: "same origin IPv6 canonicalized", host: "[::1]:8080", origins: []string{"http://[0:0:0:0:0:0:0:1]:8080"}, wantErr: false},
				{name: "same origin IPv6 default port 443", host: "[::1]", origins: []string{"https://[::1]:443"}, wantErr: false},
				{name: "mismatched scheme port 80 on https", host: "cam.example.com:80", origins: []string{"https://cam.example.com"}, wantErr: true},
				{name: "explicitly allowed origin overrides cross-site", host: "127.0.0.1:8080", origins: []string{"https://trusted.example.com"}, fetchSite: "cross-site", wantErr: false},
				{name: "explicitly allowed IPv6 origin", host: "127.0.0.1:8080", origins: []string{"http://[::1]:9000"}, fetchSite: "cross-site", wantErr: false},
				{name: "cross-origin rejected", host: "cam.example.com", origins: []string{"https://evil.example.com"}, wantErr: true},
				{name: "Sec-Fetch-Site cross-site rejected even if host matches", host: "cam.example.com", origins: []string{"https://cam.example.com"}, fetchSite: "cross-site", wantErr: true},
				{name: "missing Origin rejected by default", host: "cam.example.com", origins: nil, wantErr: true},
				{name: "Origin null rejected", host: "cam.example.com", origins: []string{"null"}, wantErr: true},
				{name: "empty Origin rejected", host: "cam.example.com", origins: []string{""}, wantErr: true},
				{name: "multiple Origin headers rejected", host: "cam.example.com", origins: []string{"https://cam.example.com", "https://evil.com"}, wantErr: true},
				{name: "trailing colon empty port in Host rejected", host: "example.com:", origins: []string{"http://example.com"}, wantErr: true},
				{name: "trailing colon empty port in IPv6 Host rejected", host: "[::1]:", origins: []string{"http://[::1]"}, wantErr: true},
			}

			for _, tc := range wsCases {
				t.Run("WS/"+tc.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, "http://example.invalid/api/ws?src=cam1", nil)
					req.Host = tc.host
					for _, o := range tc.origins {
						req.Header.Add("Origin", o)
					}
					if tc.fetchSite != "" {
						req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
					}
					err := g.CheckWSOrigin(req)
					if (err != nil) != tc.wantErr {
						t.Fatalf("CheckWSOrigin() err=%v, wantErr=%v", err, tc.wantErr)
					}
				})
			}

			mutCases := []struct {
				name      string
				host      string
				origins   []string
				fetchSite string
				hasCookie bool
				wantErr   bool
			}{
				{name: "same origin POST allowed", host: "cam.example.com", origins: []string{"https://cam.example.com"}, hasCookie: true, wantErr: false},
				{name: "missing Origin without cookie allowed (Basic/CLI)", host: "cam.example.com", origins: nil, hasCookie: false, wantErr: false},
				{name: "missing Origin WITH auth cookie rejected", host: "cam.example.com", origins: nil, hasCookie: true, wantErr: true},
				{name: "missing Origin with Sec-Fetch-Site cross-site rejected", host: "cam.example.com", origins: nil, fetchSite: "cross-site", hasCookie: false, wantErr: true},
				{name: "cross-site Origin rejected", host: "cam.example.com", origins: []string{"https://evil.com"}, hasCookie: true, wantErr: true},
				{name: "allowed_origins overrides cross-site", host: "cam.example.com", origins: []string{"https://trusted.example.com"}, fetchSite: "cross-site", hasCookie: true, wantErr: false},
			}

			for _, tc := range mutCases {
				t.Run("Mutation/"+tc.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodPost, "http://example.invalid/api/ptz", nil)
					req.Host = tc.host
					for _, o := range tc.origins {
						req.Header.Add("Origin", o)
					}
					if tc.fetchSite != "" {
						req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
					}
					if tc.hasCookie {
						req.AddCookie(&http.Cookie{Name: CookieName, Value: "v1.abc.def"})
					}
					err := g.CheckMutationOrigin(req)
					if (err != nil) != tc.wantErr {
						t.Fatalf("CheckMutationOrigin() err=%v, wantErr=%v", err, tc.wantErr)
					}
				})
			}
		})
	}

	t.Run("allow_missing_ws_origin permits missing Origin unless Sec-Fetch-Site is cross-site", func(t *testing.T) {
		t.Parallel()
		g := newTestGuard(t, nil, config.HTTPConfig{
			Listen:               "127.0.0.1:8080",
			AllowMissingWSOrigin: true,
		}, clk)

		reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ws?src=cam1", nil)
		if err := g.CheckWSOrigin(reqOK); err != nil {
			t.Fatalf("expected missing Origin allowed when configured, got %v", err)
		}

		reqCross := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/ws?src=cam1", nil)
		reqCross.Header.Set("Sec-Fetch-Site", "cross-site")
		if err := g.CheckWSOrigin(reqCross); err == nil {
			t.Fatal("expected Sec-Fetch-Site: cross-site rejected even with AllowMissingWSOrigin=true")
		}
	})

	t.Run("POST /login and POST /logout enforce CSRF and return 403", func(t *testing.T) {
		t.Parallel()
		cfg := testAuthConfig(t, config.CookieSecureFalse, time.Hour)
		g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

		rrLogin := postLoginForm(t, g, "cam.example.com", "192.0.2.90:1234", url.Values{
			"username": {"admin"},
			"password": {cfg.Password.Value()},
		}, func(r *http.Request) {
			r.Header.Set("Origin", "https://evil.example.com")
		})
		if rrLogin.Code != http.StatusForbidden {
			t.Fatalf("cross-site POST /login = %d, want 403", rrLogin.Code)
		}

		reqLogout := httptest.NewRequest(http.MethodPost, "http://cam.example.com/logout", nil)
		reqLogout.Host = "cam.example.com"
		reqLogout.Header.Set("Origin", "https://evil.example.com")
		rrLogout := httptest.NewRecorder()
		g.HandleLogout(rrLogout, reqLogout)
		if rrLogout.Code != http.StatusForbidden {
			t.Fatalf("cross-site POST /logout = %d, want 403", rrLogout.Code)
		}
	})
}

func TestWithLoginTemplateAndContextHelpers(t *testing.T) {
	t.Parallel()

	if IsUnixTransport(context.Background()) {
		t.Fatal("plain context should not report Unix transport")
	}
	if IsUnixTransport(nil) {
		t.Fatal("nil context should not report Unix transport")
	}
	if !IsUnixTransport(ContextWithUnixTransport(context.Background())) {
		t.Fatal("tagged context should report Unix transport")
	}

	custom := template.Must(template.New("custom").Parse(`CUSTOM:{{.Next}}|{{.Error}}`))
	clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	cfg := testAuthConfig(t, config.CookieSecureFalse, time.Hour)
	g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk, WithLoginTemplate(custom))

	rr := httptest.NewRecorder()
	g.HandleLogin(rr, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/login?next=stream.html", nil))
	if rr.Code != http.StatusOK || rr.Body.String() != "CUSTOM:stream.html|" {
		t.Fatalf("custom template output = %d %q", rr.Code, rr.Body.String())
	}
}

func TestGuardConcurrencyRaceSafety(t *testing.T) {
	t.Parallel()

	t.Run("atomic rate limit under 32 parallel attempts from same IP", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		cfg := testAuthConfig(t, config.CookieSecureFalse, time.Hour)
		g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

		const total = 32
		var (
			wg      sync.WaitGroup
			start   = make(chan struct{})
			got401  atomic.Int32
			got429  atomic.Int32
			gotElse atomic.Int32
		)

		for i := 0; i < total; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rr := postLoginForm(t, g, "127.0.0.1:8080", "198.51.100.77:4000", url.Values{
					"username": {"admin"},
					"password": {"wrong"},
				}, nil)
				switch rr.Code {
				case http.StatusUnauthorized:
					got401.Add(1)
				case http.StatusTooManyRequests:
					got429.Add(1)
				default:
					gotElse.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		if got401.Load() != defaultMaxLoginFailures || got429.Load() != total-defaultMaxLoginFailures || gotElse.Load() != 0 {
			t.Fatalf("parallel rate limit counts: 401=%d 429=%d other=%d, want 401=%d 429=%d other=0",
				got401.Load(), got429.Load(), gotElse.Load(), defaultMaxLoginFailures, total-defaultMaxLoginFailures)
		}
	})

	t.Run("multi-IP concurrent stress", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		cfg := testAuthConfig(t, config.CookieSecureAuto, time.Hour)
		g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk, withMaxRateLimitKeys(16))

		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				ip := fmt.Sprintf("198.51.100.%d:4000", id+1)
				for j := 0; j < 15; j++ {
					postLoginForm(t, g, "127.0.0.1:8080", ip, url.Values{
						"username": {"admin"},
						"password": {"wrong"},
					}, nil)
				}
			}(i)
		}
		wg.Wait()
	})
}

func TestBasicAuthRateLimitingAndHTMLNavigationUnaffected(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	cfg := testAuthConfig(t, config.CookieSecureFalse, time.Hour)
	g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

	handler := g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// 10 invalid Basic Auth attempts -> 401 without WWW-Authenticate.
	for i := 1; i <= 10; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
		req.RemoteAddr = "203.0.113.55:1234"
		req.SetBasicAuth("admin", "wrong")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized || rr.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("Basic attempt %d = %d www-auth=%q, want 401 empty", i, rr.Code, rr.Header().Get("WWW-Authenticate"))
		}
	}

	// 11th attempt (even with valid Basic credentials) -> 429 + Cache-Control: no-store.
	reqBlocked := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
	reqBlocked.RemoteAddr = "203.0.113.55:1235"
	reqBlocked.SetBasicAuth("admin", cfg.Password.Value())
	rrBlocked := httptest.NewRecorder()
	handler.ServeHTTP(rrBlocked, reqBlocked)
	if rrBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("11th Basic attempt = %d, want 429", rrBlocked.Code)
	}
	if rrBlocked.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("429 Cache-Control = %q, want no-store", rrBlocked.Header().Get("Cache-Control"))
	}

	// Plain HTML navigation WITHOUT Authorization: Basic from the same locked-out IP
	// must NOT get 429; it redirects cleanly to login.
	reqHTML := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/", nil)
	reqHTML.RemoteAddr = "203.0.113.55:1236"
	reqHTML.Header.Set("Accept", "text/html")
	rrHTML := httptest.NewRecorder()
	handler.ServeHTTP(rrHTML, reqHTML)
	if rrHTML.Code != http.StatusSeeOther || rrHTML.Header().Get("Location") != "login" {
		t.Fatalf("HTML navigation from throttled IP = %d loc=%q, want 303 login", rrHTML.Code, rrHTML.Header().Get("Location"))
	}

	// After window expires, valid Basic Auth succeeds and resets the bucket.
	clk.Advance(time.Minute)
	reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/streams", nil)
	reqOK.RemoteAddr = "203.0.113.55:1237"
	reqOK.SetBasicAuth("admin", cfg.Password.Value())
	rrOK := httptest.NewRecorder()
	handler.ServeHTTP(rrOK, reqOK)
	if rrOK.Code != http.StatusOK {
		t.Fatalf("Basic Auth after window reset = %d, want 200", rrOK.Code)
	}
}

func TestConfigImmutabilityAndMaxAgeClamp(t *testing.T) {
	t.Parallel()

	clk := newFakeClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	// 100 years exceeds math.MaxInt32 seconds (~68 years).
	cfg := testAuthConfig(t, config.CookieSecureTrue, 100*365*24*time.Hour)
	g := newTestGuard(t, cfg, config.HTTPConfig{Listen: "127.0.0.1:8080"}, clk)

	// Mutating caller's AuthConfig after New must not affect Guard.
	cfg.Username = "mutated"
	cfg.CookieSecure = config.CookieSecureFalse
	cfg.CookieTTL = time.Second

	rr := postLoginForm(t, g, "127.0.0.1:8080", "192.0.2.99:1234", url.Values{
		"username": {"admin"},
		"password": {cfg.Password.Value()},
	}, nil)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("login after caller mutation = %d, want 303", rr.Code)
	}
	c := findAuthCookie(t, rr)
	if c == nil {
		t.Fatal("expected auth cookie")
	}
	if !c.Secure {
		t.Error("expected Secure=true preserved despite caller mutation")
	}
	if c.MaxAge != math.MaxInt32 {
		t.Errorf("cookie.MaxAge = %d, want clamped math.MaxInt32 (%d)", c.MaxAge, math.MaxInt32)
	}
}
