package playback

import (
	"bufio"
	"bytes"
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

	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/digest"
	"github.com/pion/rtp"
)

const (
	multitransURI          = "rtsp://127.0.0.1/multitrans"
	multitransMethod       = "MULTITRANS"
	dataWindowSize         = 50
	maxPlayRangeSeconds    = 48 * 3600
	maxProtocolHeaderLines = 64
	maxProtocolLineBytes   = 4096
	maxProtocolBodyBytes   = 64 << 10 // 64 KiB cap for inline RTSP/MULTITRANS JSON bodies
	maxInterleavedPayload  = 65535

	videoClockRate    uint32 = 90000
	discontinuityStep uint32 = 4500             // 50 ms at 90 kHz
	maxNormalDelta    uint32 = 5 * videoClockRate // 5 s at 90 kHz

	wallClockExtProfile uint16 = 0x0100

	defaultHandshakeTimeout = 5 * time.Second
	defaultWriteTimeout     = 3 * time.Second
	defaultCommandTimeout   = 5 * time.Second
	defaultStopTimeout      = 1 * time.Second

	streamSequenceAckBody = `{"type":"notification","params":{"event_type":"stream_sequence"}}`
)

var (
	// ErrInvalidScale indicates an unsupported playback speed scale (only 1/1, 2/1, 4/1 are allowed).
	ErrInvalidScale = errors.New("playback: invalid scale")
	// ErrInvalidRange indicates an invalid playback [Start, End] Unix timestamp range.
	ErrInvalidRange = errors.New("playback: invalid range")
	// ErrProtocol indicates an unexpected RTSP status, malformed wire framing/JSON, or camera error_code.
	ErrProtocol = errors.New("playback: protocol error")

	wallClockExtPrefix = [8]byte{0x03, 0x00, 0x01, 0x04, 0x04, 0x00, 0x05, 0x00}
	eventTypeExclude   = []int{144, 148, 88, 173, 176}
)

// Scale is a validated TP-Link historic playback speed.
type Scale string

const (
	Scale1x Scale = "1/1"
	Scale2x Scale = "2/1"
	Scale4x Scale = "4/1"
)

// ParseScale validates a playback speed string. Only "1/1", "2/1", and "4/1" are supported.
func ParseScale(raw string) (Scale, error) {
	switch Scale(raw) {
	case Scale1x, Scale2x, Scale4x:
		return Scale(raw), nil
	default:
		return "", fmt.Errorf("%w: %q (must be \"1/1\", \"2/1\", or \"4/1\")", ErrInvalidScale, raw)
	}
}

// String returns the canonical TP-Link scale string.
func (s Scale) String() string { return string(s) }

func (s Scale) isValid() bool {
	return s == Scale1x || s == Scale2x || s == Scale4x
}

// PlayRequest is a validated playback start/seek/speed-change command.
type PlayRequest struct {
	Start int64
	End   int64
	Scale Scale
	Gen   uint64
}

// ParsePlayRequest validates start/end Unix timestamps (0 < start < end, span <= 48h)
// and playback scale ("1/1", "2/1", "4/1").
func ParsePlayRequest(start, end int64, rawScale string, gen uint64) (PlayRequest, error) {
	scale, err := ParseScale(rawScale)
	if err != nil {
		return PlayRequest{}, err
	}
	req := PlayRequest{
		Start: start,
		End:   end,
		Scale: scale,
		Gen:   gen,
	}
	if err := req.Validate(); err != nil {
		return PlayRequest{}, err
	}
	return req, nil
}

// Validate verifies all invariants on a PlayRequest.
func (r PlayRequest) Validate() error {
	if !r.Scale.isValid() {
		return fmt.Errorf("%w: %q", ErrInvalidScale, r.Scale)
	}
	if r.Start <= 0 {
		return fmt.Errorf("%w: start timestamp must be > 0", ErrInvalidRange)
	}
	if r.End <= r.Start {
		return fmt.Errorf("%w: end timestamp must be > start timestamp", ErrInvalidRange)
	}
	if r.End-r.Start > maxPlayRangeSeconds {
		return fmt.Errorf("%w: range exceeds 48h", ErrInvalidRange)
	}
	return nil
}

// ParseWallClockExtension extracts the recorded Unix epoch timestamp (seconds)
// from TP-Link's 12-byte RFC 3550 RTP header extension (profile 0x0100) carried
// on keyframe VPS packets.
func ParseWallClockExtension(pkt *rtp.Packet) (uint32, bool) {
	if pkt == nil || !pkt.Extension || pkt.ExtensionProfile != wallClockExtProfile {
		return 0, false
	}
	ext := pkt.GetExtension(0)
	if len(ext) != 12 {
		return 0, false
	}
	if !bytes.Equal(ext[:8], wallClockExtPrefix[:]) {
		return 0, false
	}
	return binary.BigEndian.Uint32(ext[8:12]), true
}

