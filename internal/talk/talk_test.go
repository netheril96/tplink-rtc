package talk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/digest"
	"github.com/pion/rtp"
	"gopkg.in/hraban/opus.v2"
)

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
	tk := &fakeTicker{
		ch:     make(chan time.Time, 32),
		stopCh: make(chan struct{}),
	}
	c.mu.Lock()
	c.tickers = append(c.tickers, tk)
	c.mu.Unlock()
	select {
	case c.created <- d:
	default:
	}
	return tk
}

func (c *fakeClock) tick() {
	c.mu.Lock()
	c.now = c.now.Add(time.Millisecond)
	now := c.now
	tks := append([]*fakeTicker(nil), c.tickers...)
	c.mu.Unlock()
	for _, tk := range tks {
		tk.fire(now)
	}
}

type fakeTicker struct {
	ch       chan time.Time
	stopOnce sync.Once
	stopCh   chan struct{}
}

func (t *fakeTicker) C() <-chan time.Time { return t.ch }

func (t *fakeTicker) Stop() {
	t.stopOnce.Do(func() {
		close(t.stopCh)
	})
}

func (t *fakeTicker) Reset(time.Duration) {}

func (t *fakeTicker) fire(ts time.Time) {
	select {
	case <-t.stopCh:
		return
	default:
	}
	select {
	case t.ch <- ts:
	case <-t.stopCh:
	}
}

type fakeMTReq struct {
	method  string
	uri     string
	headers textproto.MIMEHeader
	body    []byte
}

func readFakeMTReq(br *bufio.Reader) (fakeMTReq, error) {
	line, err := readBoundedLine(br, 4096)
	if err != nil {
		return fakeMTReq{}, err
	}
	parts := strings.Fields(line)
	if len(parts) < 3 {
		return fakeMTReq{}, fmt.Errorf("bad request line %q", line)
	}
	hdrs := make(textproto.MIMEHeader)
	for {
		l, err := readBoundedLine(br, 4096)
		if err != nil {
			return fakeMTReq{}, err
		}
		if l == "" {
			break
		}
		k, v, _ := strings.Cut(l, ":")
		hdrs.Add(textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(k)), strings.TrimSpace(v))
	}
	var body []byte
	if clStr := hdrs.Get("Content-Length"); clStr != "" {
		cl, err := strconv.Atoi(clStr)
		if err != nil {
			return fakeMTReq{}, err
		}
		if cl > 0 {
			body = make([]byte, cl)
			if _, err := io.ReadFull(br, body); err != nil {
				return fakeMTReq{}, err
			}
		}
	}
	return fakeMTReq{method: parts[0], uri: parts[1], headers: hdrs, body: body}, nil
}

