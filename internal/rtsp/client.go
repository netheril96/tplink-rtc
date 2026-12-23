package rtsp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/digest"
	"github.com/netheril96/tplink-rtc/internal/h265"
	"github.com/pion/rtp"
)

const (
	defaultRTSPPort         = 554
	defaultDialTimeout      = 5 * time.Second
	defaultIOTimeout        = 10 * time.Second
	defaultReadTimeout      = 15 * time.Second
	defaultWriteTimeout     = 3 * time.Second
	defaultTeardownTimeout  = 1 * time.Second
	defaultKeepalive        = 25 * time.Second
	minKeepalive            = 5 * time.Second
	maxKeepalive            = 60 * time.Second
	maxHeaderLines          = 64
	maxHeaderLineBytes      = 8192
	maxInterleavedFrameSize = 65535
	maxPendingKeepalives    = 3
	readerBufSize           = 64 << 10
)

// DialFunc dials a network connection for RTSP transport (injectable for tests).
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Config configures an RTSP-over-TCP client session to a TP-Link camera.
type Config struct {
	Host             string
	Port             int
	Path             string
	User             string
	Password         string
	DialTimeout      time.Duration
	IOTimeout        time.Duration
	ReadTimeout      time.Duration
	WriteTimeout     time.Duration
	TeardownTimeout  time.Duration
	KeepaliveDefault time.Duration
	MaxFrameSize     int
	Clock            clock.Clock
	DialContext      DialFunc
}

// Handler receives decoded media produced by the RTSP session.
type Handler struct {
	OnVideo func(au h265.AccessUnit)
	OnAudio func(ulaw8k []byte)
}

// Client manages a single RTSP-over-TCP session with a TP-Link camera.
type Client struct {
	cfg Config
}

// NewClient constructs a Client with defaults applied to unset Config fields.
func NewClient(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, errors.New("rtsp: host is required")
	}
	if cfg.Port == 0 {
		cfg.Port = defaultRTSPPort
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("rtsp: invalid port %d", cfg.Port)
	}
	if cfg.Path == "" {
		cfg.Path = "/stream1"
	}
	if !strings.HasPrefix(cfg.Path, "/") {
		return nil, fmt.Errorf("rtsp: path %q must start with '/'", cfg.Path)
	}
	for i := range len(cfg.Path) {
		if cfg.Path[i] <= 0x20 || cfg.Path[i] == 0x7f {
			return nil, fmt.Errorf("rtsp: path %q contains invalid characters", cfg.Path)
		}
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.IOTimeout <= 0 {
		cfg.IOTimeout = defaultIOTimeout
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = defaultReadTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultWriteTimeout
	}
	if cfg.TeardownTimeout <= 0 {
		cfg.TeardownTimeout = defaultTeardownTimeout
	}
	if cfg.KeepaliveDefault <= 0 {
		cfg.KeepaliveDefault = defaultKeepalive
	}
	if cfg.MaxFrameSize <= 0 {
		cfg.MaxFrameSize = h265.MaxFrameSize
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.DialContext == nil {
		d := &net.Dialer{}
		cfg.DialContext = d.DialContext
	}
	return &Client{cfg: cfg}, nil
}

// Run dials the camera, completes DESCRIBE/SETUP/PLAY over TCP interleaved RTP,
// and streams H.265 access units and 8 kHz μ-law audio to handler until ctx is
// cancelled or an unrecoverable error occurs. On cancellation it sends a
// best-effort TEARDOWN under a bounded deadline before closing the connection.
func (c *Client) Run(ctx context.Context, handler Handler) error {
	addr := net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.Port))

	dialCtx, dialCancel := context.WithTimeout(ctx, c.cfg.DialTimeout)
	conn, err := c.cfg.DialContext(dialCtx, "tcp", addr)
	dialCancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("rtsp: dial %s: %w", addr, err)
	}

	s := &session{
		cfg:     c.cfg,
		addr:    addr,
		conn:    conn,
		br:      bufio.NewReaderSize(conn, readerBufSize),
		baseURL: &url.URL{Scheme: "rtsp", Host: addr, Path: c.cfg.Path},
		pending: make(map[int]struct{}),
	}

	return s.run(ctx, handler)
}

