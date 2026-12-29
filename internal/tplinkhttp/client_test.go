package tplinkhttp

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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

func (c *fakeClock) NewTimer(time.Duration) clock.Timer   { panic("unused in tplinkhttp tests") }
func (c *fakeClock) NewTicker(time.Duration) clock.Ticker { panic("unused in tplinkhttp tests") }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func testCameras() map[config.CameraName]config.CameraConfig {
	return map[config.CameraName]config.CameraConfig{
		"cam1": {
			Host:     "10.88.40.31",
			RTSPPort: 554,
			User:     "admin",
			Password: config.NewSecretString("pass:with:colons-测试"),
		},
		"cam2": {
			Host:     "10.88.40.32",
			RTSPPort: 554,
			User:     "viewer",
			Password: config.NewSecretString("other-secret"),
		},
	}
}

func mustDateRange(t *testing.T, start, end string) DateRange {
	t.Helper()
	dr, err := ParseDateRange(start, end)
	if err != nil {
		t.Fatalf("ParseDateRange(%q, %q) failed: %v", start, end, err)
	}
	return dr
}

func mustTZ(t *testing.T, raw string) TimezoneOffset {
	t.Helper()
	tz, err := ParseTimezoneOffset(raw)
	if err != nil {
		t.Fatalf("ParseTimezoneOffset(%q) failed: %v", raw, err)
	}
	return tz
}

func mustTimeRange(t *testing.T, start, end int64) TimeRange {
	t.Helper()
	tr, err := ParseTimeRange(start, end)
	if err != nil {
		t.Fatalf("ParseTimeRange(%d, %d) failed: %v", start, end, err)
	}
	return tr
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func readBodyString(t *testing.T, r io.ReadCloser) string {
	t.Helper()
	if r == nil {
		return ""
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	return string(b)
}

func TestParseDateRange(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		name  string
		start string
		end   string
	}{
		{name: "single_day", start: "20261224", end: "20261224"},
		{name: "normal_month", start: "20261124", end: "20261224"},
		{name: "leap_day", start: "20240228", end: "20240229"},
		{name: "exact_366_days_leap", start: "20240101", end: "20250101"},
		{name: "exact_366_days_non_leap", start: "20250101", end: "20260102"},
	}
	for _, tc := range validCases {
		tc := tc
		t.Run("valid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			dr, err := ParseDateRange(tc.start, tc.end)
			if err != nil {
				t.Fatalf("ParseDateRange(%q, %q) unexpected error: %v", tc.start, tc.end, err)
			}
			if dr.Start() != tc.start || dr.End() != tc.end {
				t.Fatalf("got (%q, %q), want (%q, %q)", dr.Start(), dr.End(), tc.start, tc.end)
			}
		})
	}

	invalidCases := []struct {
		name  string
		start string
		end   string
	}{
		{name: "empty_start", start: "", end: "20261224"},
		{name: "empty_end", start: "20261224", end: ""},
		{name: "short", start: "2026122", end: "20261224"},
		{name: "dashes", start: "2026-12-24", end: "2026-12-25"},
		{name: "non_digit", start: "2026122a", end: "20261225"},
		{name: "non_leap_feb29", start: "20260229", end: "20260301"},
		{name: "month_13", start: "20261301", end: "20261302"},
		{name: "apr_31", start: "20260430", end: "20260431"},
		{name: "start_after_end", start: "20261225", end: "20261224"},
		{name: "span_367_leap", start: "20240101", end: "20250102"},
		{name: "span_367_non_leap", start: "20250101", end: "20260103"},
		{name: "extreme_span_no_overflow", start: "00010101", end: "99991231"},
	}
	for _, tc := range invalidCases {
		tc := tc
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseDateRange(tc.start, tc.end); !errors.Is(err, ErrInvalidRange) {
				t.Fatalf("ParseDateRange(%q, %q) err = %v, want ErrInvalidRange", tc.start, tc.end, err)
			}
		})
	}
}

func TestParseTimezoneOffset(t *testing.T) {
	t.Parallel()

	valid := []string{
		"GMT+00:00",
		"GMT-00:00",
		"GMT+08:00",
		"GMT-05:30",
		"GMT+09:45",
		"GMT+00:15",
		"GMT+14:00",
		"GMT-14:45",
	}
	for _, raw := range valid {
		raw := raw
		t.Run("valid/"+raw, func(t *testing.T) {
			t.Parallel()
			tz, err := ParseTimezoneOffset(raw)
			if err != nil {
				t.Fatalf("ParseTimezoneOffset(%q) unexpected error: %v", raw, err)
			}
			if tz.String() != raw {
				t.Fatalf("String() = %q, want %q", tz.String(), raw)
			}
		})
	}

	invalid := []string{
		"",
		"UTC+08:00",
		"GMT+8:00",
		"GMT08:00",
		"GMT+15:00",
		"GMT-15:00",
		"GMT+20:00",
		"GMT+08:10",
		"GMT+08:60",
		"GMT+08:00 ",
		" GMT+08:00",
		"GMT+08:00\n",
		"gmt+08:00",
	}
	for _, raw := range invalid {
		raw := raw
		t.Run("invalid/"+raw, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseTimezoneOffset(raw); !errors.Is(err, ErrInvalidTimezone) {
				t.Fatalf("ParseTimezoneOffset(%q) err = %v, want ErrInvalidTimezone", raw, err)
			}
		})
	}
}

func TestParseTimeRange(t *testing.T) {
	t.Parallel()

	if tr, err := ParseTimeRange(1, 2); err != nil || tr.Start() != 1 || tr.End() != 2 {
		t.Fatalf("ParseTimeRange(1, 2) = (%v, %v)", tr, err)
	}
	const max48h = 48 * 3600
	if tr, err := ParseTimeRange(1798041600, 1798041600+max48h); err != nil || tr.End()-tr.Start() != max48h {
		t.Fatalf("ParseTimeRange(exact 48h) = (%v, %v)", tr, err)
	}

	invalid := []struct {
		name       string
		start, end int64
	}{
		{name: "zero_start", start: 0, end: 100},
		{name: "negative_start", start: -10, end: 100},
		{name: "equal", start: 100, end: 100},
		{name: "reversed", start: 200, end: 100},
		{name: "exceeds_48h_by_1s", start: 1798041600, end: 1798041600 + max48h + 1},
	}
	for _, tc := range invalid {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseTimeRange(tc.start, tc.end); !errors.Is(err, ErrInvalidRange) {
				t.Fatalf("ParseTimeRange(%d, %d) err = %v, want ErrInvalidRange", tc.start, tc.end, err)
			}
		})
	}
}

func TestZeroValueInputsAndUnknownCamera(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("should not be called")
	})))

	if _, err := c.SearchDates(context.Background(), "cam1", DateRange{}, mustTZ(t, "GMT+08:00"), false); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("zero DateRange err = %v, want ErrInvalidRange", err)
	}
	if _, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), TimezoneOffset{}, false); !errors.Is(err, ErrInvalidTimezone) {
		t.Fatalf("zero TimezoneOffset err = %v, want ErrInvalidTimezone", err)
	}
	if _, err := c.SearchDates(context.Background(), "unknown", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("unknown cam SearchDates err = %v, want ErrCameraNotFound", err)
	}
	if _, err := c.GetEvents(context.Background(), "cam1", TimeRange{}, false); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("zero TimeRange err = %v, want ErrInvalidRange", err)
	}
	if _, err := c.GetEvents(context.Background(), "unknown", mustTimeRange(t, 1000, 2000), false); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("unknown cam GetEvents err = %v, want ErrCameraNotFound", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls, got %d", calls.Load())
	}
}