// serveFakeMultitrans handles CSeq 0/1/2 handshake, streams interleaved RTP
// packets into pktCh, and completes CSeq 3/4 stop + TEARDOWN before closing.
func serveFakeMultitrans(
	conn net.Conn,
	user, password, sessionID string,
	pktCh chan<- *rtp.Packet,
	stopInfo chan<- string,
	eofCh chan<- struct{},
) error {
	defer func() {
		_ = conn.Close()
		if eofCh != nil {
			close(eofCh)
		}
	}()

	br := bufio.NewReader(conn)
	ch := digest.Challenge{Realm: "TP-Link", Nonce: "aabbccdd", Algorithm: "MD5"}

	// CSeq 0
	r0, err := readFakeMTReq(br)
	if err != nil {
		return err
	}
	if r0.method != "MULTITRANS" || r0.uri != multitransURI || r0.headers.Get("CSeq") != "0" {
		return fmt.Errorf("unexpected CSeq 0: %+v", r0)
	}
	_, _ = fmt.Fprintf(conn, "RTSP/1.0 401 Unauthorized\r\nCSeq: 0\r\nWWW-Authenticate: Digest realm=%q, nonce=%q\r\n\r\n", ch.Realm, ch.Nonce)

	// CSeq 1
	r1, err := readFakeMTReq(br)
	if err != nil {
		return err
	}
	wantAuth := digest.Authorize(user, password, multitransMethod, multitransURI, ch)
	if r1.headers.Get("CSeq") != "1" || r1.headers.Get("Authorization") != wantAuth {
		return fmt.Errorf("CSeq 1 auth mismatch: got %q want %q", r1.headers.Get("Authorization"), wantAuth)
	}
	_, _ = io.WriteString(conn, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n")

	// CSeq 2
	r2, err := readFakeMTReq(br)
	if err != nil {
		return err
	}
	if r2.headers.Get("CSeq") != "2" || string(r2.body) != talkStartBody {
		return fmt.Errorf("unexpected CSeq 2: cseq=%q body=%q", r2.headers.Get("CSeq"), string(r2.body))
	}
	body2 := `{"type":"response","seq":0,"error_code":0}`
	if sessionID != "" {
		_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: 2\r\nX-Session-Id: %s\r\nContent-Length: %d\r\n\r\n%s", sessionID, len(body2), body2)
	} else {
		_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: 2\r\nContent-Length: %d\r\n\r\n%s", len(body2), body2)
	}

	// Read interleaved `$` RTP packets until CSeq 3 stop request arrives.
	for {
		peek, err := br.Peek(1)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if peek[0] == '$' {
			var hdr [4]byte
			if _, err := io.ReadFull(br, hdr[:]); err != nil {
				return err
			}
			if hdr[1] != multitransRTPChannel {
				return fmt.Errorf("unexpected interleaved channel %d, want 1", hdr[1])
			}
			n := int(binary.BigEndian.Uint16(hdr[2:4]))
			raw := make([]byte, n)
			if _, err := io.ReadFull(br, raw); err != nil {
				return err
			}
			var pkt rtp.Packet
			if err := pkt.Unmarshal(raw); err != nil {
				return err
			}
			if pktCh != nil {
				pktCh <- &pkt
			}
			continue
		}

		// CSeq 3 stop
		r3, err := readFakeMTReq(br)
		if err != nil {
			return err
		}
		if r3.method != "MULTITRANS" || r3.headers.Get("CSeq") != "3" || string(r3.body) != talkStopBody {
			return fmt.Errorf("unexpected CSeq 3: %+v body=%q", r3.headers, string(r3.body))
		}
		gotSID := r3.headers.Get("X-Session-Id")
		_, _ = io.WriteString(conn, "RTSP/1.0 200 OK\r\nCSeq: 3\r\n\r\n")

		// CSeq 4 TEARDOWN
		r4, err := readFakeMTReq(br)
		if err != nil {
			return err
		}
		if r4.method != "TEARDOWN" || r4.uri != multitransURI || r4.headers.Get("CSeq") != "4" {
			return fmt.Errorf("unexpected CSeq 4: %+v", r4)
		}
		_, _ = io.WriteString(conn, "RTSP/1.0 200 OK\r\nCSeq: 4\r\n\r\n")

		if stopInfo != nil {
			stopInfo <- gotSID
		}
		// Wait for client TCP close so tests can verify TCP EOF occurred before Close() returned.
		_, _ = br.ReadByte()
		return nil
	}
}

func TestProtocolHandshakeSendAndStop(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		serverSID   string
		expectedSID string
	}{
		{"explicit X-Session-Id propagated", "42", "42"},
		{"omitted X-Session-Id defaults to 0", "", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			clientConn, serverConn := net.Pipe()
			pktCh := make(chan *rtp.Packet, 4)
			stopInfo := make(chan string, 1)
			srvErr := make(chan error, 1)

			go func() {
				srvErr <- serveFakeMultitrans(serverConn, "admin", "secret", tc.serverSID, pktCh, stopInfo, nil)
			}()

			proto := NewProtocolConn(clientConn, ProtocolOptions{
				User:             "admin",
				Password:         "secret",
				SSRC:             0xAABBCCDD,
				InitialSeq:       100,
				DeterministicSeq: true,
			})
			if err := proto.Start(context.Background()); err != nil {
				t.Fatalf("Start failed: %v", err)
			}
			if got := proto.SessionID(); got != tc.expectedSID {
				t.Fatalf("SessionID() = %q, want %q", got, tc.expectedSID)
			}

			payload := bytes.Repeat([]byte{0xD5}, 500)
			if err := proto.SendULawPacket(payload, 16000); err != nil {
				t.Fatalf("SendULawPacket failed: %v", err)
			}
			pkt := <-pktCh
			if pkt.Version != 2 || pkt.PayloadType != 102 || pkt.SequenceNumber != 100 || pkt.Timestamp != 16000 || pkt.SSRC != 0xAABBCCDD || !bytes.Equal(pkt.Payload, payload) {
				t.Fatalf("unexpected RTP packet: header=%+v len=%d", pkt.Header, len(pkt.Payload))
			}

			if err := proto.Stop(); err != nil {
				t.Fatalf("Stop failed: %v", err)
			}
			// Idempotent second Stop.
			if err := proto.Stop(); err != nil {
				t.Fatalf("second Stop failed: %v", err)
			}
			if gotSID := <-stopInfo; gotSID != tc.expectedSID {
				t.Fatalf("CSeq 3 echoed X-Session-Id = %q, want %q", gotSID, tc.expectedSID)
			}
			if err := <-srvErr; err != nil {
				t.Fatalf("fake server error: %v", err)
			}
		})
	}
}

