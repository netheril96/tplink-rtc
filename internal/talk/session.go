package talk

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
)

const (
	defaultTalkPort     = 554
	defaultDialTimeout  = 5 * time.Second
	minJitterBufferSize = 2400 // 150 ms at 16 kHz μ-law
)

// DialFunc dials a TCP connection for MULTITRANS transport (injectable for tests).
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Config configures a TP-Link MULTITRANS two-way audio talk session.
type Config struct {
	Host             string
	Port             int
	User             string
	Password         string
	SampleRate       config.SampleRate
	DialTimeout      time.Duration
	HandshakeTimeout time.Duration
	WriteTimeout     time.Duration
	StopTimeout      time.Duration
	SSRC             uint32
	InitialSeq       uint16
	InitialTS        uint32
	DeterministicRTP bool
	Clock            clock.Clock
	DialContext      DialFunc
	DecoderFactory   func() (OpusDecoder, error)
}

// Session manages an active TP-Link MULTITRANS backchannel session: decoding
// incoming Opus RTP payloads to 16 kHz mono PCM, encoding to G.711 μ-law into a
// bounded oldest-drop jitter buffer, and pacing fixed-size RTP PT 102 frames to
// the camera.
type Session struct {
	proto       *ProtocolConn
	sampleRate  config.SampleRate
	chunkSize   int
	stopTimeout time.Duration
	clk         clock.Clock
	initialTS   uint32

	decodeMu    sync.Mutex
	decoder     OpusDecoder
	pcmScratch  []int16
	ulawScratch []byte

	ringMu sync.Mutex
	ring   *ulawRing

	stopOnce sync.Once
	stopCh   chan struct{}
	done     chan struct{}

	// Optional test-only hook invoked at the end of each paceLoop tick.
	onTickDone atomic.Pointer[func()]

	errMu    sync.Mutex
	runErr   error
	closeErr error
}

// Start dials the camera, completes the MULTITRANS handshake synchronously, and
// launches the paced sender goroutine. If dialing, decoder setup, or handshake
// fails, no background goroutines are left running and TCP is closed.
func Start(ctx context.Context, cfg Config) (*Session, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, errors.New("talk: host is required")
	}
	if cfg.Port == 0 {
		cfg.Port = defaultTalkPort
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("talk: invalid port %d", cfg.Port)
	}
	sr := cfg.SampleRate
	if sr == 0 {
		sr = config.DefaultTalkSampleRate
	}
	validatedSR, err := config.ParseSampleRate(int(sr))
	if err != nil {
		return nil, fmt.Errorf("talk: %w", err)
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	if cfg.DialContext == nil {
		d := &net.Dialer{}
		cfg.DialContext = d.DialContext
	}
	if cfg.DecoderFactory == nil {
		cfg.DecoderFactory = NewLibOpus16kMonoDecoder
	}

	decoder, err := cfg.DecoderFactory()
	if err != nil {
		return nil, fmt.Errorf("talk: init opus decoder: %w", err)
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	dialCtx, dialCancel := context.WithTimeout(ctx, cfg.DialTimeout)
	conn, err := cfg.DialContext(dialCtx, "tcp", addr)
	dialCancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("talk: dial %s: %w", addr, err)
	}

	proto := NewProtocolConn(conn, ProtocolOptions{
		User:             cfg.User,
		Password:         cfg.Password,
		SSRC:             cfg.SSRC,
		InitialSeq:       cfg.InitialSeq,
		DeterministicSeq: cfg.DeterministicRTP,
		HandshakeTimeout: cfg.HandshakeTimeout,
		WriteTimeout:     cfg.WriteTimeout,
		StopTimeout:      cfg.StopTimeout,
	})

	if err := proto.Start(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}

	chunkSize := validatedSR.ChunkSize()
	ringCap := max(3*chunkSize, minJitterBufferSize)
	initialTS := cfg.InitialTS
	if !cfg.DeterministicRTP {
		initialTS = cryptoRandUint32()
	}

	stopTimeout := cfg.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = defaultStopTimeout
	}

	s := &Session{
		proto:       proto,
		sampleRate:  validatedSR,
		chunkSize:   chunkSize,
		stopTimeout: stopTimeout,
		clk:         cfg.Clock,
		initialTS:   initialTS,
		decoder:     decoder,
		pcmScratch:  make([]int16, MaxOpus16kFrameSamples),
		ulawScratch: make([]byte, 0, MaxOpus16kFrameSamples),
		ring:        newULawRing(ringCap),
		stopCh:      make(chan struct{}),
		done:        make(chan struct{}),
	}

	go s.paceLoop()
	return s, nil
}

