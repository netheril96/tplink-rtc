package digest

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Challenge holds a validated RFC 2617 MD5 Digest authentication challenge.
type Challenge struct {
	Realm     string
	Nonce     string
	Algorithm string
}

// ParseChallenge parses an RFC 2617 WWW-Authenticate Digest challenge header.
// It fails fast if the scheme is not Digest, if the syntax is malformed, if
// realm or nonce is missing, or if an algorithm other than MD5 is specified.
func ParseChallenge(header string) (Challenge, error) {
	for i := 0; i < len(header); i++ {
		b := header[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return Challenge{}, errors.New("digest: header contains control characters")
		}
	}

	s := strings.Trim(header, " \t")
	if len(s) < len("Digest") || !strings.EqualFold(s[:len("Digest")], "Digest") {
		return Challenge{}, errors.New("digest: unsupported authentication scheme")
	}
	rest := s[len("Digest"):]
	if len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
		return Challenge{}, errors.New("digest: expected whitespace after Digest scheme")
	}
	rest = strings.TrimLeft(rest, " \t")
	if rest == "" {
		return Challenge{}, errors.New("digest: empty challenge parameters")
	}

	var (
		ch         Challenge
		hasRealm   bool
		hasNonce   bool
		hasAlg     bool
		i          = 0
		n          = len(rest)
	)

	for i < n {
		// Skip whitespace before parameter name.
		for i < n && isSpace(rest[i]) {
			i++
		}
		if i >= n {
			break
		}

		// Parse parameter key (HTTP token).
		keyStart := i
		for i < n && isTokenChar(rest[i]) {
			i++
		}
		key := rest[keyStart:i]
		if key == "" {
			return Challenge{}, fmt.Errorf("digest: expected parameter name at offset %d", keyStart)
		}

		for i < n && isSpace(rest[i]) {
			i++
		}
		if i >= n || rest[i] != '=' {
			return Challenge{}, fmt.Errorf("digest: expected '=' after parameter %q", key)
		}
		i++ // consume '='

		for i < n && isSpace(rest[i]) {
			i++
		}
		if i >= n {
			return Challenge{}, fmt.Errorf("digest: missing value for parameter %q", key)
		}

		var val string
		if rest[i] == '"' {
			var err error
			val, i, err = parseQuotedString(rest, i)
			if err != nil {
				return Challenge{}, fmt.Errorf("digest: parameter %q: %w", key, err)
			}
		} else {
			valStart := i
			for i < n && rest[i] != ',' && !isSpace(rest[i]) {
				if rest[i] == '"' {
					return Challenge{}, fmt.Errorf("digest: unexpected quote in unquoted value for %q", key)
				}
				i++
			}
			val = rest[valStart:i]
			if val == "" {
				return Challenge{}, fmt.Errorf("digest: empty unquoted value for parameter %q", key)
			}
		}

		switch strings.ToLower(key) {
		case "realm":
			if hasRealm {
				return Challenge{}, errors.New("digest: duplicate realm parameter")
			}
			hasRealm = true
			ch.Realm = val
		case "nonce":
			if hasNonce {
				return Challenge{}, errors.New("digest: duplicate nonce parameter")
			}
			hasNonce = true
			ch.Nonce = val
		case "algorithm":
			if hasAlg {
				return Challenge{}, errors.New("digest: duplicate algorithm parameter")
			}
			hasAlg = true
			if !strings.EqualFold(val, "MD5") {
				return Challenge{}, fmt.Errorf("digest: unsupported algorithm %q (only MD5 is supported)", val)
			}
			ch.Algorithm = "MD5"
		}

		// Expect end of header or comma separator before the next parameter.
		for i < n && isSpace(rest[i]) {
			i++
		}
		if i < n {
			if rest[i] != ',' {
				return Challenge{}, fmt.Errorf("digest: expected ',' after parameter %q", key)
			}
			i++ // consume ','
			// Reject trailing comma with nothing after it.
			for i < n && isSpace(rest[i]) {
				i++
			}
			if i >= n {
				return Challenge{}, errors.New("digest: trailing comma in challenge")
			}
		}
	}

	if ch.Realm == "" {
		return Challenge{}, errors.New("digest: missing or empty realm")
	}
	if ch.Nonce == "" {
		return Challenge{}, errors.New("digest: missing or empty nonce")
	}
	if ch.Algorithm == "" {
		ch.Algorithm = "MD5"
	}

	return ch, nil
}

// Authorize builds an RFC 2617 MD5 Digest Authorization header value matching
// the TP-Link RTSP/MULTITRANS wire format:
//
//	Digest username="...", realm="...", nonce="...", uri="...", response="..."
func Authorize(username, password, method, uri string, ch Challenge) string {
	ha1 := md5Hex(username + ":" + ch.Realm + ":" + password)
	ha2 := md5Hex(method + ":" + uri)
	response := md5Hex(ha1 + ":" + ch.Nonce + ":" + ha2)

	return fmt.Sprintf(
		`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
		escapeQuoted(username),
		escapeQuoted(ch.Realm),
		escapeQuoted(ch.Nonce),
		escapeQuoted(uri),
		response,
	)
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func parseQuotedString(s string, start int) (string, int, error) {
	// s[start] is guaranteed to be '"'.
	var b strings.Builder
	i := start + 1
	for i < len(s) {
		c := s[i]
		if c == '\\' {
			i++
			if i >= len(s) {
				return "", i, errors.New("unterminated escape sequence in quoted string")
			}
			b.WriteByte(s[i])
			i++
			continue
		}
		if c == '"' {
			return b.String(), i + 1, nil
		}
		b.WriteByte(c)
		i++
	}
	return "", i, errors.New("unterminated quoted string")
}

func escapeQuoted(s string) string {
	if !strings.ContainsAny(s, `\"`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' || s[i] == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t'
}

// isTokenChar reports whether b is a valid HTTP tchar (RFC 7230 section 3.2.6).
func isTokenChar(b byte) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}
