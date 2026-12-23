package digest

import (
	"crypto/md5"
	"fmt"
	"testing"
)

func TestParseChallengeValid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header string
		want   Challenge
	}{
		{
			name:   "typical TP-Link header",
			header: `Digest realm="TP-Link IP-Camera", nonce="64f8a9c1b2e3d405"`,
			want: Challenge{
				Realm:     "TP-Link IP-Camera",
				Nonce:     "64f8a9c1b2e3d405",
				Algorithm: "MD5",
			},
		},
		{
			name:   "reordered with extra fields and quoted commas",
			header: `Digest stale=FALSE, qop="auth,auth-int", nonce="abc123", domain="/stream1", realm="Cam, Living Room", algorithm=MD5`,
			want: Challenge{
				Realm:     "Cam, Living Room",
				Nonce:     "abc123",
				Algorithm: "MD5",
			},
		},
		{
			name:   "case-insensitive scheme keys and lowercase md5",
			header: `  digest   REALM="my-realm", NONCE="n1", ALGORITHM="md5"  `,
			want: Challenge{
				Realm:     "my-realm",
				Nonce:     "n1",
				Algorithm: "MD5",
			},
		},
		{
			name:   "unquoted values and tight commas",
			header: `Digest realm=tplink,nonce=deadbeef,algorithm=MD5`,
			want: Challenge{
				Realm:     "tplink",
				Nonce:     "deadbeef",
				Algorithm: "MD5",
			},
		},
		{
			name:   "whitespace around equals and commas",
			header: "Digest\trealm = \"r1\" ,\tnonce = \"n1\" , stale = FALSE",
			want: Challenge{
				Realm:     "r1",
				Nonce:     "n1",
				Algorithm: "MD5",
			},
		},
		{
			name:   "escaped quotes and backslashes inside quoted strings",
			header: `Digest realm="TP-\"Link\"\\Cam", nonce="n=1,2"`,
			want: Challenge{
				Realm:     `TP-"Link"\Cam`,
				Nonce:     "n=1,2",
				Algorithm: "MD5",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseChallenge(tc.header)
			if err != nil {
				t.Fatalf("ParseChallenge(%q) unexpected error: %v", tc.header, err)
			}
			if got != tc.want {
				t.Fatalf("ParseChallenge(%q) = %+v, want %+v", tc.header, got, tc.want)
			}
		})
	}
}

func TestParseChallengeInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header string
	}{
		{name: "empty header", header: ""},
		{name: "whitespace only", header: "   \t  "},
		{name: "Basic scheme", header: `Basic realm="TP-Link"`},
		{name: "Bearer scheme", header: `Bearer token="abc"`},
		{name: "Digest without params", header: "Digest"},
		{name: "Digest with only spaces", header: "Digest   "},
		{name: "Digest without space separator", header: `Digestrealm="a", nonce="b"`},
		{name: "missing realm", header: `Digest nonce="12345"`},
		{name: "empty realm", header: `Digest realm="", nonce="12345"`},
		{name: "missing nonce", header: `Digest realm="TP-Link"`},
		{name: "empty nonce", header: `Digest realm="TP-Link", nonce=""`},
		{name: "unsupported SHA-256", header: `Digest realm="r", nonce="n", algorithm=SHA-256`},
		{name: "unsupported SHA-256 quoted", header: `Digest realm="r", nonce="n", algorithm="SHA-256"`},
		{name: "unsupported MD5-sess", header: `Digest realm="r", nonce="n", algorithm=MD5-sess`},
		{name: "empty algorithm", header: `Digest realm="r", nonce="n", algorithm=""`},
		{name: "duplicate realm", header: `Digest realm="a", nonce="n", realm="b"`},
		{name: "duplicate nonce", header: `Digest realm="a", nonce="n1", nonce="n2"`},
		{name: "duplicate algorithm", header: `Digest realm="a", nonce="n", algorithm=MD5, algorithm=MD5`},
		{name: "unterminated quote", header: `Digest realm="unterminated, nonce="n"`},
		{name: "unterminated escape in quote", header: `Digest realm="a\`},
		{name: "missing comma between params", header: `Digest realm="a" nonce="b"`},
		{name: "garbage after closing quote", header: `Digest realm="a"extra, nonce="b"`},
		{name: "missing equals", header: `Digest realm, nonce="b"`},
		{name: "missing value at EOF", header: `Digest realm="a", nonce=`},
		{name: "empty unquoted value", header: `Digest realm=, nonce="b"`},
		{name: "trailing comma", header: `Digest realm="a", nonce="b",`},
		{name: "quote inside unquoted value", header: `Digest realm=a"b, nonce="n"`},
		{name: "CRLF injection", header: "Digest realm=\"a\", nonce=\"n\"\r\nEvil: 1"},
		{name: "NUL byte", header: "Digest realm=\"a\x00\", nonce=\"n\""},
		{name: "BEL ASCII control char", header: "Digest realm=\"a\x07\", nonce=\"n\""},
		{name: "ESC ASCII control char", header: "Digest realm=\"a\x1b\", nonce=\"n\""},
		{name: "DEL ASCII control char", header: "Digest realm=\"a\x7f\", nonce=\"n\""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseChallenge(tc.header)
			if err == nil {
				t.Fatalf("ParseChallenge(%q) unexpectedly succeeded with %+v", tc.header, got)
			}
		})
	}
}

