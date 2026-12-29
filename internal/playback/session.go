package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/h265"
	"github.com/pion/rtp"
)

const (
	// DefaultMaxSessionsPerCamera is the default maximum number of concurrent
	// active Port 554 playback connections allowed per camera.
	DefaultMaxSessionsPerCamera = 2
	// DefaultReadStallTimeout is the default read deadline on an active Port 554
	// playback stream before treating the camera as stalled.
	DefaultReadStallTimeout = 15 * time.Second

	defaultDialTimeout      = 5 * time.Second
	defaultVideoPayloadType = uint8(100)
	maxNotifyQueue          = 64
	redactedPlaceholder     = "[REDACTED]"
)

var (
	// ErrCameraNotFound indicates the requested camera is not configured in the manager.
	ErrCameraNotFound = errors.New("playback: camera not found")
	// ErrTooManySessions indicates the per-camera concurrent playback limit has been reached.
	ErrTooManySessions = errors.New("playback: too many concurrent sessions for camera")
	// ErrSessionClosed indicates the playback session has already been closed.
	ErrSessionClosed = errors.New("playback: session closed")
	// ErrManagerClosed indicates the playback manager has been shut down.
	ErrManagerClosed = errors.New("playback: manager closed")
)

// State represents the canonical lifecycle state of a historic playback session.
type State string

const (
	StateIdle     State = "idle"
	StatePlaying  State = "playing"
	StatePaused   State = "paused"
	StateFinished State = "finished"
	StateError    State = "error"
)

// StateUpdate is an asynchronously delivered playback lifecycle or wall-clock
// progress notification tagged with the client's command generation (Gen).
type StateUpdate struct {
	State State  `json:"state"`
	Time  int64  `json:"time,omitempty"`
	Scale Scale  `json:"scale,omitempty"`
	Gen   uint64 `json:"gen,omitempty"`
	Error string `json:"error,omitempty"`
}

// MediaSink receives rebased H.265 video and Opus audio RTP packets.
// *rtc.Peer implements MediaSink directly.
type MediaSink interface {
	WriteVideoRTP(pkt *rtp.Packet) error
	WriteAudioRTP(pkt *rtp.Packet) error
}

// RawMediaSink receives rebased H.265 access units, raw 16 kHz μ-law audio
// chunks, and stream discontinuity signals for server-side recording.
// recorder.Session implements RawMediaSink directly.
//
// Implementations MUST be non-blocking so recording backpressure never stalls
// playback delivery.
type RawMediaSink interface {
	PushVideo(au h265.AccessUnit)
	PushAudio(ulaw16k []byte)
	MarkDiscontinuity()
}

// SessionCallbacks receives serialized, lock-free playback state notifications.
type SessionCallbacks struct {
	OnStateChange func(StateUpdate)
}

// Session controls one historic recording playback stream for a single viewer.
type Session interface {
	Play(ctx context.Context, req PlayRequest) error
	Pause(ctx context.Context, gen uint64) error
	SetRawMediaSink(sink RawMediaSink)
	CurrentPlaybackInfo() (State, Scale, int64)
	Close() error
}

// Service manages historic recording playback sessions across configured cameras.
type Service interface {
	Open(cam config.CameraName, sink MediaSink, cb SessionCallbacks) (Session, error)
	Close() error
}

// ManagerOption customizes a Manager constructed with NewManager.
type ManagerOption func(*managerOptions)

type managerOptions struct {
	clk                clock.Clock
	dial               func(ctx context.Context, network, addr string) (net.Conn, error)
	opusEncoderFactory func() (audio.OpusEncoder, error)
	maxSessionsPerCam  int
	readStallTimeout   time.Duration
	handshakeTimeout   time.Duration
	writeTimeout       time.Duration
	commandTimeout     time.Duration
	stopTimeout        time.Duration
}

// WithClock overrides the clock used for protocol timestamps and command timers.
func WithClock(clk clock.Clock) ManagerOption {
	return func(o *managerOptions) {
		if clk != nil {
			o.clk = clk
		}
	}
}

// WithDialer overrides the TCP dialer used to connect to camera Port 554.
func WithDialer(fn func(ctx context.Context, network, addr string) (net.Conn, error)) ManagerOption {
	return func(o *managerOptions) {
		if fn != nil {
			o.dial = fn
		}
	}
}