// TSRebaser maintains a monotonic 32-bit wrapping 90 kHz video RTP timestamp
// timeline across mid-session seeks (where the camera resets RTP timestamps to 0)
// and recording gaps. It is single-owner and not concurrency-safe.
type TSRebaser struct {
	initialized   bool
	discontinuity bool
	initialOutTS  uint32
	lastInTS      uint32
	lastOutTS     uint32
}

// NewTSRebaser creates a TSRebaser whose first rebased access unit starts at initialOutTS.
func NewTSRebaser(initialOutTS uint32) *TSRebaser {
	return &TSRebaser{initialOutTS: initialOutTS}
}

// MarkDiscontinuity records an upcoming timeline break (such as a seek or speed change)
// so the next admitted access unit advances by discontinuityStep (50 ms) and re-anchors.
func (r *TSRebaser) MarkDiscontinuity() {
	if r.initialized {
		r.discontinuity = true
	}
}

// Rebase maps an incoming 90 kHz camera RTP timestamp to a continuous outgoing
// 90 kHz RTP timestamp, handling 32-bit wraparound, explicit discontinuities,
// and unexpected camera gaps larger than 5 seconds.
func (r *TSRebaser) Rebase(inTS uint32) uint32 {
	if !r.initialized {
		r.initialized = true
		r.discontinuity = false
		r.lastInTS = inTS
		r.lastOutTS = r.initialOutTS
		return r.lastOutTS
	}

	if r.discontinuity {
		r.discontinuity = false
		r.lastInTS = inTS
		r.lastOutTS += discontinuityStep
		return r.lastOutTS
	}

	delta := inTS - r.lastInTS
	r.lastInTS = inTS
	if delta == 0 {
		return r.lastOutTS
	}
	if delta > maxNormalDelta {
		r.lastOutTS += discontinuityStep
		return r.lastOutTS
	}
	r.lastOutTS += delta
	return r.lastOutTS
}

// ProtocolOptions configures a TP-Link Port 554 MULTITRANS playback connection.
type ProtocolOptions struct {
	User             string
	Password         string
	ClientID         string
	Clock            clock.Clock
	HandshakeTimeout time.Duration
	WriteTimeout     time.Duration
	CommandTimeout   time.Duration
	StopTimeout      time.Duration
}

// EventKind classifies an event demuxed by ProtocolConn.ReadEvent.
type EventKind uint8

const (
	EventRTP EventKind = iota + 1
	EventStreamSequence
	EventStreamStatus
	EventResponse
	EventNotification
)

// Event represents a single interleaved RTP packet or inline RTSP/JSON message
// read from the camera's Port 554 MULTITRANS stream.
type Event struct {
	Kind         EventKind
	Channel      byte
	Payload      []byte
	DataSequence int
	StreamStatus string
	ResponseSeq  int
	StatusCode   int
	ErrorCode    int

	deliverOnce *sync.Once
	deliverFn   func()
}

// Deliver resolves any caller waiting on this EventResponse. It is idempotent
// and safe to call on any Event. Read loops should invoke Deliver after
// completing any synchronous response handling (such as resetting media state
// on a do.play response).
func (e Event) Deliver() {
	if e.deliverOnce != nil && e.deliverFn != nil {
		e.deliverOnce.Do(e.deliverFn)
	}
}

// PendingCommand tracks an in-flight MULTITRANS JSON request correlated by seq.
type PendingCommand struct {
	conn *ProtocolConn
	seq  int
	done chan struct{}
	err  error
}

// Seq returns the JSON sequence number assigned to this command.
func (c *PendingCommand) Seq() int { return c.seq }

// Wait blocks until the command response is delivered by the read loop, the
// connection is aborted/closed, ctx is canceled, or CommandTimeout expires.
func (c *PendingCommand) Wait(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// Fast path if already resolved.
	select {
	case <-c.done:
		return c.err
	default:
	}

	timer := c.conn.clk.NewTimer(c.conn.commandTimeout)
	defer timer.Stop()

	select {
	case <-c.done:
		return c.err
	case <-c.conn.abortCh:
		c.conn.cancelPending(c.seq)
		return net.ErrClosed
	case <-ctx.Done():
		c.conn.cancelPending(c.seq)
		return ctx.Err()
	case <-timer.C():
		c.conn.cancelPending(c.seq)
		return context.DeadlineExceeded
	}
}

