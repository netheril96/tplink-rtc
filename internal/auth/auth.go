package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
)

const (
	// CookieName is the HttpOnly HMAC-SHA256 signed session cookie name.
	CookieName = "tplink-rtc-auth"

	cookieVersion          = "v2"
	passwordFingerprintLen = 16
	maxLoginBodyBytes      = 4096
	maxSlidingRefreshAge   = 24 * time.Hour
	maxFutureIATSkewSec    = 60
	unixRateLimitKey       = "unix"
	invalidCredentialsMsg  = "用户名或密码错误"
)

type unixTransportKey struct{}

// Identity represents the authenticated principal and its live feature permissions.
type Identity struct {
	Username    string
	Permissions config.PermissionSet
}

type identityContextKey struct{}

func contextWithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityContextKey{}, id)
}

// IdentityFromContext returns the Identity attached to ctx, or the zero
// Identity (zero permissions, fail-closed) if absent.
func IdentityFromContext(ctx context.Context) Identity {
	if ctx == nil {
		return Identity{}
	}
	id, _ := ctx.Value(identityContextKey{}).(Identity)
	return id
}

// ContextWithUnixTransport returns a derived context tagged as originating from
// the Unix Domain Socket listener (intended for http.Server.ConnContext).
func ContextWithUnixTransport(ctx context.Context) context.Context {
	return context.WithValue(ctx, unixTransportKey{}, true)
}

// IsUnixTransport reports whether ctx was tagged as originating from the UDS
// listener.
func IsUnixTransport(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(unixTransportKey{}).(bool)
	return v
}

// LoginPageData is passed to the login HTML template.
type LoginPageData struct {
	Next  string
	Error string
}

