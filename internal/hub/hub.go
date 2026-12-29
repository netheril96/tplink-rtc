package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/h265"
	"github.com/netheril96/tplink-rtc/internal/rtsp"
	"github.com/netheril96/tplink-rtc/internal/talk"
	"github.com/pion/rtp"
)

const (
	defaultViewerQueueCap      = 64
	defaultBackoffInitial      = 500 * time.Millisecond
	defaultBackoffMax          = 5 * time.Second
	defaultHealthyRunThreshold = 5 * time.Second
	defaultVideoPayloadType    = uint8(100)
	redactedPlaceholder        = "[REDACTED]"
)

var (
	// ErrCameraNotFound indicates the requested camera is not configured in the hub.
	ErrCameraNotFound = errors.New("hub: camera not found")
	// ErrTalkDisabled indicates two-way talk is disabled for the requested camera.
	ErrTalkDisabled = errors.New("hub: talk disabled for camera")
	// ErrHubClosed indicates the hub has been shut down.
	ErrHubClosed = errors.New("hub: closed")
	// ErrViewerClosed indicates the ViewerHandle has already been closed or evicted.
	ErrViewerClosed = errors.New("hub: viewer handle is closed")
)

// Source runs an on-demand camera media pull session until ctx is cancelled or
// an error occurs. *rtsp.Client implements Source directly.
type Source interface {
	Run(ctx context.Context, handler rtsp.Handler) error
}

// SourceFactory constructs a Source for a camera using the hub's Clock.
type SourceFactory func(cam config.CameraConfig, clk clock.Clock) (Source, error)

// OpusEncoderFactory constructs a 16 kHz mono Opus encoder for a camera RTSP session.
type OpusEncoderFactory func() (audio.OpusEncoder, error)

// TalkSession represents an active TP-Link MULTITRANS talk backchannel.
// *talk.Session implements TalkSession directly.
type TalkSession interface {
	WriteOpus(payload []byte) error
	Close() error
	Done() <-chan struct{}
	Err() error
}

// TalkOpener dials and starts a TalkSession for a camera.
type TalkOpener func(ctx context.Context, cam config.CameraConfig) (TalkSession, error)

// ViewerMediaSink receives per-viewer packetized RTP packets. *rtc.Peer
// implements ViewerMediaSink directly.
type ViewerMediaSink interface {
	WriteVideoRTP(pkt *rtp.Packet) error
	WriteAudioRTP(pkt *rtp.Packet) error
}

// RawMediaSink receives un-transcoded H.265 access units, raw 16 kHz μ-law
// audio chunks, and stream discontinuity signals for server-side recording.
// recorder.Session implements RawMediaSink directly.
//
// Implementations MUST be non-blocking so recording backpressure never stalls
// live viewer fan-out.
type RawMediaSink interface {
	PushVideo(au h265.AccessUnit)
	PushAudio(ulaw16k []byte)
	MarkDiscontinuity()
}

// TalkReason classifies canonical talk/state transitions emitted to clients.
type TalkReason string

const (
	TalkReasonStarted   TalkReason = "started"
	TalkReasonStopped   TalkReason = "stopped"
	TalkReasonPreempted TalkReason = "preempted"
	TalkReasonError     TalkReason = "error"
)

// TalkState is the canonical talk lifecycle event mirrored to WebSocket clients.
type TalkState struct {
	Active bool       `json:"active"`
	Reason TalkReason `json:"reason"`
	Error  string     `json:"error,omitempty"`
}

// StreamInfo holds public, credential-free per-camera capability flags for /api/streams.
type StreamInfo struct {
	PTZ  bool `json:"ptz"`
	Talk bool `json:"talk"`
}

// Option customizes a Hub constructed with New.
type Option func(*hubOptions)

type hubOptions struct {
	clk                 clock.Clock
	sourceFactory       SourceFactory
	opusEncoderFactory  OpusEncoderFactory
	talkOpener          TalkOpener
	viewerQueueCap      int
	backoffInitial      time.Duration
	backoffMax          time.Duration
	healthyRunThreshold time.Duration
}