func TestEncodeURIComponentAndWireDSPath(t *testing.T) {
	t.Parallel()

	// Real TP-Link stok from protocol capture must remain completely unescaped.
	const realStok = "sJCCv!sEeeODWeix*7l7vz9Viv(WNs(0"
	if got := encodeURIComponent(realStok); got != realStok {
		t.Fatalf("encodeURIComponent(%q) = %q, want unchanged", realStok, got)
	}

	// Verify exact ECMA-262 unescaped set and uppercase percent-encoding of reserved/UTF-8 bytes.
	const allUnescaped = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	if got := encodeURIComponent(allUnescaped); got != allUnescaped {
		t.Fatalf("unescaped set altered: got %q", got)
	}
	const trickyStok = "a+b/c=d?e#f&g%h i:j!*(~')-_.中"
	const wantEncoded = "a%2Bb%2Fc%3Dd%3Fe%23f%26g%25h%20i%3Aj!*(~')-_.%E4%B8%AD"
	if got := encodeURIComponent(trickyStok); got != wantEncoded {
		t.Fatalf("encodeURIComponent(%q) = %q, want %q", trickyStok, got, wantEncoded)
	}

	// Verify that net/http preserves the exact encoded /stok=<encoded>/ds path on the wire.
	var gotRequestURI string
	step := 0
	c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		step++
		switch step {
		case 1:
			return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"N1","md5_encrypt_type":1},"error_code":-40401}`), nil
		case 2:
			body, _ := json.Marshal(map[string]any{"user_group": "root", "stok": trickyStok, "error_code": 0})
			return jsonResponse(http.StatusOK, string(body)), nil
		case 3:
			gotRequestURI = req.URL.RequestURI()
			return jsonResponse(http.StatusOK, `{"playback":{"search_results":[]},"error_code":0}`), nil
		default:
			t.Fatalf("unexpected request #%d: %s", step, req.URL.String())
			return nil, nil
		}
	})))

	if _, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false); err != nil {
		t.Fatalf("SearchDates failed: %v", err)
	}
	wantURI := "/stok=" + wantEncoded + "/ds"
	if gotRequestURI != wantURI {
		t.Fatalf("wire RequestURI = %q, want %q", gotRequestURI, wantURI)
	}
}

func TestMD5LoginExactnessAndSearchDates(t *testing.T) {
	t.Parallel()

	const (
		nonce = "L2X4trZ7"
		stok  = "sJCCv!sEeeODWeix*7l7vz9Viv(WNs(0"
	)
	wantMD5 := md5Hex("pass:with:colons-测试:" + nonce)

	var step atomic.Int32
	c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := step.Add(1)
		if req.Method != http.MethodPost {
			t.Errorf("step %d: method = %s, want POST", n, req.Method)
		}
		if req.URL.Host != "10.88.40.31:80" {
			t.Errorf("step %d: host = %q, want 10.88.40.31:80", n, req.URL.Host)
		}
		body := readBodyString(t, req.Body)

		switch n {
		case 1:
			if req.URL.Path != "/" {
				t.Errorf("step 1 path = %q, want /", req.URL.Path)
			}
			if body != `{"method":"do","login":{}}` {
				t.Errorf("step 1 body = %s", body)
			}
			return jsonResponse(http.StatusUnauthorized, fmt.Sprintf(`{
				"data": {
					"code": -40401,
					"encrypt_type": ["1", "2"],
					"key": "ignored-rsa-key",
					"nonce": %q,
					"md5_encrypt_type": 1
				},
				"error_code": -40401
			}`, nonce)), nil

		case 2:
			if req.URL.Path != "/" {
				t.Errorf("step 2 path = %q, want /", req.URL.Path)
			}
			var parsed struct {
				Method string `json:"method"`
				Login  struct {
					Username       string `json:"username"`
					Password       string `json:"password"`
					EncryptType    string `json:"encrypt_type"`
					MD5EncryptType string `json:"md5_encrypt_type"`
				} `json:"login"`
			}
			if err := json.Unmarshal([]byte(body), &parsed); err != nil {
				t.Fatalf("unmarshal step 2 body: %v", err)
			}
			if parsed.Method != "do" ||
				parsed.Login.Username != "admin" ||
				parsed.Login.Password != wantMD5 ||
				parsed.Login.EncryptType != "2" ||
				parsed.Login.MD5EncryptType != "1" {
				t.Fatalf("step 2 body mismatch: %+v (want password %q)", parsed, wantMD5)
			}
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"user_group":"root","stok":%q,"error_code":0}`, stok)), nil

		case 3:
			wantURI := "/stok=" + stok + "/ds"
			if req.URL.RequestURI() != wantURI {
				t.Errorf("step 3 URI = %q, want %q", req.URL.RequestURI(), wantURI)
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(body), &parsed); err != nil {
				t.Fatalf("unmarshal step 3 body: %v", err)
			}
			if body != `{"method":"do","playback":{"search_year_utility":{"start_date":"20261124","end_date":"20261224","timezone":"GMT+08:00","channel":[0]}}}` {
				t.Errorf("step 3 body = %s", body)
			}
			return jsonResponse(http.StatusOK, `{
				"playback": {
					"search_results": [
						{"search_results_3": {"date": "20261225"}},
						{"search_results_1": {"date": "20261223"}},
						{"search_results_2": {"date": "20261224"}},
						{"search_results_4": {"date": "20261224"}}
					]
				},
				"error_code": 0
			}`), nil

		default:
			t.Fatalf("unexpected request #%d", n)
			return nil, nil
		}
	})))

	dates, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261124", "20261224"), mustTZ(t, "GMT+08:00"), false)
	if err != nil {
		t.Fatalf("SearchDates failed: %v", err)
	}
	wantDates := []string{"20261223", "20261224", "20261225"}
	if !slices.Equal(dates, wantDates) {
		t.Fatalf("dates = %v, want %v", dates, wantDates)
	}
}

func TestMD5UnsupportedFailFastWithoutStep2(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
	}{
		{
			name: "md5_encrypt_type_missing",
			body: `{"data":{"nonce":"abc","encrypt_type":["1","2"]},"error_code":-40401}`,
		},
		{
			name: "md5_encrypt_type_zero",
			body: `{"data":{"nonce":"abc","md5_encrypt_type":0},"error_code":-40401}`,
		},
		{
			name: "md5_encrypt_type_two",
			body: `{"data":{"nonce":"abc","md5_encrypt_type":2},"error_code":-40401}`,
		},
		{
			name: "empty_nonce",
			body: `{"data":{"nonce":"","md5_encrypt_type":1},"error_code":-40401}`,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32
			c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return jsonResponse(http.StatusUnauthorized, tc.body), nil
			})))

			_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false)
			if !errors.Is(err, ErrUnsupportedAuth) {
				t.Fatalf("err = %v, want ErrUnsupportedAuth", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("expected exactly 1 HTTP call (no Step 2 attempt), got %d", calls.Load())
			}
		})
	}
}

func TestEmptyStokNeverIssuedToDS(t *testing.T) {
	t.Parallel()

	var dsCalled atomic.Bool
	step := 0
	c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/ds") {
			dsCalled.Store(true)
		}
		step++
		switch step {
		case 1:
			return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
		case 2:
			return jsonResponse(http.StatusOK, `{"user_group":"root","stok":"","error_code":0}`), nil
		default:
			t.Fatalf("unexpected call %d", step)
			return nil, nil
		}
	})))

	_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false)
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("err = %v, want ErrProtocol", err)
	}
	if dsCalled.Load() {
		t.Fatal("/ds must never be called when login returns empty stok")
	}
}

func TestSanitizeHTTPErrorRedactsStokAndBlocksRedirects(t *testing.T) {
	t.Parallel()

	const secretStok = "SUPER_SECRET_STOK+VALUE/123"
	encodedStok := encodeURIComponent(secretStok)

	t.Run("url_error_redacts_stok", func(t *testing.T) {
		t.Parallel()

		step := 0
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			step++
			switch step {
			case 1:
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			case 2:
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":%q,"error_code":0}`, secretStok)), nil
			case 3:
				// Return a raw transport error; http.Client wraps it in *url.Error containing req.URL with stok.
				return nil, errors.New("dial tcp 10.88.40.31:80: connection refused")
			default:
				return nil, errors.New("unexpected")
			}
		})))

		_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false)
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), secretStok) || strings.Contains(err.Error(), encodedStok) || strings.Contains(err.Error(), "/stok=") {
			t.Fatalf("error leaked stok/URL: %q", err.Error())
		}
		var uerr *url.Error
		if errors.As(err, &uerr) {
			t.Fatalf("returned error still wraps *url.Error: %#v", uerr)
		}
	})

	t.Run("adversarial_transport_echoing_url_redacted", func(t *testing.T) {
		t.Parallel()

		step := 0
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			step++
			switch step {
			case 1:
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			case 2:
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":%q,"error_code":0}`, secretStok)), nil
			case 3:
				return nil, fmt.Errorf("transport boom on %s", req.URL.String())
			default:
				return nil, errors.New("unexpected")
			}
		})))

		_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false)
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), secretStok) || strings.Contains(err.Error(), encodedStok) {
			t.Fatalf("error leaked stok: %q", err.Error())
		}
	})

	t.Run("redirect_blocked_without_stok_leak", func(t *testing.T) {
		t.Parallel()

		var redirectTargetCalled atomic.Bool
		step := 0
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host == "evil.example" {
				redirectTargetCalled.Store(true)
			}
			step++
			switch step {
			case 1:
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			case 2:
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":%q,"error_code":0}`, secretStok)), nil
			case 3:
				resp := jsonResponse(http.StatusFound, "")
				resp.Header.Set("Location", "http://evil.example/steal")
				return resp, nil
			default:
				return nil, errors.New("unexpected")
			}
		})))

		_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false)
		if !errors.Is(err, ErrRedirectBlocked) {
			t.Fatalf("err = %v, want ErrRedirectBlocked", err)
		}
		if redirectTargetCalled.Load() {
			t.Fatal("redirect target must never be contacted")
		}
		if strings.Contains(err.Error(), secretStok) || strings.Contains(err.Error(), encodedStok) || strings.Contains(err.Error(), "/stok=") {
			t.Fatalf("redirect error leaked stok: %q", err.Error())
		}
	})
}

func TestResponseBodyLimit2MiB(t *testing.T) {
	t.Parallel()

	t.Run("exceeds_2mib_fails_fast", func(t *testing.T) {
		t.Parallel()

		step := 0
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(*http.Request) (*http.Response, error) {
			step++
			switch step {
			case 1:
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			case 2:
				return jsonResponse(http.StatusOK, `{"stok":"tok1","error_code":0}`), nil
			case 3:
				oversized := bytes.Repeat([]byte("a"), int(maxResponseBytes)+1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(oversized)),
				}, nil
			default:
				return nil, errors.New("unexpected")
			}
		})))

		_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false)
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
	})

	t.Run("exact_2mib_allowed", func(t *testing.T) {
		t.Parallel()

		prefix := `{"playback":{"search_results":[{"search_results_1":{"date":"20261224"}}]},"error_code":0}`
		padLen := int(maxResponseBytes) - len(prefix)
		exactBody := make([]byte, maxResponseBytes)
		copy(exactBody, prefix)
		for i := len(prefix); i < len(exactBody); i++ {
			exactBody[i] = ' '
		}
		if padLen < 0 {
			t.Fatal("prefix larger than limit")
		}

		step := 0
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(*http.Request) (*http.Response, error) {
			step++
			switch step {
			case 1:
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			case 2:
				return jsonResponse(http.StatusOK, `{"stok":"tok1","error_code":0}`), nil
			case 3:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(exactBody)),
				}, nil
			default:
				return nil, errors.New("unexpected")
			}
		})))

		dates, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261231"), mustTZ(t, "GMT+08:00"), false)
		if err != nil {
			t.Fatalf("exact 2 MiB body failed: %v", err)
		}
		if !slices.Equal(dates, []string{"20261224"}) {
			t.Fatalf("dates = %v, want [20261224]", dates)
		}
	})
}