// Cancel removes the command from the pending table if it has not yet completed.
func (c *PendingCommand) Cancel() {
	c.conn.cancelPending(c.seq)
}

// ProtocolConn speaks TP-Link's Port 554 MULTITRANS historic playback protocol
// over a net.Conn with a single-owner reader (ReadEvent), serialized writer
// (writeMu), correlated command waiters (pendingMu), and lock-free Abort().
type ProtocolConn struct {
	conn             net.Conn
	br               *bufio.Reader
	bw               *bufio.Writer
	user             string
	password         string
	clientID         string
	clk              clock.Clock
	handshakeTimeout time.Duration
	writeTimeout     time.Duration
	commandTimeout   time.Duration
	stopTimeout      time.Duration

	// Leaf lock 1: guards TCP writes, cseq, sessionID, videoChannel, audioChannel, and stopped.
	// Never held while waiting for a response or reading from conn.
	writeMu      sync.Mutex
	cseq         int
	sessionID    string
	videoChannel byte
	audioChannel byte
	stopped      bool

	// Leaf lock 2: guards JSON command sequence allocation and in-flight response waiters.
	// Never nested with writeMu and never held across network I/O.
	pendingMu sync.Mutex
	nextSeq   int
	pending   map[int]*PendingCommand

	// Lock-free abort/close state.
	aborted       atomic.Bool
	abortCh       chan struct{}
	abortOnce     sync.Once
	closeConnOnce sync.Once
	closeConnErr  error
}

// NewProtocolConn wraps conn in a Port 554 MULTITRANS playback protocol connection.
func NewProtocolConn(conn net.Conn, opts ProtocolOptions) *ProtocolConn {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = defaultHandshakeTimeout
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = defaultWriteTimeout
	}
	if opts.CommandTimeout <= 0 {
		opts.CommandTimeout = defaultCommandTimeout
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = defaultStopTimeout
	}
	clientID := opts.ClientID
	if clientID == "" {
		clientID = newPlaybackClientID()
	}
	return &ProtocolConn{
		conn:             conn,
		br:               bufio.NewReaderSize(conn, 64<<10),
		bw:               bufio.NewWriterSize(conn, 4096),
		user:             opts.User,
		password:         opts.Password,
		clientID:         clientID,
		clk:              opts.Clock,
		handshakeTimeout: opts.HandshakeTimeout,
		writeTimeout:     opts.WriteTimeout,
		commandTimeout:   opts.CommandTimeout,
		stopTimeout:      opts.StopTimeout,
		videoChannel:     0,
		audioChannel:     1,
		nextSeq:          1,
		pending:          make(map[int]*PendingCommand),
		abortCh:          make(chan struct{}),
	}
}

// SessionID returns the params.session_id negotiated during Start.
func (p *ProtocolConn) SessionID() string {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.sessionID
}

// VideoChannel returns the negotiated interleaved RTP channel for video (default 0).
func (p *ProtocolConn) VideoChannel() byte {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.videoChannel
}

// AudioChannel returns the negotiated interleaved RTP channel for audio (default 1).
func (p *ProtocolConn) AudioChannel() byte {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.audioChannel
}