// WriteOpus decodes a single Opus RTP payload into 16 kHz mono PCM, encodes it
// to G.711 μ-law, and pushes it into the bounded jitter buffer (dropping oldest
// bytes on overflow). Zero-length payloads are ignored without invoking Decode.
func (s *Session) WriteOpus(payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	select {
	case <-s.done:
		if err := s.Err(); err != nil {
			return err
		}
		return net.ErrClosed
	default:
	}

	// Lock ordering: decodeMu -> ringMu (paceLoop only acquires ringMu).
	s.decodeMu.Lock()
	defer s.decodeMu.Unlock()

	n, err := s.decoder.Decode(payload, s.pcmScratch)
	if err != nil {
		return fmt.Errorf("talk: opus decode: %w", err)
	}
	if n <= 0 {
		return nil
	}
	if n > len(s.pcmScratch) {
		return fmt.Errorf("talk: opus decoder returned %d samples exceeding scratch buffer %d", n, len(s.pcmScratch))
	}

	ulaw := audio.AppendEncodeULaw(s.ulawScratch[:0], s.pcmScratch[:n])
	s.ulawScratch = ulaw

	s.ringMu.Lock()
	s.ring.WriteDropOldest(ulaw)
	s.ringMu.Unlock()
	return nil
}

// Done is closed once the pacing goroutine has exited and MULTITRANS Stop + TCP
// close have completed.
func (s *Session) Done() <-chan struct{} {
	return s.done
}

// Err returns any fatal transport error that terminated the session, or nil if
// the session is still running or was closed cleanly.
func (s *Session) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.runErr
}

// Close stops the pacing goroutine, waits for MULTITRANS Stop + TEARDOWN + TCP
// close to finish (strictly bounded by StopTimeout; falls back to ProtocolConn.Abort
// if paceLoop is stalled in a blocked write), and returns any stop error. Close
// is idempotent and safe for concurrent calls.
func (s *Session) Close() error {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})

	select {
	case <-s.done:
	default:
		timer := time.NewTimer(s.stopTimeout)
		defer timer.Stop()
		select {
		case <-s.done:
		case <-timer.C:
			_ = s.proto.Abort()
			<-s.done
		}
	}

	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.closeErr
}

func (s *Session) setOnTickDone(fn func()) {
	if fn == nil {
		s.onTickDone.Store(nil)
		return
	}
	s.onTickDone.Store(&fn)
}

func (s *Session) paceLoop() {
	defer close(s.done)

	ticker := s.clk.NewTicker(s.sampleRate.TickInterval())
	defer ticker.Stop()

	chunk := make([]byte, s.chunkSize)
	partialWaited := false
	ts := s.initialTS

	for {
		// Prioritize shutdown over a concurrently ready tick.
		select {
		case <-s.stopCh:
			s.setCloseErr(s.proto.Stop())
			return
		default:
		}

		select {
		case <-s.stopCh:
			s.setCloseErr(s.proto.Stop())
			return
		case <-ticker.C():
			s.ringMu.Lock()
			avail := s.ring.Len()
			var sendNow bool
			switch {
			case avail >= s.chunkSize:
				s.ring.Pop(chunk)
				partialWaited = false
				sendNow = true
			case avail > 0:
				if !partialWaited {
					partialWaited = true
				} else {
					n := s.ring.Pop(chunk[:avail])
					for i := n; i < s.chunkSize; i++ {
						chunk[i] = audio.ULawSilence
					}
					partialWaited = false
					sendNow = true
				}
			default:
				partialWaited = false
			}
			s.ringMu.Unlock()

			if sendNow {
				if err := s.proto.SendULawPacket(chunk, ts); err != nil {
					s.setRunErr(err)
					_ = s.proto.Abort()
					return
				}
			}
			ts += uint32(s.chunkSize)
			if fn := s.onTickDone.Load(); fn != nil {
				(*fn)()
			}
		}
	}
}

func (s *Session) setRunErr(err error) {
	s.errMu.Lock()
	if s.runErr == nil {
		s.runErr = err
	}
	s.errMu.Unlock()
}

func (s *Session) setCloseErr(err error) {
	s.errMu.Lock()
	if s.closeErr == nil {
		s.closeErr = err
	}
	s.errMu.Unlock()
}

// ulawRing is a fixed-capacity circular byte buffer that drops the oldest bytes
// on overflow to keep voice latency tightly bounded.
type ulawRing struct {
	buf  []byte
	head int
	size int
}

func newULawRing(capacity int) *ulawRing {
	return &ulawRing{buf: make([]byte, capacity)}
}

func (r *ulawRing) Len() int {
	return r.size
}

func (r *ulawRing) WriteDropOldest(data []byte) {
	if len(data) == 0 {
		return
	}
	capacity := len(r.buf)
	if len(data) >= capacity {
		copy(r.buf, data[len(data)-capacity:])
		r.head = 0
		r.size = capacity
		return
	}
	if overflow := r.size + len(data) - capacity; overflow > 0 {
		r.head = (r.head + overflow) % capacity
		r.size -= overflow
	}
	tail := (r.head + r.size) % capacity
	first := min(len(data), capacity-tail)
	copy(r.buf[tail:], data[:first])
	if first < len(data) {
		copy(r.buf[0:], data[first:])
	}
	r.size += len(data)
}

func (r *ulawRing) Pop(dst []byte) int {
	n := min(len(dst), r.size)
	if n == 0 {
		return 0
	}
	capacity := len(r.buf)
	first := min(n, capacity-r.head)
	copy(dst, r.buf[r.head:r.head+first])
	if first < n {
		copy(dst[first:], r.buf[:n-first])
	}
	r.head = (r.head + n) % capacity
	r.size -= n
	return n
}
