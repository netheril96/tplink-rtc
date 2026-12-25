package playback

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/digest"
	"github.com/pion/rtp"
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

func (c *fakeClock) NewTimer(d time.Duration) clock.Timer   { return clock.Real().NewTimer(d) }
func (c *fakeClock) NewTicker(d time.Duration) clock.Ticker { return clock.Real().NewTicker(d) }

type fakeRTSPRequest struct {
	Method  string
	URI     string
	Headers textproto.MIMEHeader
	Body    []byte
}

func readFakeRTSPRequest(br *bufio.Reader) (*fakeRTSPRequest, error) {
	reqLine, err := readBoundedLine(br, maxProtocolLineBytes)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(reqLine, " ")
	if len(parts) < 3 {
		return nil, fmt.Errorf("bad request line %q", reqLine)
	}
	headers := make(textproto.MIMEHeader)
	for {
		line, err := readBoundedLine(br, maxProtocolLineBytes)
		if err != nil {
			return nil, err
		}
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("bad header %q", line)
		}
		headers.Add(textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(k)), strings.TrimSpace(v))
	}
	var body []byte
	if clStr := headers.Get("Content-Length"); clStr != "" {
		cl, err := strconv.Atoi(clStr)
		if err != nil {
			return nil, err
		}
		if cl > 0 {
			body = make([]byte, cl)
			if _, err := io.ReadFull(br, body); err != nil {
				return nil, err
			}
		}
	}
	return &fakeRTSPRequest{
		Method:  parts[0],
		URI:     parts[1],
		Headers: headers,
		Body:    body,
	}, nil
}

func writeFakeRTSPResponse(w io.Writer, status int, reason string, headers map[string]string, body string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "RTSP/1.0 %d %s\r\n", status, reason)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	if body != "" {
		fmt.Fprintf(&b, "Content-Type: application/json\r\n")
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	b.WriteString(body)
	_, err := io.WriteString(w, b.String())
	return err
}

func writeInterleavedFrame(w io.Writer, channel byte, payload []byte) error {
	var hdr [4]byte
	hdr[0] = '$'
	hdr[1] = channel
	binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func performFakeCameraHandshake(t *testing.T, serverConn net.Conn, user, pass, sessionID string) (*bufio.Reader, *fakeRTSPRequest) {
	t.Helper()
	br := bufio.NewReader(serverConn)

	// CSeq 0
	req0, err := readFakeRTSPRequest(br)
	if err != nil {
		t.Errorf("server read CSeq 0: %v", err)
		return nil, nil
	}
	if req0.Method != "MULTITRANS" || req0.Headers.Get("Cseq") != "0" {
		t.Errorf("unexpected CSeq 0 request: %+v", req0)
	}
	const realm = "TP-LINK IP-Camera"
	const nonce = "a1b2c3d4e5f60708"
	if err := writeFakeRTSPResponse(serverConn, 401, "Unauthorized", map[string]string{
		"CSeq":             "0",
		"WWW-Authenticate": fmt.Sprintf(`Digest realm="%s", nonce="%s"`, realm, nonce),
	}, ""); err != nil {
		t.Errorf("server write 401: %v", err)
		return nil, nil
	}

	// CSeq 1
	req1, err := readFakeRTSPRequest(br)
	if err != nil {
		t.Errorf("server read CSeq 1: %v", err)
		return nil, nil
	}
	wantAuth := digest.Authorize(user, pass, "MULTITRANS", multitransURI, digest.Challenge{
		Realm:     realm,
		Nonce:     nonce,
		Algorithm: "MD5",
	})
	if req1.Headers.Get("Authorization") != wantAuth {
		t.Errorf("CSeq 1 Authorization = %q, want %q", req1.Headers.Get("Authorization"), wantAuth)
	}
	if err := writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{
		"CSeq":    "1",
		"Session": "deadbeef",
	}, ""); err != nil {
		t.Errorf("server write CSeq 1 200: %v", err)
		return nil, nil
	}

	// CSeq 2 (playback2)
	req2, err := readFakeRTSPRequest(br)
	if err != nil {
		t.Errorf("server read CSeq 2: %v", err)
		return nil, nil
	}
	body2 := fmt.Sprintf(`{"type":"response","seq":0,"params":{"error_code":0,"session_id":%q,"interleaved":[{"channel":0,"interleaved_id":"0-1"}]}}`, sessionID)
	if err := writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"CSeq": "2"}, body2); err != nil {
		t.Errorf("server write CSeq 2 200: %v", err)
		return nil, nil
	}

	return br, req2
}

// --- Pure unit tests ---

func TestParseScale(t *testing.T) {
	t.Parallel()

	for _, valid := range []Scale{Scale1x, Scale2x, Scale4x} {
		got, err := ParseScale(string(valid))
		if err != nil || got != valid || got.String() != string(valid) {
			t.Fatalf("ParseScale(%q) = (%q, %v), want %q", valid, got, err, valid)
		}
	}

	for _, bad := range []string{"", "1/16", "1/8", "1/4", "1/2", "8/1", "16/1", "1x", "2", " 1/1 "} {
		if _, err := ParseScale(bad); !errors.Is(err, ErrInvalidScale) {
			t.Fatalf("ParseScale(%q) err = %v, want ErrInvalidScale", bad, err)
		}
	}
}