// WithOpusEncoderFactory overrides the default libopus 16 kHz mono encoder constructor.
func WithOpusEncoderFactory(fn func() (audio.OpusEncoder, error)) ManagerOption {
	return func(o *managerOptions) {
		if fn != nil {
			o.opusEncoderFactory = fn
		}
	}
}

// WithMaxSessionsPerCamera overrides the per-camera active Port 554 session cap (default 2).
// Non-positive values are ignored.
func WithMaxSessionsPerCamera(n int) ManagerOption {
	return func(o *managerOptions) {
		if n > 0 {
			o.maxSessionsPerCam = n
		}
	}
}

// WithReadStallTimeout overrides the active playback read stall timeout (default 15s).
// Non-positive values are ignored.
func WithReadStallTimeout(d time.Duration) ManagerOption {
	return func(o *managerOptions) {
		if d > 0 {
			o.readStallTimeout = d
		}
	}
}

// WithProtocolOptions overrides positive timeout values passed to ProtocolConn.
func WithProtocolOptions(opts ProtocolOptions) ManagerOption {
	return func(o *managerOptions) {
		if opts.HandshakeTimeout > 0 {
			o.handshakeTimeout = opts.HandshakeTimeout
		}
		if opts.WriteTimeout > 0 {
			o.writeTimeout = opts.WriteTimeout
		}
		if opts.CommandTimeout > 0 {
			o.commandTimeout = opts.CommandTimeout
		}
		if opts.StopTimeout > 0 {
			o.stopTimeout = opts.StopTimeout
		}
	}
}

// Manager implements Service with per-camera concurrency slot caps, single-release
// slot ownership, and deterministic ordered teardown.
type Manager struct {
	cameras            map[config.CameraName]config.CameraConfig
	clk                clock.Clock
	dial               func(ctx context.Context, network, addr string) (net.Conn, error)
	opusEncoderFactory func() (audio.OpusEncoder, error)
	maxSessionsPerCam  int
	readStallTimeout   time.Duration
	handshakeTimeout   time.Duration
	writeTimeout       time.Duration
	commandTimeout     time.Duration
	stopTimeout        time.Duration

	// slotsMu is a leaf mutex protecting closed, activeSlots, and openSessions.
	// Never held across network I/O, callbacks, or session.opMu.
	slotsMu      sync.Mutex
	closed       bool
	activeSlots  map[config.CameraName]int
	openSessions map[*session]struct{}

	notifyWG  sync.WaitGroup
	closeOnce sync.Once
}

var _ Service = (*Manager)(nil)

// NewManager constructs a playback Manager by snapshotting cameras. No camera
// connections are opened during construction.
func NewManager(cameras map[config.CameraName]config.CameraConfig, opts ...ManagerOption) *Manager {
	dialer := &net.Dialer{Timeout: defaultDialTimeout}
	o := managerOptions{
		clk:                clock.Real(),
		dial:               dialer.DialContext,
		opusEncoderFactory: audio.NewLibOpus16kMonoEncoder,
		maxSessionsPerCam:  DefaultMaxSessionsPerCamera,
		readStallTimeout:   DefaultReadStallTimeout,
		handshakeTimeout:   defaultHandshakeTimeout,
		writeTimeout:       defaultWriteTimeout,
		commandTimeout:     defaultCommandTimeout,
		stopTimeout:        defaultStopTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	cams := make(map[config.CameraName]config.CameraConfig, len(cameras))
	for name, cfg := range cameras {
		cams[name] = cfg
	}

	return &Manager{
		cameras:            cams,
		clk:                o.clk,
		dial:               o.dial,
		opusEncoderFactory: o.opusEncoderFactory,
		maxSessionsPerCam:  o.maxSessionsPerCam,
		readStallTimeout:   o.readStallTimeout,
		handshakeTimeout:   o.handshakeTimeout,
		writeTimeout:       o.writeTimeout,
		commandTimeout:     o.commandTimeout,
		stopTimeout:        o.stopTimeout,
		activeSlots:        make(map[config.CameraName]int, len(cams)),
		openSessions:       make(map[*session]struct{}),
	}
}

// Open creates a new idle playback Session bound to cam and sink. No Port 554
// connection or concurrency slot is acquired until Session.Play is called.
func (m *Manager) Open(cam config.CameraName, sink MediaSink, cb SessionCallbacks) (Session, error) {
	if sink == nil {
		return nil, errors.New("playback: media sink is required")
	}
	camCfg, ok := m.cameras[cam]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrCameraNotFound, cam)
	}

	m.slotsMu.Lock()
	closed := m.closed
	m.slotsMu.Unlock()
	if closed {
		return nil, ErrManagerClosed
	}

	media, err := newMediaPipeline(m.opusEncoderFactory)
	if err != nil {
		return nil, err
	}

	m.slotsMu.Lock()
	if m.closed {
		m.slotsMu.Unlock()
		return nil, ErrManagerClosed
	}
	s := newSession(m, cam, camCfg, sink, cb, media)
	m.openSessions[s] = struct{}{}
	if s.onStateChange != nil {
		m.notifyWG.Add(1)
		go func() {
			defer m.notifyWG.Done()
			s.runNotify()
		}()
	}
	m.slotsMu.Unlock()

	return s, nil
}