func TestTokenRefreshOn401AndMinus40401(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"http_401", "body_minus_40401"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			var loginSeq atomic.Int32
			var dsCalls atomic.Int32
			c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := readBodyString(t, req.Body)
				if req.URL.Path == "/" {
					if strings.Contains(body, `"login":{}`) {
						return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
					}
					n := loginSeq.Add(1)
					return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":"tok-%d","error_code":0}`, n)), nil
				}

				call := dsCalls.Add(1)
				if call == 1 {
					if req.URL.Path != "/stok=tok-1/ds" {
						t.Errorf("first ds path = %q, want /stok=tok-1/ds", req.URL.Path)
					}
					if mode == "http_401" {
						return jsonResponse(http.StatusUnauthorized, `{"error_code":-40401}`), nil
					}
					return jsonResponse(http.StatusOK, `{"error_code":-40401}`), nil
				}
				if req.URL.Path != "/stok=tok-2/ds" {
					t.Errorf("retry ds path = %q, want /stok=tok-2/ds", req.URL.Path)
				}
				return jsonResponse(http.StatusOK, `{"playback":{"search_results":[{"search_results_1":{"date":"20261224"}}]},"error_code":0}`), nil
			})))

			dates, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261231"), mustTZ(t, "GMT+08:00"), false)
			if err != nil {
				t.Fatalf("SearchDates failed: %v", err)
			}
			if !slices.Equal(dates, []string{"20261224"}) {
				t.Fatalf("dates = %v, want [20261224]", dates)
			}
			if loginSeq.Load() != 2 || dsCalls.Load() != 2 {
				t.Fatalf("logins=%d dsCalls=%d, want 2 and 2", loginSeq.Load(), dsCalls.Load())
			}
		})
	}

	t.Run("persistent_401_fails_after_single_retry", func(t *testing.T) {
		t.Parallel()

		var logins atomic.Int32
		var dsCalls atomic.Int32
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				n := logins.Add(1)
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":"tok-%d","error_code":0}`, n)), nil
			}
			dsCalls.Add(1)
			return jsonResponse(http.StatusUnauthorized, `{"error_code":-40401}`), nil
		})))

		_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261231"), mustTZ(t, "GMT+08:00"), false)
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("err = %v, want ErrProtocol", err)
		}
		if logins.Load() != 2 || dsCalls.Load() != 2 {
			t.Fatalf("logins=%d dsCalls=%d, want 2 and 2", logins.Load(), dsCalls.Load())
		}
	})
}

func TestSingleflightConcurrentLoginAndCancelWhileWaiting(t *testing.T) {
	t.Parallel()

	t.Run("singleflight_cold_start", func(t *testing.T) {
		t.Parallel()

		const workers = 16
		var challengeCalls atomic.Int32
		var loginCalls atomic.Int32
		var waitersJoined atomic.Int32
		loginStarted := make(chan struct{})
		allWaitersJoined := make(chan struct{})
		releaseLogin := make(chan struct{})

		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					if challengeCalls.Add(1) == 1 {
						close(loginStarted)
						<-releaseLogin
					}
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				loginCalls.Add(1)
				return jsonResponse(http.StatusOK, `{"stok":"shared-tok","error_code":0}`), nil
			}
			if req.URL.Path != "/stok=shared-tok/ds" {
				t.Errorf("unexpected ds path: %q", req.URL.Path)
			}
			return jsonResponse(http.StatusOK, `{"playback":{"search_results":[{"search_results_1":{"date":"20261224"}}]},"error_code":0}`), nil
		})))
		c.onAuthWait = func() {
			if waitersJoined.Add(1) == workers-1 {
				close(allWaitersJoined)
			}
		}

		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				// Distinct date ranges so all workers bypass cache and hit ensureAuth concurrently.
				day := fmt.Sprintf("202612%02d", (idx%28)+1)
				_, errs[idx] = c.SearchDates(context.Background(), "cam1", mustDateRange(t, day, day), mustTZ(t, "GMT+08:00"), true)
			}(i)
		}

		<-loginStarted
		<-allWaitersJoined
		close(releaseLogin)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d failed: %v", i, err)
			}
		}
		if challengeCalls.Load() != 1 || loginCalls.Load() != 1 {
			t.Fatalf("expected 1 challenge + 1 login, got challenge=%d login=%d", challengeCalls.Load(), loginCalls.Load())
		}
	})

	t.Run("singleflight_concurrent_401_rotation", func(t *testing.T) {
		t.Parallel()

		const workers = 10
		var loginSeq atomic.Int32
		var expiredSeen atomic.Int32
		allHitExpired := make(chan struct{})
		releaseExpired := make(chan struct{})

		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				n := loginSeq.Add(1)
				return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":"tok-%d","error_code":0}`, n)), nil
			}
			if req.URL.Path == "/stok=tok-1/ds" {
				if expiredSeen.Add(1) == workers {
					close(allHitExpired)
				}
				<-releaseExpired
				return jsonResponse(http.StatusUnauthorized, `{"error_code":-40401}`), nil
			}
			if req.URL.Path == "/stok=tok-2/ds" {
				return jsonResponse(http.StatusOK, `{"playback":{"search_results":[]},"error_code":0}`), nil
			}
			t.Errorf("unexpected path %q", req.URL.Path)
			return jsonResponse(http.StatusInternalServerError, `{}`), nil
		})))

		// Warm up initial tok-1 via a normal request that fails? No, let's prime tok-1 directly via ensureAuth:
		if stok, gen, err := c.ensureAuth(context.Background(), c.cameras["cam1"], 0); err != nil || stok != "tok-1" || gen != 1 {
			t.Fatalf("prime ensureAuth = (%q, %d, %v)", stok, gen, err)
		}

		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, errs[idx] = c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), true)
			}(i)
		}

		<-allHitExpired
		close(releaseExpired)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d failed: %v", i, err)
			}
		}
		if loginSeq.Load() != 2 {
			t.Fatalf("expected exactly 2 total logins (1 initial + 1 shared refresh), got %d", loginSeq.Load())
		}
	})

	t.Run("waiter_respects_ctx_cancel_while_leader_completes", func(t *testing.T) {
		t.Parallel()

		leaderInHTTP := make(chan struct{})
		waiterJoined := make(chan struct{})
		releaseLeader := make(chan struct{})

		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					close(leaderInHTTP)
					<-releaseLeader
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok-ok","error_code":0}`), nil
			}
			return jsonResponse(http.StatusOK, `{"playback":{"search_results":[]},"error_code":0}`), nil
		})))
		var waiterOnce sync.Once
		c.onAuthWait = func() {
			waiterOnce.Do(func() { close(waiterJoined) })
		}

		leaderDone := make(chan error, 1)
		go func() {
			_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261201"), mustTZ(t, "GMT+08:00"), true)
			leaderDone <- err
		}()

		<-leaderInHTTP

		waitCtx, cancelWait := context.WithCancel(context.Background())
		waiterDone := make(chan error, 1)
		go func() {
			_, err := c.SearchDates(waitCtx, "cam1", mustDateRange(t, "20261202", "20261202"), mustTZ(t, "GMT+08:00"), true)
			waiterDone <- err
		}()

		<-waiterJoined
		cancelWait()
		select {
		case err := <-waiterDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiter err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiter did not unblock on ctx cancellation")
		}

		close(releaseLeader)
		if err := <-leaderDone; err != nil {
			t.Fatalf("leader failed: %v", err)
		}
	})

	t.Run("leader_canceled_waiter_retries_and_succeeds", func(t *testing.T) {
		t.Parallel()

		var challengeSeq atomic.Int32
		leaderEntered := make(chan struct{})
		waiterJoined := make(chan struct{})

		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					if challengeSeq.Add(1) == 1 {
						close(leaderEntered)
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n2","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok-retry","error_code":0}`), nil
			}
			return jsonResponse(http.StatusOK, `{"playback":{"search_results":[{"search_results_1":{"date":"20261224"}}]},"error_code":0}`), nil
		})))
		var waiterOnce sync.Once
		c.onAuthWait = func() {
			waiterOnce.Do(func() { close(waiterJoined) })
		}

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		leaderDone := make(chan error, 1)
		go func() {
			_, err := c.SearchDates(leaderCtx, "cam1", mustDateRange(t, "20261201", "20261201"), mustTZ(t, "GMT+08:00"), true)
			leaderDone <- err
		}()

		<-leaderEntered

		waiterDone := make(chan error, 1)
		go func() {
			_, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261202", "20261202"), mustTZ(t, "GMT+08:00"), true)
			waiterDone <- err
		}()

		<-waiterJoined
		// Cancel leader; waiter should retry as the new leader and succeed.
		cancelLeader()
		if err := <-leaderDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("leader err = %v, want context.Canceled", err)
		}
		if err := <-waiterDone; err != nil {
			t.Fatalf("waiter should have retried and succeeded, got: %v", err)
		}
	})
}

