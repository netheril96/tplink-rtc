package talk

import (
	"bufio"
	"context"
	"crypto/rand"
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
	"time"

	"github.com/netheril96/tplink-rtc/internal/digest"
	"github.com/pion/rtp"
)

const (
	multitransURI          = "rtsp://127.0.0.1/multitrans"
	multitransMethod       = "MULTITRANS"
	multitransClientUUID   = "095250a6-c01d-4af3-8ca5-7536dd45a4ff19b6d3470c5"
	multitransRTPChannel   = byte(1)
	multitransPayloadType  = uint8(102)
	maxMultitransPayload   = 1200
	maxProtocolHeaderLines = 64
	maxProtocolLineBytes   = 4096
	maxProtocolBodyBytes   = 16 << 10 // 16 KiB cap for MULTITRANS JSON responses

	talkStartBody = `{"type":"request","seq":0,"params":{"method":"get","talk":{"mode":"aec"}}}`
	talkStopBody  = `{"type":"request","seq":1,"params":{"method":"do","stop":"null"}}`

	defaultHandshakeTimeout = 3 * time.Second
	defaultWriteTimeout     = 3 * time.Second
	defaultStopTimeout      = 1 * time.Second
)

// ProtocolOptions configures a TP-Link MULTITRANS protocol connection.
type ProtocolOptions struct {
	User             string
	Password         string
	SSRC             uint32
	InitialSeq       uint16
	DeterministicSeq bool
	HandshakeTimeout time.Duration
	WriteTimeout     time.Duration
	StopTimeout      time.Duration
}

// ProtocolConn speaks TP-Link's proprietary MULTITRANS TCP interleaved RTP
// backchannel protocol over a net.Conn.
type ProtocolConn struct {
	conn             net.Conn
	br               *bufio.Reader
	bw               *bufio.Writer
	user             string
	password         string
	ssrc             uint32
	handshakeTimeout time.Duration
	writeTimeout     time.Duration
	stopTimeout      time.Duration

	mu            sync.Mutex
	seq           uint16
	sessionID     string
	closed        bool
	aborted       atomic.Bool
	closeConnOnce sync.Once
	closeConnErr  error
}

// NewProtocolConn wraps conn in a TP-Link MULTITRANS protocol connection.
func NewProtocolConn(conn net.Conn, opts ProtocolOptions) *ProtocolConn {
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = defaultHandshakeTimeout
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = defaultWriteTimeout
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = defaultStopTimeout
	}
	ssrc := opts.SSRC
	if ssrc == 0 {
		ssrc = cryptoRandUint32()
	}
	seq := opts.InitialSeq
	if !opts.DeterministicSeq {
		seq = uint16(cryptoRandUint32())
	}
	return &ProtocolConn{
		conn:             conn,
		br:               bufio.NewReaderSize(conn, 8192),
		bw:               bufio.NewWriterSize(conn, 4096),
		user:             opts.User,
		password:         opts.Password,
		ssrc:             ssrc,
		seq:              seq,
		sessionID:        "0",
		handshakeTimeout: opts.HandshakeTimeout,
		writeTimeout:     opts.WriteTimeout,
		stopTimeout:      opts.StopTimeout,
	}
}

// SessionID returns the X-Session-Id negotiated during Start (default "0").
func (p *ProtocolConn) SessionID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessionID
}