type rtspResponse struct {
	StatusCode int
	Status     string
	Headers    textproto.MIMEHeader
	Body       []byte
}

type session struct {
	cfg        Config
	addr       string
	conn       net.Conn
	br         *bufio.Reader
	baseURL    *url.URL
	controlURL string

	writeMu   sync.Mutex
	cseq      int
	hasAuth   bool
	challenge digest.Challenge
	sessionID string
	keepalive time.Duration

	pendingMu sync.Mutex
	pending   map[int]struct{}

	cancelMu  sync.Mutex
	cancelled bool

	videoRTPCh  byte
	videoRTCPCh byte
	audioRTPCh  byte
	audioRTCPCh byte
}

func (s *session) run(ctx context.Context, handler Handler) error {
	// Ensure context cancellation unblocks any in-progress Read or Write without races.
	watchDone := make(chan struct{})
	watcherExited := make(chan struct{})
	go func() {
		defer close(watcherExited)
		select {
		case <-ctx.Done():
			s.cancelMu.Lock()
			s.cancelled = true
			_ = s.conn.SetDeadline(time.Now())
			s.cancelMu.Unlock()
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

	defer func() {
		stopWatcher()
		_ = s.conn.Close()
	}()

	sdpDesc, err := s.handshake(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	// Stream phase: single reader loop owns s.br; keepalive goroutine sends
	// periodic OPTIONS using s.writeMu.
	kaCtx, kaCancel := context.WithCancel(ctx)
	kaErrCh := make(chan error, 1)
	var kaWG sync.WaitGroup
	kaWG.Add(1)
	go func() {
		defer kaWG.Done()
		if err := s.keepaliveLoop(kaCtx); err != nil {
			select {
			case kaErrCh <- err:
			default:
			}
			// Unblock reader promptly on keepalive write/limit failure.
			s.cancelMu.Lock()
			s.cancelled = true
			_ = s.conn.SetReadDeadline(time.Now())
			s.cancelMu.Unlock()
		}
	}()

	readErr := s.readLoop(ctx, sdpDesc, handler)

	// Cancel and unblock keepaliveLoop immediately (even if it is mid-write on a
	// stalled connection) before waiting for it to exit.
	kaCancel()
	s.cancelMu.Lock()
	s.cancelled = true
	_ = s.conn.SetWriteDeadline(time.Now())
	s.cancelMu.Unlock()
	kaWG.Wait()

	// Join watcher before sendTeardown so SetWriteDeadline cannot race.
	stopWatcher()

	// Send best-effort TEARDOWN on clean cancellation before closing TCP.
	if ctx.Err() != nil && s.sessionID != "" {
		s.sendTeardown()
		return ctx.Err()
	}

	select {
	case kaErr := <-kaErrCh:
		if kaErr != nil {
			return kaErr
		}
	default:
	}

	return readErr
}

func (s *session) handshake(ctx context.Context) (*SessionDescription, error) {
	// 1. DESCRIBE
	descURL := s.baseURL.String()
	descRes, err := s.doRequest(ctx, "DESCRIBE", descURL, map[string]string{
		"Accept": "application/sdp",
	})
	if err != nil {
		return nil, fmt.Errorf("rtsp: DESCRIBE %s: %w", s.addr, err)
	}

	baseHdr := strings.TrimSpace(descRes.Headers.Get("Content-Base"))
	if baseHdr == "" {
		baseHdr = strings.TrimSpace(descRes.Headers.Get("Content-Location"))
	}
	if baseHdr != "" {
		u, err := url.Parse(baseHdr)
		if err != nil || !strings.EqualFold(u.Scheme, "rtsp") || u.Host == "" {
			return nil, fmt.Errorf("rtsp: invalid Content-Base/Content-Location %q", truncateForError(baseHdr, 64))
		}
		s.baseURL = sanitizeURL(u)
	}

	sdpDesc, err := ParseSDP(descRes.Body, s.baseURL)
	if err != nil {
		return nil, err
	}
	s.controlURL = sdpDesc.ControlURL

	s.keepalive = s.cfg.KeepaliveDefault

	// 2. SETUP video (request interleaved=0-1)
	vidRes, err := s.doRequest(ctx, "SETUP", sdpDesc.Video.ControlURL, map[string]string{
		"Transport": "RTP/AVP/TCP;unicast;interleaved=0-1",
	})
	if err != nil {
		return nil, fmt.Errorf("rtsp: SETUP video %s: %w", s.addr, err)
	}
	if err := s.applySessionHeader(vidRes.Headers.Get("Session")); err != nil {
		return nil, fmt.Errorf("rtsp: SETUP video: %w", err)
	}
	s.videoRTPCh, s.videoRTCPCh, err = parseInterleavedChannels(vidRes.Headers.Get("Transport"))
	if err != nil {
		return nil, fmt.Errorf("rtsp: SETUP video: %w", err)
	}

	// 3. SETUP audio (request interleaved=2-3)
	audRes, err := s.doRequest(ctx, "SETUP", sdpDesc.Audio.ControlURL, map[string]string{
		"Transport": "RTP/AVP/TCP;unicast;interleaved=2-3",
	})
	if err != nil {
		return nil, fmt.Errorf("rtsp: SETUP audio %s: %w", s.addr, err)
	}
	if err := s.applySessionHeader(audRes.Headers.Get("Session")); err != nil {
		return nil, fmt.Errorf("rtsp: SETUP audio: %w", err)
	}
	s.audioRTPCh, s.audioRTCPCh, err = parseInterleavedChannels(audRes.Headers.Get("Transport"))
	if err != nil {
		return nil, fmt.Errorf("rtsp: SETUP audio: %w", err)
	}
	if s.audioRTPCh == s.videoRTPCh {
		return nil, fmt.Errorf("rtsp: SETUP audio assigned colliding RTP channel %d", s.audioRTPCh)
	}

	// 4. PLAY (against resolved aggregate control URL)
	if _, err := s.doRequest(ctx, "PLAY", s.controlURL, map[string]string{
		"Range": "npt=0.000-",
	}); err != nil {
		return nil, fmt.Errorf("rtsp: PLAY %s: %w", s.addr, err)
	}

	return sdpDesc, nil
}

func (s *session) doRequest(ctx context.Context, method, uri string, extraHeaders map[string]string) (*rtspResponse, error) {
	for attempt := range 2 {
		cseq, err := s.writeRequest(ctx, method, uri, extraHeaders, s.cfg.IOTimeout)
		if err != nil {
			return nil, err
		}

		res, err := s.readHandshakeResponse(ctx)
		if err != nil {
			return nil, err
		}

		if cseqHdr := strings.TrimSpace(res.Headers.Get("CSeq")); cseqHdr != "" {
			gotCSeq, err := strconv.Atoi(cseqHdr)
			if err != nil || gotCSeq != cseq {
				return nil, fmt.Errorf("unexpected CSeq %q (want %d)", cseqHdr, cseq)
			}
		}

		if res.StatusCode == 200 {
			return res, nil
		}

		if res.StatusCode == 401 && attempt == 0 {
			if s.cfg.User == "" && s.cfg.Password == "" {
				return nil, errors.New("authentication required but no credentials configured")
			}
			ch, err := parseDigestAuthHeaders(res.Headers.Values("Www-Authenticate"))
			if err != nil {
				return nil, err
			}
			s.writeMu.Lock()
			s.challenge = ch
			s.hasAuth = true
			s.writeMu.Unlock()
			continue
		}

		if res.StatusCode == 401 {
			return nil, errors.New("authentication failed (HTTP 401)")
		}
		return nil, fmt.Errorf("unexpected status %d %s", res.StatusCode, res.Status)
	}

	return nil, errors.New("authentication retry exhausted")
}

// formatRequestLocked builds a wire-formatted RTSP/1.0 request.
// Caller must hold s.writeMu.
func (s *session) formatRequestLocked(method, uri string, cseq int, extraHeaders map[string]string) string {
	var b strings.Builder
	b.Grow(256)
	fmt.Fprintf(&b, "%s %s RTSP/1.0\r\n", method, uri)
	fmt.Fprintf(&b, "CSeq: %d\r\n", cseq)
	if s.sessionID != "" {
		fmt.Fprintf(&b, "Session: %s\r\n", s.sessionID)
	}
	if s.hasAuth {
		authHdr := digest.Authorize(s.cfg.User, s.cfg.Password, method, uri, s.challenge)
		fmt.Fprintf(&b, "Authorization: %s\r\n", authHdr)
	}
	for k, v := range extraHeaders {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	b.WriteString("\r\n")
	return b.String()
}

func (s *session) writeRequest(ctx context.Context, method, uri string, extraHeaders map[string]string, timeout time.Duration) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.armWriteDeadline(ctx, timeout); err != nil {
		return 0, err
	}

	s.cseq++
	cseq := s.cseq
	reqStr := s.formatRequestLocked(method, uri, cseq, extraHeaders)
	if _, err := io.WriteString(s.conn, reqStr); err != nil {
		return cseq, err
	}
	return cseq, nil
}

func (s *session) readHandshakeResponse(ctx context.Context) (*rtspResponse, error) {
	if err := s.armReadDeadline(ctx, s.cfg.IOTimeout); err != nil {
		return nil, err
	}
	return readRTSPResponse(s.br)
}

func (s *session) keepaliveLoop(ctx context.Context) error {
	ticker := s.cfg.Clock.NewTicker(s.keepalive)
	defer ticker.Stop()

	uri := s.controlURL
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C():
			s.pendingMu.Lock()
			inFlight := len(s.pending)
			s.pendingMu.Unlock()
			if inFlight >= maxPendingKeepalives {
				return fmt.Errorf("rtsp: keepalive timeout (%d unacknowledged OPTIONS)", inFlight)
			}

			s.writeMu.Lock()
			if err := s.armWriteDeadline(ctx, s.cfg.WriteTimeout); err != nil {
				s.writeMu.Unlock()
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			s.cseq++
			cseq := s.cseq
			s.pendingMu.Lock()
			s.pending[cseq] = struct{}{}
			s.pendingMu.Unlock()
			reqStr := s.formatRequestLocked("OPTIONS", uri, cseq, nil)
			_, err := io.WriteString(s.conn, reqStr)
			s.writeMu.Unlock()
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("rtsp: keepalive OPTIONS write: %w", err)
			}
		}
	}
}

func (s *session) readLoop(ctx context.Context, sdpDesc *SessionDescription, handler Handler) error {
	depay := h265.NewDepayloader(sdpDesc.Video.ParameterSets, s.cfg.MaxFrameSize)
	downsampler := audio.NewDownsampler16kTo8k()

	// Single reusable frame buffer owned solely by this reader loop. Both
	// depay.Push and downsampler.ProcessULaw copy/consume input synchronously.
	frameBuf := make([]byte, maxInterleavedFrameSize)
	var hdr [4]byte

	for {
		if err := s.armReadDeadline(ctx, s.cfg.ReadTimeout); err != nil {
			return err
		}

		peek, err := s.br.Peek(1)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("rtsp: read stream: %w", err)
		}

		if peek[0] == '$' {
			if _, err := io.ReadFull(s.br, hdr[:]); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("rtsp: read interleaved header: %w", err)
			}
			ch := hdr[1]
			length := int(hdr[2])<<8 | int(hdr[3])
			if length == 0 {
				continue
			}
			payload := frameBuf[:length]
			if _, err := io.ReadFull(s.br, payload); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("rtsp: read interleaved frame (%d bytes): %w", length, err)
			}

			switch ch {
			case s.videoRTPCh:
				var pkt rtp.Packet
				if err := pkt.Unmarshal(payload); err != nil {
					depay.Reset()
					continue
				}
				if au, ok := depay.Push(&pkt); ok && handler.OnVideo != nil {
					handler.OnVideo(au)
				}
			case s.audioRTPCh:
				var pkt rtp.Packet
				if err := pkt.Unmarshal(payload); err != nil {
					continue
				}
				if len(pkt.Payload) == 0 {
					continue
				}
				if ulaw8k := downsampler.ProcessULaw(pkt.Payload); len(ulaw8k) > 0 && handler.OnAudio != nil {
					handler.OnAudio(ulaw8k)
				}
			}
			continue
		}

		// Interleaved RTSP response (e.g. reply to periodic OPTIONS keepalive).
		res, err := readRTSPResponse(s.br)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("rtsp: read interleaved response: %w", err)
		}
		if res.StatusCode != 200 {
			return fmt.Errorf("rtsp: keepalive response status %d %s", res.StatusCode, res.Status)
		}
		cseqHdr := strings.TrimSpace(res.Headers.Get("CSeq"))
		cseq, err := strconv.Atoi(cseqHdr)
		if err != nil {
			return fmt.Errorf("rtsp: keepalive response missing valid CSeq %q", cseqHdr)
		}
		s.pendingMu.Lock()
		_, expected := s.pending[cseq]
		delete(s.pending, cseq)
		s.pendingMu.Unlock()
		if !expected {
			return fmt.Errorf("rtsp: unexpected response CSeq %d during PLAY", cseq)
		}
	}
}