func TestLockoutCircuitBreaker(t *testing.T) {
	t.Parallel()

	t.Run("consecutive_failures_30s_then_5m_and_reset_on_success", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
		var httpCalls atomic.Int32
		var failLogin atomic.Bool
		failLogin.Store(true)
		var remaining atomic.Int32
		remaining.Store(9)

		c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				if failLogin.Load() {
					r := remaining.Load()
					return jsonResponse(http.StatusUnauthorized, fmt.Sprintf(`{"data":{"code":-40401,"time":%d,"max_time":10},"error_code":-40401}`, r)), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok-good","error_code":0}`), nil
			}
			return jsonResponse(http.StatusOK, `{"playback":{"search_results":[]},"error_code":0}`), nil
		})))

		dr := mustDateRange(t, "20261224", "20261224")
		tz := mustTZ(t, "GMT+08:00")

		// Failure 1 -> 30s cooldown.
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrProtocol) {
			t.Fatalf("fail 1 err = %v, want ErrProtocol", err)
		}
		callsAfter1 := httpCalls.Load()

		// Immediate retry blocked by cooldown without touching camera.
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrAuthCooldown) {
			t.Fatalf("during 30s cooldown err = %v, want ErrAuthCooldown", err)
		}
		if httpCalls.Load() != callsAfter1 {
			t.Fatalf("cooldown hit camera: calls %d -> %d", callsAfter1, httpCalls.Load())
		}

		// Still in cooldown at +29s.
		clk.Advance(29 * time.Second)
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrAuthCooldown) {
			t.Fatalf("at 29s err = %v, want ErrAuthCooldown", err)
		}
		if httpCalls.Load() != callsAfter1 {
			t.Fatalf("at 29s hit camera")
		}

		// Failure 2 at +30s -> another 30s cooldown.
		clk.Advance(1 * time.Second)
		remaining.Store(8)
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrProtocol) {
			t.Fatalf("fail 2 err = %v, want ErrProtocol", err)
		}

		// Failure 3 at +30s -> escalates to 5m cooldown (consecAuthFails == 3).
		clk.Advance(30 * time.Second)
		remaining.Store(7)
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrProtocol) {
			t.Fatalf("fail 3 err = %v, want ErrProtocol", err)
		}
		callsAfter3 := httpCalls.Load()

		// At +4m59s, still in 5m cooldown with 0 camera requests.
		clk.Advance(4*time.Minute + 59*time.Second)
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrAuthCooldown) {
			t.Fatalf("at 4m59s err = %v, want ErrAuthCooldown", err)
		}
		if httpCalls.Load() != callsAfter3 {
			t.Fatalf("at 4m59s hit camera")
		}

		// Other camera (cam2) must NOT be affected by cam1's cooldown.
		failLogin.Store(false)
		if _, err := c.SearchDates(context.Background(), "cam2", dr, tz, true); err != nil {
			t.Fatalf("cam2 affected by cam1 cooldown: %v", err)
		}

		// At +5m, cam1 succeeds and resets consecAuthFails to 0.
		clk.Advance(1 * time.Second)
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); err != nil {
			t.Fatalf("cam1 recovery failed: %v", err)
		}

		// Verify consecAuthFails was reset: expire stok via 401 on /ds + fail Step 2 -> should be 30s, NOT 5m.
		failLogin.Store(true)
		remaining.Store(9)
		c.cameras["cam1"].authMu.Lock()
		c.cameras["cam1"].stok = ""
		c.cameras["cam1"].authMu.Unlock()

		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrProtocol) {
			t.Fatalf("post-reset fail err = %v, want ErrProtocol", err)
		}
		clk.Advance(30 * time.Second)
		failLogin.Store(false)
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); err != nil {
			t.Fatalf("expected 30s cooldown after reset, got: %v", err)
		}
	})

	t.Run("data_time_boundaries_0_2_and_3", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			dataTime    int
			wantLong5m  bool
		}{
			{name: "time_3_stays_30s", dataTime: 3, wantLong5m: false},
			{name: "time_2_escalates_5m", dataTime: 2, wantLong5m: true},
			{name: "time_0_escalates_5m", dataTime: 0, wantLong5m: true},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
				var httpCalls atomic.Int32
				var failLogin atomic.Bool
				failLogin.Store(true)

				c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					httpCalls.Add(1)
					body := readBodyString(t, req.Body)
					if req.URL.Path == "/" {
						if strings.Contains(body, `"login":{}`) {
							return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
						}
						if failLogin.Load() {
							return jsonResponse(http.StatusOK, fmt.Sprintf(`{"data":{"code":-40401,"time":%d,"max_time":10},"error_code":-40401}`, tc.dataTime)), nil
						}
						return jsonResponse(http.StatusOK, `{"stok":"tok-ok","error_code":0}`), nil
					}
					return jsonResponse(http.StatusOK, `{"playback":{"search_results":[]},"error_code":0}`), nil
				})))

				dr := mustDateRange(t, "20261224", "20261224")
				tz := mustTZ(t, "GMT+08:00")

				if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrProtocol) {
					t.Fatalf("1st fail err = %v, want ErrProtocol", err)
				}
				callsAfterFail := httpCalls.Load()
				failLogin.Store(false)

				if tc.wantLong5m {
					clk.Advance(4*time.Minute + 59*time.Second)
					if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrAuthCooldown) {
						t.Fatalf("data.time=%d: expected 5m cooldown at 4m59s, got: %v", tc.dataTime, err)
					}
					if httpCalls.Load() != callsAfterFail {
						t.Fatalf("expected 0 camera calls during 5m cooldown")
					}
					clk.Advance(1 * time.Second)
					if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); err != nil {
						t.Fatalf("data.time=%d: expected recovery at 5m, got: %v", tc.dataTime, err)
					}
				} else {
					clk.Advance(29 * time.Second)
					if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); !errors.Is(err, ErrAuthCooldown) {
						t.Fatalf("data.time=%d: expected 30s cooldown at 29s, got: %v", tc.dataTime, err)
					}
					if httpCalls.Load() != callsAfterFail {
						t.Fatalf("expected 0 camera calls during 30s cooldown")
					}
					clk.Advance(1 * time.Second)
					if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); err != nil {
						t.Fatalf("data.time=%d: expected recovery at 30s (not 5m), got: %v", tc.dataTime, err)
					}
				}
			})
		}
	})

	t.Run("transient_network_error_does_not_trip_cooldown", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
		var step atomic.Int32
		c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := step.Add(1)
			switch n {
			case 1:
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			case 2:
				return nil, errors.New("temporary network glitch")
			case 3:
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n2","md5_encrypt_type":1},"error_code":-40401}`), nil
			case 4:
				return jsonResponse(http.StatusOK, `{"stok":"tok-ok","error_code":0}`), nil
			default:
				return jsonResponse(http.StatusOK, `{"playback":{"search_results":[]},"error_code":0}`), nil
			}
		})))

		dr := mustDateRange(t, "20261224", "20261224")
		tz := mustTZ(t, "GMT+08:00")
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); err == nil {
			t.Fatal("expected network error")
		}
		// Immediate retry without advancing clock must succeed (not ErrAuthCooldown).
		if _, err := c.SearchDates(context.Background(), "cam1", dr, tz, true); err != nil {
			t.Fatalf("immediate retry after network error failed: %v", err)
		}
	})
}

func TestBareIPv6HostURL(t *testing.T) {
	t.Parallel()

	cams := map[config.CameraName]config.CameraConfig{
		"ipv6cam": {
			Host:     "2001:db8::1",
			RTSPPort: 554,
			User:     "admin",
			Password: config.NewSecretString("pw"),
		},
	}

	var seenHosts []string
	step := 0
	c := NewClient(cams, WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		seenHosts = append(seenHosts, req.URL.Host)
		step++
		switch step {
		case 1:
			return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
		case 2:
			return jsonResponse(http.StatusOK, `{"stok":"tok6","error_code":0}`), nil
		case 3:
			return jsonResponse(http.StatusOK, `{"playback":{"search_results":[{"search_results_1":{"date":"20261224"}}]},"error_code":0}`), nil
		default:
			return nil, errors.New("unexpected")
		}
	})))

	dates, err := c.SearchDates(context.Background(), "ipv6cam", mustDateRange(t, "20261224", "20261224"), mustTZ(t, "GMT+08:00"), false)
	if err != nil {
		t.Fatalf("IPv6 SearchDates failed: %v", err)
	}
	if !slices.Equal(dates, []string{"20261224"}) {
		t.Fatalf("dates = %v", dates)
	}
	for i, h := range seenHosts {
		if h != "[2001:db8::1]:80" {
			t.Fatalf("seenHosts[%d] = %q, want [2001:db8::1]:80", i, h)
		}
	}
}