func TestParsePlayRequest(t *testing.T) {
	t.Parallel()

	const base int64 = 1798041600
	req, err := ParsePlayRequest(base, base+maxPlayRangeSeconds, "2/1", 7)
	if err != nil {
		t.Fatalf("valid 48h request failed: %v", err)
	}
	if req.Start != base || req.End != base+maxPlayRangeSeconds || req.Scale != Scale2x || req.Gen != 7 {
		t.Fatalf("unexpected req: %+v", req)
	}

	if err := (PlayRequest{}).Validate(); !errors.Is(err, ErrInvalidScale) {
		t.Fatalf("zero PlayRequest Validate err = %v, want ErrInvalidScale", err)
	}

	rangeBad := []struct {
		name       string
		start, end int64
	}{
		{name: "zero_start", start: 0, end: 100},
		{name: "negative_start", start: -1, end: 100},
		{name: "equal", start: 100, end: 100},
		{name: "reversed", start: 200, end: 100},
		{name: "exceeds_48h_by_1s", start: base, end: base + maxPlayRangeSeconds + 1},
	}
	for _, tc := range rangeBad {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParsePlayRequest(tc.start, tc.end, "1/1", 1); !errors.Is(err, ErrInvalidRange) {
				t.Fatalf("ParsePlayRequest(%d, %d) err = %v, want ErrInvalidRange", tc.start, tc.end, err)
			}
		})
	}

	if _, err := ParsePlayRequest(base, base+60, "8/1", 1); !errors.Is(err, ErrInvalidScale) {
		t.Fatalf("bad scale err = %v, want ErrInvalidScale", err)
	}
}

func buildRawRTPWithExtension(profile uint16, extPayload []byte, rtpPayload []byte) []byte {
	// 12-byte fixed RTP header with V=2, X=1, PT=96.
	buf := make([]byte, 12+4+len(extPayload)+len(rtpPayload))
	buf[0] = 0x90 // V=2, P=0, X=1, CC=0
	buf[1] = 96   // M=0, PT=96
	binary.BigEndian.PutUint16(buf[2:4], 42)
	binary.BigEndian.PutUint32(buf[4:8], 90000)
	binary.BigEndian.PutUint32(buf[8:12], 0x11223344)
	// 4-byte extension header: profile (16-bit) + length in 32-bit words (16-bit).
	binary.BigEndian.PutUint16(buf[12:14], profile)
	binary.BigEndian.PutUint16(buf[14:16], uint16(len(extPayload)/4))
	copy(buf[16:16+len(extPayload)], extPayload)
	copy(buf[16+len(extPayload):], rtpPayload)
	return buf
}

func TestParseWallClockExtensionWire(t *testing.T) {
	t.Parallel()

	// Real capture value from tplink_playback_protocol.md: 0x6b2b3b23 = 1797995299.
	ext := []byte{0x03, 0x00, 0x01, 0x04, 0x04, 0x00, 0x05, 0x00, 0x6b, 0x2b, 0x3b, 0x23}
	raw := buildRawRTPWithExtension(0x0100, ext, []byte{0x40, 0x01, 0x0c})

	var pkt rtp.Packet
	if err := pkt.Unmarshal(raw); err != nil {
		t.Fatalf("rtp.Packet.Unmarshal failed: %v", err)
	}
	epoch, ok := ParseWallClockExtension(&pkt)
	if !ok || epoch != 1797995299 {
		t.Fatalf("ParseWallClockExtension = (%d, %v), want (1797995299, true)", epoch, ok)
	}

	// Nil packet.
	if _, ok := ParseWallClockExtension(nil); ok {
		t.Fatal("expected false for nil packet")
	}

	// Missing extension bit (X=0).
	noExtRaw := []byte{0x80, 96, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0x40, 0x01}
	var noExtPkt rtp.Packet
	if err := noExtPkt.Unmarshal(noExtRaw); err != nil {
		t.Fatalf("unmarshal noExt: %v", err)
	}
	if _, ok := ParseWallClockExtension(&noExtPkt); ok {
		t.Fatal("expected false when X=0")
	}

	// Wrong profile.
	wrongProfRaw := buildRawRTPWithExtension(0x0101, ext, []byte{0x40})
	var wrongProfPkt rtp.Packet
	if err := wrongProfPkt.Unmarshal(wrongProfRaw); err != nil {
		t.Fatalf("unmarshal wrongProf: %v", err)
	}
	if _, ok := ParseWallClockExtension(&wrongProfPkt); ok {
		t.Fatal("expected false for wrong extension profile")
	}

	// Truncated extension (2 words = 8 bytes instead of 3 words = 12 bytes).
	shortRaw := buildRawRTPWithExtension(0x0100, ext[:8], []byte{0x40})
	var shortPkt rtp.Packet
	if err := shortPkt.Unmarshal(shortRaw); err != nil {
		t.Fatalf("unmarshal short: %v", err)
	}
	if _, ok := ParseWallClockExtension(&shortPkt); ok {
		t.Fatal("expected false for 8-byte extension")
	}

	// Oversized extension (4 words = 16 bytes).
	longExt := append(bytes.Clone(ext), 0, 0, 0, 0)
	longRaw := buildRawRTPWithExtension(0x0100, longExt, []byte{0x40})
	var longPkt rtp.Packet
	if err := longPkt.Unmarshal(longRaw); err != nil {
		t.Fatalf("unmarshal long: %v", err)
	}
	if _, ok := ParseWallClockExtension(&longPkt); ok {
		t.Fatal("expected false for 16-byte extension")
	}

	// Wrong prefix byte in each of the 8 prefix positions.
	for i := 0; i < 8; i++ {
		badExt := bytes.Clone(ext)
		badExt[i] ^= 0xff
		var badPkt rtp.Packet
		if err := badPkt.Unmarshal(buildRawRTPWithExtension(0x0100, badExt, []byte{0x40})); err != nil {
			t.Fatalf("unmarshal badPrefix[%d]: %v", i, err)
		}
		if _, ok := ParseWallClockExtension(&badPkt); ok {
			t.Fatalf("expected false for corrupted prefix byte %d", i)
		}
	}
}