// Start performs the 3-step TP-Link MULTITRANS handshake (CSeq 0/1/2) under
// HandshakeTimeout and ctx cancellation.
func (p *ProtocolConn) Start(ctx context.Context) error {
	deadline := time.Now().Add(p.handshakeTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	var (
		cancelMu  sync.Mutex
		cancelled bool
	)
	watchDone := make(chan struct{})
	watcherExited := make(chan struct{})
	go func() {
		defer close(watcherExited)
		select {
		case <-ctx.Done():
			cancelMu.Lock()
			cancelled = true
			_ = p.conn.SetDeadline(time.Now())
			cancelMu.Unlock()
		case <-watchDone:
		}
	}()
	var stopWatchOnce sync.Once
	stopWatcher := func() {
		stopWatchOnce.Do(func() {
			close(watchDone)
			<-watcherExited
		})
	}
	defer stopWatcher()

	armDeadline := func() error {
		cancelMu.Lock()
		defer cancelMu.Unlock()
		if cancelled || ctx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("talk: handshake aborted")
		}
		return p.conn.SetDeadline(deadline)
	}

	writeAndRead := func(req string) (*protocolResponse, error) {
		if err := armDeadline(); err != nil {
			return nil, err
		}
		if _, err := p.bw.WriteString(req); err != nil {
			return nil, err
		}
		if err := p.bw.Flush(); err != nil {
			return nil, err
		}
		return readProtocolResponse(p.br)
	}

	// CSeq 0: initial unauthenticated MULTITRANS to obtain Digest challenge.
	req0 := "MULTITRANS " + multitransURI + " RTSP/1.0\r\n" +
		"CSeq: 0\r\n" +
		"Content-Length: 0\r\n" +
		"X-Handshake: unused debug\r\n" +
		"X-Client-Model: Android\r\n" +
		"X-Client-UUID: " + multitransClientUUID + "\r\n\r\n"
	resp0, err := writeAndRead(req0)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("talk: MULTITRANS CSeq 0: %w", err)
	}

	ch, err := parseDigestChallenge(resp0.Headers.Values("Www-Authenticate"))
	if err != nil {
		return fmt.Errorf("talk: MULTITRANS CSeq 0: %w", err)
	}

	// CSeq 1: authenticated MULTITRANS; strictly require HTTP/RTSP 200.
	authHdr := digest.Authorize(p.user, p.password, multitransMethod, multitransURI, ch)
	req1 := "MULTITRANS " + multitransURI + " RTSP/1.0\r\n" +
		"CSeq: 1\r\n" +
		"Content-Type: application/json\r\n" +
		"X-Handshake: unused\r\n" +
		"Authorization: " + authHdr + "\r\n" +
		"X-Client-Model: Android\r\n" +
		"X-Client-UUID: " + multitransClientUUID + "\r\n\r\n"
	resp1, err := writeAndRead(req1)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("talk: MULTITRANS CSeq 1: %w", err)
	}
	if resp1.StatusCode != 200 {
		return fmt.Errorf("talk: MULTITRANS CSeq 1 rejected with status %d %s", resp1.StatusCode, resp1.Status)
	}

	// CSeq 2: start talk session (mode=aec); strictly require 200 and error_code == 0.
	req2 := fmt.Sprintf("MULTITRANS %s RTSP/1.0\r\n"+
		"CSeq: 2\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n\r\n%s",
		multitransURI, len(talkStartBody), talkStartBody)
	resp2, err := writeAndRead(req2)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("talk: MULTITRANS CSeq 2: %w", err)
	}
	if resp2.StatusCode != 200 {
		return fmt.Errorf("talk: MULTITRANS CSeq 2 rejected with status %d %s", resp2.StatusCode, resp2.Status)
	}

	if len(resp2.Body) > 0 {
		var body struct {
			ErrorCode *int `json:"error_code"`
			Params    *struct {
				ErrorCode *int `json:"error_code"`
			} `json:"params"`
		}
		if err := json.Unmarshal(resp2.Body, &body); err == nil {
			if body.ErrorCode != nil && *body.ErrorCode != 0 {
				return fmt.Errorf("talk: MULTITRANS CSeq 2 returned error_code %d", *body.ErrorCode)
			}
			if body.Params != nil && body.Params.ErrorCode != nil && *body.Params.ErrorCode != 0 {
				return fmt.Errorf("talk: MULTITRANS CSeq 2 returned params.error_code %d", *body.Params.ErrorCode)
			}
		}
	}

	sessionID := "0"
	if rawSID := strings.TrimSpace(resp2.Headers.Get("X-Session-Id")); rawSID != "" {
		for i := range len(rawSID) {
			if rawSID[i] < 0x20 || rawSID[i] == 0x7f {
				return errors.New("talk: MULTITRANS X-Session-Id contains control characters")
			}
		}
		sessionID = rawSID
	}

	p.mu.Lock()
	p.sessionID = sessionID
	p.mu.Unlock()

	// Join watcher before clearing the handshake deadline so they cannot race.
	stopWatcher()
	_ = p.conn.SetDeadline(time.Time{})

	return nil
}

