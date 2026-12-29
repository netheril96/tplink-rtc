package rtsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/digest"
	"github.com/netheril96/tplink-rtc/internal/h265"
	"github.com/pion/rtp"
)

// Fake deterministic clock for RTSP keepalive tests.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	tickers []*fakeTicker
	created chan time.Duration
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		now:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		created: make(chan time.Duration, 4),
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) clock.Timer {
	return clock.Real().NewTimer(d)
}

func (c *fakeClock) NewTicker(d time.Duration) clock.Ticker {
	tk := &fakeTicker{ch: make(chan time.Time, 8)}
	c.mu.Lock()
	c.tickers = append(c.tickers, tk)
	c.mu.Unlock()
	select {
	case c.created <- d:
	default:
	}
	return tk
}

func (c *fakeClock) tickAll() {
	c.mu.Lock()
	c.now = c.now.Add(time.Second)
	now := c.now
	tks := append([]*fakeTicker(nil), c.tickers...)
	c.mu.Unlock()
	for _, tk := range tks {
		tk.fire(now)
	}
}

type fakeTicker struct {
	mu      sync.Mutex
	ch      chan time.Time
	stopped bool
}

func (t *fakeTicker) C() <-chan time.Time { return t.ch }

func (t *fakeTicker) Stop() {
	t.mu.Lock()
	t.stopped = true
	t.mu.Unlock()
}

func (t *fakeTicker) Reset(time.Duration) {}

func (t *fakeTicker) fire(ts time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return
	}
	select {
	case t.ch <- ts:
	default:
	}
}

// Build exact TP-Link SDP fixture matching probed camera layout:
// track1 = H265/90000 with 4-byte Annex-B prefixed sprop-* (AAAAAUAB...)
// track2 = PCMU/16000 on static PT 0
// track3 = application/TP-LINK smart/1/90000 (ignored)
func tpLinkFixtureSDP() (sdp string, rawVPS, rawSPS, rawPPS []byte) {
	rawVPS, _ = base64.StdEncoding.DecodeString("QAEMAf//IUAAAAMAkAAAAwAAAwCWJQJA")
	rawSPS, _ = base64.StdEncoding.DecodeString("QgEBIUAAAAMAkAAAAwAAAwCWoAPAgBDlnruRKFzUBAQEEAAAAwAQAAADAUCA")
	rawPPS, _ = base64.StdEncoding.DecodeString("RAHA88Dm2Q==")

	vpsB64 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 0, 1}, rawVPS...))
	spsB64 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 0, 1}, rawSPS...))
	ppsB64 := base64.StdEncoding.EncodeToString(append([]byte{0, 0, 0, 1}, rawPPS...))

	sdp = strings.Join([]string{
		"v=0",
		"o=- 1700000000 1 IN IP4 10.88.40.31",
		"s=TP-Link IP-Camera",
		"t=0 0",
		"a=control:*",
		"m=video 0 RTP/AVP 96",
		"c=IN IP4 0.0.0.0",
		"a=rtpmap:96 H265/90000",
		"a=fmtp:96 profile-id=1; sprop-vps=" + vpsB64 + "; sprop-sps=" + spsB64 + "; sprop-pps=" + ppsB64,
		"a=control:track1",
		"m=audio 0 RTP/AVP 0",
		"c=IN IP4 0.0.0.0",
		"a=rtpmap:0 PCMU/16000",
		"a=control:track2",
		"m=application/TP-LINK 0 RTP/AVP smart/1/90000",
		"a=control:track3",
		"",
	}, "\r\n")
	return sdp, rawVPS, rawSPS, rawPPS
}

func TestParseSDPTPLinkFixture(t *testing.T) {
	t.Parallel()

	sdpStr, rawVPS, rawSPS, rawPPS := tpLinkFixtureSDP()

	// Base URL without trailing slash (must resolve track1 -> /stream1/track1, stripping credentials).
	baseNoSlash, _ := url.Parse("rtsp://admin:secret@10.88.40.31:554/stream1")
	sd, err := ParseSDP([]byte(sdpStr), baseNoSlash)
	if err != nil {
		t.Fatalf("ParseSDP failed: %v", err)
	}
	if sd.ControlURL != "rtsp://10.88.40.31:554/stream1" {
		t.Fatalf("ControlURL = %q, want rtsp://10.88.40.31:554/stream1", sd.ControlURL)
	}
	if sd.Video.PayloadType != 96 || sd.Video.ClockRate != 90000 {
		t.Fatalf("unexpected video track: %+v", sd.Video)
	}
	if sd.Video.ControlURL != "rtsp://10.88.40.31:554/stream1/track1" {
		t.Fatalf("Video.ControlURL = %q, want rtsp://10.88.40.31:554/stream1/track1", sd.Video.ControlURL)
	}
	if !sd.Video.ParameterSets.Valid() ||
		!bytes.Equal(sd.Video.ParameterSets.VPS, rawVPS) ||
		!bytes.Equal(sd.Video.ParameterSets.SPS, rawSPS) ||
		!bytes.Equal(sd.Video.ParameterSets.PPS, rawPPS) {
		t.Fatalf("video sprop parameter sets mismatch")
	}
	if sd.Audio.PayloadType != 0 || sd.Audio.ClockRate != 16000 || sd.Audio.Channels != 1 {
		t.Fatalf("unexpected audio track: %+v", sd.Audio)
	}
	if sd.Audio.ControlURL != "rtsp://10.88.40.31:554/stream1/track2" {
		t.Fatalf("Audio.ControlURL = %q, want rtsp://10.88.40.31:554/stream1/track2", sd.Audio.ControlURL)
	}

	// Base URL WITH trailing slash and LF-only line endings.
	baseSlash, _ := url.Parse("rtsp://10.88.40.31:554/stream1/")
	lfSDP := strings.ReplaceAll(sdpStr, "\r\n", "\n")
	sd2, err := ParseSDP([]byte(lfSDP), baseSlash)
	if err != nil {
		t.Fatalf("ParseSDP (LF + trailing slash) failed: %v", err)
	}
	if sd2.Video.ControlURL != "rtsp://10.88.40.31:554/stream1/track1" || sd2.Audio.ControlURL != "rtsp://10.88.40.31:554/stream1/track2" {
		t.Fatalf("trailing-slash resolution failed: video=%q audio=%q", sd2.Video.ControlURL, sd2.Audio.ControlURL)
	}

	// Absolute and root-relative a=control values.
	absSDP := strings.Replace(sdpStr, "a=control:track1", "a=control:rtsp://10.88.40.31:554/live/v0", 1)
	absSDP = strings.Replace(absSDP, "a=control:track2", "a=control:/live/a0", 1)
	sd3, err := ParseSDP([]byte(absSDP), baseNoSlash)
	if err != nil {
		t.Fatalf("ParseSDP (abs/root-relative) failed: %v", err)
	}
	if sd3.Video.ControlURL != "rtsp://10.88.40.31:554/live/v0" || sd3.Audio.ControlURL != "rtsp://10.88.40.31:554/live/a0" {
		t.Fatalf("abs/root-relative control URLs mismatch: video=%q audio=%q", sd3.Video.ControlURL, sd3.Audio.ControlURL)
	}

	// Non-"*" session-level a=control: updates both aggregate ControlURL and track control URLs.
	sessCtrlSDP := strings.Replace(sdpStr, "a=control:*", "a=control:agg/v1", 1)
	sd4, err := ParseSDP([]byte(sessCtrlSDP), baseNoSlash)
	if err != nil {
		t.Fatalf("ParseSDP (session control) failed: %v", err)
	}
	if sd4.ControlURL != "rtsp://10.88.40.31:554/stream1/agg/v1" ||
		sd4.Video.ControlURL != "rtsp://10.88.40.31:554/stream1/agg/v1/track1" ||
		sd4.Audio.ControlURL != "rtsp://10.88.40.31:554/stream1/agg/v1/track2" {
		t.Fatalf("session-level control resolution mismatch: agg=%q video=%q audio=%q",
			sd4.ControlURL, sd4.Video.ControlURL, sd4.Audio.ControlURL)
	}
}