func TestProtocolFailFastAndBoundedStop(t *testing.T) {
	t.Parallel()

	t.Run("handshake failure modes", func(t *testing.T) {
		t.Parallel()
		const secretPass = "do-not-leak-pass"
		cases := []struct {
			name string
			run  func(conn net.Conn)
		}{
			{
				name: "missing Digest challenge on CSeq 0",
				run: func(conn net.Conn) {
					br := bufio.NewReader(conn)
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 200 OK\r\nCSeq: 0\r\n\r\n")
				},
			},
			{
				name: "non-200 on CSeq 1 auth",
				run: func(conn net.Conn) {
					br := bufio.NewReader(conn)
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 401 Unauthorized\r\nCSeq: 0\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n")
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 401 Unauthorized\r\nCSeq: 1\r\n\r\n")
				},
			},
			{
				name: "non-200 on CSeq 2 talk start",
				run: func(conn net.Conn) {
					br := bufio.NewReader(conn)
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 401 Unauthorized\r\nCSeq: 0\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n")
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n")
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 503 Service Unavailable\r\nCSeq: 2\r\n\r\n")
				},
			},
			{
				name: "non-zero JSON error_code on CSeq 2",
				run: func(conn net.Conn) {
					br := bufio.NewReader(conn)
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 401 Unauthorized\r\nCSeq: 0\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n")
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n")
					_, _ = readFakeMTReq(br)
					body := `{"type":"response","seq":0,"error_code":-40210}`
					_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: 2\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				},
			},
			{
				name: "non-zero nested params.error_code on CSeq 2",
				run: func(conn net.Conn) {
					br := bufio.NewReader(conn)
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 401 Unauthorized\r\nCSeq: 0\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n")
					_, _ = readFakeMTReq(br)
					_, _ = io.WriteString(conn, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n")
					_, _ = readFakeMTReq(br)
					body := `{"type":"response","seq":0,"params":{"error_code":-40108}}`
					_, _ = fmt.Fprintf(conn, "RTSP/1.0 200 OK\r\nCSeq: 2\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				c, s := net.Pipe()
				go func() {
					defer s.Close()
					tc.run(s)
				}()
				proto := NewProtocolConn(c, ProtocolOptions{User: "admin", Password: secretPass})
				err := proto.Start(context.Background())
				_ = c.Close()
				if err == nil {
					t.Fatalf("%s: expected error", tc.name)
				}
				if strings.Contains(err.Error(), secretPass) {
					t.Fatalf("%s: error leaked password: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("bounded Stop deadline on wedged socket", func(t *testing.T) {
		t.Parallel()
		c, s := net.Pipe()
		defer s.Close()

		// Server completes handshake then stops reading/writing forever (wedged camera).
		go func() {
			br := bufio.NewReader(s)
			_, _ = readFakeMTReq(br)
			_, _ = io.WriteString(s, "RTSP/1.0 401 Unauthorized\r\nCSeq: 0\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n")
			_, _ = readFakeMTReq(br)
			_, _ = io.WriteString(s, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n")
			_, _ = readFakeMTReq(br)
			_, _ = io.WriteString(s, "RTSP/1.0 200 OK\r\nCSeq: 2\r\n\r\n")
			// Wedge: never read CSeq 3!
		}()

		proto := NewProtocolConn(c, ProtocolOptions{
			User:        "admin",
			Password:    "pass",
			StopTimeout: 80 * time.Millisecond,
		})
		if err := proto.Start(context.Background()); err != nil {
			t.Fatalf("Start failed: %v", err)
		}

		// Invalid payload lengths rejected immediately.
		if err := proto.SendULawPacket(nil, 0); err == nil {
			t.Fatal("expected error for empty payload")
		}
		if err := proto.SendULawPacket(make([]byte, maxMultitransPayload+1), 0); err == nil {
			t.Fatal("expected error for oversized payload")
		}

		start := time.Now()
		err := proto.Stop()
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected timeout error from Stop on wedged socket")
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("Stop took %v on wedged socket, expected <= ~80ms", elapsed)
		}
	})

	t.Run("Start(ctx) cancellation unblocks promptly during blocked handshake", func(t *testing.T) {
		t.Parallel()
		c, s := net.Pipe()
		defer s.Close()

		writeEntered := make(chan struct{})
		wrapped := &notifyWriteConn{Conn: c, triggerAt: 1, entered: writeEntered}
		proto := NewProtocolConn(wrapped, ProtocolOptions{
			User:             "admin",
			Password:         "pass",
			HandshakeTimeout: 10 * time.Second,
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- proto.Start(ctx) }()

		<-writeEntered
		start := time.Now()
		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Start err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("Start cancel took %v, expected prompt unblock", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Start did not unblock on ctx cancel")
		}
		_ = c.Close()
	})

	t.Run("Session.Close bounded by StopTimeout when paceLoop is blocked in SendULawPacket", func(t *testing.T) {
		t.Parallel()
		c, s := net.Pipe()
		defer s.Close()

		clk := newFakeClock()
		handshakeDone := make(chan struct{})
		go func() {
			br := bufio.NewReader(s)
			_, _ = readFakeMTReq(br)
			_, _ = io.WriteString(s, "RTSP/1.0 401 Unauthorized\r\nCSeq: 0\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n")
			_, _ = readFakeMTReq(br)
			_, _ = io.WriteString(s, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n")
			_, _ = readFakeMTReq(br)
			_, _ = io.WriteString(s, "RTSP/1.0 200 OK\r\nCSeq: 2\r\n\r\n")
			close(handshakeDone)
			// Intentionally stop reading so SendULawPacket blocks on net.Pipe!
		}()

		writeEntered := make(chan struct{})
		// Handshake writes CSeq 0, 1, 2 (3 flushes); 4th write is SendULawPacket.
		wrapped := &notifyWriteConn{Conn: c, triggerAt: 4, entered: writeEntered}

		sess, err := Start(context.Background(), Config{
			Host:           "10.88.40.31",
			User:           "admin",
			Password:       "pass",
			SampleRate:     32,
			WriteTimeout:   10 * time.Second,
			StopTimeout:    80 * time.Millisecond,
			Clock:          clk,
			DialContext:    func(context.Context, string, string) (net.Conn, error) { return wrapped, nil },
			DecoderFactory: func() (OpusDecoder, error) { return &fakeDecoder{}, nil },
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		<-handshakeDone
		<-clk.created

		if err := sess.WriteOpus(bytes.Repeat([]byte{0xD0}, 500)); err != nil {
			t.Fatalf("WriteOpus: %v", err)
		}
		clk.tick()
		<-writeEntered

		start := time.Now()
		_ = sess.Close()
		elapsed := time.Since(start)
		if elapsed > time.Second {
			t.Fatalf("Session.Close took %v on blocked SendULawPacket, expected <= ~80ms", elapsed)
		}
		// Verify TCP connection is already closed when Close() returns.
		if !wrapped.closed.Load() {
			t.Fatal("underlying TCP connection was not closed before Session.Close returned")
		}
	})
}

func TestRealLibOpus48kStereoTo16kULawRoundTrip(t *testing.T) {
	t.Parallel()

	// Encode a 1000 Hz stereo sine wave at 48 kHz (20 ms frames = 960 samples/channel).
	enc, err := opus.NewEncoder(48000, 2, opus.AppVoIP)
	if err != nil {
		t.Fatalf("opus.NewEncoder: %v", err)
	}

	const (
		fs48k         = 48000.0
		toneHz        = 1000.0
		frameSamples  = 960 // 20 ms at 48 kHz per channel
		numFrames     = 20  // 400 ms total -> 6400 samples at 16 kHz -> 12 full 500-byte chunks
		chunkSize     = 500
		expectedPacks = 12
	)

	opusFrames := make([][]byte, 0, numFrames)
	pcm48k := make([]int16, frameSamples*2)
	opusBuf := make([]byte, 1024)
	sampleIdx := 0
	for range numFrames {
		for i := range frameSamples {
			v := int16(math.Round(16000.0 * math.Sin(2*math.Pi*toneHz*float64(sampleIdx)/fs48k)))
			pcm48k[2*i] = v
			pcm48k[2*i+1] = v
			sampleIdx++
		}
		n, err := enc.Encode(pcm48k, opusBuf)
		if err != nil {
			t.Fatalf("opus.Encode: %v", err)
		}
		opusFrames = append(opusFrames, bytes.Clone(opusBuf[:n]))
	}

	clientConn, serverConn := net.Pipe()
	clk := newFakeClock()
	pktCh := make(chan *rtp.Packet, 32)
	stopInfo := make(chan string, 1)
	srvErr := make(chan error, 1)

	go func() {
		srvErr <- serveFakeMultitrans(serverConn, "admin", "secret", "7", pktCh, stopInfo, nil)
	}()

	sess, err := Start(context.Background(), Config{
		Host:             "10.88.40.31",
		Port:             554,
		User:             "admin",
		Password:         "secret",
		SampleRate:       config.DefaultTalkSampleRate, // 32 Hz -> 500 B / 31.25 ms
		SSRC:             0x12345678,
		InitialSeq:       10,
		InitialTS:        1000,
		DeterministicRTP: true,
		Clock:            clk,
		DialContext:      func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		// Uses default NewLibOpus16kMonoDecoder (real CGO libopus 16 kHz mono)!
	})
	if err != nil {
		t.Fatalf("Session Start failed: %v", err)
	}

	if d := <-clk.created; d != time.Second/32 {
		t.Fatalf("ticker interval = %v, want %v", d, time.Second/32)
	}

	// Interleave feeding Opus frames with ticks so the 2400-byte jitter buffer never overflows.
	var received []*rtp.Packet
	for i, frame := range opusFrames {
		if err := sess.WriteOpus(frame); err != nil {
			t.Fatalf("WriteOpus[%d]: %v", i, err)
		}
		// 1 frame = 320 bytes at 16 kHz; tick every 2 frames (~640 B) to stay well below 2400 B cap.
		if i%2 == 1 {
			clk.tick()
			select {
			case p := <-pktCh:
				received = append(received, p)
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for RTP packet at frame %d", i)
			}
		}
	}
	// Drain remaining full chunks.
	for len(received) < expectedPacks {
		clk.tick()
		select {
		case p := <-pktCh:
			received = append(received, p)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out draining packet %d", len(received))
		}
	}

	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server error: %v", err)
	}

	// Verify RTP header continuity and collect decoded 16 kHz PCM.
	var pcm16k []int16
	for i, p := range received {
		if p.PayloadType != 102 || p.SSRC != 0x12345678 || p.SequenceNumber != uint16(10+i) || p.Timestamp != uint32(1000+i*chunkSize) || len(p.Payload) != chunkSize {
			t.Fatalf("pkt[%d] header/len mismatch: header=%+v len=%d", i, p.Header, len(p.Payload))
		}
		pcm16k = audio.AppendDecodeULaw(pcm16k, p.Payload)
	}

	// Analyze steady-state region (skip first 40 ms Opus algorithmic startup delay = 640 samples).
	steady := pcm16k[640:]
	dftMag := func(freqHz float64) float64 {
		var re, im float64
		for i, s := range steady {
			angle := 2 * math.Pi * freqHz * float64(i) / 16000.0
			re += float64(s) * math.Cos(angle)
			im += float64(s) * math.Sin(angle)
		}
		return math.Hypot(re, im) / float64(len(steady))
	}

	mag1k := dftMag(1000)
	mag500 := dftMag(500)
	mag2500 := dftMag(2500)
	mag4000 := dftMag(4000)
	if mag1k < 5000 {
		t.Fatalf("1 kHz decoded tone too weak: mag=%.1f", mag1k)
	}
	if mag1k < 15*mag500 || mag1k < 15*mag2500 || mag1k < 15*mag4000 {
		t.Fatalf("1 kHz tone not dominant at 16 kHz: mag1k=%.1f mag500=%.1f mag2500=%.1f mag4000=%.1f",
			mag1k, mag500, mag2500, mag4000)
	}
}

// fakeDecoder maps each input byte b directly to DecodeULawSample(b), so test
// expectations can assert exact μ-law byte sequences deterministically.
type fakeDecoder struct {
	calls atomic.Int64
}

func (d *fakeDecoder) Decode(payload []byte, pcm []int16) (int, error) {
	d.calls.Add(1)
	n := min(len(payload), len(pcm))
	for i := range n {
		pcm[i] = audio.DecodeULawSample(payload[i])
	}
	return n, nil
}

func TestSessionZeroPayloadSkipDTXTailFlushAndOverflow(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	clk := newFakeClock()
	dec := &fakeDecoder{}
	pktCh := make(chan *rtp.Packet, 32)
	stopInfo := make(chan string, 1)
	eofCh := make(chan struct{})
	srvErr := make(chan error, 1)

	go func() {
		srvErr <- serveFakeMultitrans(serverConn, "admin", "pass", "99", pktCh, stopInfo, eofCh)
	}()

	const (
		chunkSize = 500 // 16000 / 32
		ringCap   = 2400
	)
	sess, err := Start(context.Background(), Config{
		Host:             "10.88.40.31",
		User:             "admin",
		Password:         "pass",
		SampleRate:       32,
		SSRC:             0x5555,
		InitialSeq:       1,
		InitialTS:        10000,
		DeterministicRTP: true,
		Clock:            clk,
		DialContext:      func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		DecoderFactory:   func() (OpusDecoder, error) { return dec, nil },
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	<-clk.created

	tickDone := make(chan struct{}, 16)
	sess.setOnTickDone(func() { tickDone <- struct{}{} })
	stepTick := func() {
		t.Helper()
		clk.tick()
		select {
		case <-tickDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for paceLoop tick completion")
		}
	}

	// 1. Zero-length payloads must be skipped without invoking Decode.
	if err := sess.WriteOpus(nil); err != nil {
		t.Fatalf("WriteOpus(nil): %v", err)
	}
	if err := sess.WriteOpus([]byte{}); err != nil {
		t.Fatalf("WriteOpus(empty): %v", err)
	}
	if got := dec.calls.Load(); got != 0 {
		t.Fatalf("decoder called %d times on empty payloads, want 0", got)
	}

	// 2. Opus DTX / silence: 3 ticks with empty buffer emit 0 packets but advance TS by 3*500.
	stepTick()
	stepTick()
	stepTick()
	select {
	case p := <-pktCh:
		t.Fatalf("unexpected packet during DTX silence: %+v", p.Header)
	default:
	}

	// Feed 1 full chunk (500 bytes of 0xE0) and tick once -> packet 0 must be at TS = 10000 + 3*500 = 11500.
	fullA := bytes.Repeat([]byte{0xE0}, chunkSize)
	if err := sess.WriteOpus(fullA); err != nil {
		t.Fatalf("WriteOpus(fullA): %v", err)
	}
	stepTick()
	p0 := <-pktCh
	if p0.SequenceNumber != 1 || p0.Timestamp != 11500 || !bytes.Equal(p0.Payload, fullA) {
		t.Fatalf("post-DTX packet mismatch: seq=%d ts=%d want seq=1 ts=11500", p0.SequenceNumber, p0.Timestamp)
	}

	// 3. Partial-tail flush: feed 200 bytes of 0xC0 (< 500).
	// Tick 1 waits one tick for jitter (no packet, TS advances to 12500);
	// Tick 2 flushes the 200 bytes padded with 300 bytes of ULawSilence (0xFF) at TS = 12500!
	tail200 := bytes.Repeat([]byte{0xC0}, 200)
	if err := sess.WriteOpus(tail200); err != nil {
		t.Fatalf("WriteOpus(tail200): %v", err)
	}
	stepTick() // tick at ts=12000: waits once
	select {
	case p := <-pktCh:
		t.Fatalf("partial tail flushed on first tick instead of waiting: %+v", p.Header)
	default:
	}
	stepTick() // tick at ts=12500: flushes padded tail
	p1 := <-pktCh
	wantP1 := append(bytes.Clone(tail200), bytes.Repeat([]byte{audio.ULawSilence}, 300)...)
	if p1.SequenceNumber != 2 || p1.Timestamp != 12500 || !bytes.Equal(p1.Payload, wantP1) {
		t.Fatalf("tail-flush packet mismatch: seq=%d ts=%d", p1.SequenceNumber, p1.Timestamp)
	}

	// 4. Partial-tail rescued by arriving frame before 2nd tick (no silence padding!).
	part1 := bytes.Repeat([]byte{0xB0}, 200)
	part2 := bytes.Repeat([]byte{0xB1}, 300)
	if err := sess.WriteOpus(part1); err != nil {
		t.Fatalf("WriteOpus(part1): %v", err)
	}
	stepTick() // ts=13000: waits once
	if err := sess.WriteOpus(part2); err != nil {
		t.Fatalf("WriteOpus(part2): %v", err)
	}
	stepTick() // ts=13500: full 500 bytes ready!
	p2 := <-pktCh
	wantP2 := append(bytes.Clone(part1), part2...)
	if p2.SequenceNumber != 3 || p2.Timestamp != 13500 || !bytes.Equal(p2.Payload, wantP2) {
		t.Fatalf("rescued partial packet mismatch: seq=%d ts=%d", p2.SequenceNumber, p2.Timestamp)
	}

	// 5. Jitter-buffer overflow drops OLDEST bytes:
	// ringCap = 2400. Push 3000 bytes in 6 chunks of 500 bytes with distinct μ-law codes
	// (0x81, 0x82, 0x83, 0x84, 0x85, 0x86). Oldest 600 bytes (all 500 of 0x81 + first 100 of 0x82)
	// must be dropped, leaving [400*0x82, 500*0x83, 500*0x84, 500*0x85, 500*0x86] = 2400 bytes!
	for i, code := range []byte{0x81, 0x82, 0x83, 0x84, 0x85, 0x86} {
		if err := sess.WriteOpus(bytes.Repeat([]byte{code}, 500)); err != nil {
			t.Fatalf("overflow WriteOpus[%d]: %v", i, err)
		}
	}
	var drained []byte
	// 4 full chunks (2000 bytes) + 1 wait tick + 1 padded tail chunk (400 real + 100 silence)
	for range 4 {
		stepTick()
		p := <-pktCh
		drained = append(drained, p.Payload...)
	}
	stepTick() // wait tick for remaining 400 bytes
	stepTick() // flush 400 bytes + 100 silence
	pTail := <-pktCh
	drained = append(drained, pTail.Payload[:400]...)

	var wantNewest []byte
	wantNewest = append(wantNewest, bytes.Repeat([]byte{0x82}, 400)...)
	wantNewest = append(wantNewest, bytes.Repeat([]byte{0x83}, 500)...)
	wantNewest = append(wantNewest, bytes.Repeat([]byte{0x84}, 500)...)
	wantNewest = append(wantNewest, bytes.Repeat([]byte{0x85}, 500)...)
	wantNewest = append(wantNewest, bytes.Repeat([]byte{0x86}, 500)...)
	if len(wantNewest) != ringCap || !bytes.Equal(drained, wantNewest) {
		t.Fatalf("overflow did not drop oldest bytes cleanly (len=%d)", len(drained))
	}

	// 6. Close() must complete CSeq 3 + CSeq 4 + TCP close BEFORE returning (serialized preemption guarantee).
	if err := sess.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	select {
	case sid := <-stopInfo:
		if sid != "99" {
			t.Fatalf("stop X-Session-Id = %q, want 99", sid)
		}
	default:
		t.Fatal("Close returned before MULTITRANS Stop/TEARDOWN completed")
	}
	select {
	case <-eofCh:
	case <-time.After(time.Second):
		t.Fatal("TCP connection was not closed when Close() returned")
	}
	// Idempotent second Close.
	if err := sess.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}

func TestSessionConcurrentWriteOpusAndClose(t *testing.T) {
	t.Parallel()

	clientConn, serverConn := net.Pipe()
	clk := newFakeClock()
	pktCh := make(chan *rtp.Packet, 256)
	go func() {
		_ = serveFakeMultitrans(serverConn, "admin", "pass", "1", pktCh, nil, nil)
	}()
	// Drain packets continuously so pipe writes never stall.
	drainStop := make(chan struct{})
	go func() {
		for {
			select {
			case <-drainStop:
				return
			case <-pktCh:
			}
		}
	}()
	defer close(drainStop)

	sess, err := Start(context.Background(), Config{
		Host:           "10.88.40.31",
		User:           "admin",
		Password:       "pass",
		SampleRate:     32,
		Clock:          clk,
		DialContext:    func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
		DecoderFactory: func() (OpusDecoder, error) { return &fakeDecoder{}, nil },
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	<-clk.created

	var wg sync.WaitGroup
	wg.Add(4)
	for range 2 {
		go func() {
			defer wg.Done()
			frame := bytes.Repeat([]byte{0xD0}, 320)
			for range 50 {
				_ = sess.WriteOpus(frame)
			}
		}()
	}
	go func() {
		defer wg.Done()
		for range 20 {
			clk.tick()
		}
	}()
	go func() {
		defer wg.Done()
		_ = sess.Close()
		_ = sess.Close()
	}()
	wg.Wait()
	_ = sess.Close()
}

func TestStartConfigValidation(t *testing.T) {
	t.Parallel()

	for _, cfg := range []Config{
		{Host: ""},
		{Host: "10.0.0.1", Port: -1},
		{Host: "10.0.0.1", Port: 70000},
		{Host: "10.0.0.1", SampleRate: 10},    // below 16
		{Host: "10.0.0.1", SampleRate: 48},    // doesn't divide 16000
		{Host: "10.0.0.1", SampleRate: 16000}, // above 1000
	} {
		if _, err := Start(context.Background(), cfg); err == nil {
			t.Fatalf("Start(%+v) succeeded, want error", cfg)
		}
	}
}

func TestULawRingSingleWriteAtAndAboveCapacity(t *testing.T) {
	t.Parallel()

	r := newULawRing(8)
	// Advance head != 0 first to test wrap-around reset on >= capacity writes.
	r.WriteDropOldest([]byte{1, 2, 3, 4, 5})
	tmp := make([]byte, 3)
	if n := r.Pop(tmp); n != 3 || !bytes.Equal(tmp, []byte{1, 2, 3}) {
		t.Fatalf("initial Pop = (%d, %v)", n, tmp)
	}

	// Single write of exact capacity (8 bytes) replaces entire buffer cleanly.
	exact := []byte{10, 11, 12, 13, 14, 15, 16, 17}
	r.WriteDropOldest(exact)
	if r.Len() != 8 {
		t.Fatalf("Len() after exact-cap write = %d, want 8", r.Len())
	}
	got := make([]byte, 8)
	if n := r.Pop(got); n != 8 || !bytes.Equal(got, exact) {
		t.Fatalf("Pop after exact-cap write = (%d, %v), want %v", n, got, exact)
	}

	// Single write larger than capacity (12 bytes > 8) retains exact newest 8 bytes.
	r.WriteDropOldest([]byte{99, 98})
	oversized := []byte{20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}
	r.WriteDropOldest(oversized)
	if r.Len() != 8 {
		t.Fatalf("Len() after oversized write = %d, want 8", r.Len())
	}
	got = make([]byte, 8)
	if n := r.Pop(got); n != 8 || !bytes.Equal(got, oversized[4:]) {
		t.Fatalf("Pop after oversized write = (%d, %v), want %v", n, got, oversized[4:])
	}
}

type notifyWriteConn struct {
	net.Conn
	mu        sync.Mutex
	writes    int
	triggerAt int
	entered   chan struct{}
	closed    atomic.Bool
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

func (c *notifyWriteConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}