func TestGetEventsPaginationDeduplicationSortingAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("multipage_dedup_sort_and_fresh_client_id", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.UnixMicro(1798128942994308))

		type capturedReq struct {
			ClientID   string
			Timestamp  string
			StartIndex string
			MaxNum     string
			Channel    []string
			StartTime  string
			EndTime    string
		}
		var mu sync.Mutex
		var captured []capturedReq

		c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok-ev","error_code":0}`), nil
			}

			var parsed getEventListRequest
			if err := json.Unmarshal([]byte(body), &parsed); err != nil {
				t.Fatalf("unmarshal get_event_list: %v", err)
			}
			p := parsed.Playback.GetEventList
			mu.Lock()
			captured = append(captured, capturedReq{
				ClientID:   p.ClientID,
				Timestamp:  p.Timestamp,
				StartIndex: p.StartIndex,
				MaxNum:     p.MaxNum,
				Channel:    p.Channel,
				StartTime:  p.StartTime,
				EndTime:    p.EndTime,
			})
			mu.Unlock()

			switch p.StartIndex {
			case "0":
				starts := make([]string, 100)
				ends := make([]string, 100)
				types := make([]string, 100)
				for i := 0; i < 100; i++ {
					// Emit in reverse order to verify deterministic sorting.
					ts := 1798042000 + int64(99-i)*10
					starts[i] = strconv.FormatInt(ts, 10)
					ends[i] = strconv.FormatInt(ts+5, 10)
					types[i] = "1"
				}
				respBytes, _ := json.Marshal(map[string]any{
					"playback": map[string]any{
						"event_list": map[string]any{
							"start_time": starts,
							"end_time":   ends,
							"event_type": types,
							"channel":    make([]int, 100),
						},
					},
					"error_code": 0,
				})
				return jsonResponse(http.StatusOK, string(respBytes)), nil

			case "100":
				// Includes exact duplicate of (1798042000, 1798042005, 1) plus motion/person events with same start.
				return jsonResponse(http.StatusOK, `{
					"playback": {
						"event_list": {
							"start_time": ["1798042000", "1798042000", "1798042000", "1798041600"],
							"end_time":   ["1798042005", "1798042005", "1798042005", "1798041900"],
							"event_type": ["1",          "26",         "2",          "1"]
						}
					},
					"error_code": 0
				}`), nil

			default:
				t.Fatalf("unexpected start_index %q", p.StartIndex)
				return nil, nil
			}
		})))

		win := mustTimeRange(t, 1798041600, 1798127999)
		events, err := c.GetEvents(context.Background(), "cam1", win, false)
		if err != nil {
			t.Fatalf("GetEvents failed: %v", err)
		}

		// 100 from page 0 + 3 unique from page 1 (1 exact duplicate dropped) = 103.
		if len(events) != 103 {
			t.Fatalf("len(events) = %d, want 103", len(events))
		}
		if events[0] != (Event{Start: 1798041600, End: 1798041900, Type: EventContinuous}) {
			t.Fatalf("events[0] = %+v", events[0])
		}
		// Tie-breaking at Start=1798042000, End=1798042005 must order Type 1 < 2 < 26.
		if events[1] != (Event{Start: 1798042000, End: 1798042005, Type: EventContinuous}) ||
			events[2] != (Event{Start: 1798042000, End: 1798042005, Type: EventMotion}) ||
			events[3] != (Event{Start: 1798042000, End: 1798042005, Type: EventPerson}) {
			t.Fatalf("tie-broken events[1..3] = %+v", events[1:4])
		}

		if len(captured) != 2 {
			t.Fatalf("captured pages = %d, want 2", len(captured))
		}
		if captured[0].ClientID == "" || captured[0].ClientID != captured[1].ClientID {
			t.Fatalf("client_id must be non-empty and constant across pages: %q vs %q", captured[0].ClientID, captured[1].ClientID)
		}
		if captured[0].Timestamp != "1798128942994308" || captured[1].Timestamp != "1798128942994308" {
			t.Fatalf("timestamps = %q, %q", captured[0].Timestamp, captured[1].Timestamp)
		}
		if captured[0].MaxNum != "100" || !slices.Equal(captured[0].Channel, []string{"0"}) {
			t.Fatalf("unexpected params: %+v", captured[0])
		}

		// A fresh GetEvents call (bypassCache=true) must generate a fresh client_id and updated timestamp.
		clk.Advance(2 * time.Millisecond)
		if _, err := c.GetEvents(context.Background(), "cam1", win, true); err != nil {
			t.Fatalf("second GetEvents failed: %v", err)
		}
		if captured[2].ClientID == captured[0].ClientID {
			t.Fatalf("expected fresh client_id on new call, got same %q", captured[2].ClientID)
		}
		if captured[2].Timestamp != strconv.FormatInt(clk.Now().UnixMicro(), 10) {
			t.Fatalf("second call timestamp = %q, want %d", captured[2].Timestamp, clk.Now().UnixMicro())
		}
	})

	t.Run("null_or_missing_event_list_is_empty", func(t *testing.T) {
		t.Parallel()

		for _, body := range []string{
			`{"playback":{"event_list":null},"error_code":0}`,
			`{"playback":{},"error_code":0}`,
			`{"error_code":0}`,
			`{"playback":{"event_list":{"start_time":[],"end_time":[],"event_type":[]}},"error_code":0}`,
		} {
			body := body
			t.Run(body, func(t *testing.T) {
				t.Parallel()
				c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					reqBody := readBodyString(t, req.Body)
					if req.URL.Path == "/" {
						if strings.Contains(reqBody, `"login":{}`) {
							return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
						}
						return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
					}
					return jsonResponse(http.StatusOK, body), nil
				})))

				events, err := c.GetEvents(context.Background(), "cam1", mustTimeRange(t, 1000, 2000), false)
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if events == nil || len(events) != 0 {
					t.Fatalf("events = %#v, want empty non-nil slice", events)
				}
			})
		}
	})

	t.Run("mismatched_parallel_arrays_and_bad_values_fail_fast", func(t *testing.T) {
		t.Parallel()

		badBodies := []string{
			`{"playback":{"event_list":{"start_time":["1000","2000"],"end_time":["1500"],"event_type":["1","2"]}},"error_code":0}`,
			`{"playback":{"event_list":{"start_time":["1000"],"end_time":["1500"],"event_type":["1","2"]}},"error_code":0}`,
			`{"playback":{"event_list":{"start_time":["notanint"],"end_time":["1500"],"event_type":["1"]}},"error_code":0}`,
			`{"playback":{"event_list":{"start_time":["2000"],"end_time":["1500"],"event_type":["1"]}},"error_code":0}`,
			`{"playback":{"event_list":{"start_time":["1000"],"end_time":["1500"],"event_type":["0"]}},"error_code":0}`,
			`{"playback":{"event_list":{}},"error_code":-1}`,
		}
		for i, bad := range badBodies {
			bad := bad
			t.Run(fmt.Sprintf("case_%d", i), func(t *testing.T) {
				t.Parallel()
				c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					reqBody := readBodyString(t, req.Body)
					if req.URL.Path == "/" {
						if strings.Contains(reqBody, `"login":{}`) {
							return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
						}
						return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
					}
					return jsonResponse(http.StatusOK, bad), nil
				})))

				if _, err := c.GetEvents(context.Background(), "cam1", mustTimeRange(t, 1000, 2000), false); !errors.Is(err, ErrProtocol) {
					t.Fatalf("bad body %s: err = %v, want ErrProtocol", bad, err)
				}
			})
		}
	})

	t.Run("max_event_pages_cap_stops_at_100_pages", func(t *testing.T) {
		t.Parallel()

		var dsPages atomic.Int32
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqBody := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(reqBody, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
			}
			pageNum := int(dsPages.Add(1)) - 1
			starts := make([]string, 100)
			ends := make([]string, 100)
			types := make([]string, 100)
			for i := 0; i < 100; i++ {
				ts := int64(1700000000 + pageNum*100 + i)
				starts[i] = strconv.FormatInt(ts, 10)
				ends[i] = strconv.FormatInt(ts+1, 10)
				types[i] = "2"
			}
			respBytes, _ := json.Marshal(map[string]any{
				"playback": map[string]any{
					"event_list": map[string]any{
						"start_time": starts,
						"end_time":   ends,
						"event_type": types,
					},
				},
				"error_code": 0,
			})
			return jsonResponse(http.StatusOK, string(respBytes)), nil
		})))

		events, err := c.GetEvents(context.Background(), "cam1", mustTimeRange(t, 1700000000, 1700086400), false)
		if err != nil {
			t.Fatalf("GetEvents failed: %v", err)
		}
		if dsPages.Load() != maxEventPages {
			t.Fatalf("ds pages = %d, want %d", dsPages.Load(), maxEventPages)
		}
		if len(events) != maxEventPages*eventPageSize {
			t.Fatalf("len(events) = %d, want %d", len(events), maxEventPages*eventPageSize)
		}
	})
}