func TestParseSDPFailFast(t *testing.T) {
	t.Parallel()

	baseURL, _ := url.Parse("rtsp://10.88.40.31:554/stream1")
	validSDP, _, _, _ := tpLinkFixtureSDP()

	cases := []struct {
		name string
		sdp  string
	}{
		{"empty SDP", ""},
		{"oversized SDP", strings.Repeat("a=x\r\n", (maxSDPSize/5)+10)},
		{"H264 video", strings.Replace(validSDP, "a=rtpmap:96 H265/90000", "a=rtpmap:96 H264/90000", 1)},
		{"wrong video clock rate", strings.Replace(validSDP, "a=rtpmap:96 H265/90000", "a=rtpmap:96 H265/45000", 1)},
		{"static MJPEG video", strings.Replace(strings.Replace(validSDP, "m=video 0 RTP/AVP 96", "m=video 0 RTP/AVP 26", 1), "a=rtpmap:96 H265/90000\r\n", "", 1)},
		{"PCMU/8000 explicit", strings.Replace(validSDP, "a=rtpmap:0 PCMU/16000", "a=rtpmap:0 PCMU/8000", 1)},
		{"PCMU/8000 static fallback", strings.Replace(validSDP, "a=rtpmap:0 PCMU/16000\r\n", "", 1)},
		{"PCMU/16000 stereo", strings.Replace(validSDP, "a=rtpmap:0 PCMU/16000", "a=rtpmap:0 PCMU/16000/2", 1)},
		{"PCMA/16000 audio", strings.Replace(validSDP, "a=rtpmap:0 PCMU/16000", "a=rtpmap:0 PCMA/16000", 1)},
		{"AAC audio", strings.Replace(validSDP, "a=rtpmap:0 PCMU/16000", "a=rtpmap:0 MPEG4-GENERIC/16000", 1)},
		{"missing video track", "v=0\r\nm=audio 0 RTP/AVP 0\r\na=rtpmap:0 PCMU/16000\r\na=control:track2\r\n"},
		{"missing audio track", "v=0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H265/90000\r\na=control:track1\r\n"},
		{"duplicate video track", validSDP + "m=video 0 RTP/AVP 96\r\na=rtpmap:96 H265/90000\r\na=control:track4\r\n"},
		{"duplicate audio track", validSDP + "m=audio 0 RTP/AVP 0\r\na=rtpmap:0 PCMU/16000\r\na=control:track4\r\n"},
		{"unknown media type", validSDP + "m=text 0 RTP/AVP 98\r\na=control:track4\r\n"},
		{"malformed sprop base64", strings.Replace(validSDP, "sprop-vps=", "sprop-vps=%%%bad%%%", 1)},
		{"missing video control", strings.Replace(validSDP, "a=control:track1\r\n", "", 1)},
		{"missing audio control", strings.Replace(validSDP, "a=control:track2\r\n", "", 1)},
		{"scheme-relative control", strings.Replace(validSDP, "a=control:track1", "a=control://evil.com/track1", 1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseSDP([]byte(tc.sdp), baseURL); err == nil {
				t.Fatalf("ParseSDP(%s) succeeded, want error", tc.name)
			}
		})
	}

	if _, err := ParseSDP([]byte(validSDP), nil); err == nil {
		t.Fatalf("ParseSDP(nil baseURL) succeeded, want error")
	}
	httpURL, _ := url.Parse("http://10.88.40.31/stream1")
	if _, err := ParseSDP([]byte(validSDP), httpURL); err == nil {
		t.Fatalf("ParseSDP(http baseURL) succeeded, want error")
	}
}