var defaultLoginTemplate = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
  <title>登录 — 摄像头监控</title>
  <style>
    :root { color-scheme: dark; }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      min-height: 100dvh;
      display: grid;
      place-items: center;
      padding: env(safe-area-inset-top, 16px) 16px env(safe-area-inset-bottom, 16px);
      background: #0d0f12;
      color: #f3f4f6;
      font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
    }
    form {
      width: 100%;
      max-width: 340px;
      background: #171a21;
      border: 1px solid #2a2f3a;
      border-radius: 12px;
      padding: 24px;
      display: flex;
      flex-direction: column;
      gap: 14px;
    }
    h1 { margin: 0 0 4px; font-size: 1.25rem; }
    label { display: flex; flex-direction: column; gap: 6px; font-size: 0.9rem; color: #d1d5db; }
    input[type="text"], input[type="password"] {
      width: 100%;
      padding: 10px 12px;
      border-radius: 8px;
      border: 1px solid #374151;
      background: #0d0f12;
      color: #f9fafb;
      font-size: 1rem;
    }
    button {
      margin-top: 4px;
      padding: 11px 16px;
      border: 0;
      border-radius: 8px;
      background: #2563eb;
      color: #fff;
      font-size: 1rem;
      font-weight: 600;
      cursor: pointer;
    }
    .error {
      margin: 0;
      padding: 10px 12px;
      border-radius: 8px;
      background: rgba(239, 68, 68, 0.15);
      border: 1px solid rgba(239, 68, 68, 0.45);
      color: #fca5a5;
      font-size: 0.9rem;
    }
  </style>
</head>
<body>
  <form method="post" action="login">
    <h1>摄像头监控</h1>
    {{- if .Error}}
    <p class="error" role="alert">{{.Error}}</p>
    {{- end}}
    <input type="hidden" name="next" value="{{.Next}}">
    <label>
      用户名
      <input type="text" name="username" autocomplete="username" required autofocus>
    </label>
    <label>
      密码
      <input type="password" name="password" autocomplete="current-password" required>
    </label>
    <button type="submit">登录</button>
  </form>
</body>
</html>
`))

// Option customizes Guard construction.
type Option func(*guardOptions)

type guardOptions struct {
	loginTemplate *template.Template
	maxRateKeys   int
}

// WithLoginTemplate overrides the built-in login HTML template.
func WithLoginTemplate(tmpl *template.Template) Option {
	return func(o *guardOptions) {
		o.loginTemplate = tmpl
	}
}

// withMaxRateLimitKeys overrides the bounded rate-limiter map cap (tests).
func withMaxRateLimitKeys(n int) Option {
	return func(o *guardOptions) {
		o.maxRateKeys = n
	}
}

type userRecord struct {
	username     string
	permissions  config.PermissionSet
	userHash     [sha256.Size]byte
	passHash     [sha256.Size]byte
	passFPBytes  [passwordFingerprintLen]byte
	passFPBase64 string
}

func (u userRecord) identity() Identity {
	return Identity{
		Username:    u.username,
		Permissions: u.permissions,
	}
}

// Guard enforces optional built-in authentication (HMAC-SHA256 session cookies
// and Basic Auth) together with always-on Origin/Sec-Fetch-Site CSRF/CSWSH
// protection.
type Guard struct {
	enabled          bool
	cookieSecureMode config.CookieSecureMode
	cookieTTL        time.Duration
	clk              clock.Clock
	origin           *OriginChecker
	limiter          *loginRateLimiter
	loginTmpl        *template.Template
	users            []userRecord
	usersByName      map[string]int
	cookieSecret     []byte
}

// New constructs a Guard. If authCfg is nil, built-in authentication is
// disabled while Origin/CSRF checks remain active.
func New(authCfg *config.AuthConfig, httpCfg config.HTTPConfig, clk clock.Clock, opts ...Option) (*Guard, error) {
	if clk == nil {
		clk = clock.Real()
	}

	var o guardOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	originChecker, err := NewOriginChecker(httpCfg.AllowedOrigins, httpCfg.AllowMissingWSOrigin)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	tmpl := defaultLoginTemplate
	if o.loginTemplate != nil {
		tmpl = o.loginTemplate
	}

	g := &Guard{
		clk:       clk,
		origin:    originChecker,
		limiter:   newLoginRateLimiter(clk, defaultMaxLoginFailures, defaultRateLimitWindow, o.maxRateKeys),
		loginTmpl: tmpl,
	}

	if authCfg != nil {
		if len(authCfg.Users) == 0 {
			return nil, errors.New("auth: users must be non-empty when auth is enabled")
		}
		if authCfg.CookieTTL <= 0 {
			return nil, errors.New("auth: cookie_ttl must be > 0")
		}
		secureMode, err := config.ParseCookieSecureMode(string(authCfg.CookieSecure))
		if err != nil {
			return nil, fmt.Errorf("auth: %w", err)
		}
		secret := authCfg.CookieSecret.Bytes()
		if len(secret) < config.MinCookieSecretLen {
			return nil, fmt.Errorf("auth: cookie_secret must be at least %d bytes", config.MinCookieSecretLen)
		}

		users := make([]userRecord, len(authCfg.Users))
		usersByName := make(map[string]int, len(authCfg.Users))
		for i, u := range authCfg.Users {
			if err := u.Validate(); err != nil {
				return nil, fmt.Errorf("auth: users[%d]: %w", i, err)
			}
			if _, dup := usersByName[u.Username]; dup {
				return nil, fmt.Errorf("auth: users[%d]: duplicate username %q", i, u.Username)
			}
			pass := u.Password.Value()
			fpBytes, fpB64 := computePasswordFingerprint(secret, u.Username, pass)
			users[i] = userRecord{
				username:     u.Username,
				permissions:  u.Permissions,
				userHash:     sha256.Sum256([]byte(u.Username)),
				passHash:     sha256.Sum256([]byte(pass)),
				passFPBytes:  fpBytes,
				passFPBase64: fpB64,
			}
			usersByName[u.Username] = i
		}

		g.enabled = true
		g.cookieSecureMode = secureMode
		g.cookieTTL = authCfg.CookieTTL
		g.users = users
		g.usersByName = usersByName
		g.cookieSecret = secret
	}

	return g, nil
}

// Enabled reports whether built-in authentication is active.
func (g *Guard) Enabled() bool {
	return g.enabled
}

// CheckWSOrigin validates Origin and Sec-Fetch-Site headers for WebSocket
// upgrades. Always enforced even when built-in auth is disabled.
func (g *Guard) CheckWSOrigin(r *http.Request) error {
	return g.origin.CheckWSOrigin(r)
}

// CheckMutationOrigin validates Origin and Sec-Fetch-Site headers for
// state-changing HTTP mutations. Always enforced even when built-in auth is
// disabled.
func (g *Guard) CheckMutationOrigin(r *http.Request) error {
	return g.origin.CheckMutationOrigin(r)
}

// Middleware wraps next with optional authentication.
//
// When built-in auth is disabled, requests pass through with an Identity
// granting PermAll (callers still enforce CheckWSOrigin / CheckMutationOrigin
// on WS and mutation handlers).
// When built-in auth is enabled, every non-exempt route requires either a valid
// HMAC-SHA256 session cookie (with sliding refresh) or a valid Basic Auth
// header, and attaches the authenticated user's live Identity to r.Context().
func (g *Guard) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.enabled {
			ctx := contextWithIdentity(r.Context(), Identity{Permissions: config.PermAll})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		if isExemptPath(r) {
			next.ServeHTTP(w, r)
			return
		}

		id, res := g.authenticateRequest(w, r)
		switch res {
		case authAuthenticated:
			ctx := contextWithIdentity(r.Context(), id)
			next.ServeHTTP(w, r.WithContext(ctx))
		case authRateLimited:
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		case authUnauthenticated:
			g.respondUnauthenticated(w, r)
		}
	})
}

// RequirePermission wraps next so only requests whose authenticated Identity
// grants perm are permitted; all others fail closed with 403 Forbidden.
func (g *Guard) RequirePermission(perm config.PermissionSet, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IdentityFromContext(r.Context()).Permissions.Has(perm) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// HandleLogin serves GET/HEAD /login and processes POST /login form submissions.
// Returns 404 Not Found when built-in authentication is disabled.
func (g *Guard) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if !g.enabled {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		w.Header().Set("Cache-Control", "no-store")
		nextTarget := SanitizeNext(r.URL.Query().Get("next"))
		_, res := g.authenticateRequest(w, r)
		switch res {
		case authAuthenticated:
			redirectRelative(w, nextTarget)
			return
		case authRateLimited:
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}
		g.renderLogin(w, r, http.StatusOK, LoginPageData{Next: nextTarget})

	case http.MethodPost:
		w.Header().Set("Cache-Control", "no-store")
		if err := g.CheckMutationOrigin(r); err != nil {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/x-www-form-urlencoded" {
			http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxLoginBodyBytes)
		if err := r.ParseForm(); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}

		rawNext := r.PostFormValue("next")
		if rawNext == "" {
			rawNext = r.URL.Query().Get("next")
		}
		nextTarget := SanitizeNext(rawNext)

		username := r.PostFormValue("username")
		password := r.PostFormValue("password")
		user, credsOK := g.verifyCredentials(username, password)
		if !g.limiter.Attempt(clientRateLimitKey(r), credsOK) {
			g.renderLogin(w, r, http.StatusTooManyRequests, LoginPageData{
				Next:  nextTarget,
				Error: "登录失败次数过多，请稍后再试。",
			})
			return
		}
		if !credsOK {
			g.renderLogin(w, r, http.StatusUnauthorized, LoginPageData{
				Next:  nextTarget,
				Error: invalidCredentialsMsg,
			})
			return
		}

		g.setSessionCookie(w, r, user)
		redirectRelative(w, nextTarget)

	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// HandleLogout clears the session cookie and redirects to the login page.
// Returns 404 Not Found when built-in authentication is disabled.
func (g *Guard) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if !g.enabled {
		http.NotFound(w, r)
		return
	}

	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	if err := g.CheckMutationOrigin(r); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   g.cookieSecure(r),
	})
	redirectRelative(w, "login")
}

// SanitizeNext validates a post-login redirect target against open-redirect
// attacks and subpath escapes. Only safe relative paths without scheme, host,
// leading '/', "//", '\', ':', ".." segments, or control characters are kept;
// everything else falls back to "./".
func SanitizeNext(raw string) string {
	if raw == "" {
		return "./"
	}
	if strings.ContainsAny(raw, "\\#") {
		return "./"
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "./"
		}
	}

	pathPart, _, _ := strings.Cut(raw, "?")
	if !isSafeRelativePath(pathPart) {
		return "./"
	}

	decodedPath, err := url.PathUnescape(pathPart)
	if err != nil {
		return "./"
	}
	for _, r := range decodedPath {
		if unicode.IsControl(r) {
			return "./"
		}
	}
	if strings.ContainsRune(decodedPath, '\\') || !isSafeRelativePath(decodedPath) {
		return "./"
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "./"
	}
	return raw
}

func isSafeRelativePath(p string) bool {
	if p == "" || p[0] == '/' {
		return false
	}
	if strings.Contains(p, "//") || strings.ContainsRune(p, ':') {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

func isExemptPath(r *http.Request) bool {
	if r.URL.RawPath != "" {
		return false
	}
	p := r.URL.Path
	if p == "/login" && (r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodPost) {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch p {
	case "/manifest.webmanifest", "/icon.svg", "/icon-180.png", "/icon-192.png", "/icon-512.png":
		return true
	default:
		return false
	}
}

type authResult uint8

const (
	authUnauthenticated authResult = iota
	authAuthenticated
	authRateLimited
)

func (g *Guard) authenticateRequest(w http.ResponseWriter, r *http.Request) (Identity, authResult) {
	if cookie, err := r.Cookie(CookieName); err == nil {
		if payload, user, ok := g.verifyCookieValue(cookie.Value); ok {
			if g.shouldRefreshCookie(payload) {
				g.setSessionCookie(w, r, user)
			}
			return user.identity(), authAuthenticated
		}
	}

	if username, pass, ok := r.BasicAuth(); ok {
		user, credsOK := g.verifyCredentials(username, pass)
		if !g.limiter.Attempt(clientRateLimitKey(r), credsOK) {
			return Identity{}, authRateLimited
		}
		if credsOK {
			return user.identity(), authAuthenticated
		}
	}
	return Identity{}, authUnauthenticated
}

func (g *Guard) verifyCredentials(username, password string) (userRecord, bool) {
	userHash := sha256.Sum256([]byte(username))
	passHash := sha256.Sum256([]byte(password))

	matchedIdx := -1
	matched := 0
	for i := range g.users {
		userOK := subtle.ConstantTimeCompare(userHash[:], g.users[i].userHash[:])
		passOK := subtle.ConstantTimeCompare(passHash[:], g.users[i].passHash[:])
		eq := userOK & passOK
		matchedIdx = subtle.ConstantTimeSelect(eq, i, matchedIdx)
		matched |= eq
	}
	if matched != 1 || matchedIdx < 0 {
		return userRecord{}, false
	}
	return g.users[matchedIdx], true
}

func computePasswordFingerprint(cookieSecret []byte, username, password string) ([passwordFingerprintLen]byte, string) {
	mac := hmac.New(sha256.New, cookieSecret)
	_, _ = mac.Write([]byte("pw|"))
	_, _ = mac.Write([]byte(username))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(password))
	sum := mac.Sum(nil)

	var fp [passwordFingerprintLen]byte
	copy(fp[:], sum[:passwordFingerprintLen])
	return fp, base64.RawURLEncoding.EncodeToString(fp[:])
}

type cookiePayload struct {
	User string `json:"user"`
	PF   string `json:"pf"`
	IAT  int64  `json:"iat"`
	EXP  int64  `json:"exp"`
}

func (g *Guard) mintCookieValue(user userRecord) (string, error) {
	now := g.clk.Now()
	iat := now.Unix()
	exp := now.Add(g.cookieTTL).Unix()
	if exp <= iat {
		exp = iat + 1
	}

	rawJSON, err := json.Marshal(cookiePayload{
		User: user.username,
		PF:   user.passFPBase64,
		IAT:  iat,
		EXP:  exp,
	})
	if err != nil {
		return "", err
	}

	payloadB64 := base64.RawURLEncoding.EncodeToString(rawJSON)
	signingInput := cookieVersion + "." + payloadB64
	mac := g.computeMAC(signingInput)
	sigB64 := base64.RawURLEncoding.EncodeToString(mac)
	return signingInput + "." + sigB64, nil
}

func (g *Guard) verifyCookieValue(value string) (cookiePayload, userRecord, bool) {
	var (
		zeroPayload cookiePayload
		zeroUser    userRecord
	)

	firstDot := strings.IndexByte(value, '.')
	if firstDot <= 0 {
		return zeroPayload, zeroUser, false
	}
	version := value[:firstDot]
	if version != cookieVersion {
		return zeroPayload, zeroUser, false
	}

	rest := value[firstDot+1:]
	secondDot := strings.IndexByte(rest, '.')
	if secondDot <= 0 || secondDot == len(rest)-1 {
		return zeroPayload, zeroUser, false
	}
	payloadB64 := rest[:secondDot]
	sigB64 := rest[secondDot+1:]
	if strings.ContainsRune(sigB64, '.') {
		return zeroPayload, zeroUser, false
	}

	gotMAC, err := base64.RawURLEncoding.Strict().DecodeString(sigB64)
	if err != nil || len(gotMAC) != sha256.Size {
		return zeroPayload, zeroUser, false
	}

	expectedMAC := g.computeMAC(version + "." + payloadB64)
	if !hmac.Equal(gotMAC, expectedMAC) {
		return zeroPayload, zeroUser, false
	}

	rawJSON, err := base64.RawURLEncoding.Strict().DecodeString(payloadB64)
	if err != nil {
		return zeroPayload, zeroUser, false
	}

	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	dec.DisallowUnknownFields()
	var payload cookiePayload
	if err := dec.Decode(&payload); err != nil {
		return zeroPayload, zeroUser, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return zeroPayload, zeroUser, false
	}

	idx, ok := g.usersByName[payload.User]
	if !ok {
		return zeroPayload, zeroUser, false
	}
	user := g.users[idx]

	gotPF, err := base64.RawURLEncoding.Strict().DecodeString(payload.PF)
	if err != nil || len(gotPF) != passwordFingerprintLen {
		return zeroPayload, zeroUser, false
	}
	if subtle.ConstantTimeCompare(gotPF, user.passFPBytes[:]) != 1 {
		return zeroPayload, zeroUser, false
	}

	now := g.clk.Now().Unix()
	if payload.EXP <= payload.IAT || now >= payload.EXP || payload.IAT > now+maxFutureIATSkewSec {
		return zeroPayload, zeroUser, false
	}

	return payload, user, true
}

func (g *Guard) computeMAC(signingInput string) []byte {
	mac := hmac.New(sha256.New, g.cookieSecret)
	_, _ = mac.Write([]byte(signingInput))
	return mac.Sum(nil)
}

func (g *Guard) shouldRefreshCookie(payload cookiePayload) bool {
	refreshAfter := min(maxSlidingRefreshAge, g.cookieTTL/2)
	refreshSec := int64(refreshAfter / time.Second)
	if refreshSec < 1 {
		refreshSec = 1
	}
	return g.clk.Now().Unix()-payload.IAT >= refreshSec
}

func (g *Guard) setSessionCookie(w http.ResponseWriter, r *http.Request, user userRecord) {
	val, err := g.mintCookieValue(user)
	if err != nil {
		return
	}
	ttlSec := int64(g.cookieTTL / time.Second)
	if ttlSec < 1 {
		ttlSec = 1
	} else if ttlSec > math.MaxInt32 {
		ttlSec = math.MaxInt32
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    val,
		Path:     "/",
		MaxAge:   int(ttlSec),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   g.cookieSecure(r),
	})
}

func (g *Guard) cookieSecure(r *http.Request) bool {
	switch g.cookieSecureMode {
	case config.CookieSecureTrue:
		return true
	case config.CookieSecureFalse:
		return false
	case config.CookieSecureAuto:
		if !IsUnixTransport(r.Context()) {
			return false
		}
		first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
		return strings.EqualFold(strings.TrimSpace(first), "https")
	default:
		return true
	}
}

func (g *Guard) respondUnauthenticated(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	if isHTMLNavigation(r) {
		target := "login"
		rel := strings.TrimPrefix(r.URL.Path, "/")
		if rel != "" {
			if r.URL.RawQuery != "" {
				rel += "?" + r.URL.RawQuery
			}
			safeNext := SanitizeNext(rel)
			if safeNext != "./" {
				target = "login?next=" + url.QueryEscape(safeNext)
			}
		}
		redirectRelative(w, target)
		return
	}

	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}

func (g *Guard) renderLogin(w http.ResponseWriter, r *http.Request, status int, data LoginPageData) {
	var buf bytes.Buffer
	if err := g.loginTmpl.Execute(&buf, data); err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

func isHTMLNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func redirectRelative(w http.ResponseWriter, location string) {
	// Set Location directly instead of http.Redirect so relative targets are
	// never rewritten to root-absolute paths (breaking reverse-proxy subpaths).
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}

func clientRateLimitKey(r *http.Request) string {
	if IsUnixTransport(r.Context()) {
		return unixRateLimitKey
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}