func TestCachingTTLsBypassEvictionAndCloneSafety(t *testing.T) {
	t.Parallel()

	t.Run("date_cache_ttl_bypass_and_clone_safety", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		var dsCalls atomic.Int32
		c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqBody := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(reqBody, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
			}
			n := dsCalls.Add(1)
			day := fmt.Sprintf("202612%02d", 20+n)
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"playback":{"search_results":[{"search_results_1":{"date":%q}}]},"error_code":0}`, day)), nil
		})))

		dr := mustDateRange(t, "20261201", "20261231")
		tz := mustTZ(t, "GMT+08:00")

		d1, err := c.SearchDates(context.Background(), "cam1", dr, tz, false)
		if err != nil {
			t.Fatalf("call 1: %v", err)
		}
		if !slices.Equal(d1, []string{"20261221"}) {
			t.Fatalf("d1 = %v", d1)
		}
		// Mutate returned slice to verify cache isolation.
		d1[0] = "MUTATED"

		// At +59s, must hit cache with 0 new /ds calls and return unmutated slice.
		clk.Advance(59 * time.Second)
		d2, err := c.SearchDates(context.Background(), "cam1", dr, tz, false)
		if err != nil {
			t.Fatalf("call 2: %v", err)
		}
		if dsCalls.Load() != 1 {
			t.Fatalf("expected cache hit (1 ds call), got %d", dsCalls.Load())
		}
		if !slices.Equal(d2, []string{"20261221"}) {
			t.Fatalf("cache was mutated: got %v", d2)
		}

		// bypassCache=true forces fresh fetch and updates cache.
		d3, err := c.SearchDates(context.Background(), "cam1", dr, tz, true)
		if err != nil {
			t.Fatalf("bypass call: %v", err)
		}
		if dsCalls.Load() != 2 || !slices.Equal(d3, []string{"20261222"}) {
			t.Fatalf("bypass got dsCalls=%d d3=%v", dsCalls.Load(), d3)
		}
		d4, err := c.SearchDates(context.Background(), "cam1", dr, tz, false)
		if err != nil || dsCalls.Load() != 2 || !slices.Equal(d4, []string{"20261222"}) {
			t.Fatalf("cached after bypass: dsCalls=%d d4=%v err=%v", dsCalls.Load(), d4, err)
		}

		// At +60s from bypass store, expires and re-fetches.
		clk.Advance(60 * time.Second)
		d5, err := c.SearchDates(context.Background(), "cam1", dr, tz, false)
		if err != nil || dsCalls.Load() != 3 || !slices.Equal(d5, []string{"20261223"}) {
			t.Fatalf("post-expiry: dsCalls=%d d5=%v err=%v", dsCalls.Load(), d5, err)
		}
	})

	t.Run("event_cache_past_1h_vs_recent_15s_and_clone_safety", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		clk := newFakeClock(now)

		var dsCalls atomic.Int32
		c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqBody := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(reqBody, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
			}
			n := dsCalls.Add(1)
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{
				"playback":{"event_list":{"start_time":["%d"],"end_time":["%d"],"event_type":["1"]}},
				"error_code":0
			}`, 1000+n, 1010+n)), nil
		})))

		// Past window: end < now - 5m -> 1h TTL.
		pastWin := mustTimeRange(t, now.Add(-2*time.Hour).Unix(), now.Add(-5*time.Minute-time.Second).Unix())
		// Boundary window: end == now - 5m -> NOT < now - 5m, so 15s TTL.
		boundaryWin := mustTimeRange(t, now.Add(-time.Hour).Unix(), now.Add(-5*time.Minute).Unix())
		// Recent/today window: end > now -> 15s TTL.
		recentWin := mustTimeRange(t, now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())
		// MaxInt64 boundary window: must NOT wrap in time.Unix and misclassify as past (1h); must get 15s TTL.
		maxInt64Win := mustTimeRange(t, math.MaxInt64-3600, math.MaxInt64)

		ePast, err := c.GetEvents(context.Background(), "cam1", pastWin, false)
		if err != nil {
			t.Fatalf("pastWin fetch: %v", err)
		}
		ePast[0].Start = 999999 // verify clone safety

		if _, err := c.GetEvents(context.Background(), "cam1", boundaryWin, false); err != nil {
			t.Fatalf("boundaryWin fetch: %v", err)
		}
		if _, err := c.GetEvents(context.Background(), "cam1", recentWin, false); err != nil {
			t.Fatalf("recentWin fetch: %v", err)
		}
		if _, err := c.GetEvents(context.Background(), "cam1", maxInt64Win, false); err != nil {
			t.Fatalf("maxInt64Win fetch: %v", err)
		}
		if dsCalls.Load() != 4 {
			t.Fatalf("dsCalls = %d, want 4", dsCalls.Load())
		}

		// At +14s: all four hit cache.
		clk.Advance(14 * time.Second)
		gotPast, _ := c.GetEvents(context.Background(), "cam1", pastWin, false)
		if gotPast[0].Start != 1001 {
			t.Fatalf("cached events mutated: got %+v", gotPast[0])
		}
		_, _ = c.GetEvents(context.Background(), "cam1", boundaryWin, false)
		_, _ = c.GetEvents(context.Background(), "cam1", recentWin, false)
		_, _ = c.GetEvents(context.Background(), "cam1", maxInt64Win, false)
		if dsCalls.Load() != 4 {
			t.Fatalf("expected 4 cache hits at +14s, dsCalls = %d", dsCalls.Load())
		}

		// At +15s: boundaryWin, recentWin, and maxInt64Win expire; pastWin stays cached!
		clk.Advance(1 * time.Second)
		_, _ = c.GetEvents(context.Background(), "cam1", pastWin, false)
		if dsCalls.Load() != 4 {
			t.Fatalf("pastWin should still be cached at +15s, dsCalls = %d", dsCalls.Load())
		}
		_, _ = c.GetEvents(context.Background(), "cam1", boundaryWin, false)
		_, _ = c.GetEvents(context.Background(), "cam1", recentWin, false)
		_, _ = c.GetEvents(context.Background(), "cam1", maxInt64Win, false)
		if dsCalls.Load() != 7 {
			t.Fatalf("boundaryWin, recentWin, and maxInt64Win should have expired at +15s, dsCalls = %d", dsCalls.Load())
		}

		// At +59m59s total: pastWin still cached!
		clk.Advance(59*time.Minute + 44*time.Second)
		_, _ = c.GetEvents(context.Background(), "cam1", pastWin, false)
		if dsCalls.Load() != 7 {
			t.Fatalf("pastWin should still be cached at +59m59s, dsCalls = %d", dsCalls.Load())
		}

		// At +1h total: pastWin expires!
		clk.Advance(1 * time.Second)
		_, _ = c.GetEvents(context.Background(), "cam1", pastWin, false)
		if dsCalls.Load() != 8 {
			t.Fatalf("pastWin should have expired at +1h, dsCalls = %d", dsCalls.Load())
		}
	})

	t.Run("deterministic_eviction_expired_first_then_oldest", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		var dsCalls atomic.Int32
		c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqBody := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(reqBody, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
			}
			dsCalls.Add(1)
			if strings.Contains(reqBody, "search_year_utility") {
				return jsonResponse(http.StatusOK, `{"playback":{"search_results":[]},"error_code":0}`), nil
			}
			return jsonResponse(http.StatusOK, `{"playback":{"event_list":null},"error_code":0}`), nil
		})))

		tz := mustTZ(t, "GMT+08:00")

		// Fill date cache to capacity (16 entries), spacing timestamps by 1s so entry 0 is oldest.
		for i := 0; i < maxDateCacheEntries; i++ {
			day := fmt.Sprintf("202611%02d", i+1)
			if _, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, day, day), tz, false); err != nil {
				t.Fatalf("seed date %d: %v", i, err)
			}
			clk.Advance(1 * time.Second)
		}
		// Insert 17th while none are expired -> entry 0 (oldest storedAt) must be evicted.
		if _, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261117", "20261117"), tz, false); err != nil {
			t.Fatalf("17th date: %v", err)
		}
		callsBeforeCheck := dsCalls.Load()
		// Entry 1 must still be cached.
		if _, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261102", "20261102"), tz, false); err != nil {
			t.Fatalf("check entry 1: %v", err)
		}
		if dsCalls.Load() != callsBeforeCheck {
			t.Fatalf("entry 1 should still be cached")
		}
		// Entry 0 was evicted so querying it triggers a new /ds call.
		if _, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261101", "20261101"), tz, false); err != nil {
			t.Fatalf("check entry 0: %v", err)
		}
		if dsCalls.Load() != callsBeforeCheck+1 {
			t.Fatalf("entry 0 should have been evicted")
		}

		// Verify event cache cap (128): mix 127 past (1h TTL) + 1 recent (15s TTL),
		// advance 20s so the recent entry expires, then insert #129 -> expired recent entry is evicted
		// while the oldest unexpired past entry (index 0) is preserved!
		now := clk.Now()
		baseStart := now.Add(-24 * time.Hour).Unix()
		for i := 0; i < maxEventCacheEntries-1; i++ {
			win := mustTimeRange(t, baseStart+int64(i*10), baseStart+int64(i*10)+5)
			if _, err := c.GetEvents(context.Background(), "cam1", win, false); err != nil {
				t.Fatalf("seed event %d: %v", i, err)
			}
			clk.Advance(time.Millisecond)
		}
		// 128th entry is recent (15s TTL).
		recentWin := mustTimeRange(t, now.Unix()-10, now.Unix()+100)
		if _, err := c.GetEvents(context.Background(), "cam1", recentWin, false); err != nil {
			t.Fatalf("seed recent event: %v", err)
		}
		// Expire the recent entry.
		clk.Advance(20 * time.Second)
		// Insert #129 (past entry) -> should evict expired recentWin and keep past entry 0!
		extraWin := mustTimeRange(t, baseStart+9999, baseStart+10004)
		if _, err := c.GetEvents(context.Background(), "cam1", extraWin, false); err != nil {
			t.Fatalf("insert 129th event: %v", err)
		}
		callsAfter129 := dsCalls.Load()
		firstPastWin := mustTimeRange(t, baseStart, baseStart+5)
		if _, err := c.GetEvents(context.Background(), "cam1", firstPastWin, false); err != nil {
			t.Fatalf("query firstPastWin: %v", err)
		}
		if dsCalls.Load() != callsAfter129 {
			t.Fatalf("firstPastWin should have been preserved because expired recentWin was evicted first")
		}

		// Now fill back up to 128 unexpired entries (none expired) and insert one more -> oldest past entry 0 evicted.
		fillWin := mustTimeRange(t, baseStart+20000, baseStart+20005)
		if _, err := c.GetEvents(context.Background(), "cam1", fillWin, false); err != nil {
			t.Fatalf("fill event: %v", err)
		}
		callsAfterFill := dsCalls.Load()
		if _, err := c.GetEvents(context.Background(), "cam1", firstPastWin, false); err != nil {
			t.Fatalf("re-query evicted firstPastWin: %v", err)
		}
		if dsCalls.Load() != callsAfterFill+1 {
			t.Fatalf("firstPastWin should have been evicted once cache exceeded 128 live entries")
		}
	})
}

func TestClientOptionsAndStaleFailedGenReuse(t *testing.T) {
	t.Parallel()

	t.Run("timeout_option_defaults_and_ignores_non_positive", func(t *testing.T) {
		t.Parallel()

		cDefault := NewClient(testCameras())
		if cDefault.httpClient.Timeout != DefaultTimeout {
			t.Fatalf("default timeout = %v, want %v", cDefault.httpClient.Timeout, DefaultTimeout)
		}
		cIgnored := NewClient(testCameras(), WithTimeout(0), WithTimeout(-time.Second))
		if cIgnored.httpClient.Timeout != DefaultTimeout {
			t.Fatalf("non-positive timeout changed default: %v", cIgnored.httpClient.Timeout)
		}
		cCustom := NewClient(testCameras(), WithTimeout(2*time.Second))
		if cCustom.httpClient.Timeout != 2*time.Second {
			t.Fatalf("custom timeout = %v, want 2s", cCustom.httpClient.Timeout)
		}
	})

	t.Run("stale_failedGen_reuses_already_rotated_stok", func(t *testing.T) {
		t.Parallel()

		var loginSeq atomic.Int32
		c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body := readBodyString(t, req.Body)
			if strings.Contains(body, `"login":{}`) {
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			}
			n := loginSeq.Add(1)
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":"tok-%d","error_code":0}`, n)), nil
		})))

		s := c.cameras["cam1"]
		stok1, gen1, err := c.ensureAuth(context.Background(), s, 0)
		if err != nil || stok1 != "tok-1" || gen1 != 1 {
			t.Fatalf("initial ensureAuth = (%q, %d, %v)", stok1, gen1, err)
		}
		// Caller A rotates gen1 -> gen2.
		stok2, gen2, err := c.ensureAuth(context.Background(), s, gen1)
		if err != nil || stok2 != "tok-2" || gen2 != 2 {
			t.Fatalf("rotate ensureAuth = (%q, %d, %v)", stok2, gen2, err)
		}
		// Caller B arrives late reporting failedGen == gen1 -> must reuse tok-2 with 0 extra logins.
		stokB, genB, err := c.ensureAuth(context.Background(), s, gen1)
		if err != nil || stokB != "tok-2" || genB != 2 {
			t.Fatalf("stale failedGen ensureAuth = (%q, %d, %v)", stokB, genB, err)
		}
		if loginSeq.Load() != 2 {
			t.Fatalf("expected 2 total logins, got %d", loginSeq.Load())
		}
	})

	t.Run("search_dates_empty_null_and_malformed_date", func(t *testing.T) {
		t.Parallel()

		for _, emptyBody := range []string{
			`{"playback":{"search_results":null},"error_code":0}`,
			`{"playback":{},"error_code":0}`,
			`{"error_code":0}`,
		} {
			emptyBody := emptyBody
			c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				reqBody := readBodyString(t, req.Body)
				if req.URL.Path == "/" {
					if strings.Contains(reqBody, `"login":{}`) {
						return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
					}
					return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
				}
				return jsonResponse(http.StatusOK, emptyBody), nil
			})))

			got, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false)
			if err != nil || got == nil || len(got) != 0 {
				t.Fatalf("empty body %s: got (%#v, %v)", emptyBody, got, err)
			}
		}

		cBad := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqBody := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(reqBody, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
			}
			return jsonResponse(http.StatusOK, `{"playback":{"search_results":[{"search_results_1":{"date":"20260229"}}]},"error_code":0}`), nil
		})))
		if _, err := cBad.SearchDates(context.Background(), "cam1", mustDateRange(t, "20260201", "20260228"), mustTZ(t, "GMT+08:00"), false); !errors.Is(err, ErrProtocol) {
			t.Fatalf("invalid date in response err = %v, want ErrProtocol", err)
		}
	})

	t.Run("ds_rejects_null_and_missing_error_code", func(t *testing.T) {
		t.Parallel()

		for _, badBody := range []string{`null`, `{}`} {
			badBody := badBody
			t.Run(badBody, func(t *testing.T) {
				t.Parallel()
				c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					reqBody := readBodyString(t, req.Body)
					if req.URL.Path == "/" {
						if strings.Contains(reqBody, `"login":{}`) {
							return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
						}
						return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
					}
					return jsonResponse(http.StatusOK, badBody), nil
				})))

				if _, err := c.SearchDates(context.Background(), "cam1", mustDateRange(t, "20261201", "20261202"), mustTZ(t, "GMT+08:00"), false); !errors.Is(err, ErrProtocol) {
					t.Fatalf("SearchDates(%s) err = %v, want ErrProtocol", badBody, err)
				}
				if _, err := c.GetEvents(context.Background(), "cam1", mustTimeRange(t, 1000, 2000), false); !errors.Is(err, ErrProtocol) {
					t.Fatalf("GetEvents(%s) err = %v, want ErrProtocol", badBody, err)
				}
			})
		}
	})
}