// WithClock injects a Clock for deterministic idle-grace and reconnect-backoff timing.
func WithClock(clk clock.Clock) Option {
	return func(o *hubOptions) {
		if clk != nil {
			o.clk = clk
		}
	}
}

// WithSourceFactory overrides the default RTSP Source constructor.
func WithSourceFactory(fn SourceFactory) Option {
	return func(o *hubOptions) {
		if fn != nil {
			o.sourceFactory = fn
		}
	}
}

// WithOpusEncoderFactory overrides the default libopus 16 kHz mono encoder constructor.
func WithOpusEncoderFactory(fn OpusEncoderFactory) Option {
	return func(o *hubOptions) {
		if fn != nil {
			o.opusEncoderFactory = fn
		}
	}
}

// WithTalkOpener overrides the default MULTITRANS TalkSession opener.
func WithTalkOpener(fn TalkOpener) Option {
	return func(o *hubOptions) {
		if fn != nil {
			o.talkOpener = fn
		}
	}
}

// WithViewerQueueSize overrides the per-viewer bounded media queue capacity.
func WithViewerQueueSize(n int) Option {
	return func(o *hubOptions) {
		if n > 0 {
			o.viewerQueueCap = n
		}
	}
}

// WithBackoff overrides the initial and maximum RTSP reconnect backoff durations.
func WithBackoff(initial, max time.Duration) Option {
	return func(o *hubOptions) {
		if initial > 0 {
			o.backoffInitial = initial
		}
		if max > 0 {
			o.backoffMax = max
		}
	}
}

// Hub coordinates on-demand RTSP ingestion, per-viewer media fan-out, and
// serialized single-talker preemption across all configured cameras.
type Hub struct {
	cameras map[config.CameraName]*cameraHub

	ctx       context.Context
	cancel    context.CancelFunc
	closed    atomic.Bool
	closeOnce sync.Once
}

// New constructs a Hub by snapshotting the camera configurations. No camera
// network connections are opened during construction.
func New(cameras map[config.CameraName]config.CameraConfig, opts ...Option) *Hub {
	o := hubOptions{
		clk:                 clock.Real(),
		sourceFactory:       defaultSourceFactory,
		opusEncoderFactory:  audio.NewLibOpus16kMonoEncoder,
		viewerQueueCap:      defaultViewerQueueCap,
		backoffInitial:      defaultBackoffInitial,
		backoffMax:          defaultBackoffMax,
		healthyRunThreshold: defaultHealthyRunThreshold,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.backoffMax < o.backoffInitial {
		o.backoffMax = o.backoffInitial
	}
	if o.talkOpener == nil {
		o.talkOpener = defaultTalkOpener(o.clk)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cams := make(map[config.CameraName]*cameraHub, len(cameras))
	for name, camCfg := range cameras {
		cams[name] = &cameraHub{
			name:                name,
			cam:                 camCfg,
			clk:                 o.clk,
			sourceFactory:       o.sourceFactory,
			opusEncoderFactory:  o.opusEncoderFactory,
			talkOpener:          o.talkOpener,
			viewerQueueCap:      o.viewerQueueCap,
			backoffInitial:      o.backoffInitial,
			backoffMax:          o.backoffMax,
			healthyRunThreshold: o.healthyRunThreshold,
			hubCtx:              ctx,
			viewers:             make(map[*viewer]struct{}),
			recorders:           make(map[*rawRecorder]struct{}),
		}
	}

	return &Hub{
		cameras: cams,
		ctx:     ctx,
		cancel:  cancel,
	}
}

// Streams returns a fresh map of public per-camera capability flags.
// Camera credentials, hosts, and ports are never exposed.
func (h *Hub) Streams() map[config.CameraName]StreamInfo {
	out := make(map[config.CameraName]StreamInfo, len(h.cameras))
	for name, ch := range h.cameras {
		out[name] = StreamInfo{
			PTZ:  ch.cam.PTZ.Enabled,
			Talk: ch.cam.Talk.Enabled,
		}
	}
	return out
}

// AddViewer subscribes a new viewer to cam, starting the camera's on-demand
// RTSP session if needed (or cancelling an active idle-grace countdown).
//
// onSlowEvict is invoked asynchronously with no hub locks held if this viewer's
// bounded media queue overflows and the viewer is evicted. onTalkState receives
// strictly ordered canonical talk lifecycle notifications with no hub locks
// held, so re-entrant StartTalk/StopTalk/Close calls from either callback are
// safe. Both callbacks are optional.
func (h *Hub) AddViewer(
	cam config.CameraName,
	sink ViewerMediaSink,
	onSlowEvict func(),
	onTalkState func(TalkState),
) (*ViewerHandle, error) {
	if sink == nil {
		return nil, errors.New("hub: viewer media sink is required")
	}
	if h.closed.Load() {
		return nil, ErrHubClosed
	}
	ch, ok := h.cameras[cam]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrCameraNotFound, cam)
	}
	return ch.addViewer(sink, onSlowEvict, onTalkState)
}