func TestTSRebaser(t *testing.T) {
	t.Parallel()

	t.Run("zero_value_normal_speeds_and_discontinuity", func(t *testing.T) {
		t.Parallel()

		var r TSRebaser
		// MarkDiscontinuity before first packet must not shift initial output.
		r.MarkDiscontinuity()
		if got := r.Rebase(10000); got != 0 {
			t.Fatalf("first Rebase = %d, want 0", got)
		}
		// Same timestamp (delta == 0) keeps output unchanged.
		if got := r.Rebase(10000); got != 0 {
			t.Fatalf("delta=0 Rebase = %d, want 0", got)
		}
		// 1x (+4500), 2x (+2250), 4x (+45000).
		if got := r.Rebase(14500); got != 4500 {
			t.Fatalf("1x Rebase = %d, want 4500", got)
		}
		if got := r.Rebase(16750); got != 6750 {
			t.Fatalf("2x Rebase = %d, want 6750", got)
		}
		if got := r.Rebase(61750); got != 51750 {
			t.Fatalf("4x Rebase = %d, want 51750", got)
		}

		// Seek discontinuity: camera resets inTS to 0. Double MarkDiscontinuity is idempotent.
		r.MarkDiscontinuity()
		r.MarkDiscontinuity()
		if got := r.Rebase(0); got != 51750+discontinuityStep {
			t.Fatalf("post-seek Rebase(0) = %d, want %d", got, 51750+discontinuityStep)
		}
		// Back-to-back seek where previous inTS was 0 and new inTS is also 0.
		r.MarkDiscontinuity()
		if got := r.Rebase(0); got != 51750+2*discontinuityStep {
			t.Fatalf("back-to-back seek Rebase(0) = %d, want %d", got, 51750+2*discontinuityStep)
		}
		if got := r.Rebase(4500); got != 51750+3*discontinuityStep {
			t.Fatalf("post-seek normal Rebase(4500) = %d, want %d", got, 51750+3*discontinuityStep)
		}
	})

	t.Run("uint32_wraparound_and_gap_clamp", func(t *testing.T) {
		t.Parallel()

		initialOut := uint32(0xFFFF_F000)
		r := NewTSRebaser(initialOut)
		if got := r.Rebase(0xFFFF_FE00); got != initialOut {
			t.Fatalf("initial = 0x%x, want 0xfffff000", got)
		}
		// Input wraps by +4500 (0xFFFF_FE00 + 4500 = 0x0000_0F94); output also wraps.
		wantWrap := initialOut + 4500
		if got := r.Rebase(0x0000_0F94); got != wantWrap {
			t.Fatalf("wrap Rebase = 0x%x, want 0x%x", got, wantWrap)
		}

		// Exact 5s boundary (maxNormalDelta = 450000) is preserved.
		if got := r.Rebase(0x0000_0F94 + maxNormalDelta); got != wantWrap+maxNormalDelta {
			t.Fatalf("exact 5s delta = %d, want %d", got, wantWrap+maxNormalDelta)
		}

		// 5s + 1 tick is clamped to discontinuityStep (+4500).
		prevOut := wantWrap + maxNormalDelta
		prevIn := uint32(0x0000_0F94) + maxNormalDelta
		if got := r.Rebase(prevIn + maxNormalDelta + 1); got != prevOut+discontinuityStep {
			t.Fatalf("large gap clamp = %d, want %d", got, prevOut+discontinuityStep)
		}

		// Backward timestamp jump (e.g. unexpected reset) is clamped to +4500, never goes backward.
		curOut := prevOut + discontinuityStep
		if got := r.Rebase(0); got != curOut+discontinuityStep {
			t.Fatalf("backward jump clamp = %d, want %d", got, curOut+discontinuityStep)
		}
	})
}

// --- net.Pipe protocol tests ---