func TestParseSessionAndTransportHeaders(t *testing.T) {
	t.Parallel()

	id, ka, hasTO, err := parseSessionHeader("7116520596809429228")
	if err != nil || id != "7116520596809429228" || hasTO || ka != 0 {
		t.Fatalf("parseSessionHeader(no timeout) = (%q, %v, %v, %v)", id, ka, hasTO, err)
	}

	id, ka, hasTO, err = parseSessionHeader("216525287999;timeout=60")
	if err != nil || id != "216525287999" || !hasTO || ka != 30*time.Second {
		t.Fatalf("parseSessionHeader(timeout=60) = (%q, %v, %v, %v)", id, ka, hasTO, err)
	}

	// Clamping low (4s / 2 = 2s -> clamped to 5s) and high (300s / 2 = 150s -> clamped to 60s).
	_, kaLow, _, err := parseSessionHeader("s1; timeout=4")
	if err != nil || kaLow != 5*time.Second {
		t.Fatalf("low timeout clamp = %v, %v; want 5s", kaLow, err)
	}
	_, kaHigh, _, err := parseSessionHeader("s1; timeout=300")
	if err != nil || kaHigh != 60*time.Second {
		t.Fatalf("high timeout clamp = %v, %v; want 60s", kaHigh, err)
	}

	for _, bad := range []string{"", "   ", ";timeout=60", "s1;timeout=0", "s1;timeout=abc"} {
		if _, _, _, err := parseSessionHeader(bad); err == nil {
			t.Fatalf("parseSessionHeader(%q) succeeded, want error", bad)
		}
	}

	rtpCh, rtcpCh, err := parseInterleavedChannels("RTP/AVP/TCP;unicast;interleaved=10-11;ssrc=10117CB7")
	if err != nil || rtpCh != 10 || rtcpCh != 11 {
		t.Fatalf("parseInterleavedChannels(10-11) = (%d, %d, %v)", rtpCh, rtcpCh, err)
	}
	rtpCh, rtcpCh, err = parseInterleavedChannels("RTP/AVP/TCP;unicast;interleaved=4")
	if err != nil || rtpCh != 4 || rtcpCh != 5 {
		t.Fatalf("parseInterleavedChannels(4) = (%d, %d, %v)", rtpCh, rtcpCh, err)
	}
	for _, bad := range []string{"", "RTP/AVP/TCP;unicast", "RTP/AVP/TCP;interleaved=", "RTP/AVP/TCP;interleaved=300-301", "RTP/AVP/TCP;interleaved=255"} {
		if _, _, err := parseInterleavedChannels(bad); err == nil {
			t.Fatalf("parseInterleavedChannels(%q) succeeded, want error", bad)
		}
	}
}

// Helper for fake RTSP server to read a single client RTSP request.
type fakeReq struct {
	method  string
	uri     string
	headers textproto.MIMEHeader
}

func readFakeReq(br *bufio.Reader) (fakeReq, error) {
	line, err := readBoundedLine(br, 4096)
	if err != nil {
		return fakeReq{}, err
	}
	parts := strings.Fields(line)
	if len(parts) < 3 {
		return fakeReq{}, fmt.Errorf("bad request line %q", line)
	}
	hdrs := make(textproto.MIMEHeader)
	for {
		l, err := readBoundedLine(br, 4096)
		if err != nil {
			return fakeReq{}, err
		}
		if l == "" {
			break
		}
		k, v, _ := strings.Cut(l, ":")
		hdrs.Add(textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(k)), strings.TrimSpace(v))
	}
	return fakeReq{method: parts[0], uri: parts[1], headers: hdrs}, nil
}