// SendULawPacket marshals payload (1..1200 bytes of 16 kHz μ-law audio) into a
// single RTP PT 102 packet and writes it on TCP interleaved channel 1.
func (p *ProtocolConn) SendULawPacket(payload []byte, timestamp uint32) error {
	if len(payload) == 0 || len(payload) > maxMultitransPayload {
		return fmt.Errorf("talk: invalid μ-law payload length %d (must be 1..%d)", len(payload), maxMultitransPayload)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed || p.aborted.Load() {
		return net.ErrClosed
	}

	pkt := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			PayloadType:    multitransPayloadType,
			SequenceNumber: p.seq,
			Timestamp:      timestamp,
			SSRC:           p.ssrc,
		},
		Payload: payload,
	}
	pktBytes, err := pkt.Marshal()
	if err != nil {
		return fmt.Errorf("talk: marshal RTP packet: %w", err)
	}
	p.seq++

	if err := p.conn.SetWriteDeadline(time.Now().Add(p.writeTimeout)); err != nil {
		return fmt.Errorf("talk: set write deadline: %w", err)
	}

	var hdr [4]byte
	hdr[0] = '$'
	hdr[1] = multitransRTPChannel
	binary.BigEndian.PutUint16(hdr[2:4], uint16(len(pktBytes)))
	if _, err := p.bw.Write(hdr[:]); err != nil {
		return fmt.Errorf("talk: write interleaved header: %w", err)
	}
	if _, err := p.bw.Write(pktBytes); err != nil {
		return fmt.Errorf("talk: write interleaved RTP payload: %w", err)
	}
	if err := p.bw.Flush(); err != nil {
		return fmt.Errorf("talk: flush RTP packet: %w", err)
	}
	return nil
}

// Abort immediately expires connection deadlines and closes the underlying TCP
// connection without acquiring p.mu, allowing callers to interrupt an in-flight
// SendULawPacket or Stop on a wedged camera. Abort is idempotent.
func (p *ProtocolConn) Abort() error {
	p.aborted.Store(true)
	_ = p.conn.SetDeadline(time.Now())
	return p.closeConn()
}

func (p *ProtocolConn) closeConn() error {
	p.closeConnOnce.Do(func() {
		p.closeConnErr = p.conn.Close()
	})
	return p.closeConnErr
}

// Stop sends the MULTITRANS CSeq 3 stop JSON (with captured X-Session-Id) and
// CSeq 4 TEARDOWN under a bounded StopTimeout deadline, then closes the
// underlying TCP connection. Stop is idempotent and always closes conn.
func (p *ProtocolConn) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return nil
	}
	p.closed = true
	defer p.closeConn()

	if p.aborted.Load() {
		return net.ErrClosed
	}

	deadline := time.Now().Add(p.stopTimeout)
	if err := p.conn.SetDeadline(deadline); err != nil {
		return err
	}

	req3 := fmt.Sprintf("MULTITRANS %s RTSP/1.0\r\n"+
		"CSeq: 3\r\n"+
		"X-Session-Id: %s\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n\r\n%s",
		multitransURI, p.sessionID, len(talkStopBody), talkStopBody)

	if _, err := p.bw.WriteString(req3); err != nil {
		return fmt.Errorf("talk: write stop CSeq 3: %w", err)
	}
	if err := p.bw.Flush(); err != nil {
		return fmt.Errorf("talk: flush stop CSeq 3: %w", err)
	}
	if _, err := readProtocolResponse(p.br); err != nil {
		return fmt.Errorf("talk: read stop CSeq 3 response: %w", err)
	}

	req4 := "TEARDOWN " + multitransURI + " RTSP/1.0\r\nCSeq: 4\r\n\r\n"
	if _, err := p.bw.WriteString(req4); err != nil {
		return fmt.Errorf("talk: write TEARDOWN CSeq 4: %w", err)
	}
	if err := p.bw.Flush(); err != nil {
		return fmt.Errorf("talk: flush TEARDOWN CSeq 4: %w", err)
	}
	if _, err := readProtocolResponse(p.br); err != nil {
		return fmt.Errorf("talk: read TEARDOWN CSeq 4 response: %w", err)
	}

	return nil
}