func TestProtocolConnHandshakeAndSessionParsing(t *testing.T) {
	t.Parallel()

	t.Run("success_with_non_zero_session_id", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		clk := newFakeClock(time.UnixMicro(1798128942994308))
		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{
			User:     "admin",
			Password: "secret-password",
			ClientID: "D03AC1D8-1697-4BCE-A653-AC39314C5C20",
			Clock:    clk,
		})

		serverDone := make(chan *fakeRTSPRequest, 1)
		go func() {
			_, req2 := performFakeCameraHandshake(t, serverConn, "admin", "secret-password", "1")
			serverDone <- req2
		}()

		if err := pc.Start(context.Background(), req); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		req2 := <-serverDone
		if req2 == nil {
			t.Fatal("missing CSeq 2 request")
		}
		if req2.Headers.Get("X-Data-Window-Size") != "50" {
			t.Fatalf("X-Data-Window-Size = %q, want 50", req2.Headers.Get("X-Data-Window-Size"))
		}
		var parsed playback2Request
		if err := json.Unmarshal(req2.Body, &parsed); err != nil {
			t.Fatalf("unmarshal playback2 body: %v", err)
		}
		pb := parsed.Params.Playback2
		if parsed.Type != "request" || parsed.Seq != 0 || parsed.Params.Method != "get" ||
			len(pb.PrivaryAuth) != 1 || pb.PrivaryAuth[0] != 0 ||
			pb.ClientID != "D03AC1D8-1697-4BCE-A653-AC39314C5C20" ||
			pb.Scale != "1/1" || pb.StartTime != "1798041600" || pb.EndTime != "1798127999" ||
			pb.Timestamp != "1798128942994308" {
			t.Fatalf("unexpected playback2 body: %s", string(req2.Body))
		}
		if pc.SessionID() != "1" || pc.VideoChannel() != 0 || pc.AudioChannel() != 1 {
			t.Fatalf("negotiated state = (sid=%q, v=%d, a=%d)", pc.SessionID(), pc.VideoChannel(), pc.AudioChannel())
		}
	})

	t.Run("omitted_interleaved_defaults_to_0_and_1", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "4/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

		go func() {
			br := bufio.NewReader(serverConn)
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 401, "Unauthorized", map[string]string{
				"WWW-Authenticate": `Digest realm="TP-LINK IP-Camera", nonce="abc"`,
			}, "")
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, "")
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, `{"type":"response","seq":0,"params":{"error_code":0,"session_id":"0"}}`)
		}()

		if err := pc.Start(context.Background(), req); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		if pc.SessionID() != "0" || pc.VideoChannel() != 0 || pc.AudioChannel() != 1 {
			t.Fatalf("defaults = (sid=%q, v=%d, a=%d)", pc.SessionID(), pc.VideoChannel(), pc.AudioChannel())
		}
	})

	t.Run("rejects_bad_session_id_and_interleaved_id", func(t *testing.T) {
		t.Parallel()

		badBodies := []struct {
			name string
			body string
		}{
			{
				name: "missing_session_id",
				body: `{"type":"response","seq":0,"params":{"error_code":0,"interleaved":[{"channel":0,"interleaved_id":"0-1"}]}}`,
			},
			{
				name: "whitespace_session_id",
				body: `{"type":"response","seq":0,"params":{"error_code":0,"session_id":"   "}}`,
			},
			{
				name: "control_char_session_id",
				body: `{"type":"response","seq":0,"params":{"error_code":0,"session_id":"0\r\nX-Injected: 1"}}`,
			},
			{
				name: "nonzero_error_code",
				body: `{"type":"response","seq":0,"params":{"error_code":-1,"session_id":"0"}}`,
			},
			{
				name: "missing_error_code",
				body: `{"type":"response","seq":0,"params":{"session_id":"0"}}`,
			},
			{
				name: "unsupported_interleaved_id",
				body: `{"type":"response","seq":0,"params":{"error_code":0,"session_id":"0","interleaved":[{"channel":0,"interleaved_id":"2-3"}]}}`,
			},
			{
				name: "missing_channel_0",
				body: `{"type":"response","seq":0,"params":{"error_code":0,"session_id":"0","interleaved":[{"channel":1,"interleaved_id":"0-1"}]}}`,
			},
		}

		for _, tc := range badBodies {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				clientConn, serverConn := net.Pipe()
				defer clientConn.Close()
				defer serverConn.Close()

				req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
				pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

				go func() {
					br := bufio.NewReader(serverConn)
					_, _ = readFakeRTSPRequest(br)
					_ = writeFakeRTSPResponse(serverConn, 401, "Unauthorized", map[string]string{
						"WWW-Authenticate": `Digest realm="TP-LINK IP-Camera", nonce="abc"`,
					}, "")
					_, _ = readFakeRTSPRequest(br)
					_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, "")
					_, _ = readFakeRTSPRequest(br)
					_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, tc.body)
				}()

				if err := pc.Start(context.Background(), req); !errors.Is(err, ErrProtocol) {
					t.Fatalf("Start(%s) err = %v, want ErrProtocol", tc.name, err)
				}
			})
		}
	})
}