// Close deterministically closes all open playback sessions, waits for their
// read loops and notification workers to exit, and rejects future Open calls
// with ErrManagerClosed. Idempotent.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		m.slotsMu.Lock()
		m.closed = true
		sessions := make([]*session, 0, len(m.openSessions))
		for s := range m.openSessions {
			sessions = append(sessions, s)
		}
		m.slotsMu.Unlock()

		for _, s := range sessions {
			_ = s.Close()
		}
		m.notifyWG.Wait()
	})
	return nil
}

func (m *Manager) acquireSlot(cam config.CameraName) (*slotLease, error) {
	m.slotsMu.Lock()
	defer m.slotsMu.Unlock()

	if m.closed {
		return nil, ErrManagerClosed
	}
	if m.activeSlots[cam] >= m.maxSessionsPerCam {
		return nil, fmt.Errorf("%w: camera %q (max %d)", ErrTooManySessions, cam, m.maxSessionsPerCam)
	}
	m.activeSlots[cam]++
	return &slotLease{mgr: m, cam: cam}, nil
}

func (m *Manager) releaseSlot(cam config.CameraName) {
	m.slotsMu.Lock()
	if m.activeSlots[cam] > 0 {
		m.activeSlots[cam]--
	}
	m.slotsMu.Unlock()
}

func (m *Manager) unregisterSession(s *session) {
	m.slotsMu.Lock()
	delete(m.openSessions, s)
	m.slotsMu.Unlock()
}

// slotLease represents single-release ownership of one per-camera concurrency slot.
type slotLease struct {
	mgr         *Manager
	cam         config.CameraName
	releaseOnce sync.Once
}

func (l *slotLease) Release() {
	if l == nil {
		return
	}
	l.releaseOnce.Do(func() {
		l.mgr.releaseSlot(l.cam)
	})
}

type mediaPipeline struct {
	depay         *h265.Depayloader
	gate          *h265.KeyframeGate
	rebaser       *TSRebaser
	audioRepacker *audio.OpusRepacker
}

func newMediaPipeline(encFactory func() (audio.OpusEncoder, error)) (*mediaPipeline, error) {
	enc, err := encFactory()
	if err != nil {
		return nil, fmt.Errorf("playback: init opus encoder: %w", err)
	}
	audioRepacker, err := audio.NewOpusRepacker(
		enc,
		rand.Uint32(),
		uint16(rand.Uint32()),
		rand.Uint32(),
		audio.DefaultOpusPayloadType,
	)
	if err != nil {
		return nil, fmt.Errorf("playback: init opus repacker: %w", err)
	}
	payloader := h265.NewPayloader(
		h265.DefaultMTU,
		rand.Uint32(),
		uint16(rand.Uint32()),
		defaultVideoPayloadType,
	)
	return &mediaPipeline{
		depay:         h265.NewDepayloader(h265.ParameterSets{}, h265.MaxFrameSize),
		gate:          h265.NewKeyframeGate(payloader),
		rebaser:       NewTSRebaser(rand.Uint32()),
		audioRepacker: audioRepacker,
	}, nil
}

func (p *mediaPipeline) resetForDiscontinuity() {
	p.depay.Reset()
	p.gate.ResetGate()
	p.rebaser.MarkDiscontinuity()
	_ = p.audioRepacker.MarkDiscontinuity()
}

type pendingSeekState struct {
	seq   int
	start int64
	scale Scale
	gen   uint64
}