// Start performs the 3-step MULTITRANS playback handshake (CSeq 0/1/2) under
// HandshakeTimeout, ctx cancellation, and lock-free Abort().
func (p *ProtocolConn) Start(ctx context.Context, req PlayRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if p.aborted.Load() {
		return net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}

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
		case <-p.abortCh:
			cancelMu.Lock()
			cancelled = true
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
		if p.aborted.Load() {
			return net.ErrClosed
		}
		if cancelled || ctx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return net.ErrClosed
		}
		return p.conn.SetDeadline(deadline)
	}

	writeAndRead := func(rawReq string) (*protocolResponse, error) {
		if err := armDeadline(); err != nil {
			return nil, err
		}
		if _, err := p.bw.WriteString(rawReq); err != nil {
			return nil, err
		}
		if err := p.bw.Flush(); err != nil {
			return nil, err
		}
		return readProtocolResponse(p.br)
	}

	mapErr := func(stage string, err error) error {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: MULTITRANS %s: %w", ErrProtocol, stage, err)
	}

	// CSeq 0: initial unauthenticated MULTITRANS to obtain Digest challenge.
	req0 := "MULTITRANS " + multitransURI + " RTSP/1.0\r\n" +
		"CSeq: 0\r\n" +
		"Content-Length: 0\r\n" +
		"X-Handshake: unused debug\r\n\r\n"
	resp0, err := writeAndRead(req0)
	if err != nil {
		return mapErr("CSeq 0", err)
	}
	if resp0.StatusCode != 401 {
		return fmt.Errorf("%w: MULTITRANS CSeq 0 expected status 401, got %d %s", ErrProtocol, resp0.StatusCode, resp0.Status)
	}

	ch, err := parseDigestChallenge(resp0.Headers.Values("Www-Authenticate"))
	if err != nil {
		return fmt.Errorf("%w: MULTITRANS CSeq 0: %v", ErrProtocol, err)
	}

	// CSeq 1: MD5 Digest authenticated MULTITRANS; strictly require 200 OK.
	authHdr := digest.Authorize(p.user, p.password, multitransMethod, multitransURI, ch)
	req1 := "MULTITRANS " + multitransURI + " RTSP/1.0\r\n" +
		"CSeq: 1\r\n" +
		"Content-Type: application/json\r\n" +
		"X-Handshake: unused\r\n" +
		"Authorization: " + authHdr + "\r\n" +
		"X-Client-Model: \r\n" +
		"X-Client-UUID: \r\n\r\n"
	resp1, err := writeAndRead(req1)
	if err != nil {
		return mapErr("CSeq 1", err)
	}
	if resp1.StatusCode != 200 {
		return fmt.Errorf("%w: MULTITRANS CSeq 1 rejected with status %d %s", ErrProtocol, resp1.StatusCode, resp1.Status)
	}

	// CSeq 2: start historic playback (playback2).
	pbBody, err := json.Marshal(playback2Request{
		Type: "request",
		Seq:  0,
		Params: playback2RequestParams{
			Method: "get",
			Playback2: playback2Params{
				Channels:         []int{0},
				PrivaryAuth:      []int{0},
				ClientID:         p.clientID,
				Scale:            req.Scale.String(),
				StartTime:        strconv.FormatInt(req.Start, 10),
				EndTime:          strconv.FormatInt(req.End, 10),
				Timestamp:        strconv.FormatInt(p.clk.Now().UnixMicro(), 10),
				EventTypeExclude: eventTypeExclude,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("playback: marshal playback2 request: %w", err)
	}

	req2 := fmt.Sprintf("MULTITRANS %s RTSP/1.0\r\n"+
		"CSeq: 2\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n"+
		"X-Data-Window-Size: %d\r\n\r\n%s",
		multitransURI, len(pbBody), dataWindowSize, pbBody)
	resp2, err := writeAndRead(req2)
	if err != nil {
		return mapErr("CSeq 2", err)
	}
	if resp2.StatusCode != 200 {
		return fmt.Errorf("%w: MULTITRANS CSeq 2 rejected with status %d %s", ErrProtocol, resp2.StatusCode, resp2.Status)
	}
	if len(resp2.Body) == 0 {
		return fmt.Errorf("%w: MULTITRANS CSeq 2 returned empty body", ErrProtocol)
	}

	var parsed playback2Response
	if err := json.Unmarshal(resp2.Body, &parsed); err != nil {
		return fmt.Errorf("%w: MULTITRANS CSeq 2 invalid JSON: %v", ErrProtocol, err)
	}
	if parsed.Params == nil || parsed.Params.ErrorCode == nil {
		return fmt.Errorf("%w: MULTITRANS CSeq 2 missing params.error_code", ErrProtocol)
	}
	if *parsed.Params.ErrorCode != 0 {
		return fmt.Errorf("%w: MULTITRANS CSeq 2 returned error_code %d", ErrProtocol, *parsed.Params.ErrorCode)
	}

	sid := parsed.Params.SessionID
	if err := validateSessionID(sid); err != nil {
		return fmt.Errorf("%w: MULTITRANS CSeq 2: %v", ErrProtocol, err)
	}

	videoCh, audioCh, err := parseInterleavedMapping(parsed.Params.Interleaved)
	if err != nil {
		return fmt.Errorf("%w: MULTITRANS CSeq 2: %v", ErrProtocol, err)
	}

	p.writeMu.Lock()
	p.cseq = 2
	p.sessionID = sid
	p.videoChannel = videoCh
	p.audioChannel = audioCh
	p.writeMu.Unlock()

	// Join watcher before clearing the handshake deadline so they cannot race.
	stopWatcher()
	if p.aborted.Load() {
		return net.ErrClosed
	}
	_ = p.conn.SetDeadline(time.Time{})
	return nil
}

// ReadEvent demuxes the next interleaved '$' RTP frame or inline RTSP/1.0
// response/notification from the TCP stream. Must be called by a single reader
// goroutine after Start succeeds.
func (p *ProtocolConn) ReadEvent(readTimeout time.Duration) (Event, error) {
	if p.aborted.Load() {
		return Event{}, net.ErrClosed
	}
	if readTimeout > 0 {
		if err := p.conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			if p.aborted.Load() {
				return Event{}, net.ErrClosed
			}
			p.failAllPending(err)
			return Event{}, err
		}
	} else {
		if err := p.conn.SetReadDeadline(time.Time{}); err != nil {
			if p.aborted.Load() {
				return Event{}, net.ErrClosed
			}
			p.failAllPending(err)
			return Event{}, err
		}
	}

	peek, err := p.br.Peek(1)
	if err != nil {
		if p.aborted.Load() {
			err = net.ErrClosed
		}
		p.failAllPending(err)
		return Event{}, err
	}

	switch peek[0] {
	case '$':
		var hdr [4]byte
		if _, err := io.ReadFull(p.br, hdr[:]); err != nil {
			if p.aborted.Load() {
				err = net.ErrClosed
			}
			p.failAllPending(err)
			return Event{}, err
		}
		length := int(binary.BigEndian.Uint16(hdr[2:4]))
		if length == 0 || length > maxInterleavedPayload {
			protoErr := fmt.Errorf("%w: invalid interleaved RTP frame length %d", ErrProtocol, length)
			p.failAllPending(protoErr)
			return Event{}, protoErr
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(p.br, payload); err != nil {
			if p.aborted.Load() {
				err = net.ErrClosed
			}
			p.failAllPending(err)
			return Event{}, err
		}
		return Event{
			Kind:    EventRTP,
			Channel: hdr[1],
			Payload: payload,
		}, nil

	case 'R':
		resp, err := readProtocolResponse(p.br)
		if err != nil {
			if p.aborted.Load() {
				err = net.ErrClosed
			} else {
				err = fmt.Errorf("%w: inline RTSP message: %w", ErrProtocol, err)
			}
			p.failAllPending(err)
			return Event{}, err
		}
		ev, err := p.parseInlineResponse(resp)
		if err != nil {
			p.failAllPending(err)
			return Event{}, err
		}
		return ev, nil

	default:
		protoErr := fmt.Errorf("%w: unexpected framing byte 0x%02x", ErrProtocol, peek[0])
		p.failAllPending(protoErr)
		return Event{}, protoErr
	}
}

func (p *ProtocolConn) parseInlineResponse(resp *protocolResponse) (Event, error) {
	if len(resp.Body) == 0 {
		if resp.StatusCode != 200 {
			return Event{}, fmt.Errorf("%w: unexpected inline RTSP status %d %s", ErrProtocol, resp.StatusCode, resp.Status)
		}
		if seqHdr := strings.TrimSpace(resp.Headers.Get("X-Data-Sequence")); seqHdr != "" {
			seq, err := strconv.Atoi(seqHdr)
			if err != nil || seq < 0 {
				return Event{}, fmt.Errorf("%w: invalid X-Data-Sequence header %q", ErrProtocol, seqHdr)
			}
			return Event{
				Kind:         EventStreamSequence,
				DataSequence: seq,
				StatusCode:   resp.StatusCode,
			}, nil
		}
		return Event{
			Kind:       EventNotification,
			StatusCode: resp.StatusCode,
		}, nil
	}

	var msg inlineJSONMessage
	if err := json.Unmarshal(resp.Body, &msg); err != nil {
		return Event{}, fmt.Errorf("%w: invalid inline JSON body: %v", ErrProtocol, err)
	}

	switch msg.Type {
	case "response":
		if msg.Seq == nil {
			return Event{}, fmt.Errorf("%w: inline response missing seq", ErrProtocol)
		}
		if msg.Params == nil || msg.Params.ErrorCode == nil {
			return Event{}, fmt.Errorf("%w: inline response seq %d missing params.error_code", ErrProtocol, *msg.Seq)
		}
		seq := *msg.Seq
		errCode := *msg.Params.ErrorCode
		statusCode := resp.StatusCode

		var resultErr error
		if statusCode != 200 || errCode != 0 {
			resultErr = fmt.Errorf("%w: command seq %d rejected (status=%d, error_code=%d)", ErrProtocol, seq, statusCode, errCode)
		}

		once := &sync.Once{}
		return Event{
			Kind:        EventResponse,
			ResponseSeq: seq,
			StatusCode:  statusCode,
			ErrorCode:   errCode,
			deliverOnce: once,
			deliverFn: func() {
				p.deliverPending(seq, resultErr)
			},
		}, nil

	case "notification":
		if msg.Params == nil {
			return Event{Kind: EventNotification, StatusCode: resp.StatusCode}, nil
		}
		switch msg.Params.EventType {
		case "stream_sequence":
			var seq int
			if msg.Params.Sequence != nil {
				seq = *msg.Params.Sequence
			} else if seqHdr := strings.TrimSpace(resp.Headers.Get("X-Data-Sequence")); seqHdr != "" {
				v, err := strconv.Atoi(seqHdr)
				if err != nil {
					return Event{}, fmt.Errorf("%w: invalid X-Data-Sequence header %q", ErrProtocol, seqHdr)
				}
				seq = v
			} else {
				return Event{}, fmt.Errorf("%w: stream_sequence notification missing sequence", ErrProtocol)
			}
			if seq < 0 {
				return Event{}, fmt.Errorf("%w: negative stream_sequence %d", ErrProtocol, seq)
			}
			return Event{
				Kind:         EventStreamSequence,
				DataSequence: seq,
				StatusCode:   resp.StatusCode,
			}, nil

		case "stream_status":
			return Event{
				Kind:         EventStreamStatus,
				StreamStatus: msg.Params.Status,
				StatusCode:   resp.StatusCode,
			}, nil

		default:
			return Event{Kind: EventNotification, StatusCode: resp.StatusCode}, nil
		}

	default:
		if msg.Type == "" {
			return Event{}, fmt.Errorf("%w: inline JSON message missing type", ErrProtocol)
		}
		if resp.StatusCode != 200 {
			return Event{}, fmt.Errorf("%w: unexpected inline RTSP status %d %s", ErrProtocol, resp.StatusCode, resp.Status)
		}
		return Event{Kind: EventNotification, StatusCode: resp.StatusCode}, nil
	}
}

// SendDataReceived sends a fire-and-forget X-Data-Received acknowledgment for
// seq > 0 without awaiting an RTSP reply. For seq <= 0 (including the initial
// keyframe sequence: 0), it is a no-op matching the official TP-Link client.
func (p *ProtocolConn) SendDataReceived(seq int) error {
	if seq <= 0 {
		return nil
	}
	if p.aborted.Load() {
		return net.ErrClosed
	}

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	if p.stopped || p.aborted.Load() {
		return net.ErrClosed
	}
	if p.sessionID == "" {
		return fmt.Errorf("%w: session not started", ErrProtocol)
	}

	p.cseq++
	req := fmt.Sprintf("MULTITRANS %s RTSP/1.0\r\n"+
		"CSeq: %d\r\n"+
		"X-Session-Id: %s\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n"+
		"X-Data-Received: %d\r\n\r\n%s",
		multitransURI, p.cseq, p.sessionID, len(streamSequenceAckBody), seq, streamSequenceAckBody)

	if err := p.conn.SetWriteDeadline(time.Now().Add(p.writeTimeout)); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		return fmt.Errorf("playback: set write deadline for X-Data-Received: %w", err)
	}
	if _, err := p.bw.WriteString(req); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		return fmt.Errorf("playback: write X-Data-Received: %w", err)
	}
	if err := p.bw.Flush(); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		return fmt.Errorf("playback: flush X-Data-Received: %w", err)
	}
	return nil
}