type protocolResponse struct {
	StatusCode int
	Status     string
	Headers    textproto.MIMEHeader
	Body       []byte
}

func readProtocolResponse(br *bufio.Reader) (*protocolResponse, error) {
	statusLine, err := readBoundedLine(br, maxProtocolLineBytes)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(statusLine, "RTSP/1.") {
		return nil, fmt.Errorf("malformed RTSP status line %q", truncate(statusLine, 64))
	}
	rest := statusLine[len("RTSP/1."):]
	_, afterVer, ok := strings.Cut(rest, " ")
	if !ok {
		return nil, fmt.Errorf("malformed RTSP status line %q", truncate(statusLine, 64))
	}
	afterVer = strings.TrimLeft(afterVer, " ")
	codeStr, reason, _ := strings.Cut(afterVer, " ")
	if len(codeStr) != 3 {
		return nil, fmt.Errorf("invalid RTSP status code %q", codeStr)
	}
	code, err := strconv.Atoi(codeStr)
	if err != nil || code < 100 || code > 599 {
		return nil, fmt.Errorf("invalid RTSP status code %q", codeStr)
	}

	headers := make(textproto.MIMEHeader)
	for count := 0; ; count++ {
		if count >= maxProtocolHeaderLines {
			return nil, fmt.Errorf("MULTITRANS response exceeds %d header lines", maxProtocolHeaderLines)
		}
		line, err := readBoundedLine(br, maxProtocolLineBytes)
		if err != nil {
			return nil, err
		}
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("malformed header line %q", truncate(line, 64))
		}
		key := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(k))
		if key == "" {
			return nil, errors.New("empty header name")
		}
		headers.Add(key, strings.TrimSpace(v))
	}

	var body []byte
	if clStr := strings.TrimSpace(headers.Get("Content-Length")); clStr != "" {
		cl, err := strconv.Atoi(clStr)
		if err != nil || cl < 0 || cl > maxProtocolBodyBytes {
			return nil, fmt.Errorf("invalid Content-Length %q", clStr)
		}
		if cl > 0 {
			body = make([]byte, cl)
			if _, err := io.ReadFull(br, body); err != nil {
				return nil, fmt.Errorf("read response body: %w", err)
			}
		}
	}

	return &protocolResponse{
		StatusCode: code,
		Status:     strings.TrimSpace(reason),
		Headers:    headers,
		Body:       body,
	}, nil
}

func readBoundedLine(br *bufio.Reader, maxBytes int) (string, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		line = append(line, frag...)
		if len(line) > maxBytes {
			return "", fmt.Errorf("response line exceeds %d bytes", maxBytes)
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return "", err
		}
	}
	line = line[:len(line)-1]
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return string(line), nil
}

func parseDigestChallenge(headers []string) (digest.Challenge, error) {
	if len(headers) == 0 {
		return digest.Challenge{}, errors.New("missing WWW-Authenticate header")
	}
	var lastErr error
	for _, h := range headers {
		trimmed := strings.TrimSpace(h)
		if len(trimmed) >= len("Digest") && strings.EqualFold(trimmed[:len("Digest")], "Digest") {
			ch, err := digest.ParseChallenge(trimmed)
			if err == nil {
				return ch, nil
			}
			lastErr = err
		}
	}
	if lastErr != nil {
		return digest.Challenge{}, lastErr
	}
	return digest.Challenge{}, errors.New("unsupported authentication scheme (only MD5 Digest is supported)")
}

func cryptoRandUint32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