func TestAuthorizeGoldenVectors(t *testing.T) {
	t.Parallel()

	t.Run("TP-Link MULTITRANS parity with go2rtc protocol", func(t *testing.T) {
		t.Parallel()

		user := "admin"
		pass := "camera-password"
		realm := "TP-Link IP-Camera"
		nonce := "64f8a9c1b2e3d405"
		method := "MULTITRANS"
		uri := "rtsp://127.0.0.1/multitrans"

		// Independent reference calculation matching go2rtc/internal/tplinkipc/protocol.go.
		ha1 := md5.Sum(fmt.Appendf(nil, "%s:%s:%s", user, realm, pass))
		ha2 := md5.Sum(fmt.Appendf(nil, "%s:%s", method, uri))
		resp := md5.Sum(fmt.Appendf(nil, "%x:%s:%x", ha1, nonce, ha2))
		want := fmt.Sprintf(
			`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%x"`,
			user, realm, nonce, uri, resp,
		)

		ch, err := ParseChallenge(`Digest realm="TP-Link IP-Camera", nonce="64f8a9c1b2e3d405"`)
		if err != nil {
			t.Fatalf("ParseChallenge failed: %v", err)
		}

		got := Authorize(user, pass, method, uri, ch)
		if got != want {
			t.Fatalf("Authorize() =\n  %s\nwant:\n  %s", got, want)
		}
	})

	t.Run("RFC 2069/2617 static golden vector", func(t *testing.T) {
		t.Parallel()

		// Independently verified RFC 2069 / RFC 2617 (no-qop) MD5 vector:
		// HA1 = MD5("Mufasa:testrealm@host.com:Circle Of Life") = 939e7578ed9e3c518a452acee763bce9
		// HA2 = MD5("GET:/dir/index.html")                      = 39aff3a2bab6126f332b942af96d3366
		// Response = MD5("939e7578ed9e3c518a452acee763bce9:dcd98b7102dd2f0e8b11d0f600bfb0c093:39aff3a2bab6126f332b942af96d3366")
		//          = 670fd8c2df070c60b045671b8b24ff02
		ch := Challenge{
			Realm:     "testrealm@host.com",
			Nonce:     "dcd98b7102dd2f0e8b11d0f600bfb0c093",
			Algorithm: "MD5",
		}
		got := Authorize("Mufasa", "Circle Of Life", "GET", "/dir/index.html", ch)
		want := `Digest username="Mufasa", realm="testrealm@host.com", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", uri="/dir/index.html", response="670fd8c2df070c60b045671b8b24ff02"`
		if got != want {
			t.Fatalf("Authorize() =\n  %s\nwant:\n  %s", got, want)
		}
	})

	t.Run("escapes quotes and backslashes in formatted header", func(t *testing.T) {
		t.Parallel()

		ch := Challenge{
			Realm:     `realm"1\2`,
			Nonce:     "nonce1",
			Algorithm: "MD5",
		}
		got := Authorize(`user"a\b`, "pass", "DESCRIBE", "rtsp://10.0.0.1:554/stream1", ch)
		ha1 := md5.Sum([]byte(`user"a\b:realm"1\2:pass`))
		ha2 := md5.Sum([]byte("DESCRIBE:rtsp://10.0.0.1:554/stream1"))
		resp := md5.Sum(fmt.Appendf(nil, "%x:nonce1:%x", ha1, ha2))
		want := fmt.Sprintf(
			`Digest username="user\"a\\b", realm="realm\"1\\2", nonce="nonce1", uri="rtsp://10.0.0.1:554/stream1", response="%x"`,
			resp,
		)
		if got != want {
			t.Fatalf("Authorize() =\n  %s\nwant:\n  %s", got, want)
		}
	})
}