// BeginPlay allocates a command sequence number, registers its pending waiter,
// optionally invokes beforeSend(seq) before writing to TCP (so callers can arm
// pre-seek RTP suppression synchronously), and writes the mid-session do.play
// request. Callers wait for the camera response via PendingCommand.Wait(ctx).
func (p *ProtocolConn) BeginPlay(req PlayRequest, beforeSend func(seq int)) (*PendingCommand, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if p.aborted.Load() {
		return nil, net.ErrClosed
	}

	cmd := p.registerPending()
	if beforeSend != nil {
		beforeSend(cmd.seq)
	}

	bodyBytes, err := json.Marshal(doPlayRequest{
		Type: "request",
		Seq:  cmd.seq,
		Params: doPlayRequestParams{
			Method: "do",
			Play: doPlayParams{
				StartTime: strconv.FormatInt(req.Start, 10),
				EndTime:   strconv.FormatInt(req.End, 10),
				Scale:     req.Scale.String(),
				Timestamp: strconv.FormatInt(p.clk.Now().UnixMicro(), 10),
			},
		},
	})
	if err != nil {
		p.cancelPending(cmd.seq)
		return nil, fmt.Errorf("playback: marshal do.play request: %w", err)
	}

	if err := p.writeSessionRequest(bodyBytes, p.writeTimeout); err != nil {
		p.cancelPending(cmd.seq)
		return nil, err
	}
	return cmd, nil
}