func TestProtocolConnDemuxAndFlowControl(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

	ackReceived := make(chan *fakeRTSPRequest, 1)
	go func() {
		br, _ := performFakeCameraHandshake(t, serverConn, "admin", "pw", "7")
		if br == nil {
			return
		}
		// Send video RTP, sequence: 0, audio RTP, sequence: 25, then read fire-and-forget ACK, then send finished.
		_ = writeInterleavedFrame(serverConn, 0, []byte{0x80, 96, 0, 1})
		_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{
			"X-Session-Id":    "7",
			"X-Data-Sequence": "0",
		}, `{"type":"notification","params":{"event_type":"stream_sequence","sequence":0}}`)
		_ = writeInterleavedFrame(serverConn, 1, []byte{0x80, 0, 0, 2})
		_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{
			"X-Session-Id":    "7",
			"X-Data-Sequence": "25",
		}, `{"type":"notification","params":{"event_type":"stream_sequence","sequence":25}}`)

		// Expect ONLY the ACK for sequence 25 (sequence 0 must NOT be sent!).
		ackReq, err := readFakeRTSPRequest(br)
		if err != nil {
			t.Errorf("server read X-Data-Received: %v", err)
			return
		}
		ackReceived <- ackReq

		// Notice: camera does NOT send any RTSP reply to X-Data-Received (fire-and-forget!).
		_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{
			"X-Session-Id": "7",
		}, `{"type":"notification","params":{"event_type":"stream_status","status":"finished"}}`)
	}()

	if err := pc.Start(context.Background(), req); err != nil {
		t.Fatalf("Start: %v", err)
	}

	ev1, err := pc.ReadEvent(2 * time.Second)
	if err != nil || ev1.Kind != EventRTP || ev1.Channel != 0 || !bytes.Equal(ev1.Payload, []byte{0x80, 96, 0, 1}) {
		t.Fatalf("ev1 = (%+v, %v)", ev1, err)
	}

	ev2, err := pc.ReadEvent(2 * time.Second)
	if err != nil || ev2.Kind != EventStreamSequence || ev2.DataSequence != 0 {
		t.Fatalf("ev2 = (%+v, %v)", ev2, err)
	}
	// Must be a no-op (writes nothing on the pipe).
	if err := pc.SendDataReceived(ev2.DataSequence); err != nil {
		t.Fatalf("SendDataReceived(0): %v", err)
	}

	ev3, err := pc.ReadEvent(2 * time.Second)
	if err != nil || ev3.Kind != EventRTP || ev3.Channel != 1 || !bytes.Equal(ev3.Payload, []byte{0x80, 0, 0, 2}) {
		t.Fatalf("ev3 = (%+v, %v)", ev3, err)
	}

	ev4, err := pc.ReadEvent(2 * time.Second)
	if err != nil || ev4.Kind != EventStreamSequence || ev4.DataSequence != 25 {
		t.Fatalf("ev4 = (%+v, %v)", ev4, err)
	}
	if err := pc.SendDataReceived(ev4.DataSequence); err != nil {
		t.Fatalf("SendDataReceived(25): %v", err)
	}

	ackReq := <-ackReceived
	if ackReq.Method != "MULTITRANS" ||
		ackReq.Headers.Get("Cseq") != "3" ||
		ackReq.Headers.Get("X-Session-Id") != "7" ||
		ackReq.Headers.Get("X-Data-Received") != "25" ||
		string(ackReq.Body) != streamSequenceAckBody {
		t.Fatalf("unexpected X-Data-Received request: %+v body=%q", ackReq, string(ackReq.Body))
	}

	ev5, err := pc.ReadEvent(2 * time.Second)
	if err != nil || ev5.Kind != EventStreamStatus || ev5.StreamStatus != "finished" {
		t.Fatalf("ev5 = (%+v, %v)", ev5, err)
	}
}

func TestProtocolConnHeaderSequenceFallbackAndPlayErrors(t *testing.T) {
	t.Parallel()

	t.Run("x_data_sequence_header_fallback", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

		go func() {
			br, _ := performFakeCameraHandshake(t, serverConn, "admin", "pw", "0")
			if br == nil {
				return
			}
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{
				"X-Data-Sequence": "50",
			}, `{"type":"notification","params":{"event_type":"stream_sequence"}}`)
		}()

		if err := pc.Start(context.Background(), req); err != nil {
			t.Fatalf("Start: %v", err)
		}
		ev, err := pc.ReadEvent(2 * time.Second)
		if err != nil || ev.Kind != EventStreamSequence || ev.DataSequence != 50 {
			t.Fatalf("ev = (%+v, %v), want DataSequence=50", ev, err)
		}
	})

	t.Run("do_play_error_code_and_ctx_cancel", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

		go func() {
			br, _ := performFakeCameraHandshake(t, serverConn, "admin", "pw", "0")
			if br == nil {
				return
			}
			// First do.play (seq 1): return error_code -1.
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, `{"type":"response","seq":1,"params":{"error_code":-1}}`)

			// Second do.play (seq 2): caller cancels ctx before response arrives, then late response arrives.
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, `{"type":"response","seq":2,"params":{"error_code":0}}`)
		}()

		if err := pc.Start(context.Background(), req); err != nil {
			t.Fatalf("Start: %v", err)
		}

		cmd1, err := pc.BeginPlay(req, nil)
		if err != nil {
			t.Fatalf("BeginPlay 1: %v", err)
		}
		ev1, err := pc.ReadEvent(2 * time.Second)
		if err != nil || ev1.Kind != EventResponse || ev1.ResponseSeq != 1 || ev1.ErrorCode != -1 {
			t.Fatalf("ev1 = (%+v, %v)", ev1, err)
		}
		ev1.Deliver()
		if err := cmd1.Wait(context.Background()); !errors.Is(err, ErrProtocol) {
			t.Fatalf("cmd1.Wait err = %v, want ErrProtocol", err)
		}

		cmd2, err := pc.BeginPlay(req, nil)
		if err != nil {
			t.Fatalf("BeginPlay 2: %v", err)
		}
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := cmd2.Wait(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("cmd2.Wait err = %v, want context.Canceled", err)
		}
		// Late response delivery must be a safe no-op.
		ev2, err := pc.ReadEvent(2 * time.Second)
		if err != nil || ev2.Kind != EventResponse || ev2.ResponseSeq != 2 {
			t.Fatalf("ev2 = (%+v, %v)", ev2, err)
		}
		ev2.Deliver()
	})
}