type session struct {
	mgr      *Manager
	cam      config.CameraName
	camCfg   config.CameraConfig
	rtspPort int
	sink     MediaSink

	onStateChange func(StateUpdate)

	sessCtx    context.Context
	sessCancel context.CancelFunc
	closed     atomic.Bool
	closeOnce  sync.Once

	// media is owned exclusively by the active Port 554 read loop goroutine.
	// Across Pause/Resume reconnects, happens-before is established by joining
	// the previous read loop (<-readDone) under opMu before starting the next.
	media *mediaPipeline

	// Lock hierarchy (strictly acyclic):
	//   1. opMu serializes Play, Pause, Close (NEVER acquired by read loop or runNotify).
	//   2. Disjoint leaf locks (never nested, never held across I/O or callbacks):
	//      activeConnMu, seekMu, stateMu, rawSinkMu, notifyMu, mgr.slotsMu.
	opMu             sync.Mutex
	conn             *ProtocolConn
	readDone         chan struct{}
	connExpectedStop *atomic.Bool

	activeConnMu sync.Mutex
	activeConn   *ProtocolConn

	seekMu      sync.Mutex
	pendingSeek *pendingSeekState

	stateMu   sync.Mutex
	liveState State
	lastTime  int64
	lastScale Scale

	rawSinkMu sync.Mutex
	rawSink   RawMediaSink

	notifyMu     sync.Mutex
	notifyQueue  []StateUpdate
	notifySignal chan struct{}
	notifyClosed bool
}

var _ Session = (*session)(nil)

func newSession(mgr *Manager, cam config.CameraName, camCfg config.CameraConfig, sink MediaSink, cb SessionCallbacks, media *mediaPipeline) *session {
	rtspPort := camCfg.RTSPPort
	if rtspPort <= 0 {
		rtspPort = config.DefaultRTSPPort
	}
	sessCtx, sessCancel := context.WithCancel(context.Background())
	return &session{
		mgr:           mgr,
		cam:           cam,
		camCfg:        camCfg,
		rtspPort:      rtspPort,
		sink:          sink,
		onStateChange: cb.OnStateChange,
		sessCtx:       sessCtx,
		sessCancel:    sessCancel,
		media:         media,
		liveState:     StateIdle,
		notifySignal:  make(chan struct{}, 1),
	}
}

// SetRawMediaSink attaches or detaches (when nil) a non-blocking raw media tap
// for server-side recording. Safe for concurrent and re-entrant use.
func (s *session) SetRawMediaSink(sink RawMediaSink) {
	s.rawSinkMu.Lock()
	s.rawSink = sink
	s.rawSinkMu.Unlock()
}

// CurrentPlaybackInfo returns the live playback state, scale, and last known
// wall-clock timestamp synchronously tracked by Play, Pause, and the active
// read loop.
func (s *session) CurrentPlaybackInfo() (State, Scale, int64) {
	s.stateMu.Lock()
	st, scale, t := s.liveState, s.lastScale, s.lastTime
	s.stateMu.Unlock()
	return st, scale, t
}