// SendPlay sends a mid-session do.play request and waits for the correlated
// camera response delivered by the read loop.
func (p *ProtocolConn) SendPlay(ctx context.Context, req PlayRequest) error {
	cmd, err := p.BeginPlay(req, nil)
	if err != nil {
		return err
	}
	return cmd.Wait(ctx)
}

func (p *ProtocolConn) writeSessionRequest(body []byte, timeout time.Duration) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	if p.stopped || p.aborted.Load() {
		return net.ErrClosed
	}
	if p.sessionID == "" {
		return fmt.Errorf("%w: session not started", ErrProtocol)
	}

	p.cseq++
	rawReq := fmt.Sprintf("MULTITRANS %s RTSP/1.0\r\n"+
		"CSeq: %d\r\n"+
		"X-Session-Id: %s\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n\r\n%s",
		multitransURI, p.cseq, p.sessionID, len(body), body)

	if err := p.conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		return fmt.Errorf("playback: set write deadline: %w", err)
	}
	if _, err := p.bw.WriteString(rawReq); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		return fmt.Errorf("playback: write request: %w", err)
	}
	if err := p.bw.Flush(); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		return fmt.Errorf("playback: flush request: %w", err)
	}
	return nil
}

// StopAndClose sends do.stop and TEARDOWN under a bounded StopTimeout (and ctx
// cancellation) without touching the single-owner bufio.Reader, then closes the
// underlying TCP connection and wakes any pending waiters. Idempotent.
func (p *ProtocolConn) StopAndClose(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// Allocate seq before acquiring writeMu to keep pendingMu and writeMu disjoint.
	stopSeq := p.allocSeq()

	p.writeMu.Lock()
	defer p.writeMu.Unlock()

	if p.stopped {
		return nil
	}
	p.stopped = true

	defer func() {
		p.signalAbort()
		_ = p.closeConn()
	}()

	if p.aborted.Load() {
		return net.ErrClosed
	}
	if p.sessionID == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	deadline := time.Now().Add(p.stopTimeout)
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
			_ = p.conn.SetWriteDeadline(time.Now())
			cancelMu.Unlock()
		case <-p.abortCh:
			cancelMu.Lock()
			cancelled = true
			cancelMu.Unlock()
		case <-watchDone:
		}
	}()
	defer func() {
		close(watchDone)
		<-watcherExited
	}()

	cancelMu.Lock()
	if p.aborted.Load() {
		cancelMu.Unlock()
		return net.ErrClosed
	}
	if cancelled || ctx.Err() != nil {
		cancelMu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return net.ErrClosed
	}
	deadlineErr := p.conn.SetWriteDeadline(deadline)
	cancelMu.Unlock()
	if deadlineErr != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		return deadlineErr
	}

	stopBody := fmt.Sprintf(`{"type":"request","seq":%d,"params":{"method":"do","stop":"null"}}`, stopSeq)
	p.cseq++
	stopReq := fmt.Sprintf("MULTITRANS %s RTSP/1.0\r\n"+
		"CSeq: %d\r\n"+
		"X-Session-Id: %s\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: %d\r\n\r\n%s",
		multitransURI, p.cseq, p.sessionID, len(stopBody), stopBody)

	if _, err := p.bw.WriteString(stopReq); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("playback: write do.stop: %w", err)
	}
	if err := p.bw.Flush(); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("playback: flush do.stop: %w", err)
	}

	p.cseq++
	teardownReq := fmt.Sprintf("TEARDOWN %s RTSP/1.0\r\nCSeq: %d\r\n\r\n", multitransURI, p.cseq)
	if _, err := p.bw.WriteString(teardownReq); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("playback: write TEARDOWN: %w", err)
	}
	if err := p.bw.Flush(); err != nil {
		if p.aborted.Load() {
			return net.ErrClosed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("playback: flush TEARDOWN: %w", err)
	}
	return nil
}