func TestLensMaskGetAndSetWirePayloadsAndNoStaleCache(t *testing.T) {
	t.Parallel()

	const stok = "sJCCv!sEeeODWeix*7l7vz9Viv(WNs(0"
	var (
		mu         sync.Mutex
		loginCount int
		dsPayloads []string
		maskState  = "off"
	)

	c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", req.Method)
		}
		if req.URL.Host != "10.88.40.31:80" {
			t.Errorf("host = %q, want 10.88.40.31:80", req.URL.Host)
		}
		body := readBodyString(t, req.Body)

		if req.URL.Path == "/" {
			if strings.Contains(body, `"login":{}`) {
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"N-mask","md5_encrypt_type":1},"error_code":-40401}`), nil
			}
			mu.Lock()
			loginCount++
			mu.Unlock()
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"user_group":"root","stok":%q,"error_code":0}`, stok)), nil
		}

		wantURI := "/stok=" + stok + "/ds"
		if req.URL.RequestURI() != wantURI {
			t.Errorf("ds URI = %q, want %q", req.URL.RequestURI(), wantURI)
		}

		mu.Lock()
		dsPayloads = append(dsPayloads, body)
		cur := maskState
		switch body {
		case `{"method":"set","lens_mask":{"lens_mask_info":{"enabled":"on"}}}`:
			maskState = "on"
		case `{"method":"set","lens_mask":{"lens_mask_info":{"enabled":"off"}}}`:
			maskState = "off"
		}
		mu.Unlock()

		if strings.Contains(body, `"method":"get"`) {
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"lens_mask":{"lens_mask_info":{"enabled":%q}},"error_code":0}`, cur)), nil
		}
		return jsonResponse(http.StatusOK, `{"error_code":0}`), nil
	})))

	// 1. Initial GetLensMask -> false ("off").
	got, err := c.GetLensMask(context.Background(), "cam1")
	if err != nil || got {
		t.Fatalf("GetLensMask #1 = (%v, %v), want (false, nil)", got, err)
	}

	// 2. External state change on camera (no SetLensMask from us) -> immediate next GetLensMask must NOT be stale-cached.
	mu.Lock()
	maskState = "on"
	mu.Unlock()

	got, err = c.GetLensMask(context.Background(), "cam1")
	if err != nil || !got {
		t.Fatalf("GetLensMask #2 = (%v, %v), want (true, nil)", got, err)
	}

	// 3. SetLensMask(false) with nil ctx normalization -> sends "off", subsequent GetLensMask returns false.
	//nolint:staticcheck // SA1012: intentionally testing nil context normalization
	if err := c.SetLensMask(nil, "cam1", false); err != nil {
		t.Fatalf("SetLensMask(nil, false) failed: %v", err)
	}
	//nolint:staticcheck // SA1012: intentionally testing nil context normalization
	got, err = c.GetLensMask(nil, "cam1")
	if err != nil || got {
		t.Fatalf("GetLensMask #3 (nil ctx) = (%v, %v), want (false, nil)", got, err)
	}

	// 4. SetLensMask(true) -> sends "on", subsequent GetLensMask returns true.
	if err := c.SetLensMask(context.Background(), "cam1", true); err != nil {
		t.Fatalf("SetLensMask(true) failed: %v", err)
	}
	got, err = c.GetLensMask(context.Background(), "cam1")
	if err != nil || !got {
		t.Fatalf("GetLensMask #4 = (%v, %v), want (true, nil)", got, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if loginCount != 1 {
		t.Fatalf("loginCount = %d, want 1 (reused cached stok)", loginCount)
	}
	wantPayloads := []string{
		`{"method":"get","lens_mask":{"name":"lens_mask_info"}}`,
		`{"method":"get","lens_mask":{"name":"lens_mask_info"}}`,
		`{"method":"set","lens_mask":{"lens_mask_info":{"enabled":"off"}}}`,
		`{"method":"get","lens_mask":{"name":"lens_mask_info"}}`,
		`{"method":"set","lens_mask":{"lens_mask_info":{"enabled":"on"}}}`,
		`{"method":"get","lens_mask":{"name":"lens_mask_info"}}`,
	}
	if !slices.Equal(dsPayloads, wantPayloads) {
		t.Fatalf("dsPayloads =\n%v\nwant:\n%v", dsPayloads, wantPayloads)
	}
}

func TestLensMaskPreCanceledContextAndUnknownCamera(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected HTTP call")
	})))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := c.GetLensMask(canceledCtx, "cam1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetLensMask(canceled) err = %v, want context.Canceled", err)
	}
	if err := c.SetLensMask(canceledCtx, "cam1", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("SetLensMask(canceled) err = %v, want context.Canceled", err)
	}
	if _, err := c.GetLensMask(context.Background(), "unknown"); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("GetLensMask(unknown) err = %v, want ErrCameraNotFound", err)
	}
	if err := c.SetLensMask(context.Background(), "unknown", false); !errors.Is(err, ErrCameraNotFound) {
		t.Fatalf("SetLensMask(unknown) err = %v, want ErrCameraNotFound", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls, got %d", calls.Load())
	}
}

func TestLensMaskTokenRefreshOnExpiredStok(t *testing.T) {
	t.Parallel()

	for _, op := range []string{"get", "set"} {
		for _, mode := range []string{"body_minus_40401", "http_401"} {
			op, mode := op, mode
			t.Run(op+"/"+mode, func(t *testing.T) {
				t.Parallel()

				var loginSeq atomic.Int32
				var dsCalls atomic.Int32
				c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					body := readBodyString(t, req.Body)
					if req.URL.Path == "/" {
						if strings.Contains(body, `"login":{}`) {
							return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
						}
						n := loginSeq.Add(1)
						return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":"tok-%d","error_code":0}`, n)), nil
					}

					call := dsCalls.Add(1)
					if call == 1 {
						if req.URL.Path != "/stok=tok-1/ds" {
							t.Errorf("first ds path = %q, want /stok=tok-1/ds", req.URL.Path)
						}
						if mode == "http_401" {
							return jsonResponse(http.StatusUnauthorized, `{"error_code":-40401}`), nil
						}
						return jsonResponse(http.StatusOK, `{"error_code":-40401}`), nil
					}
					if req.URL.Path != "/stok=tok-2/ds" {
						t.Errorf("retry ds path = %q, want /stok=tok-2/ds", req.URL.Path)
					}
					if op == "get" {
						return jsonResponse(http.StatusOK, `{"lens_mask":{"lens_mask_info":{"enabled":"on"}},"error_code":0}`), nil
					}
					return jsonResponse(http.StatusOK, `{"error_code":0}`), nil
				})))

				if op == "get" {
					got, err := c.GetLensMask(context.Background(), "cam1")
					if err != nil || !got {
						t.Fatalf("GetLensMask after re-auth = (%v, %v), want (true, nil)", got, err)
					}
				} else {
					if err := c.SetLensMask(context.Background(), "cam1", true); err != nil {
						t.Fatalf("SetLensMask after re-auth failed: %v", err)
					}
				}
				if loginSeq.Load() != 2 || dsCalls.Load() != 2 {
					t.Fatalf("logins=%d dsCalls=%d, want 2 and 2", loginSeq.Load(), dsCalls.Load())
				}
			})
		}
	}
}