// AddRecorder subscribes a non-blocking raw media tap to cam, sharing the
// camera's on-demand RTSP session (starting it if idle, or cancelling an
// active idle-grace countdown).
func (h *Hub) AddRecorder(cam config.CameraName, sink RawMediaSink) (*RecorderHandle, error) {
	if sink == nil {
		return nil, errors.New("hub: raw media sink is required")
	}
	if h.closed.Load() {
		return nil, ErrHubClosed
	}
	ch, ok := h.cameras[cam]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrCameraNotFound, cam)
	}
	return ch.addRecorder(sink)
}

// Close shuts down all cameras, closing active talk sessions, cancelling RTSP
// sessions and timers, evicting viewers, and waiting for all hub goroutines to
// exit. Close is idempotent.
func (h *Hub) Close() error {
	h.closeOnce.Do(func() {
		h.closed.Store(true)
		h.cancel()
		for _, ch := range h.cameras {
			ch.close()
		}
	})
	return nil
}

// ViewerHandle represents one subscribed viewer on a camera. Its methods are
// safe for concurrent use and re-entrant invocation from callbacks.
type ViewerHandle struct {
	cam *cameraHub
	v   *viewer
}

// StartTalk acquires exclusive MULTITRANS talk ownership for this viewer on its
// camera, cleanly tearing down any previous talker BEFORE dialing the new
// session. Calling StartTalk when this viewer already holds talk is a no-op.
func (vh *ViewerHandle) StartTalk(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return vh.cam.startTalk(ctx, vh.v)
}

// WriteTalkOpus routes an incoming Opus RTP payload to the camera's active
// MULTITRANS session if this viewer currently holds talk; otherwise it drops
// the payload cleanly.
func (vh *ViewerHandle) WriteTalkOpus(payload []byte) {
	if len(payload) == 0 {
		return
	}
	vh.cam.writeTalkOpus(vh.v, payload)
}

// StopTalk releases talk ownership if held by this viewer, tearing down the
// MULTITRANS session and emitting TalkReasonStopped once. Idempotent.
func (vh *ViewerHandle) StopTalk() {
	vh.cam.stopTalk(vh.v)
}

// Close unsubscribes this viewer from the camera, releases talk if held,
// triggers idle grace / RTSP teardown if this was the last subscriber, and waits
// for this viewer's media delivery goroutine to exit. Close does not wait on
// the talk-state notification dispatcher so it can be called safely from inside
// onTalkState. Idempotent.
func (vh *ViewerHandle) Close() {
	vh.v.closeOnce.Do(func() {
		vh.v.closed.Store(true)
		vh.cam.stopTalk(vh.v)
		vh.cam.removeViewer(vh.v)
		vh.v.closeNotify()
		<-vh.v.done
	})
}

type rawRecorder struct {
	sink      RawMediaSink
	closeOnce sync.Once
}

// RecorderHandle represents one subscribed raw-media recording tap on a camera.
// Its Close method is idempotent and safe to invoke re-entrantly from inside
// RawMediaSink callbacks.
type RecorderHandle struct {
	cam *cameraHub
	r   *rawRecorder
}

// Close unsubscribes this recorder from the camera and triggers idle grace /
// RTSP teardown if no viewers or recorders remain. Idempotent.
func (rh *RecorderHandle) Close() {
	if rh == nil || rh.r == nil {
		return
	}
	rh.r.closeOnce.Do(func() {
		rh.cam.removeRecorder(rh.r)
	})
}

