package auth

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// OriginChecker validates Origin and Sec-Fetch-Site headers for WebSocket
// upgrades (CSWSH defense) and state-changing HTTP mutations (CSRF defense).
// It runs unconditionally even when built-in authentication is disabled.
type OriginChecker struct {
	allowedOrigins       map[string]struct{}
	allowMissingWSOrigin bool
}

// NewOriginChecker constructs an OriginChecker from configured allowed origins
// and the WebSocket missing-Origin policy.
func NewOriginChecker(allowedOrigins []string, allowMissingWSOrigin bool) (*OriginChecker, error) {
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for i, raw := range allowedOrigins {
		_, _, canonical, err := canonicalizeOrigin(raw)
		if err != nil {
			return nil, fmt.Errorf("allowed_origins[%d] %q: %w", i, raw, err)
		}
		allowed[canonical] = struct{}{}
	}
	return &OriginChecker{
		allowedOrigins:       allowed,
		allowMissingWSOrigin: allowMissingWSOrigin,
	}, nil
}

// CheckWSOrigin enforces Origin and Sec-Fetch-Site rules on WebSocket upgrades.
// Browsers always send Origin on WebSocket upgrades, so a missing Origin is
// rejected unless allowMissingWSOrigin was explicitly configured.
func (c *OriginChecker) CheckWSOrigin(r *http.Request) error {
	origins := r.Header.Values("Origin")
	isCrossSite := isCrossSiteFetch(r)

	if len(origins) == 0 {
		if isCrossSite {
			return errors.New("cross-site WebSocket upgrade rejected")
		}
		if !c.allowMissingWSOrigin {
			return errors.New("missing Origin header on WebSocket upgrade")
		}
		return nil
	}
	if len(origins) > 1 {
		return errors.New("multiple Origin headers are not allowed")
	}

	return c.validatePresentOrigin(origins[0], r.Host, isCrossSite)
}

// CheckMutationOrigin enforces Origin and Sec-Fetch-Site rules on state-changing
// HTTP requests (POST /api/ptz, POST /login, POST /logout).
//
// If Origin is present, it must match an explicitly allowed origin or r.Host
// (while respecting Sec-Fetch-Site: cross-site). If Origin is absent, the
// request is rejected when Sec-Fetch-Site is cross-site OR when the auth cookie
// is present, while permitting cookie-less non-browser Basic Auth or UDS CLI calls.
func (c *OriginChecker) CheckMutationOrigin(r *http.Request) error {
	origins := r.Header.Values("Origin")
	isCrossSite := isCrossSiteFetch(r)

	if len(origins) == 0 {
		if isCrossSite {
			return errors.New("cross-site request rejected")
		}
		if _, err := r.Cookie(CookieName); err == nil {
			return errors.New("missing Origin header on cookie-authenticated mutation")
		}
		return nil
	}
	if len(origins) > 1 {
		return errors.New("multiple Origin headers are not allowed")
	}

	return c.validatePresentOrigin(origins[0], r.Host, isCrossSite)
}

func (c *OriginChecker) validatePresentOrigin(rawOrigin, reqHost string, isCrossSite bool) error {
	scheme, originHostPort, canonical, err := canonicalizeOrigin(rawOrigin)
	if err != nil {
		return fmt.Errorf("invalid Origin header: %w", err)
	}

	// Explicitly allowed origins override Sec-Fetch-Site: cross-site.
	if _, ok := c.allowedOrigins[canonical]; ok {
		return nil
	}

	if isCrossSite {
		return errors.New("cross-site request rejected")
	}

	reqHostPort, err := canonicalizeRequestHost(reqHost, scheme)
	if err != nil {
		return fmt.Errorf("invalid request Host header: %w", err)
	}

	if originHostPort != reqHostPort {
		return fmt.Errorf("Origin %q does not match Host %q", canonical, reqHost)
	}
	return nil
}

func isCrossSiteFetch(r *http.Request) bool {
	for _, v := range r.Header.Values("Sec-Fetch-Site") {
		if strings.EqualFold(strings.TrimSpace(v), "cross-site") {
			return true
		}
	}
	return false
}

func canonicalizeOrigin(raw string) (scheme, hostPort, canonical string, err error) {
	if raw == "" {
		return "", "", "", errors.New("empty origin")
	}
	if hasWhitespaceOrControl(raw) {
		return "", "", "", errors.New("origin contains whitespace or control characters")
	}
	if strings.ContainsRune(raw, '#') {
		return "", "", "", errors.New("origin must not contain fragment")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", err
	}
	scheme = strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", "", fmt.Errorf("unsupported origin scheme %q", u.Scheme)
	}
	if u.User != nil {
		return "", "", "", errors.New("origin must not contain userinfo")
	}
	if u.Host == "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return "", "", "", errors.New("origin missing valid host")
	}
	if u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", "", errors.New("origin must not contain path, query, or fragment")
	}

	host, err := normalizeHost(u.Hostname(), strings.HasPrefix(u.Host, "["))
	if err != nil {
		return "", "", "", err
	}

	port := u.Port()
	if port != "" {
		port, err = normalizePort(port, scheme)
		if err != nil {
			return "", "", "", err
		}
	}

	hostPort = formatHostPort(host, port)
	canonical = scheme + "://" + hostPort
	return scheme, hostPort, canonical, nil
}

func canonicalizeRequestHost(reqHost, scheme string) (string, error) {
	if reqHost == "" {
		return "", errors.New("empty Host header")
	}
	if hasWhitespaceOrControl(reqHost) {
		return "", errors.New("Host header contains whitespace or control characters")
	}

	var (
		rawHost   string
		port      string
		hasPort   bool
		bracketed bool
	)

	if h, p, err := net.SplitHostPort(reqHost); err == nil {
		rawHost = h
		port = p
		hasPort = true
		bracketed = strings.HasPrefix(reqHost, "[")
	} else {
		if strings.HasPrefix(reqHost, "[") && strings.HasSuffix(reqHost, "]") {
			rawHost = reqHost[1 : len(reqHost)-1]
			bracketed = true
		} else if strings.ContainsAny(reqHost, ":[]") {
			return "", fmt.Errorf("malformed Host %q", reqHost)
		} else {
			rawHost = reqHost
		}
	}

	if rawHost == "" {
		return "", errors.New("empty host")
	}

	host, err := normalizeHost(rawHost, bracketed)
	if err != nil {
		return "", err
	}

	if hasPort {
		port, err = normalizePort(port, scheme)
		if err != nil {
			return "", err
		}
	}

	return formatHostPort(host, port), nil
}

func normalizeHost(host string, bracketed bool) (string, error) {
	if bracketed {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", fmt.Errorf("invalid IPv6 host %q", host)
		}
		return addr.String(), nil
	}
	if strings.ContainsAny(host, "@\\[]/:") {
		return "", fmt.Errorf("invalid host %q", host)
	}
	return strings.ToLower(host), nil
}

func normalizePort(port, scheme string) (string, error) {
	if port == "" {
		return "", errors.New("empty port")
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return "", fmt.Errorf("non-numeric port %q", port)
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("port %q out of range", port)
	}
	if (scheme == "http" && n == 80) || (scheme == "https" && n == 443) {
		return "", nil
	}
	return strconv.Itoa(n), nil
}

func formatHostPort(host, port string) string {
	if strings.ContainsRune(host, ':') {
		if port == "" {
			return "[" + host + "]"
		}
		return "[" + host + "]:" + port
	}
	if port == "" {
		return host
	}
	return host + ":" + port
}

func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