func TestProtocolConnMidSessionPlayAndSynchronousDelivery(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	clk := newFakeClock(time.UnixMicro(1798129909442024))
	initialReq, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	seekReq, _ := ParsePlayRequest(1798049400, 1798127999, "2/1", 2)
	pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw", Clock: clk})

	playReqCaptured := make(chan *fakeRTSPRequest, 1)
	go func() {
		br, _ := performFakeCameraHandshake(t, serverConn, "admin", "pw", "3")
		if br == nil {
			return
		}
		playReq, err := readFakeRTSPRequest(br)
		if err != nil {
			t.Errorf("server read do.play: %v", err)
			return
		}
		playReqCaptured <- playReq

		// Camera emits 2 trailing pre-seek RTP packets BEFORE the do.play response, then post-seek RTP.
		_ = writeInterleavedFrame(serverConn, 0, []byte("pre-seek-1"))
		_ = writeInterleavedFrame(serverConn, 0, []byte("pre-seek-2"))
		_ = writeFakeRTSPResponse(serverConn, 200, "OK", map[string]string{"X-Session-Id": "3"},
			`{"type":"response","seq":1,"params":{"error_code":0}}`)
		_ = writeInterleavedFrame(serverConn, 0, []byte("post-seek-idr"))
	}()

	if err := pc.Start(context.Background(), initialReq); err != nil {
		t.Fatalf("Start: %v", err)
	}

	var (
		armedSeq        atomic.Int32
		resetCompleted  atomic.Bool
		suppressedCount atomic.Int32
		postSeekPayload = make(chan []byte, 1)
	)

	// Start read loop simulating Commit 5's single-owner synchronous reset on EventResponse.
	readLoopDone := make(chan error, 1)
	go func() {
		for {
			ev, err := pc.ReadEvent(2 * time.Second)
			if err != nil {
				readLoopDone <- err
				return
			}
			switch ev.Kind {
			case EventRTP:
				if armedSeq.Load() != 0 && !resetCompleted.Load() {
					suppressedCount.Add(1)
					continue
				}
				postSeekPayload <- ev.Payload
				readLoopDone <- nil
				return
			case EventResponse:
				if int32(ev.ResponseSeq) == armedSeq.Load() && ev.StatusCode == 200 && ev.ErrorCode == 0 {
					// Synchronous reset happens STRICTLY BEFORE ev.Deliver() unblocks cmd.Wait().
					resetCompleted.Store(true)
				}
				ev.Deliver()
			}
		}
	}()

	cmd, err := pc.BeginPlay(seekReq, func(seq int) {
		armedSeq.Store(int32(seq))
	})
	if err != nil {
		t.Fatalf("BeginPlay: %v", err)
	}
	if cmd.Seq() != 1 {
		t.Fatalf("cmd.Seq() = %d, want 1", cmd.Seq())
	}

	if err := cmd.Wait(context.Background()); err != nil {
		t.Fatalf("cmd.Wait failed: %v", err)
	}
	// Guarantee: media reset completed strictly before Wait returned.
	if !resetCompleted.Load() {
		t.Fatal("cmd.Wait returned before read loop completed synchronous media reset")
	}
	if suppressedCount.Load() != 2 {
		t.Fatalf("suppressed pre-seek packets = %d, want 2", suppressedCount.Load())
	}

	gotPost := <-postSeekPayload
	if string(gotPost) != "post-seek-idr" {
		t.Fatalf("post-seek payload = %q, want post-seek-idr", string(gotPost))
	}
	if err := <-readLoopDone; err != nil {
		t.Fatalf("read loop error: %v", err)
	}

	wirePlay := <-playReqCaptured
	if wirePlay.Headers.Get("X-Session-Id") != "3" || wirePlay.Headers.Get("Cseq") != "3" {
		t.Fatalf("wire do.play headers = %+v", wirePlay.Headers)
	}
	var body doPlayRequest
	if err := json.Unmarshal(wirePlay.Body, &body); err != nil {
		t.Fatalf("unmarshal do.play: %v", err)
	}
	if body.Seq != 1 || body.Params.Method != "do" ||
		body.Params.Play.StartTime != "1798049400" ||
		body.Params.Play.EndTime != "1798127999" ||
		body.Params.Play.Scale != "2/1" ||
		body.Params.Play.Timestamp != "1798129909442024" {
		t.Fatalf("unexpected do.play body: %s", string(wirePlay.Body))
	}
}

func TestProtocolConnStopAndClose(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
	pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

	received := make(chan []*fakeRTSPRequest, 1)
	go func() {
		br, _ := performFakeCameraHandshake(t, serverConn, "admin", "pw", "4")
		if br == nil {
			return
		}
		stopReq, err := readFakeRTSPRequest(br)
		if err != nil {
			t.Errorf("server read do.stop: %v", err)
			return
		}
		tdReq, err := readFakeRTSPRequest(br)
		if err != nil {
			t.Errorf("server read TEARDOWN: %v", err)
			return
		}
		received <- []*fakeRTSPRequest{stopReq, tdReq}
	}()

	if err := pc.Start(context.Background(), req); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := pc.StopAndClose(context.Background()); err != nil {
		t.Fatalf("StopAndClose: %v", err)
	}
	// Idempotent second call.
	if err := pc.StopAndClose(context.Background()); err != nil {
		t.Fatalf("second StopAndClose: %v", err)
	}

	reqs := <-received
	if reqs[0].Method != "MULTITRANS" || reqs[0].Headers.Get("X-Session-Id") != "4" ||
		!strings.Contains(string(reqs[0].Body), `"stop":"null"`) {
		t.Fatalf("unexpected do.stop: %+v body=%q", reqs[0], string(reqs[0].Body))
	}
	if reqs[1].Method != "TEARDOWN" || reqs[1].URI != multitransURI || reqs[1].Headers.Get("Cseq") != "4" {
		t.Fatalf("unexpected TEARDOWN: %+v", reqs[1])
	}
}