type rtspState int

const (
	rtspIdle rtspState = iota
	rtspRunning
	rtspDraining
)

type viewerMsgKind int

const (
	msgVideo viewerMsgKind = iota
	msgAudio
	msgDiscontinuity
)

type viewerMsg struct {
	kind  viewerMsgKind
	au    h265.AccessUnit
	audio []byte
}

type viewer struct {
	sink        ViewerMediaSink
	onSlowEvict func()
	onTalkState func(TalkState)

	queue          chan viewerMsg
	queueCloseOnce sync.Once
	done           chan struct{}
	closed         atomic.Bool
	closeOnce      sync.Once

	videoGate       *h265.KeyframeGate
	audioPacketizer *audio.OpusPacketizer

	// notifyMu is a leaf mutex protecting the per-viewer FIFO TalkState queue.
	// Callbacks are drained on a dedicated dispatcher goroutine with zero locks held.
	notifyMu     sync.Mutex
	notifyQueue  []TalkState
	notifySignal chan struct{}
	notifyClosed bool
}

func newViewer(queueCap int, sink ViewerMediaSink, onSlowEvict func(), onTalkState func(TalkState)) *viewer {
	payloader := h265.NewPayloader(
		h265.DefaultMTU,
		rand.Uint32(),
		uint16(rand.Uint32()),
		defaultVideoPayloadType,
	)
	return &viewer{
		sink:            sink,
		onSlowEvict:     onSlowEvict,
		onTalkState:     onTalkState,
		queue:           make(chan viewerMsg, queueCap),
		done:            make(chan struct{}),
		videoGate:       h265.NewKeyframeGate(payloader),
		audioPacketizer: audio.NewDefaultOpusPacketizer(),
		notifySignal:    make(chan struct{}, 1),
	}
}

func (v *viewer) closeQueue() {
	v.queueCloseOnce.Do(func() {
		close(v.queue)
	})
}

func (v *viewer) enqueueTalkState(st TalkState) {
	if v.onTalkState == nil {
		return
	}
	v.notifyMu.Lock()
	if v.notifyClosed {
		v.notifyMu.Unlock()
		return
	}
	v.notifyQueue = append(v.notifyQueue, st)
	v.notifyMu.Unlock()

	select {
	case v.notifySignal <- struct{}{}:
	default:
	}
}

func (v *viewer) closeNotify() {
	if v.onTalkState == nil {
		return
	}
	v.notifyMu.Lock()
	if v.notifyClosed {
		v.notifyMu.Unlock()
		return
	}
	v.notifyClosed = true
	v.notifyMu.Unlock()

	select {
	case v.notifySignal <- struct{}{}:
	default:
	}
}

func (v *viewer) runNotify() {
	for {
		v.notifyMu.Lock()
		if len(v.notifyQueue) == 0 {
			if v.notifyClosed {
				v.notifyMu.Unlock()
				return
			}
			v.notifyMu.Unlock()
			<-v.notifySignal
			continue
		}
		st := v.notifyQueue[0]
		v.notifyQueue[0] = TalkState{}
		v.notifyQueue = v.notifyQueue[1:]
		if len(v.notifyQueue) == 0 {
			v.notifyQueue = nil
		}
		v.notifyMu.Unlock()

		v.onTalkState(st)
	}
}

func (v *viewer) run() {
	defer close(v.done)
	for msg := range v.queue {
		if v.closed.Load() {
			return
		}
		switch msg.kind {
		case msgVideo:
			pkts := v.videoGate.Packetize(msg.au)
			for _, pkt := range pkts {
				if v.closed.Load() {
					return
				}
				if err := v.sink.WriteVideoRTP(pkt); err != nil {
					break
				}
			}
		case msgAudio:
			if pkt := v.audioPacketizer.Packetize(msg.audio); pkt != nil {
				_ = v.sink.WriteAudioRTP(pkt)
			}
		case msgDiscontinuity:
			v.videoGate.ResetGate()
			v.audioPacketizer.MarkDiscontinuity()
		}
	}
}