// Abort immediately cancels all pending command waiters, expires connection
// deadlines, and closes the underlying TCP connection without acquiring any
// mutex. Abort is idempotent and safe to invoke concurrently with any call.
func (p *ProtocolConn) Abort() error {
	p.aborted.Store(true)
	p.signalAbort()
	_ = p.conn.SetDeadline(time.Now())
	return p.closeConn()
}

func (p *ProtocolConn) signalAbort() {
	p.abortOnce.Do(func() {
		close(p.abortCh)
	})
}

func (p *ProtocolConn) closeConn() error {
	p.closeConnOnce.Do(func() {
		p.closeConnErr = p.conn.Close()
	})
	return p.closeConnErr
}

func (p *ProtocolConn) allocSeq() int {
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	seq := p.nextSeq
	p.nextSeq++
	return seq
}

func (p *ProtocolConn) registerPending() *PendingCommand {
	p.pendingMu.Lock()
	defer p.pendingMu.Unlock()
	seq := p.nextSeq
	p.nextSeq++
	cmd := &PendingCommand{
		conn: p,
		seq:  seq,
		done: make(chan struct{}),
	}
	p.pending[seq] = cmd
	return cmd
}

func (p *ProtocolConn) cancelPending(seq int) {
	p.pendingMu.Lock()
	delete(p.pending, seq)
	p.pendingMu.Unlock()
}