func (s *session) sendTeardown() {
	// Called exclusively after readLoop, keepaliveLoop, and cancellation watcher have exited.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.cseq++
	reqStr := s.formatRequestLocked("TEARDOWN", s.controlURL, s.cseq, nil)
	_ = s.conn.SetWriteDeadline(time.Now().Add(s.cfg.TeardownTimeout))
	_, _ = io.WriteString(s.conn, reqStr)
}

func (s *session) armReadDeadline(ctx context.Context, d time.Duration) error {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if s.cancelled || ctx.Err() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("rtsp: session aborted")
	}
	return s.conn.SetReadDeadline(time.Now().Add(d))
}

// armWriteDeadline sets a write deadline unless the session has been cancelled.
// Lock ordering: callers holding s.writeMu acquire s.cancelMu (writeMu -> cancelMu).
func (s *session) armWriteDeadline(ctx context.Context, d time.Duration) error {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if s.cancelled || ctx.Err() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("rtsp: session aborted")
	}
	return s.conn.SetWriteDeadline(time.Now().Add(d))
}

func (s *session) applySessionHeader(raw string) error {
	id, ka, hasTimeout, err := parseSessionHeader(raw)
	if err != nil {
		return err
	}
	if s.sessionID == "" {
		s.sessionID = id
	} else if s.sessionID != id {
		return fmt.Errorf("mismatched Session header %q (want %q)", id, s.sessionID)
	}
	if hasTimeout {
		s.keepalive = ka
	}
	return nil
}