type cameraHub struct {
	name                config.CameraName
	cam                 config.CameraConfig
	clk                 clock.Clock
	sourceFactory       SourceFactory
	opusEncoderFactory  OpusEncoderFactory
	talkOpener          TalkOpener
	viewerQueueCap      int
	backoffInitial      time.Duration
	backoffMax          time.Duration
	healthyRunThreshold time.Duration
	hubCtx              context.Context

	// Lock hierarchy (strictly acyclic):
	//   - mu guards viewers, recorders, RTSP state machine, and grace timer (never acquires talkOpMu/talkMu).
	//   - sourceRunMu serializes Source.Run invocations inside sourceLoop (never acquired under mu).
	//   - talkOpMu serializes talk Start/Stop/Preempt/Drop (only acquires leaf locks talkMu and v.notifyMu).
	//   - talkMu and v.notifyMu are pure leaf locks; callbacks always execute with zero locks held.
	mu         sync.Mutex
	closed     bool
	viewers    map[*viewer]struct{}
	recorders  map[*rawRecorder]struct{}
	state      rtspState
	loopCancel context.CancelFunc
	graceTimer clock.Timer
	graceStop  chan struct{}
	graceGen   uint64

	sourceRunMu sync.Mutex
	wg          sync.WaitGroup

	talkOpMu           sync.Mutex
	talkMu             sync.RWMutex
	activeTalker       *viewer
	activeSession      TalkSession
	activeExpectedStop chan struct{}
	talkWatchWG        sync.WaitGroup
}

func (c *cameraHub) addViewer(sink ViewerMediaSink, onSlowEvict func(), onTalkState func(TalkState)) (*ViewerHandle, error) {
	v := newViewer(c.viewerQueueCap, sink, onSlowEvict, onTalkState)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrHubClosed
	}

	c.viewers[v] = struct{}{}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		v.run()
	}()

	if v.onTalkState != nil {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			v.runNotify()
		}()
	}

	c.ensureSourceRunningLocked()
	c.mu.Unlock()

	return &ViewerHandle{cam: c, v: v}, nil
}

func (c *cameraHub) addRecorder(sink RawMediaSink) (*RecorderHandle, error) {
	r := &rawRecorder{sink: sink}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrHubClosed
	}
	c.recorders[r] = struct{}{}
	c.ensureSourceRunningLocked()
	c.mu.Unlock()

	return &RecorderHandle{cam: c, r: r}, nil
}

func (c *cameraHub) ensureSourceRunningLocked() {
	switch c.state {
	case rtspIdle:
		c.state = rtspRunning
		runCtx, runCancel := context.WithCancel(c.hubCtx)
		c.loopCancel = runCancel
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.sourceLoop(runCtx)
		}()
	case rtspDraining:
		c.stopGraceTimerLocked()
		c.state = rtspRunning
	case rtspRunning:
		// Share active RTSP session.
	}
}

func (c *cameraHub) hasSubscribersLocked() bool {
	return len(c.viewers) > 0 || len(c.recorders) > 0
}

func (c *cameraHub) removeViewer(v *viewer) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.viewers[v]; !exists {
		return
	}
	delete(c.viewers, v)
	v.closeQueue()
	c.maybeStartDrainLocked()
}

func (c *cameraHub) removeRecorder(r *rawRecorder) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.recorders[r]; !exists {
		return
	}
	delete(c.recorders, r)
	c.maybeStartDrainLocked()
}

func (c *cameraHub) maybeStartDrainLocked() {
	if c.hasSubscribersLocked() || c.state != rtspRunning {
		return
	}
	if c.cam.IdleGrace == 0 {
		c.state = rtspIdle
		if c.loopCancel != nil {
			c.loopCancel()
			c.loopCancel = nil
		}
		return
	}

	c.state = rtspDraining
	c.graceGen++
	gen := c.graceGen
	timer := c.clk.NewTimer(c.cam.IdleGrace)
	stopCh := make(chan struct{})
	c.graceTimer = timer
	c.graceStop = stopCh

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		select {
		case <-timer.C():
			c.onGraceExpired(gen)
		case <-stopCh:
		}
	}()
}