func TestLensMaskFailClosedProtocolErrors(t *testing.T) {
	t.Parallel()

	newMockClient := func(dsStatus int, dsBody string) *Client {
		return NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			reqBody := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(reqBody, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok","error_code":0}`), nil
			}
			return jsonResponse(dsStatus, dsBody), nil
		})))
	}

	getCases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "nonzero_error_code", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":"on"}},"error_code":-40210}`},
		{name: "missing_error_code", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":"on"}}}`},
		{name: "missing_lens_mask", status: http.StatusOK, body: `{"error_code":0}`},
		{name: "null_lens_mask", status: http.StatusOK, body: `{"lens_mask":null,"error_code":0}`},
		{name: "missing_lens_mask_info", status: http.StatusOK, body: `{"lens_mask":{},"error_code":0}`},
		{name: "null_lens_mask_info", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":null},"error_code":0}`},
		{name: "missing_enabled", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{}},"error_code":0}`},
		{name: "null_enabled", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":null}},"error_code":0}`},
		{name: "bool_enabled_type", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":true}},"error_code":0}`},
		{name: "unexpected_enabled_true", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":"true"}},"error_code":0}`},
		{name: "unexpected_enabled_false", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":"false"}},"error_code":0}`},
		{name: "unexpected_enabled_1", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":"1"}},"error_code":0}`},
		{name: "unexpected_enabled_empty", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":""}},"error_code":0}`},
		{name: "unexpected_enabled_uppercase_ON", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":"ON"}},"error_code":0}`},
		{name: "unexpected_enabled_whitespace", status: http.StatusOK, body: `{"lens_mask":{"lens_mask_info":{"enabled":"on "}},"error_code":0}`},
		{name: "malformed_json", status: http.StatusOK, body: `{not-json`},
		{name: "null_json", status: http.StatusOK, body: `null`},
		{name: "http_500", status: http.StatusInternalServerError, body: `{"error_code":0}`},
	}

	for _, tc := range getCases {
		tc := tc
		t.Run("get/"+tc.name, func(t *testing.T) {
			t.Parallel()
			c := newMockClient(tc.status, tc.body)
			got, err := c.GetLensMask(context.Background(), "cam1")
			if !errors.Is(err, ErrProtocol) {
				t.Fatalf("GetLensMask(%s) = (%v, %v), want ErrProtocol", tc.name, got, err)
			}
			if got {
				t.Fatalf("GetLensMask(%s) returned true on error", tc.name)
			}
		})
	}

	setCases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "nonzero_error_code", status: http.StatusOK, body: `{"error_code":-40210}`},
		{name: "missing_error_code", status: http.StatusOK, body: `{}`},
		{name: "malformed_json", status: http.StatusOK, body: `{not-json`},
		{name: "null_json", status: http.StatusOK, body: `null`},
		{name: "http_500", status: http.StatusInternalServerError, body: `{"error_code":0}`},
	}

	for _, tc := range setCases {
		tc := tc
		t.Run("set/"+tc.name, func(t *testing.T) {
			t.Parallel()
			c := newMockClient(tc.status, tc.body)
			if err := c.SetLensMask(context.Background(), "cam1", true); !errors.Is(err, ErrProtocol) {
				t.Fatalf("SetLensMask(%s) err = %v, want ErrProtocol", tc.name, err)
			}
		})
	}
}

func TestLensMaskAuthCooldownAndSecretRedaction(t *testing.T) {
	t.Parallel()

	t.Run("auth_cooldown_blocks_get_and_set_until_expiry", func(t *testing.T) {
		t.Parallel()

		clk := newFakeClock(time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC))
		var (
			rejectLogin atomic.Bool
			httpCalls   atomic.Int32
		)
		rejectLogin.Store(true)

		c := NewClient(testCameras(), WithClock(clk), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			httpCalls.Add(1)
			body := readBodyString(t, req.Body)
			if req.URL.Path == "/" {
				if strings.Contains(body, `"login":{}`) {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
				}
				if rejectLogin.Load() {
					return jsonResponse(http.StatusUnauthorized, `{"data":{"code":-40401,"time":8},"error_code":-40401}`), nil
				}
				return jsonResponse(http.StatusOK, `{"stok":"tok-ok","error_code":0}`), nil
			}
			if strings.Contains(body, `"method":"get"`) {
				return jsonResponse(http.StatusOK, `{"lens_mask":{"lens_mask_info":{"enabled":"off"}},"error_code":0}`), nil
			}
			return jsonResponse(http.StatusOK, `{"error_code":0}`), nil
		})))

		// First attempt triggers login failure and starts 30s cooldown.
		if _, err := c.GetLensMask(context.Background(), "cam1"); !errors.Is(err, ErrProtocol) {
			t.Fatalf("initial failed login err = %v, want ErrProtocol", err)
		}
		callsAfterFail := httpCalls.Load()

		// Both GetLensMask and SetLensMask must immediately fail with ErrAuthCooldown and 0 HTTP calls.
		if _, err := c.GetLensMask(context.Background(), "cam1"); !errors.Is(err, ErrAuthCooldown) {
			t.Fatalf("GetLensMask during cooldown err = %v, want ErrAuthCooldown", err)
		}
		if err := c.SetLensMask(context.Background(), "cam1", true); !errors.Is(err, ErrAuthCooldown) {
			t.Fatalf("SetLensMask during cooldown err = %v, want ErrAuthCooldown", err)
		}
		if httpCalls.Load() != callsAfterFail {
			t.Fatalf("expected 0 HTTP calls during cooldown, got %d extra", httpCalls.Load()-callsAfterFail)
		}

		// Advance past cooldown -> login recovers and both operations succeed.
		rejectLogin.Store(false)
		clk.Advance(authCooldownInitial)
		if err := c.SetLensMask(context.Background(), "cam1", true); err != nil {
			t.Fatalf("SetLensMask after cooldown failed: %v", err)
		}
		if got, err := c.GetLensMask(context.Background(), "cam1"); err != nil || got {
			t.Fatalf("GetLensMask after cooldown = (%v, %v), want (false, nil)", got, err)
		}
	})

	t.Run("secret_redaction_on_transport_errors", func(t *testing.T) {
		t.Parallel()

		const secretStok = "MASK_SECRET_STOK+VALUE/999"
		encodedStok := encodeURIComponent(secretStok)
		camPass := testCameras()["cam1"].Password.Value()

		for _, op := range []string{"get", "set"} {
			for _, mode := range []string{"url_error", "adversarial_echo"} {
				op, mode := op, mode
				t.Run(op+"/"+mode, func(t *testing.T) {
					t.Parallel()

					c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
						body := readBodyString(t, req.Body)
						if req.URL.Path == "/" {
							if strings.Contains(body, `"login":{}`) {
								return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
							}
							return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":%q,"error_code":0}`, secretStok)), nil
						}
						if mode == "url_error" {
							return nil, errors.New("dial tcp 10.88.40.31:80: connection refused")
						}
						return nil, fmt.Errorf("dial failed on %s with pass=%s", req.URL.String(), camPass)
					})))

					var err error
					if op == "get" {
						_, err = c.GetLensMask(context.Background(), "cam1")
					} else {
						err = c.SetLensMask(context.Background(), "cam1", true)
					}
					if err == nil {
						t.Fatalf("%s/%s expected error", op, mode)
					}
					msg := err.Error()
					forbidden := []string{secretStok, encodedStok, camPass}
					if mode == "url_error" {
						forbidden = append(forbidden, "/stok=")
					}
					for _, secret := range forbidden {
						if strings.Contains(msg, secret) {
							t.Fatalf("%s/%s error leaked %q: %q", op, mode, secret, msg)
						}
					}
					if mode == "adversarial_echo" && !strings.Contains(msg, redactedPlaceholder) {
						t.Fatalf("%s/%s error missing redacted placeholder: %q", op, mode, msg)
					}
					var uerr *url.Error
					if errors.As(err, &uerr) {
						t.Fatalf("%s/%s error still wraps *url.Error: %#v", op, mode, uerr)
					}
				})
			}
		}
	})
}

func TestLensMaskConcurrentRaceSafety(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		loginByHost = make(map[string]int)
		stateByHost = map[string]string{
			"10.88.40.31:80": "off",
			"10.88.40.32:80": "on",
		}
	)

	c := NewClient(testCameras(), WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := readBodyString(t, req.Body)
		host := req.URL.Host
		if req.URL.Path == "/" {
			if strings.Contains(body, `"login":{}`) {
				return jsonResponse(http.StatusUnauthorized, `{"data":{"nonce":"n1","md5_encrypt_type":1},"error_code":-40401}`), nil
			}
			mu.Lock()
			loginByHost[host]++
			mu.Unlock()
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"stok":"tok-%s","error_code":0}`, host)), nil
		}

		mu.Lock()
		defer mu.Unlock()
		switch body {
		case `{"method":"set","lens_mask":{"lens_mask_info":{"enabled":"on"}}}`:
			stateByHost[host] = "on"
			return jsonResponse(http.StatusOK, `{"error_code":0}`), nil
		case `{"method":"set","lens_mask":{"lens_mask_info":{"enabled":"off"}}}`:
			stateByHost[host] = "off"
			return jsonResponse(http.StatusOK, `{"error_code":0}`), nil
		case `{"method":"get","lens_mask":{"name":"lens_mask_info"}}`:
			return jsonResponse(http.StatusOK, fmt.Sprintf(`{"lens_mask":{"lens_mask_info":{"enabled":%q}},"error_code":0}`, stateByHost[host])), nil
		default:
			return nil, fmt.Errorf("unexpected ds body: %s", body)
		}
	})))

	const workers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	errCh := make(chan error, workers*4)

	for i := 0; i < workers; i++ {
		i := i
		cam := config.CameraName("cam1")
		if i%2 == 1 {
			cam = config.CameraName("cam2")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := c.GetLensMask(context.Background(), cam); err != nil {
				errCh <- fmt.Errorf("worker %d Get #1: %w", i, err)
				return
			}
			if err := c.SetLensMask(context.Background(), cam, i%3 == 0); err != nil {
				errCh <- fmt.Errorf("worker %d Set: %w", i, err)
				return
			}
			if _, err := c.GetLensMask(context.Background(), cam); err != nil {
				errCh <- fmt.Errorf("worker %d Get #2: %w", i, err)
				return
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if loginByHost["10.88.40.31:80"] != 1 || loginByHost["10.88.40.32:80"] != 1 {
		t.Fatalf("expected singleflight 1 login per camera, got %v", loginByHost)
	}
}