func parseSessionHeader(raw string) (sessionID string, keepalive time.Duration, hasTimeout bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, false, errors.New("missing Session header")
	}
	parts := strings.Split(raw, ";")
	sessionID = strings.TrimSpace(parts[0])
	if sessionID == "" {
		return "", 0, false, errors.New("empty Session ID")
	}
	for i := range len(sessionID) {
		if sessionID[i] <= 0x20 || sessionID[i] == 0x7f {
			return "", 0, false, errors.New("Session ID contains invalid characters")
		}
	}

	for _, param := range parts[1:] {
		k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "timeout") {
			secs, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || secs <= 0 {
				return "", 0, false, fmt.Errorf("invalid Session timeout %q", v)
			}
			d := time.Duration(secs) * time.Second / 2
			if d < minKeepalive {
				d = minKeepalive
			}
			if d > maxKeepalive {
				d = maxKeepalive
			}
			keepalive = d
			hasTimeout = true
		}
	}
	return sessionID, keepalive, hasTimeout, nil
}

func parseInterleavedChannels(transport string) (rtpCh, rtcpCh byte, err error) {
	if strings.TrimSpace(transport) == "" {
		return 0, 0, errors.New("missing Transport header")
	}
	for param := range strings.SplitSeq(transport, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "interleaved") {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			return 0, 0, errors.New("empty interleaved parameter in Transport header")
		}
		rtpStr, rtcpStr, hasDash := strings.Cut(v, "-")
		n1, err := strconv.Atoi(strings.TrimSpace(rtpStr))
		if err != nil || n1 < 0 || n1 > 255 {
			return 0, 0, fmt.Errorf("invalid interleaved RTP channel %q", v)
		}
		if !hasDash {
			if n1 == 255 {
				return 0, 0, fmt.Errorf("invalid single interleaved channel %d", n1)
			}
			return byte(n1), byte(n1 + 1), nil
		}
		n2, err := strconv.Atoi(strings.TrimSpace(rtcpStr))
		if err != nil || n2 < 0 || n2 > 255 {
			return 0, 0, fmt.Errorf("invalid interleaved RTCP channel %q", v)
		}
		return byte(n1), byte(n2), nil
	}
	return 0, 0, fmt.Errorf("Transport header missing interleaved channel assignment: %q", truncateForError(transport, 80))
}