func (c *cameraHub) stopGraceTimerLocked() {
	if c.graceTimer != nil {
		c.graceTimer.Stop()
		c.graceTimer = nil
	}
	if c.graceStop != nil {
		close(c.graceStop)
		c.graceStop = nil
	}
	c.graceGen++
}

func (c *cameraHub) onGraceExpired(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state != rtspDraining || c.graceGen != gen || c.hasSubscribersLocked() {
		return
	}
	c.graceTimer = nil
	c.graceStop = nil
	c.state = rtspIdle
	if c.loopCancel != nil {
		c.loopCancel()
		c.loopCancel = nil
	}
}

func (c *cameraHub) stopIfIdle(ctx context.Context) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if ctx.Err() != nil {
		return true
	}
	if c.closed || !c.hasSubscribersLocked() {
		c.stopGraceTimerLocked()
		c.state = rtspIdle
		if c.loopCancel != nil {
			c.loopCancel()
			c.loopCancel = nil
		}
		return true
	}
	return false
}

func (c *cameraHub) sourceLoop(ctx context.Context) {
	backoff := c.backoffInitial

	for {
		if ctx.Err() != nil {
			return
		}

		runStart := c.clk.Now()
		c.runSourceOnce(ctx)

		if c.stopIfIdle(ctx) {
			return
		}

		// Signal discontinuity so viewers re-arm keyframe gating and audio markers
		// while preserving monotonic RTP sequence numbers and timestamps, and raw
		// recorders re-arm their keyframe gate.
		c.broadcast(viewerMsg{kind: msgDiscontinuity})
		for _, sink := range c.snapshotRecorders() {
			sink.MarkDiscontinuity()
		}

		if c.clk.Now().Sub(runStart) >= c.healthyRunThreshold {
			backoff = c.backoffInitial
		}

		timer := c.clk.NewTimer(backoff)
		select {
		case <-timer.C():
		case <-ctx.Done():
			timer.Stop()
			return
		}

		// Re-check viewer presence after backoff: if the last viewer left during
		// backoff (entering Draining with IdleGrace > backoff), do not redial an
		// idle camera.
		if c.stopIfIdle(ctx) {
			return
		}

		backoff *= 2
		if backoff > c.backoffMax {
			backoff = c.backoffMax
		}
	}
}

func (c *cameraHub) runSourceOnce(ctx context.Context) {
	// Serialize Source.Run across rapid Idle -> Running transitions so an old
	// RTSP session finishes TEARDOWN before a new session dials the camera.
	c.sourceRunMu.Lock()
	defer c.sourceRunMu.Unlock()

	if ctx.Err() != nil {
		return
	}

	src, err := c.sourceFactory(c.cam, c.clk)
	if err != nil {
		return
	}

	rawEnc, err := c.opusEncoderFactory()
	if err != nil {
		return
	}
	opusEncoder, err := audio.NewOpusFrameEncoder(rawEnc)
	if err != nil {
		return
	}

	_ = src.Run(ctx, rtsp.Handler{
		OnVideo: func(au h265.AccessUnit) {
			c.broadcast(viewerMsg{kind: msgVideo, au: au})
			for _, sink := range c.snapshotRecorders() {
				sink.PushVideo(au)
			}
		},
		OnAudio: func(ulaw16k []byte) {
			if len(ulaw16k) == 0 {
				return
			}
			if sinks := c.snapshotRecorders(); len(sinks) > 0 {
				for _, sink := range sinks {
					sink.PushAudio(bytes.Clone(ulaw16k))
				}
			}
			frames, _ := opusEncoder.Push(ulaw16k)
			for _, frame := range frames {
				c.broadcast(viewerMsg{kind: msgAudio, audio: frame})
			}
		},
	})
}

func (c *cameraHub) snapshotRecorders() []RawMediaSink {
	c.mu.Lock()
	if len(c.recorders) == 0 {
		c.mu.Unlock()
		return nil
	}
	sinks := make([]RawMediaSink, 0, len(c.recorders))
	for r := range c.recorders {
		sinks = append(sinks, r.sink)
	}
	c.mu.Unlock()
	return sinks
}