func writeInterleavedFrame(w io.Writer, ch byte, payload []byte) error {
	var hdr [4]byte
	hdr[0] = '$'
	hdr[1] = ch
	binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

type notifyWriteConn struct {
	net.Conn
	mu        sync.Mutex
	writes    int
	triggerAt int
	entered   chan struct{}
}

func (c *notifyWriteConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	shouldSignal := c.writes == c.triggerAt
	c.mu.Unlock()
	if shouldSignal {
		close(c.entered)
	}
	return c.Conn.Write(p)
}

func marshalRTP(t *testing.T, pkt *rtp.Packet) []byte {
	t.Helper()
	b, err := pkt.Marshal()
	if err != nil {
		t.Fatalf("rtp.Marshal: %v", err)
	}
	return b
}

func TestClientFullSessionDigestAuthInterleavedOptionsAndTeardown(t *testing.T) {
	t.Parallel()

	const (
		user     = "admin"
		password = "camera-secret-password"
		realm    = "TP-Link IP-Camera"
		nonce    = "64f8a9c1b2e3d405"
		sessID   = "sess-tplink-01"
	)
	challenge := digest.Challenge{Realm: realm, Nonce: nonce, Algorithm: "MD5"}
	sdpStr, rawVPS, rawSPS, rawPPS := tpLinkFixtureSDP()

	// Build test video (IDR without inline PS -> must receive SDP PS prepended; plus P-frame)
	// and two distinct 320-byte 16 kHz μ-law audio packets to verify raw pass-through
	// and buffer isolation across consecutive packets.
	idr := make([]byte, 2+1500)
	idr[0] = h265.NALUTypeIDR_W_RADL << 1
	idr[1] = 1
	for i := 2; i < len(idr); i++ {
		idr[i] = byte(i)
	}
	pFrame := make([]byte, 2+60)
	pFrame[0] = h265.NALUTypePFrame << 1
	pFrame[1] = 1
	for i := 2; i < len(pFrame); i++ {
		pFrame[i] = byte(0xA0 + i)
	}

	vidPay := h265.NewPayloader(h265.DefaultMTU, 0x1111, 50, 96)
	idrPkts := vidPay.PacketizeNALUs([][]byte{idr}, 90000)
	pPkts := vidPay.PacketizeNALUs([][]byte{pFrame}, 93000)

	audio16k1 := bytes.Repeat([]byte{audio.EncodeULawSample(1200)}, 320)
	audio16k2 := bytes.Repeat([]byte{audio.EncodeULawSample(-2400)}, 320)
	audPkt1 := &rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 0, SequenceNumber: 1, Timestamp: 16000, SSRC: 0x2222},
		Payload: audio16k1,
	}
	audPkt2 := &rtp.Packet{
		Header:  rtp.Header{Version: 2, PayloadType: 0, SequenceNumber: 2, Timestamp: 16320, SSRC: 0x2222},
		Payload: audio16k2,
	}

	clientConn, serverConn := net.Pipe()
	clk := newFakeClock()

	optionsHandled := make(chan struct{})
	teardownSeen := make(chan struct{})
	serverErrCh := make(chan error, 1)

	// Fake TP-Link RTSP server running over net.Pipe.
	go func() {
		defer serverConn.Close()
		br := bufio.NewReader(serverConn)

		verifyAuth := func(req fakeReq) error {
			want := digest.Authorize(user, password, req.method, req.uri, challenge)
			if got := req.headers.Get("Authorization"); got != want {
				return fmt.Errorf("%s auth mismatch: got %q, want %q", req.method, got, want)
			}
			return nil
		}

		// 1. Unauthenticated DESCRIBE -> 401 Digest challenge
		req, err := readFakeReq(br)
		if err != nil {
			serverErrCh <- err
			return
		}
		if req.method != "DESCRIBE" || req.headers.Get("Authorization") != "" {
			serverErrCh <- fmt.Errorf("expected unauthenticated DESCRIBE, got %+v", req)
			return
		}
		_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 401 Unauthorized\r\nCSeq: %s\r\nWWW-Authenticate: Digest realm=%q, nonce=%q\r\n\r\n",
			req.headers.Get("CSeq"), realm, nonce)

		// 2. Authenticated DESCRIBE -> 200 OK + distinct Content-Base (/live/ch1/) + SDP
		req, err = readFakeReq(br)
		if err != nil {
			serverErrCh <- err
			return
		}
		if err := verifyAuth(req); err != nil {
			serverErrCh <- err
			return
		}
		_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Base: rtsp://10.88.40.31:554/live/ch1/\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
			req.headers.Get("CSeq"), len(sdpStr), sdpStr)

		// 3. SETUP video -> must use distinct Content-Base path; server overrides interleaved to 4-5 + Session;timeout=60
		req, err = readFakeReq(br)
		if err != nil {
			serverErrCh <- err
			return
		}
		if req.method != "SETUP" || req.uri != "rtsp://10.88.40.31:554/live/ch1/track1" {
			serverErrCh <- fmt.Errorf("unexpected video SETUP: %+v", req)
			return
		}
		if err := verifyAuth(req); err != nil {
			serverErrCh <- err
			return
		}
		_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: %s;timeout=60\r\nTransport: RTP/AVP/TCP;unicast;interleaved=4-5\r\n\r\n",
			req.headers.Get("CSeq"), sessID)

		// 4. SETUP audio -> server overrides interleaved to 6-7
		req, err = readFakeReq(br)
		if err != nil {
			serverErrCh <- err
			return
		}
		if req.method != "SETUP" || req.uri != "rtsp://10.88.40.31:554/live/ch1/track2" || req.headers.Get("Session") != sessID {
			serverErrCh <- fmt.Errorf("unexpected audio SETUP: %+v", req)
			return
		}
		if err := verifyAuth(req); err != nil {
			serverErrCh <- err
			return
		}
		_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: %s\r\nTransport: RTP/AVP/TCP;unicast;interleaved=6-7\r\n\r\n",
			req.headers.Get("CSeq"), sessID)

		// 5. PLAY (must target distinct Content-Base URL)
		req, err = readFakeReq(br)
		if err != nil {
			serverErrCh <- err
			return
		}
		if req.method != "PLAY" || req.uri != "rtsp://10.88.40.31:554/live/ch1/" || req.headers.Get("Session") != sessID {
			serverErrCh <- fmt.Errorf("unexpected PLAY: %+v", req)
			return
		}
		if err := verifyAuth(req); err != nil {
			serverErrCh <- err
			return
		}
		_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: %s\r\n\r\n", req.headers.Get("CSeq"), sessID)

		// Serialize server writes on the full-duplex pipe while concurrently reading OPTIONS/TEARDOWN.
		var writeMu sync.Mutex
		sendFrame := func(ch byte, data []byte) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			return writeInterleavedFrame(serverConn, ch, data)
		}

		// Reader goroutine for keepalive OPTIONS and TEARDOWN.
		reqDone := make(chan struct{})
		go func() {
			defer close(reqDone)
			for {
				r, err := readFakeReq(br)
				if err != nil {
					return
				}
				if err := verifyAuth(r); err != nil {
					serverErrCh <- err
					return
				}
				switch r.method {
				case "OPTIONS":
					if r.uri != "rtsp://10.88.40.31:554/live/ch1/" || r.headers.Get("Session") != sessID {
						serverErrCh <- fmt.Errorf("OPTIONS wrong uri/session: uri=%q session=%q", r.uri, r.headers.Get("Session"))
						return
					}
					writeMu.Lock()
					_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nPublic: OPTIONS, DESCRIBE, SETUP, PLAY, TEARDOWN\r\n\r\n", r.headers.Get("CSeq"))
					writeMu.Unlock()
					close(optionsHandled)
				case "TEARDOWN":
					if r.uri != "rtsp://10.88.40.31:554/live/ch1/" || r.headers.Get("Session") != sessID {
						serverErrCh <- fmt.Errorf("TEARDOWN wrong uri/session: uri=%q session=%q", r.uri, r.headers.Get("Session"))
						return
					}
					close(teardownSeen)
					return
				}
			}
		}()

		// Stream IDR (channel 4), RTCP (channel 5, ignored), and audio 1 (channel 6).
		for _, pkt := range idrPkts {
			if err := sendFrame(4, marshalRTP(t, pkt)); err != nil {
				return
			}
		}
		if err := sendFrame(5, []byte{0x80, 0xC8, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00}); err != nil {
			return
		}
		if err := sendFrame(6, marshalRTP(t, audPkt1)); err != nil {
			return
		}

		// Wait for interleaved OPTIONS keepalive to be replied to mid-stream.
		<-optionsHandled

		// Stream P-frame + audio 2 after interleaved OPTIONS response.
		for _, pkt := range pPkts {
			if err := sendFrame(4, marshalRTP(t, pkt)); err != nil {
				return
			}
		}
		if err := sendFrame(6, marshalRTP(t, audPkt2)); err != nil {
			return
		}

		<-reqDone
	}()

	client, err := NewClient(Config{
		Host:            "10.88.40.31",
		Port:            554,
		Path:            "/stream1",
		User:            user,
		Password:        password,
		TeardownTimeout: 500 * time.Millisecond,
		Clock:           clk,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientConn, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu          sync.Mutex
		videoAUs    []h265.AccessUnit
		audioChunks [][]byte
	)
	firstBatchReady := make(chan struct{})
	secondBatchReady := make(chan struct{})
	firstSignaled := false
	secondSignaled := false

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- client.Run(ctx, Handler{
			OnVideo: func(au h265.AccessUnit) {
				mu.Lock()
				videoAUs = append(videoAUs, au)
				if !firstSignaled && len(videoAUs) == 1 && len(audioChunks) == 1 {
					firstSignaled = true
					close(firstBatchReady)
				}
				if !secondSignaled && len(videoAUs) == 2 && len(audioChunks) == 2 {
					secondSignaled = true
					close(secondBatchReady)
				}
				mu.Unlock()
			},
			OnAudio: func(ulaw16k []byte) {
				mu.Lock()
				// Store slice directly without cloning to verify RTSP clones away from frameBuf.
				audioChunks = append(audioChunks, ulaw16k)
				if !firstSignaled && len(videoAUs) == 1 && len(audioChunks) == 1 {
					firstSignaled = true
					close(firstBatchReady)
				}
				if !secondSignaled && len(videoAUs) == 2 && len(audioChunks) == 2 {
					secondSignaled = true
					close(secondBatchReady)
				}
				mu.Unlock()
			},
		})
	}()

	// Confirm keepalive ticker was configured with timeout/2 = 30s.
	select {
	case d := <-clk.created:
		if d != 30*time.Second {
			t.Fatalf("keepalive ticker interval = %v, want 30s", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for keepalive ticker creation")
	}

	// Wait for first IDR + audio chunk, then trigger OPTIONS keepalive mid-stream.
	select {
	case <-firstBatchReady:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first video/audio batch")
	}
	clk.tickAll()

	// Wait for post-OPTIONS P-frame + audio chunk.
	select {
	case <-secondBatchReady:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-OPTIONS video/audio batch")
	}

	// Cancel context and assert clean TEARDOWN + context.Canceled exit.
	cancel()
	select {
	case <-teardownSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TEARDOWN on cancel")
	}
	select {
	case err := <-runErrCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Client.Run returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Client.Run exit")
	}
	select {
	case sErr := <-serverErrCh:
		t.Fatalf("fake server error: %v", sErr)
	default:
	}

	mu.Lock()
	defer mu.Unlock()
	if len(videoAUs) != 2 {
		t.Fatalf("got %d video AUs, want 2", len(videoAUs))
	}
	if !videoAUs[0].IsKeyframe || len(videoAUs[0].NALUs) != 4 ||
		!bytes.Equal(videoAUs[0].NALUs[0], rawVPS) ||
		!bytes.Equal(videoAUs[0].NALUs[1], rawSPS) ||
		!bytes.Equal(videoAUs[0].NALUs[2], rawPPS) ||
		!bytes.Equal(videoAUs[0].NALUs[3], idr) {
		t.Fatalf("AU 0 did not match expected normalized IDR with SDP PS")
	}
	if videoAUs[1].IsKeyframe || len(videoAUs[1].NALUs) != 1 || !bytes.Equal(videoAUs[1].NALUs[0], pFrame) {
		t.Fatalf("AU 1 did not match expected P-frame")
	}
	if len(audioChunks) != 2 || !bytes.Equal(audioChunks[0], audio16k1) || !bytes.Equal(audioChunks[1], audio16k2) {
		t.Fatalf("unexpected raw 16 kHz audio chunks: count=%d len0=%d len1=%d", len(audioChunks), len(audioChunks[0]), len(audioChunks[1]))
	}
}

func TestClientAuthFailuresAndHandshakeErrors(t *testing.T) {
	t.Parallel()

	sdpStr, _, _, _ := tpLinkFixtureSDP()

	t.Run("wrong password fails fast without leaking password", func(t *testing.T) {
		t.Parallel()
		const secretPass = "super-secret-do-not-leak"
		clientConn, serverConn := net.Pipe()
		go func() {
			defer serverConn.Close()
			br := bufio.NewReader(serverConn)
			for range 2 {
				req, err := readFakeReq(br)
				if err != nil {
					return
				}
				_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 401 Unauthorized\r\nCSeq: %s\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n", req.headers.Get("CSeq"))
			}
		}()

		c, _ := NewClient(Config{
			Host:        "10.88.40.31",
			User:        "admin",
			Password:    secretPass,
			DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		})
		err := c.Run(context.Background(), Handler{})
		if err == nil {
			t.Fatal("expected auth failure error")
		}
		if strings.Contains(err.Error(), secretPass) {
			t.Fatalf("error leaked password: %v", err)
		}
	})

	t.Run("unsupported Basic auth scheme fails fast", func(t *testing.T) {
		t.Parallel()
		clientConn, serverConn := net.Pipe()
		go func() {
			defer serverConn.Close()
			br := bufio.NewReader(serverConn)
			req, err := readFakeReq(br)
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 401 Unauthorized\r\nCSeq: %s\r\nWWW-Authenticate: Basic realm=\"cam\"\r\n\r\n", req.headers.Get("CSeq"))
		}()

		c, _ := NewClient(Config{
			Host:        "10.88.40.31",
			User:        "admin",
			Password:    "pass",
			DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		})
		if err := c.Run(context.Background(), Handler{}); err == nil {
			t.Fatal("expected unsupported Basic auth error")
		}
	})

	t.Run("missing Session or interleaved on SETUP fails fast", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name     string
			vidResp  string
			audResp  string
			playResp string
		}{
			{
				name:    "missing Session",
				vidResp: "RTSP/1.0 200 OK\r\nCSeq: 2\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n",
			},
			{
				name:    "missing interleaved",
				vidResp: "RTSP/1.0 200 OK\r\nCSeq: 2\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast\r\n\r\n",
			},
			{
				name:    "colliding audio RTP channel",
				vidResp: "RTSP/1.0 200 OK\r\nCSeq: 2\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n",
				audResp: "RTSP/1.0 200 OK\r\nCSeq: 3\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n",
			},
			{
				name:    "mismatched audio Session ID",
				vidResp: "RTSP/1.0 200 OK\r\nCSeq: 2\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n",
				audResp: "RTSP/1.0 200 OK\r\nCSeq: 3\r\nSession: s2\r\nTransport: RTP/AVP/TCP;unicast;interleaved=2-3\r\n\r\n",
			},
			{
				name:     "non-200 PLAY response",
				vidResp:  "RTSP/1.0 200 OK\r\nCSeq: 2\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n",
				audResp:  "RTSP/1.0 200 OK\r\nCSeq: 3\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=2-3\r\n\r\n",
				playResp: "RTSP/1.0 500 Internal Server Error\r\nCSeq: 4\r\n\r\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				clientConn, serverConn := net.Pipe()
				go func() {
					defer serverConn.Close()
					br := bufio.NewReader(serverConn)
					req, err := readFakeReq(br)
					if err != nil {
						return
					}
					_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Length: %d\r\n\r\n%s", req.headers.Get("CSeq"), len(sdpStr), sdpStr)
					if _, err := readFakeReq(br); err != nil {
						return
					}
					_, _ = io.WriteString(serverConn, tc.vidResp)
					if tc.audResp != "" {
						if _, err := readFakeReq(br); err != nil {
							return
						}
						_, _ = io.WriteString(serverConn, tc.audResp)
					}
					if tc.playResp != "" {
						if _, err := readFakeReq(br); err != nil {
							return
						}
						_, _ = io.WriteString(serverConn, tc.playResp)
					}
				}()

				c, _ := NewClient(Config{
					Host:        "10.88.40.31",
					DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
				})
				if err := c.Run(context.Background(), Handler{}); err == nil {
					t.Fatalf("%s: expected error", tc.name)
				}
			})
		}
	})
}