func parseDigestAuthHeaders(headers []string) (digest.Challenge, error) {
	if len(headers) == 0 {
		return digest.Challenge{}, errors.New("401 response missing WWW-Authenticate header")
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

func readRTSPResponse(br *bufio.Reader) (*rtspResponse, error) {
	statusLine, err := readBoundedLine(br, maxHeaderLineBytes)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(statusLine, "RTSP/1.") {
		return nil, fmt.Errorf("malformed RTSP status line %q", truncateForError(statusLine, 64))
	}
	rest := statusLine[len("RTSP/1."):]
	_, afterVer, ok := strings.Cut(rest, " ")
	if !ok {
		return nil, fmt.Errorf("malformed RTSP status line %q", truncateForError(statusLine, 64))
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
	for lineCount := 0; ; lineCount++ {
		if lineCount >= maxHeaderLines {
			return nil, fmt.Errorf("RTSP response exceeds %d header lines", maxHeaderLines)
		}
		line, err := readBoundedLine(br, maxHeaderLineBytes)
		if err != nil {
			return nil, err
		}
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("malformed RTSP header line %q", truncateForError(line, 64))
		}
		key := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(k))
		if key == "" {
			return nil, errors.New("empty RTSP header name")
		}
		headers.Add(key, strings.TrimSpace(v))
	}

	var body []byte
	if clStr := strings.TrimSpace(headers.Get("Content-Length")); clStr != "" {
		cl, err := strconv.Atoi(clStr)
		if err != nil || cl < 0 || cl > maxSDPSize {
			return nil, fmt.Errorf("invalid Content-Length %q", clStr)
		}
		if cl > 0 {
			body = make([]byte, cl)
			if _, err := io.ReadFull(br, body); err != nil {
				return nil, fmt.Errorf("read response body: %w", err)
			}
		}
	}

	return &rtspResponse{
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
			return "", fmt.Errorf("RTSP line exceeds %d bytes", maxBytes)
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return "", err
		}
	}
	// Strip trailing \n and optional \r.
	line = line[:len(line)-1]
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return string(line), nil
}