func (c *cameraHub) broadcast(msg viewerMsg) {
	var evicted []*viewer

	c.mu.Lock()
	for v := range c.viewers {
		select {
		case v.queue <- msg:
		default:
			delete(c.viewers, v)
			v.closed.Store(true)
			v.closeQueue()
			c.wg.Add(1)
			evicted = append(evicted, v)
		}
	}
	if len(evicted) > 0 {
		c.maybeStartDrainLocked()
	}
	c.mu.Unlock()

	for _, v := range evicted {
		go func(ev *viewer) {
			defer c.wg.Done()
			c.stopTalk(ev)
			ev.closeNotify()
			if ev.onSlowEvict != nil {
				ev.onSlowEvict()
			}
		}(v)
	}
}

func (c *cameraHub) isClosed() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	return closed
}

func (c *cameraHub) startTalk(ctx context.Context, v *viewer) error {
	c.talkOpMu.Lock()
	defer c.talkOpMu.Unlock()

	if c.isClosed() {
		return ErrHubClosed
	}
	if v.closed.Load() {
		return ErrViewerClosed
	}
	if !c.cam.Talk.Enabled {
		v.enqueueTalkState(TalkState{
			Active: false,
			Reason: TalkReasonError,
			Error:  "talk disabled",
		})
		return fmt.Errorf("%w: %q", ErrTalkDisabled, c.name)
	}

	c.talkMu.RLock()
	alreadyActive := c.activeTalker == v
	c.talkMu.RUnlock()
	if alreadyActive {
		return nil
	}

	// Preempt any existing talker cleanly BEFORE dialing the new talker.
	if c.activeTalker != nil {
		prevViewer := c.activeTalker
		prevSess := c.activeSession
		prevExpected := c.activeExpectedStop

		c.talkMu.Lock()
		c.activeTalker = nil
		c.activeSession = nil
		c.activeExpectedStop = nil
		c.talkMu.Unlock()

		close(prevExpected)
		_ = prevSess.Close()

		prevViewer.enqueueTalkState(TalkState{
			Active: false,
			Reason: TalkReasonPreempted,
		})
	}

	dialCtx, dialCancel := context.WithCancel(ctx)
	stopAfter := context.AfterFunc(c.hubCtx, dialCancel)
	sess, err := c.talkOpener(dialCtx, c.cam)
	stopAfter()
	dialCancel()

	if err != nil {
		errMsg, retErr := sanitizeTalkError(c.name, err, c.cam.Password.Value())
		v.enqueueTalkState(TalkState{
			Active: false,
			Reason: TalkReasonError,
			Error:  errMsg,
		})
		return retErr
	}

	// Re-check closure after dial completed to avoid leaking the session.
	if c.isClosed() || v.closed.Load() {
		_ = sess.Close()
		if c.isClosed() {
			return ErrHubClosed
		}
		return ErrViewerClosed
	}

	expectedStop := make(chan struct{})
	c.talkMu.Lock()
	c.activeTalker = v
	c.activeSession = sess
	c.activeExpectedStop = expectedStop
	c.talkMu.Unlock()

	c.talkWatchWG.Add(1)
	go c.watchTalkSession(v, sess, expectedStop)

	v.enqueueTalkState(TalkState{
		Active: true,
		Reason: TalkReasonStarted,
	})
	return nil
}

func (c *cameraHub) stopTalk(v *viewer) {
	c.talkOpMu.Lock()
	defer c.talkOpMu.Unlock()

	c.talkMu.RLock()
	isOwner := c.activeTalker == v
	c.talkMu.RUnlock()
	if !isOwner {
		return
	}

	sess := c.activeSession
	expectedStop := c.activeExpectedStop

	c.talkMu.Lock()
	c.activeTalker = nil
	c.activeSession = nil
	c.activeExpectedStop = nil
	c.talkMu.Unlock()

	close(expectedStop)
	_ = sess.Close()

	v.enqueueTalkState(TalkState{
		Active: false,
		Reason: TalkReasonStopped,
	})
}