func TestClientKeepaliveFailureOversizedFrameAndFramingErrors(t *testing.T) {
	t.Parallel()

	sdpStr, _, _, _ := tpLinkFixtureSDP()

	// Helper running standard unauthenticated DESCRIBE/SETUP/PLAY handshake on serverConn.
	serveHandshake := func(conn net.Conn, br *bufio.Reader) error {
		req, err := readFakeReq(br)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Length: %d\r\n\r\n%s", req.headers.Get("CSeq"), len(sdpStr), sdpStr)
		req, err = readFakeReq(br)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n", req.headers.Get("CSeq"))
		req, err = readFakeReq(br)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=2-3\r\n\r\n", req.headers.Get("CSeq"))
		req, err = readFakeReq(br)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: s1\r\n\r\n", req.headers.Get("CSeq"))
		return nil
	}

	t.Run("non-200 keepalive OPTIONS fails session", func(t *testing.T) {
		t.Parallel()
		clientConn, serverConn := net.Pipe()
		clk := newFakeClock()

		go func() {
			defer serverConn.Close()
			br := bufio.NewReader(serverConn)
			if err := serveHandshake(serverConn, br); err != nil {
				return
			}
			req, err := readFakeReq(br)
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 454 Session Not Found\r\nCSeq: %s\r\n\r\n", req.headers.Get("CSeq"))
		}()

		c, _ := NewClient(Config{
			Host:        "10.88.40.31",
			Clock:       clk,
			DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		})

		errCh := make(chan error, 1)
		go func() { errCh <- c.Run(context.Background(), Handler{}) }()

		<-clk.created
		clk.tickAll()

		select {
		case err := <-errCh:
			if err == nil || !strings.Contains(err.Error(), "454") {
				t.Fatalf("got err=%v, want 454 keepalive error", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for non-200 keepalive error")
		}
	})

	t.Run("maxPendingKeepalives unacknowledged OPTIONS fails session", func(t *testing.T) {
		t.Parallel()
		clientConn, serverConn := net.Pipe()
		clk := newFakeClock()
		receivedOpts := make(chan struct{}, maxPendingKeepalives+1)

		go func() {
			defer serverConn.Close()
			br := bufio.NewReader(serverConn)
			if err := serveHandshake(serverConn, br); err != nil {
				return
			}
			// Read OPTIONS requests without ever replying so pending count hits maxPendingKeepalives.
			for {
				req, err := readFakeReq(br)
				if err != nil {
					return
				}
				if req.method == "OPTIONS" {
					receivedOpts <- struct{}{}
				}
			}
		}()

		c, _ := NewClient(Config{
			Host:        "10.88.40.31",
			Clock:       clk,
			DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		})

		errCh := make(chan error, 1)
		go func() { errCh <- c.Run(context.Background(), Handler{}) }()

		<-clk.created
		for range maxPendingKeepalives {
			clk.tickAll()
			select {
			case <-receivedOpts:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for server to receive OPTIONS")
			}
		}
		// One more tick hits the inFlight >= maxPendingKeepalives limit.
		clk.tickAll()

		select {
		case err := <-errCh:
			if err == nil || !strings.Contains(err.Error(), "keepalive timeout") {
				t.Fatalf("got err=%v, want keepalive timeout error", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for maxPendingKeepalives failure")
		}
	})

	t.Run("Content-Location fallback and non-wildcard session control used end-to-end", func(t *testing.T) {
		t.Parallel()
		aggSDP := strings.Replace(sdpStr, "a=control:*", "a=control:agg", 1)
		const (
			wantBase     = "rtsp://10.88.40.31:554/alt/stream"
			wantAgg      = "rtsp://10.88.40.31:554/alt/stream/agg"
			wantVidSetup = "rtsp://10.88.40.31:554/alt/stream/agg/track1"
			wantAudSetup = "rtsp://10.88.40.31:554/alt/stream/agg/track2"
		)

		clientConn, serverConn := net.Pipe()
		clk := newFakeClock()
		optsOK := make(chan struct{})
		tdSeen := make(chan struct{})
		srvErr := make(chan error, 1)

		go func() {
			defer serverConn.Close()
			br := bufio.NewReader(serverConn)

			req, err := readFakeReq(br)
			if err != nil {
				srvErr <- err
				return
			}
			// Omit Content-Base; provide Content-Location instead.
			_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Location: %s\r\nContent-Length: %d\r\n\r\n%s",
				req.headers.Get("CSeq"), wantBase, len(aggSDP), aggSDP)

			req, err = readFakeReq(br)
			if err != nil || req.method != "SETUP" || req.uri != wantVidSetup {
				srvErr <- fmt.Errorf("video SETUP uri=%q want %q (err=%v)", req.uri, wantVidSetup, err)
				return
			}
			_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n", req.headers.Get("CSeq"))

			req, err = readFakeReq(br)
			if err != nil || req.method != "SETUP" || req.uri != wantAudSetup {
				srvErr <- fmt.Errorf("audio SETUP uri=%q want %q (err=%v)", req.uri, wantAudSetup, err)
				return
			}
			_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: s1\r\nTransport: RTP/AVP/TCP;unicast;interleaved=2-3\r\n\r\n", req.headers.Get("CSeq"))

			req, err = readFakeReq(br)
			if err != nil || req.method != "PLAY" || req.uri != wantAgg {
				srvErr <- fmt.Errorf("PLAY uri=%q want %q (err=%v)", req.uri, wantAgg, err)
				return
			}
			_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: s1\r\n\r\n", req.headers.Get("CSeq"))

			for {
				r, err := readFakeReq(br)
				if err != nil {
					return
				}
				switch r.method {
				case "OPTIONS":
					if r.uri != wantAgg {
						srvErr <- fmt.Errorf("OPTIONS uri=%q want %q", r.uri, wantAgg)
						return
					}
					_, _ = fmt.Fprintf(serverConn, "RTSP/1.0 200 OK\r\nCSeq: %s\r\n\r\n", r.headers.Get("CSeq"))
					close(optsOK)
				case "TEARDOWN":
					if r.uri != wantAgg {
						srvErr <- fmt.Errorf("TEARDOWN uri=%q want %q", r.uri, wantAgg)
						return
					}
					close(tdSeen)
					return
				}
			}
		}()

		c, _ := NewClient(Config{
			Host:            "10.88.40.31",
			TeardownTimeout: 500 * time.Millisecond,
			Clock:           clk,
			DialContext:     func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errCh := make(chan error, 1)
		go func() { errCh <- c.Run(ctx, Handler{}) }()

		<-clk.created
		clk.tickAll()
		select {
		case <-optsOK:
		case err := <-srvErr:
			t.Fatalf("server error: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OPTIONS")
		}

		cancel()
		select {
		case <-tdSeen:
		case err := <-srvErr:
			t.Fatalf("server error: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for TEARDOWN")
		}
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("Run err = %v, want context.Canceled", err)
		}
		select {
		case err := <-srvErr:
			t.Fatalf("server error: %v", err)
		default:
		}
	})

	t.Run("cancel and readLoop error unblock blocked handshake/keepalive writes promptly", func(t *testing.T) {
		t.Parallel()

		// 1. Blocked handshake write (server never reads from net.Pipe, IOTimeout is long).
		clientConn1, serverConn1 := net.Pipe()
		defer serverConn1.Close()
		writeEntered1 := make(chan struct{})
		wrapped1 := &notifyWriteConn{Conn: clientConn1, triggerAt: 1, entered: writeEntered1}

		c1, _ := NewClient(Config{
			Host:        "10.88.40.31",
			IOTimeout:   10 * time.Second,
			DialContext: func(context.Context, string, string) (net.Conn, error) { return wrapped1, nil },
		})
		ctx1, cancel1 := context.WithCancel(context.Background())
		errCh1 := make(chan error, 1)
		go func() { errCh1 <- c1.Run(ctx1, Handler{}) }()

		<-writeEntered1
		start1 := time.Now()
		cancel1()
		select {
		case err := <-errCh1:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("blocked handshake cancel err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start1); elapsed > time.Second {
				t.Fatalf("blocked handshake cancel took %v, expected prompt unblock", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked handshake write did not unblock on ctx cancel")
		}

		// 2. Blocked keepalive write (server stops reading after PLAY; WriteTimeout is long).
		clientConn2, serverConn2 := net.Pipe()
		defer serverConn2.Close()
		clk2 := newFakeClock()
		handshakeDone2 := make(chan struct{})
		writeEntered2 := make(chan struct{})
		// Handshake does 4 writes (DESCRIBE, SETUP video, SETUP audio, PLAY); 5th write is OPTIONS.
		wrapped2 := &notifyWriteConn{Conn: clientConn2, triggerAt: 5, entered: writeEntered2}

		go func() {
			br := bufio.NewReader(serverConn2)
			if err := serveHandshake(serverConn2, br); err != nil {
				return
			}
			close(handshakeDone2)
			// Intentionally stop reading so keepalive OPTIONS Write blocks on net.Pipe!
		}()

		c2, _ := NewClient(Config{
			Host:            "10.88.40.31",
			WriteTimeout:    10 * time.Second,
			TeardownTimeout: 50 * time.Millisecond,
			Clock:           clk2,
			DialContext:     func(context.Context, string, string) (net.Conn, error) { return wrapped2, nil },
		})
		ctx2, cancel2 := context.WithCancel(context.Background())
		errCh2 := make(chan error, 1)
		go func() { errCh2 <- c2.Run(ctx2, Handler{}) }()

		<-handshakeDone2
		<-clk2.created
		clk2.tickAll()
		<-writeEntered2

		start2 := time.Now()
		cancel2()
		select {
		case err := <-errCh2:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("blocked keepalive cancel err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start2); elapsed > time.Second {
				t.Fatalf("blocked keepalive cancel took %v, expected prompt unblock", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked keepalive write did not unblock on ctx cancel")
		}

		// 3. Non-cancellation readLoop error unblocks a blocked keepalive write immediately.
		clientConn3, serverConn3 := net.Pipe()
		defer serverConn3.Close()
		clk3 := newFakeClock()
		handshakeDone3 := make(chan struct{})
		writeEntered3 := make(chan struct{})
		triggerBadRead := make(chan struct{})
		wrapped3 := &notifyWriteConn{Conn: clientConn3, triggerAt: 5, entered: writeEntered3}

		go func() {
			br := bufio.NewReader(serverConn3)
			if err := serveHandshake(serverConn3, br); err != nil {
				return
			}
			close(handshakeDone3)
			// Wait until keepalive OPTIONS write is blocked, then send corrupt framing (without reading OPTIONS).
			<-triggerBadRead
			_, _ = serverConn3.Write([]byte("CORRUPT STREAM\r\n"))
		}()

		c3, _ := NewClient(Config{
			Host:         "10.88.40.31",
			WriteTimeout: 10 * time.Second,
			Clock:        clk3,
			DialContext:  func(context.Context, string, string) (net.Conn, error) { return wrapped3, nil },
		})
		errCh3 := make(chan error, 1)
		go func() { errCh3 <- c3.Run(context.Background(), Handler{}) }()

		<-handshakeDone3
		<-clk3.created
		clk3.tickAll()
		<-writeEntered3

		start3 := time.Now()
		close(triggerBadRead)
		select {
		case err := <-errCh3:
			if err == nil {
				t.Fatal("expected framing error from corrupt stream")
			}
			if elapsed := time.Since(start3); elapsed > time.Second {
				t.Fatalf("readLoop exit took %v to unblock blocked keepalive write", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("readLoop error did not unblock blocked keepalive write promptly")
		}
	})

	t.Run("oversized video frame dropped cleanly while next valid frame arrives", func(t *testing.T) {
		t.Parallel()
		clientConn, serverConn := net.Pipe()

		bigFrame := make([]byte, 2+300)
		bigFrame[0] = h265.NALUTypePFrame << 1
		bigFrame[1] = 1
		smallFrame := make([]byte, 2+30)
		smallFrame[0] = h265.NALUTypePFrame << 1
		smallFrame[1] = 1

		pay := h265.NewPayloader(120, 1, 1, 96)
		bigPkts := pay.PacketizeNALUs([][]byte{bigFrame}, 1000)
		smallPkts := pay.PacketizeNALUs([][]byte{smallFrame}, 4000)

		go func() {
			defer serverConn.Close()
			br := bufio.NewReader(serverConn)
			if err := serveHandshake(serverConn, br); err != nil {
				return
			}
			for _, pkt := range bigPkts {
				_ = writeInterleavedFrame(serverConn, 0, marshalRTP(t, pkt))
			}
			for _, pkt := range smallPkts {
				_ = writeInterleavedFrame(serverConn, 0, marshalRTP(t, pkt))
			}
		}()

		c, _ := NewClient(Config{
			Host:         "10.88.40.31",
			MaxFrameSize: 100, // bigFrame (302 B) exceeds cap; smallFrame (32 B) fits
			DialContext:  func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		})

		var got []h265.AccessUnit
		_ = c.Run(context.Background(), Handler{
			OnVideo: func(au h265.AccessUnit) {
				got = append(got, au)
			},
		})
		if len(got) != 1 || got[0].Timestamp != 4000 || len(got[0].NALUs) != 1 || !bytes.Equal(got[0].NALUs[0], smallFrame) {
			t.Fatalf("expected only smallFrame after oversized drop, got %d AUs", len(got))
		}
	})

	t.Run("truncated interleaved frame and corrupt non-$ bytes fail fast", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			bytes []byte
		}{
			{"truncated interleaved frame", []byte{'$', 0, 0x01, 0x00, 0x80, 0x60}}, // declares 256 bytes, EOF after 2
			{"corrupt non-dollar stream", []byte("GARBAGE NOT RTSP\r\n")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				clientConn, serverConn := net.Pipe()
				go func() {
					defer serverConn.Close()
					br := bufio.NewReader(serverConn)
					if err := serveHandshake(serverConn, br); err != nil {
						return
					}
					_, _ = serverConn.Write(tc.bytes)
				}()

				c, _ := NewClient(Config{
					Host:        "10.88.40.31",
					DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
				})
				if err := c.Run(context.Background(), Handler{}); err == nil {
					t.Fatalf("%s: expected error", tc.name)
				}
			})
		}
	})
}

func TestNewClientValidation(t *testing.T) {
	t.Parallel()

	for _, cfg := range []Config{
		{Host: ""},
		{Host: "10.0.0.1", Port: -1},
		{Host: "10.0.0.1", Port: 70000},
		{Host: "10.0.0.1", Path: "stream1"},
		{Host: "10.0.0.1", Path: "/stream 1"},
	} {
		if _, err := NewClient(cfg); err == nil {
			t.Fatalf("NewClient(%+v) succeeded, want error", cfg)
		}
	}
	if _, err := NewClient(Config{Host: "10.0.0.1"}); err != nil {
		t.Fatalf("NewClient(valid minimal) failed: %v", err)
	}
}