func TestProtocolConnAbortUnblocksWedgedOperations(t *testing.T) {
	t.Parallel()

	t.Run("abort_unblocks_wedged_handshake", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{
			User:             "admin",
			Password:         "pw",
			HandshakeTimeout: 30 * time.Second,
		})

		req0Read := make(chan struct{})
		go func() {
			br := bufio.NewReader(serverConn)
			_, _ = readFakeRTSPRequest(br)
			close(req0Read)
			// Never reply (simulates wedged camera).
		}()

		startDone := make(chan error, 1)
		go func() {
			startDone <- pc.Start(context.Background(), req)
		}()

		<-req0Read
		_ = pc.Abort()
		_ = pc.Abort() // idempotent

		select {
		case err := <-startDone:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Start after Abort err = %v, want net.ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Start did not unblock after Abort")
		}
	})

	t.Run("abort_unblocks_wedged_read_and_command_waiter", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{
			User:           "admin",
			Password:       "pw",
			CommandTimeout: 30 * time.Second,
		})

		playRead := make(chan struct{})
		go func() {
			br, _ := performFakeCameraHandshake(t, serverConn, "admin", "pw", "0")
			if br == nil {
				return
			}
			_, _ = readFakeRTSPRequest(br)
			close(playRead)
			// Never reply to do.play and never send media.
		}()

		if err := pc.Start(context.Background(), req); err != nil {
			t.Fatalf("Start: %v", err)
		}

		readDone := make(chan error, 1)
		go func() {
			_, err := pc.ReadEvent(30 * time.Second)
			readDone <- err
		}()

		playDone := make(chan error, 1)
		go func() {
			playDone <- pc.SendPlay(context.Background(), req)
		}()

		<-playRead
		_ = pc.Abort()

		for name, ch := range map[string]chan error{"ReadEvent": readDone, "SendPlay": playDone} {
			select {
			case err := <-ch:
				if !errors.Is(err, net.ErrClosed) {
					t.Fatalf("%s after Abort err = %v, want net.ErrClosed", name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not unblock after Abort", name)
			}
		}
	})
}

func TestProtocolConnMalformedInlineFramesFailFast(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		write func(w io.Writer)
	}{
		{
			name: "unexpected_leading_byte",
			write: func(w io.Writer) {
				_, _ = w.Write([]byte("GARBAGE"))
			},
		},
		{
			name: "zero_length_interleaved_frame",
			write: func(w io.Writer) {
				_, _ = w.Write([]byte{'$', 0, 0, 0})
			},
		},
		{
			name: "inline_response_missing_error_code",
			write: func(w io.Writer) {
				_ = writeFakeRTSPResponse(w, 200, "OK", nil, `{"type":"response","seq":1,"params":{}}`)
			},
		},
		{
			name: "non_200_empty_inline_rtsp",
			write: func(w io.Writer) {
				_ = writeFakeRTSPResponse(w, 500, "Internal Server Error", nil, "")
			},
		},
		{
			name: "literal_null_inline_json",
			write: func(w io.Writer) {
				_ = writeFakeRTSPResponse(w, 200, "OK", nil, `null`)
			},
		},
		{
			name: "line_exceeds_4096_bytes",
			write: func(w io.Writer) {
				_, _ = io.WriteString(w, "RTSP/1.0 200 OK\r\nX-Huge: "+strings.Repeat("a", maxProtocolLineBytes+1)+"\r\n\r\n")
			},
		},
		{
			name: "header_lines_exceed_64",
			write: func(w io.Writer) {
				var b strings.Builder
				b.WriteString("RTSP/1.0 200 OK\r\n")
				for i := 0; i <= maxProtocolHeaderLines; i++ {
					fmt.Fprintf(&b, "X-H-%d: v\r\n", i)
				}
				b.WriteString("\r\n")
				_, _ = io.WriteString(w, b.String())
			},
		},
		{
			name: "content_length_exceeds_64kib",
			write: func(w io.Writer) {
				_, _ = fmt.Fprintf(w, "RTSP/1.0 200 OK\r\nContent-Length: %d\r\n\r\n", maxProtocolBodyBytes+1)
			},
		},
		{
			name: "duplicate_content_length",
			write: func(w io.Writer) {
				_, _ = io.WriteString(w, "RTSP/1.0 200 OK\r\nContent-Length: 2\r\nContent-Length: 2\r\n\r\n{}")
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			clientConn, serverConn := net.Pipe()
			defer clientConn.Close()
			defer serverConn.Close()

			req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
			pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

			go func() {
				br, _ := performFakeCameraHandshake(t, serverConn, "admin", "pw", "0")
				if br == nil {
					return
				}
				tc.write(serverConn)
			}()

			if err := pc.Start(context.Background(), req); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if _, err := pc.ReadEvent(2 * time.Second); !errors.Is(err, ErrProtocol) {
				t.Fatalf("ReadEvent(%s) err = %v, want ErrProtocol", tc.name, err)
			}
		})
	}
}

type notifyWriteConn struct {
	net.Conn
	arm     atomic.Bool
	entered chan struct{}
	once    sync.Once
}