// Play starts historic playback from [req.Start, req.End] at req.Scale, or
// performs a mid-session do.play seek/speed change if a Port 554 connection is
// already active.
func (s *session) Play(ctx context.Context, req PlayRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	if s.closed.Load() {
		return ErrSessionClosed
	}

	// Reap any previously terminated read loop (e.g. finished or EOF) before deciding
	// whether to send a mid-session do.play or open a new Port 554 connection.
	if s.readDone != nil {
		select {
		case <-s.readDone:
			s.conn = nil
			s.readDone = nil
			s.connExpectedStop = nil
		default:
		}
	}

	opCtx, opCancel := context.WithCancel(ctx)
	stopLink := context.AfterFunc(s.sessCtx, opCancel)
	defer func() {
		stopLink()
		opCancel()
	}()

	// Fast path: mid-session seek / range switch / speed change over active TCP conn.
	if s.conn != nil && s.readDone != nil {
		return s.playMidSessionLocked(opCtx, ctx, req)
	}

	// Cold start / resume after Pause or Finished: acquire slot and dial Port 554.
	lease, err := s.mgr.acquireSlot(s.cam)
	if err != nil {
		return err
	}
	handOff := false
	defer func() {
		if !handOff {
			lease.Release()
		}
	}()

	if s.closed.Load() {
		return ErrSessionClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	dialTimeout := s.mgr.handshakeTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(opCtx, dialTimeout)
	addr := net.JoinHostPort(s.camCfg.Host, strconv.Itoa(s.rtspPort))
	rawConn, err := s.mgr.dial(dialCtx, "tcp", addr)
	dialCancel()
	if err != nil {
		if s.closed.Load() {
			return ErrSessionClosed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return sanitizePlaybackError(s.cam, "dial", err, s.camCfg.Password.Value())
	}

	pc := NewProtocolConn(rawConn, ProtocolOptions{
		User:             s.camCfg.User,
		Password:         s.camCfg.Password.Value(),
		Clock:            s.mgr.clk,
		HandshakeTimeout: s.mgr.handshakeTimeout,
		WriteTimeout:     s.mgr.writeTimeout,
		CommandTimeout:   s.mgr.commandTimeout,
		StopTimeout:      s.mgr.stopTimeout,
	})

	// Publish activeConn before Start so concurrent Close() can Abort() lock-free.
	s.setActiveConn(pc)
	if s.closed.Load() {
		_ = pc.Abort()
		s.clearActiveConn(pc)
		return ErrSessionClosed
	}

	if err := pc.Start(opCtx, req); err != nil {
		_ = pc.Abort()
		s.clearActiveConn(pc)
		if s.closed.Load() {
			return ErrSessionClosed
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return sanitizePlaybackError(s.cam, "start", err, s.camCfg.Password.Value())
	}

	if s.closed.Load() {
		_ = pc.Abort()
		s.clearActiveConn(pc)
		return ErrSessionClosed
	}

	readDone := make(chan struct{})
	expectedStop := &atomic.Bool{}
	s.conn = pc
	s.readDone = readDone
	s.connExpectedStop = expectedStop

	s.setLiveState(StatePlaying, req.Start, req.Scale)
	s.enqueueState(StateUpdate{
		State: StatePlaying,
		Time:  req.Start,
		Scale: req.Scale,
		Gen:   req.Gen,
	})

	handOff = true
	go s.runReadLoop(pc, lease, readDone, expectedStop, req.Scale, req.Gen)
	return nil
}

func (s *session) playMidSessionLocked(opCtx, callerCtx context.Context, req PlayRequest) error {
	pc := s.conn
	readDone := s.readDone

	cmd, err := pc.BeginPlay(req, func(seq int) {
		s.setPendingSeek(pendingSeekState{
			seq:   seq,
			start: req.Start,
			scale: req.Scale,
			gen:   req.Gen,
		})
	})
	if err != nil {
		s.clearPendingSeek()
		s.teardownActiveConnLocked(pc, readDone)
		if s.closed.Load() {
			return ErrSessionClosed
		}
		return sanitizePlaybackError(s.cam, "play", err, s.camCfg.Password.Value())
	}

	if err := cmd.Wait(opCtx); err != nil {
		s.clearPendingSeekIfSeq(cmd.Seq())
		s.teardownActiveConnLocked(pc, readDone)
		if s.closed.Load() {
			return ErrSessionClosed
		}
		if callerCtx.Err() != nil {
			return callerCtx.Err()
		}
		return sanitizePlaybackError(s.cam, "play", err, s.camCfg.Password.Value())
	}

	return nil
}

func (s *session) teardownActiveConnLocked(pc *ProtocolConn, readDone chan struct{}) {
	if s.connExpectedStop != nil {
		s.connExpectedStop.Store(true)
	}
	_ = pc.Abort()
	if readDone != nil {
		<-readDone
	}
	s.conn = nil
	s.readDone = nil
	s.connExpectedStop = nil
}

// Pause tears down any active Port 554 connection (sending do.stop + TEARDOWN),
// immediately releasing the per-camera concurrency slot while remembering the
// last playback timestamp, and emits StatePaused tagged with gen.
func (s *session) Pause(ctx context.Context, gen uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	if s.closed.Load() {
		return ErrSessionClosed
	}

	if s.conn != nil {
		if s.connExpectedStop != nil {
			s.connExpectedStop.Store(true)
		}
		stopCtx, stopCancel := context.WithCancel(ctx)
		stopLink := context.AfterFunc(s.sessCtx, stopCancel)
		_ = s.conn.StopAndClose(stopCtx)
		stopLink()
		stopCancel()

		if s.readDone != nil {
			<-s.readDone
		}
		s.conn = nil
		s.readDone = nil
		s.connExpectedStop = nil
	}

	if s.closed.Load() {
		return ErrSessionClosed
	}

	lastTime, lastScale := s.setLiveStateOnly(StatePaused)
	s.enqueueState(StateUpdate{
		State: StatePaused,
		Time:  lastTime,
		Scale: lastScale,
		Gen:   gen,
	})
	return nil
}

// Close aborts any in-flight dial, handshake, read, or command immediately,
// joins the read loop, releases any held camera slot, and unregisters the
// session from Manager. Close does not wait on runNotify so it may safely be
// invoked re-entrantly from inside OnStateChange. Idempotent.
func (s *session) Close() error {
	s.closeOnce.Do(func() {
		// Unblock any wedged dial/handshake/command/read BEFORE acquiring opMu.
		s.closed.Store(true)
		s.sessCancel()
		s.abortActiveConn()
		s.closeNotify()

		s.opMu.Lock()
		if s.connExpectedStop != nil {
			s.connExpectedStop.Store(true)
		}
		if s.conn != nil {
			_ = s.conn.Abort()
		}
		if s.readDone != nil {
			<-s.readDone
			s.readDone = nil
		}
		s.conn = nil
		s.connExpectedStop = nil
		s.SetRawMediaSink(nil)
		s.setLiveStateOnly(StateIdle)
		s.opMu.Unlock()

		s.mgr.unregisterSession(s)
	})
	return nil
}

func (s *session) runReadLoop(
	pc *ProtocolConn,
	lease *slotLease,
	readDone chan struct{},
	expectedStop *atomic.Bool,
	activeScale Scale,
	activeGen uint64,
) {
	var terminalUpdate *StateUpdate
	defer func() {
		// Tear down TCP (unless Pause/teardown is gracefully sending do.stop+TEARDOWN),
		// release the concurrency slot, and close readDone strictly BEFORE emitting any
		// terminal state update so a callback that immediately calls Play() sees both
		// the freed slot and closed readDone deterministically.
		if !expectedStop.Load() {
			_ = pc.Abort()
		}
		s.SetRawMediaSink(nil)
		if terminalUpdate != nil {
			s.setLiveStateOnly(terminalUpdate.State)
		} else {
			s.setLiveStateOnly(StateIdle)
		}
		s.clearActiveConn(pc)
		s.clearPendingSeek()
		lease.Release()
		close(readDone)
		if terminalUpdate != nil && !s.closed.Load() && !expectedStop.Load() {
			s.enqueueState(*terminalUpdate)
		}
	}()

	// Reset per-connection depayloader/gate/audio state while preserving outgoing
	// RTP sequence numbers, SSRC, and rebased timestamp continuity across pauses.
	s.media.resetForDiscontinuity()
	if rawSink := s.getRawMediaSink(); rawSink != nil {
		rawSink.MarkDiscontinuity()
	}

	videoCh := pc.VideoChannel()
	audioCh := pc.AudioChannel()
	var lastWallClock int64

	for {
		ev, err := pc.ReadEvent(s.mgr.readStallTimeout)
		if err != nil {
			if !s.closed.Load() && !expectedStop.Load() {
				lastTime, _ := s.getLastState()
				cleanMsg := sanitizeErrorMessage(err, s.camCfg.Password.Value())
				terminalUpdate = &StateUpdate{
					State: StateError,
					Time:  lastTime,
					Scale: activeScale,
					Gen:   activeGen,
					Error: cleanMsg,
				}
			}
			return
		}

		switch ev.Kind {
		case EventStreamSequence:
			if ev.DataSequence > 0 {
				if err := pc.SendDataReceived(ev.DataSequence); err != nil {
					if !s.closed.Load() && !expectedStop.Load() {
						lastTime, _ := s.getLastState()
						cleanMsg := sanitizeErrorMessage(err, s.camCfg.Password.Value())
						terminalUpdate = &StateUpdate{
							State: StateError,
							Time:  lastTime,
							Scale: activeScale,
							Gen:   activeGen,
							Error: cleanMsg,
						}
					}
					return
				}
			}

		case EventStreamStatus:
			if ev.StreamStatus == "finished" {
				lastTime, _ := s.getLastState()
				terminalUpdate = &StateUpdate{
					State: StateFinished,
					Time:  lastTime,
					Scale: activeScale,
					Gen:   activeGen,
				}
				return
			}

		case EventResponse:
			// Synchronously reset media pipeline INSIDE the read loop strictly
			// BEFORE ev.Deliver() unblocks Play() and BEFORE reading post-seek RTP.
			if pending, ok := s.takePendingSeek(ev.ResponseSeq); ok {
				if ev.StatusCode == 200 && ev.ErrorCode == 0 {
					s.media.resetForDiscontinuity()
					if rawSink := s.getRawMediaSink(); rawSink != nil {
						rawSink.MarkDiscontinuity()
					}
					activeScale = pending.scale
					activeGen = pending.gen
					lastWallClock = 0
					s.setLiveState(StatePlaying, pending.start, activeScale)
					s.enqueueState(StateUpdate{
						State: StatePlaying,
						Time:  pending.start,
						Scale: activeScale,
						Gen:   activeGen,
					})
				}
			}
			ev.Deliver()

		case EventRTP:
			// Suppress stale trailing pre-seek RTP packets until do.play response arrives.
			if s.hasPendingSeek() {
				continue
			}

			switch ev.Channel {
			case videoCh:
				var pkt rtp.Packet
				if err := pkt.Unmarshal(ev.Payload); err != nil {
					continue
				}
				if epochSec, ok := ParseWallClockExtension(&pkt); ok {
					wallTime := int64(epochSec)
					if wallTime != lastWallClock {
						lastWallClock = wallTime
						s.setLiveState(StatePlaying, wallTime, activeScale)
						s.enqueueState(StateUpdate{
							State: StatePlaying,
							Time:  wallTime,
							Scale: activeScale,
							Gen:   activeGen,
						})
					}
				}
				au, ok := s.media.depay.Push(&pkt)
				if !ok || len(au.NALUs) == 0 {
					continue
				}
				// Check KeyframeGate BEFORE TSRebaser so dropped pre-IDR frames never
				// advance outgoing RTP timestamps.
				if s.media.gate.AwaitingKeyframe() && !au.IsKeyframe {
					continue
				}
				au.Timestamp = s.media.rebaser.Rebase(au.Timestamp)
				if rawSink := s.getRawMediaSink(); rawSink != nil {
					rawSink.PushVideo(au)
				}
				outPkts := s.media.gate.Packetize(au)
				for _, outPkt := range outPkts {
					if s.closed.Load() {
						return
					}
					if err := s.sink.WriteVideoRTP(outPkt); err != nil {
						break
					}
				}

			case audioCh:
				if activeScale != Scale1x {
					continue
				}
				var pkt rtp.Packet
				if err := pkt.Unmarshal(ev.Payload); err != nil {
					continue
				}
				if len(pkt.Payload) == 0 {
					continue
				}
				if rawSink := s.getRawMediaSink(); rawSink != nil {
					rawSink.PushAudio(bytes.Clone(pkt.Payload))
				}
				outPkts, _ := s.media.audioRepacker.Push(pkt.Payload)
				for _, outPkt := range outPkts {
					if s.closed.Load() {
						return
					}
					if err := s.sink.WriteAudioRTP(outPkt); err != nil {
						break
					}
				}
			}
		}
	}
}

// Leaf-lock helpers.

func (s *session) setActiveConn(pc *ProtocolConn) {
	s.activeConnMu.Lock()
	s.activeConn = pc
	s.activeConnMu.Unlock()
}

func (s *session) clearActiveConn(pc *ProtocolConn) {
	s.activeConnMu.Lock()
	if s.activeConn == pc {
		s.activeConn = nil
	}
	s.activeConnMu.Unlock()
}

func (s *session) abortActiveConn() {
	s.activeConnMu.Lock()
	pc := s.activeConn
	s.activeConnMu.Unlock()
	if pc != nil {
		_ = pc.Abort()
	}
}

func (s *session) setPendingSeek(st pendingSeekState) {
	s.seekMu.Lock()
	cp := st
	s.pendingSeek = &cp
	s.seekMu.Unlock()
}

func (s *session) hasPendingSeek() bool {
	s.seekMu.Lock()
	has := s.pendingSeek != nil
	s.seekMu.Unlock()
	return has
}

func (s *session) takePendingSeek(seq int) (pendingSeekState, bool) {
	s.seekMu.Lock()
	defer s.seekMu.Unlock()
	if s.pendingSeek == nil || s.pendingSeek.seq != seq {
		return pendingSeekState{}, false
	}
	st := *s.pendingSeek
	s.pendingSeek = nil
	return st, true
}

func (s *session) clearPendingSeek() {
	s.seekMu.Lock()
	s.pendingSeek = nil
	s.seekMu.Unlock()
}

func (s *session) clearPendingSeekIfSeq(seq int) {
	s.seekMu.Lock()
	if s.pendingSeek != nil && s.pendingSeek.seq == seq {
		s.pendingSeek = nil
	}
	s.seekMu.Unlock()
}

func (s *session) setLiveState(st State, t int64, scale Scale) {
	s.stateMu.Lock()
	s.liveState = st
	s.lastTime = t
	s.lastScale = scale
	s.stateMu.Unlock()
}

func (s *session) setLiveStateOnly(st State) (int64, Scale) {
	s.stateMu.Lock()
	s.liveState = st
	t, scale := s.lastTime, s.lastScale
	s.stateMu.Unlock()
	return t, scale
}

func (s *session) getLastState() (int64, Scale) {
	s.stateMu.Lock()
	t, scale := s.lastTime, s.lastScale
	s.stateMu.Unlock()
	return t, scale
}

func (s *session) getRawMediaSink() RawMediaSink {
	s.rawSinkMu.Lock()
	sink := s.rawSink
	s.rawSinkMu.Unlock()
	return sink
}

func (s *session) enqueueState(st StateUpdate) {
	if s.onStateChange == nil {
		return
	}
	s.notifyMu.Lock()
	if s.notifyClosed {
		s.notifyMu.Unlock()
		return
	}
	if len(s.notifyQueue) >= maxNotifyQueue {
		copy(s.notifyQueue, s.notifyQueue[1:])
		s.notifyQueue[len(s.notifyQueue)-1] = st
	} else {
		s.notifyQueue = append(s.notifyQueue, st)
	}
	s.notifyMu.Unlock()

	select {
	case s.notifySignal <- struct{}{}:
	default:
	}
}

func (s *session) closeNotify() {
	if s.onStateChange == nil {
		return
	}
	s.notifyMu.Lock()
	if s.notifyClosed {
		s.notifyMu.Unlock()
		return
	}
	s.notifyClosed = true
	s.notifyQueue = nil
	s.notifyMu.Unlock()

	select {
	case s.notifySignal <- struct{}{}:
	default:
	}
}

func (s *session) runNotify() {
	for {
		s.notifyMu.Lock()
		if len(s.notifyQueue) == 0 {
			if s.notifyClosed {
				s.notifyMu.Unlock()
				return
			}
			s.notifyMu.Unlock()
			<-s.notifySignal
			continue
		}
		st := s.notifyQueue[0]
		s.notifyQueue[0] = StateUpdate{}
		s.notifyQueue = s.notifyQueue[1:]
		if len(s.notifyQueue) == 0 {
			s.notifyQueue = nil
		}
		s.notifyMu.Unlock()

		s.onStateChange(st)
	}
}

type sanitizedErr struct {
	msg  string
	wrap error
}

func (e *sanitizedErr) Error() string { return e.msg }
func (e *sanitizedErr) Unwrap() error { return e.wrap }

func sanitizePlaybackError(camera config.CameraName, op string, err error, secret string) error {
	cleanMsg := sanitizeErrorMessage(err, secret)
	msg := fmt.Sprintf("playback: camera %q: %s: %s", camera, op, cleanMsg)
	if !errorChainContainsSecret(err, secret) {
		return &sanitizedErr{msg: msg, wrap: err}
	}
	switch {
	case errors.Is(err, ErrProtocol):
		return &sanitizedErr{msg: msg, wrap: ErrProtocol}
	case errors.Is(err, context.DeadlineExceeded):
		return &sanitizedErr{msg: msg, wrap: context.DeadlineExceeded}
	case errors.Is(err, context.Canceled):
		return &sanitizedErr{msg: msg, wrap: context.Canceled}
	default:
		return errors.New(msg)
	}
}

func sanitizeErrorMessage(err error, secret string) string {
	raw := err.Error()
	if secret == "" || !strings.Contains(raw, secret) {
		return raw
	}
	return strings.ReplaceAll(raw, secret, redactedPlaceholder)
}

func errorChainContainsSecret(err error, secret string) bool {
	if err == nil || secret == "" {
		return false
	}
	if strings.Contains(err.Error(), secret) {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return errorChainContainsSecret(u.Unwrap(), secret)
	case interface{ Unwrap() []error }:
		for _, child := range u.Unwrap() {
			if errorChainContainsSecret(child, secret) {
				return true
			}
		}
	}
	return false
}