func (c *cameraHub) writeTalkOpus(v *viewer, payload []byte) {
	c.talkMu.RLock()
	if c.activeTalker != v || c.activeSession == nil {
		c.talkMu.RUnlock()
		return
	}
	sess := c.activeSession
	c.talkMu.RUnlock()

	_ = sess.WriteOpus(payload)
}

func (c *cameraHub) watchTalkSession(v *viewer, sess TalkSession, expectedStop <-chan struct{}) {
	defer c.talkWatchWG.Done()

	select {
	case <-expectedStop:
		return
	case <-sess.Done():
	}

	c.talkOpMu.Lock()
	defer c.talkOpMu.Unlock()

	c.talkMu.RLock()
	stillActive := c.activeSession == sess
	c.talkMu.RUnlock()
	if !stillActive {
		return
	}

	c.talkMu.Lock()
	c.activeTalker = nil
	c.activeSession = nil
	c.activeExpectedStop = nil
	c.talkMu.Unlock()

	errMsg := "talk session ended unexpectedly"
	if err := sess.Err(); err != nil {
		errMsg, _ = sanitizeTalkError(c.name, err, c.cam.Password.Value())
	}

	v.enqueueTalkState(TalkState{
		Active: false,
		Reason: TalkReasonError,
		Error:  errMsg,
	})
}

func (c *cameraHub) close() {
	c.mu.Lock()
	c.closed = true
	c.stopGraceTimerLocked()
	c.state = rtspIdle
	if c.loopCancel != nil {
		c.loopCancel()
		c.loopCancel = nil
	}
	for v := range c.viewers {
		v.closed.Store(true)
		v.closeQueue()
		v.closeNotify()
		delete(c.viewers, v)
	}
	clear(c.recorders)
	c.mu.Unlock()

	// Tear down any active talk session cleanly (sending MULTITRANS Stop + TEARDOWN).
	c.talkOpMu.Lock()
	if c.activeSession != nil {
		sess := c.activeSession
		expected := c.activeExpectedStop

		c.talkMu.Lock()
		c.activeTalker = nil
		c.activeSession = nil
		c.activeExpectedStop = nil
		c.talkMu.Unlock()

		close(expected)
		_ = sess.Close()
	}
	c.talkOpMu.Unlock()

	c.talkWatchWG.Wait()
	c.wg.Wait()
}

func defaultSourceFactory(cam config.CameraConfig, clk clock.Clock) (Source, error) {
	return rtsp.NewClient(rtsp.Config{
		Host:     cam.Host,
		Port:     cam.RTSPPort,
		Path:     cam.RTSPPath,
		User:     cam.User,
		Password: cam.Password.Value(),
		Clock:    clk,
	})
}

func defaultTalkOpener(clk clock.Clock) TalkOpener {
	return func(ctx context.Context, cam config.CameraConfig) (TalkSession, error) {
		return talk.Start(ctx, talk.Config{
			Host:       cam.Host,
			Port:       cam.Talk.Port,
			User:       cam.User,
			Password:   cam.Password.Value(),
			SampleRate: cam.Talk.SampleRate,
			Clock:      clk,
		})
	}
}

type sanitizedErr struct {
	msg  string
	wrap error
}

func (e *sanitizedErr) Error() string { return e.msg }
func (e *sanitizedErr) Unwrap() error { return e.wrap }

func sanitizeTalkError(camera config.CameraName, err error, secret string) (string, error) {
	rawMsg := err.Error()
	tainted := errorChainContainsSecret(err, secret)
	cleanMsg := rawMsg
	if tainted {
		cleanMsg = strings.ReplaceAll(rawMsg, secret, redactedPlaceholder)
	}

	fullMsg := fmt.Sprintf("hub: start talk for %q: %s", camera, cleanMsg)
	if !tainted {
		return cleanMsg, &sanitizedErr{msg: fullMsg, wrap: err}
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return cleanMsg, &sanitizedErr{msg: fullMsg, wrap: context.DeadlineExceeded}
	case errors.Is(err, context.Canceled):
		return cleanMsg, &sanitizedErr{msg: fullMsg, wrap: context.Canceled}
	default:
		return cleanMsg, errors.New(fullMsg)
	}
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