func (p *ProtocolConn) deliverPending(seq int, err error) {
	p.pendingMu.Lock()
	cmd, ok := p.pending[seq]
	if ok {
		delete(p.pending, seq)
	}
	p.pendingMu.Unlock()

	if ok {
		cmd.err = err
		close(cmd.done)
	}
}

func (p *ProtocolConn) failAllPending(err error) {
	p.pendingMu.Lock()
	if len(p.pending) == 0 {
		p.pendingMu.Unlock()
		return
	}
	cmds := make([]*PendingCommand, 0, len(p.pending))
	for seq, cmd := range p.pending {
		cmds = append(cmds, cmd)
		delete(p.pending, seq)
	}
	p.pendingMu.Unlock()

	for _, cmd := range cmds {
		cmd.err = err
		close(cmd.done)
	}
}

// Wire parsing and validation helpers.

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
	clVals := headers.Values("Content-Length")
	if len(clVals) > 1 {
		return nil, errors.New("duplicate Content-Length header")
	}
	if len(clVals) == 1 {
		clStr := strings.TrimSpace(clVals[0])
		if clStr != "" {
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

func validateSessionID(sid string) error {
	if strings.TrimSpace(sid) == "" {
		return errors.New("missing or empty params.session_id")
	}
	for i := 0; i < len(sid); i++ {
		if sid[i] < 0x20 || sid[i] == 0x7f {
			return errors.New("params.session_id contains control characters")
		}
	}
	return nil
}

func parseInterleavedMapping(entries []interleavedEntry) (videoCh, audioCh byte, err error) {
	if len(entries) == 0 {
		return 0, 1, nil
	}
	for _, e := range entries {
		if e.Channel != 0 {
			continue
		}
		if e.InterleavedID != "0-1" {
			return 0, 0, fmt.Errorf("unsupported interleaved_id %q for channel 0 (expected \"0-1\")", e.InterleavedID)
		}
		return 0, 1, nil
	}
	return 0, 0, errors.New("params.interleaved missing channel 0 mapping")
}

func newPlaybackClientID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// Wire JSON structs for MULTITRANS playback commands and notifications.

type playback2Request struct {
	Type   string                 `json:"type"`
	Seq    int                    `json:"seq"`
	Params playback2RequestParams `json:"params"`
}

type playback2RequestParams struct {
	Method    string          `json:"method"`
	Playback2 playback2Params `json:"playback2"`
}

type playback2Params struct {
	Channels         []int  `json:"channels"`
	PrivaryAuth      []int  `json:"privary_auth"`
	ClientID         string `json:"client_id"`
	Scale            string `json:"scale"`
	StartTime        string `json:"start_time"`
	EndTime          string `json:"end_time"`
	Timestamp        string `json:"timestamp"`
	EventTypeExclude []int  `json:"event_type_exclude"`
}

type interleavedEntry struct {
	Channel       int    `json:"channel"`
	InterleavedID string `json:"interleaved_id"`
}

type playback2Response struct {
	Type   string `json:"type"`
	Seq    *int   `json:"seq"`
	Params *struct {
		ErrorCode   *int               `json:"error_code"`
		SessionID   string             `json:"session_id"`
		Interleaved []interleavedEntry `json:"interleaved"`
	} `json:"params"`
}

type doPlayRequest struct {
	Type   string              `json:"type"`
	Seq    int                 `json:"seq"`
	Params doPlayRequestParams `json:"params"`
}

type doPlayRequestParams struct {
	Method string       `json:"method"`
	Play   doPlayParams `json:"play"`
}

type doPlayParams struct {
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Scale     string `json:"scale"`
	Timestamp string `json:"timestamp"`
}

type inlineJSONMessage struct {
	Type   string `json:"type"`
	Seq    *int   `json:"seq"`
	Params *struct {
		EventType string `json:"event_type"`
		Sequence  *int   `json:"sequence"`
		Status    string `json:"status"`
		ErrorCode *int   `json:"error_code"`
	} `json:"params"`
}