func (c *notifyWriteConn) Write(p []byte) (int, error) {
	if c.arm.Load() {
		c.once.Do(func() { close(c.entered) })
	}
	return c.Conn.Write(p)
}

func TestProtocolConnAbortUnblocksWedgedWrites(t *testing.T) {
	t.Parallel()

	t.Run("wedged_send_data_received", func(t *testing.T) {
		t.Parallel()

		rawClient, serverConn := net.Pipe()
		defer rawClient.Close()
		defer serverConn.Close()

		wrapped := &notifyWriteConn{Conn: rawClient, entered: make(chan struct{})}
		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(wrapped, ProtocolOptions{
			User:         "admin",
			Password:     "pw",
			WriteTimeout: 30 * time.Second,
		})

		handshakeDone := make(chan struct{})
		go func() {
			performFakeCameraHandshake(t, serverConn, "admin", "pw", "0")
			close(handshakeDone)
			// Stop reading from serverConn so subsequent client Write blocks on net.Pipe.
		}()

		if err := pc.Start(context.Background(), req); err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-handshakeDone

		wrapped.arm.Store(true)
		writeDone := make(chan error, 1)
		go func() {
			writeDone <- pc.SendDataReceived(25)
		}()

		<-wrapped.entered
		_ = pc.Abort()

		select {
		case err := <-writeDone:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("SendDataReceived after Abort err = %v, want net.ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("SendDataReceived did not unblock after Abort")
		}
	})

	t.Run("wedged_stop_and_close", func(t *testing.T) {
		t.Parallel()

		rawClient, serverConn := net.Pipe()
		defer rawClient.Close()
		defer serverConn.Close()

		wrapped := &notifyWriteConn{Conn: rawClient, entered: make(chan struct{})}
		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(wrapped, ProtocolOptions{
			User:        "admin",
			Password:    "pw",
			StopTimeout: 30 * time.Second,
		})

		handshakeDone := make(chan struct{})
		go func() {
			performFakeCameraHandshake(t, serverConn, "admin", "pw", "0")
			close(handshakeDone)
			// Stop reading so StopAndClose Write blocks on net.Pipe.
		}()

		if err := pc.Start(context.Background(), req); err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-handshakeDone

		wrapped.arm.Store(true)
		stopDone := make(chan error, 1)
		go func() {
			stopDone <- pc.StopAndClose(context.Background())
		}()

		<-wrapped.entered
		_ = pc.Abort()

		select {
		case err := <-stopDone:
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("StopAndClose after Abort err = %v, want net.ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("StopAndClose did not unblock after Abort")
		}
	})
}

func TestProtocolConnHandshakeFailuresAndPreStartGuards(t *testing.T) {
	t.Parallel()

	t.Run("cseq0_non_401", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

		go func() {
			br := bufio.NewReader(serverConn)
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 200, "OK", nil, "")
		}()

		if err := pc.Start(context.Background(), req); !errors.Is(err, ErrProtocol) {
			t.Fatalf("CSeq 0 non-401 err = %v, want ErrProtocol", err)
		}
	})

	t.Run("cseq0_unsupported_auth_scheme", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

		go func() {
			br := bufio.NewReader(serverConn)
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 401, "Unauthorized", map[string]string{
				"WWW-Authenticate": `Basic realm="TP-LINK IP-Camera"`,
			}, "")
		}()

		if err := pc.Start(context.Background(), req); !errors.Is(err, ErrProtocol) {
			t.Fatalf("CSeq 0 Basic auth err = %v, want ErrProtocol", err)
		}
	})

	t.Run("cseq0_eof_preserves_io_eof", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

		go func() {
			br := bufio.NewReader(serverConn)
			_, _ = readFakeRTSPRequest(br)
			_ = serverConn.Close()
		}()

		err := pc.Start(context.Background(), req)
		if !errors.Is(err, ErrProtocol) || !errors.Is(err, io.EOF) {
			t.Fatalf("CSeq 0 EOF err = %v, want both ErrProtocol and io.EOF", err)
		}
	})

	t.Run("cseq1_401_rejected_credentials", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "wrong"})

		go func() {
			br := bufio.NewReader(serverConn)
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 401, "Unauthorized", map[string]string{
				"WWW-Authenticate": `Digest realm="TP-LINK IP-Camera", nonce="abc"`,
			}, "")
			_, _ = readFakeRTSPRequest(br)
			_ = writeFakeRTSPResponse(serverConn, 401, "Unauthorized", nil, "")
		}()

		if err := pc.Start(context.Background(), req); !errors.Is(err, ErrProtocol) {
			t.Fatalf("CSeq 1 401 err = %v, want ErrProtocol", err)
		}
	})

	t.Run("send_before_start_fails_fast", func(t *testing.T) {
		t.Parallel()

		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		req, _ := ParsePlayRequest(1798041600, 1798127999, "1/1", 1)
		pc := NewProtocolConn(clientConn, ProtocolOptions{User: "admin", Password: "pw"})

		if err := pc.SendDataReceived(25); !errors.Is(err, ErrProtocol) {
			t.Fatalf("SendDataReceived before Start err = %v, want ErrProtocol", err)
		}
		if _, err := pc.BeginPlay(req, nil); !errors.Is(err, ErrProtocol) {
			t.Fatalf("BeginPlay before Start err = %v, want ErrProtocol", err)
		}
	})
}
