package recorder

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/netheril96/tplink-rtc/internal/audio"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/h265"
)

const (
	// DefaultMaxDuration is the default maximum monotonic recording duration.
	DefaultMaxDuration = config.DefaultRecordingMaxDuration
	// DefaultFileTTL is the default retention lifetime for finalized recordings.
	DefaultFileTTL = config.DefaultRecordingFileTTL
	// DefaultFirstMediaTimeout is the default time limit waiting for initial media.
	DefaultFirstMediaTimeout = 20 * time.Second
	// DefaultSweepInterval is the default periodic TTL sweep interval.
	DefaultSweepInterval = 1 * time.Minute
	// DefaultMaxConcurrentActive is the default manager-wide active recording cap.
	DefaultMaxConcurrentActive = 4
	// DefaultPacketQueueCap is the default bounded per-session packet queue capacity.
	DefaultPacketQueueCap = 128
	// DefaultFFmpegFinalizeTimeout is the default timeout waiting for FFmpeg to
	// flush and finish (+faststart moov relocation) after closing stdin.
	DefaultFFmpegFinalizeTimeout = 30 * time.Second

	minAutoSweepInterval   = 1 * time.Second
	maxStderrCaptureBytes  = 8 << 10 // 8 KiB
	idRawBytes             = 16
	idHexLen               = idRawBytes * 2
	videoClockRate         = 90000
	audioSampleRate        = 16000
	discontinuityStepTicks = 4500              // 50 ms at 90 kHz, matching playback.TSRebaser
	maxNormalDeltaTicks    = 5 * videoClockRate // 5 s at 90 kHz
	defaultFFmpegBinary    = "ffmpeg"
)

var (
	// ErrInvalidID indicates a malformed recording identifier.
	ErrInvalidID = errors.New("recorder: invalid recording id")
	// ErrInvalidMode indicates an unsupported recording mode.
	ErrInvalidMode = errors.New("recorder: invalid recording mode")
	// ErrNotFound indicates the recording does not exist, has expired, or is not owned by the caller.
	ErrNotFound = errors.New("recorder: recording not found")
	// ErrForbidden indicates the caller lacks the permission required to access the recording.
	ErrForbidden = errors.New("recorder: recording forbidden")
	// ErrManagerClosed indicates the recording manager has been shut down.
	ErrManagerClosed = errors.New("recorder: manager closed")
	// ErrTooManyActive indicates the manager-wide concurrent active recording limit was reached.
	ErrTooManyActive = errors.New("recorder: too many concurrent recordings")
	// ErrFFmpegMissing indicates the configured ffmpeg binary could not be located.
	ErrFFmpegMissing = errors.New("recorder: ffmpeg not available")
)

// ID is a validated 32-character lowercase hexadecimal recording token (128-bit random).
type ID string

// ParseID validates that raw is an exact 32-character lowercase hexadecimal string.
func ParseID(raw string) (ID, error) {
	if len(raw) != idHexLen {
		return "", ErrInvalidID
	}
	for i := range len(raw) {
		c := raw[i]
		isDigit := c >= '0' && c <= '9'
		isHex := c >= 'a' && c <= 'f'
		if !isDigit && !isHex {
			return "", ErrInvalidID
		}
	}
	return ID(raw), nil
}

func (id ID) String() string { return string(id) }

func newRandomID(r io.Reader) (ID, error) {
	var raw [idRawBytes]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return "", fmt.Errorf("recorder: generate id: %w", err)
	}
	return ID(hex.EncodeToString(raw[:])), nil
}

// Mode selects which media tracks and output container a recording produces.
type Mode string

const (
	ModeBoth      Mode = "both"
	ModeVideoOnly Mode = "video_only"
	ModeAudioOnly Mode = "audio_only"
)

// ParseMode parses a recording mode string. An empty string defaults to ModeBoth;
// any unknown value fails fast with ErrInvalidMode.
func ParseMode(raw string) (Mode, error) {
	switch raw {
	case "", string(ModeBoth):
		return ModeBoth, nil
	case string(ModeVideoOnly):
		return ModeVideoOnly, nil
	case string(ModeAudioOnly):
		return ModeAudioOnly, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidMode, raw)
	}
}

// Valid reports whether m is one of the canonical Mode constants.
func (m Mode) Valid() bool {
	switch m {
	case ModeBoth, ModeVideoOnly, ModeAudioOnly:
		return true
	default:
		return false
	}
}

// ContentType returns the HTTP MIME type of finalized artifacts for mode m.
func (m Mode) ContentType() string {
	switch m {
	case ModeAudioOnly:
		return "audio/aac"
	default:
		return "video/mp4"
	}
}

// FileExt returns the file extension (including leading dot) for mode m.
func (m Mode) FileExt() string {
	switch m {
	case ModeAudioOnly:
		return ".aac"
	default:
		return ".mp4"
	}
}

// State represents the canonical lifecycle state of a recording session.
type State string

const (
	StateWaitingKeyframe State = "waiting_keyframe"
	StateRecording       State = "recording"
	StateFinalizing      State = "finalizing"
	StateReady           State = "ready"
	StateError           State = "error"
	StateCancelled       State = "cancelled"
)

// IsTerminal reports whether s is a final state after which no further state
// transitions will be emitted.
func (s State) IsTerminal() bool {
	switch s {
	case StateReady, StateError, StateCancelled:
		return true
	default:
		return false
	}
}

// StatusUpdate describes a recording lifecycle notification delivered via OnState.
type StatusUpdate struct {
	State      State  `json:"state"`
	Mode       Mode   `json:"mode,omitempty"`
	ID         ID     `json:"id,omitempty"`
	Filename   string `json:"filename,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
	ExpiresAt  int64  `json:"expires_at,omitempty"`
	Error      string `json:"error,omitempty"`
}

// StartOptions configures one server-side recording session.
type StartOptions struct {
	Camera            config.CameraName
	SourceKind        string
	Owner             string
	RequiredPerm      config.PermissionSet
	Mode              Mode
	FilenameTimestamp time.Time
	OnState           func(StatusUpdate)
}

// ArtifactMeta describes a finalized downloadable recording artifact.
type ArtifactMeta struct {
	ID          ID
	ContentType string
	Filename    string
	FinalizedAt time.Time
	ExpiresAt   time.Time
	Bytes       int64
	Mode        Mode
}

// Session represents one active server-side recording session. PushVideo,
// PushAudio, and MarkDiscontinuity are non-blocking and safe for concurrent use
// by media delivery goroutines.
type Session interface {
	PushVideo(au h265.AccessUnit)
	PushAudio(ulaw16k []byte)
	MarkDiscontinuity()
	Stop()
	Cancel()
	Done() <-chan struct{}
}

// FFmpegProcess abstracts a running ffmpeg subprocess for decoupled testing.
type FFmpegProcess interface {
	Stdin() io.WriteCloser
	Wait() error
	StderrTail() string
}

// FFmpegRunner abstracts locating and launching ffmpeg subprocesses.
type FFmpegRunner interface {
	Check() error
	Start(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error)
}

// BuildFFmpegArgs builds the exact argument slice passed directly to exec.CommandContext
// (never through a shell) for the given Mode and temporary .part output path.
func BuildFFmpegArgs(mode Mode, partPath string) ([]string, error) {
	switch mode {
	case ModeBoth:
		return []string{
			"-hide_banner", "-loglevel", "error",
			"-f", "matroska", "-i", "pipe:0",
			"-map", "0:v:0", "-map", "0:a:0",
			"-c:v", "copy", "-tag:v", "hvc1",
			"-c:a", "aac", "-b:a", "64k",
			"-movflags", "+faststart",
			"-f", "mp4", "-y", partPath,
		}, nil
	case ModeVideoOnly:
		return []string{
			"-hide_banner", "-loglevel", "error",
			"-f", "matroska", "-i", "pipe:0",
			"-map", "0:v:0", "-an",
			"-c:v", "copy", "-tag:v", "hvc1",
			"-movflags", "+faststart",
			"-f", "mp4", "-y", partPath,
		}, nil
	case ModeAudioOnly:
		return []string{
			"-hide_banner", "-loglevel", "error",
			"-f", "s16le", "-ar", "16000", "-ac", "1", "-i", "pipe:0",
			"-vn",
			"-c:a", "aac", "-b:a", "64k",
			"-f", "adts", "-y", partPath,
		}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrInvalidMode, mode)
	}
}

type execFFmpegRunner struct {
	binary string
}

func (r *execFFmpegRunner) Check() error {
	if _, err := exec.LookPath(r.binary); err != nil {
		return fmt.Errorf("%w: %v", ErrFFmpegMissing, err)
	}
	return nil
}

func (r *execFFmpegRunner) Start(ctx context.Context, mode Mode, partPath string) (FFmpegProcess, error) {
	args, err := BuildFFmpegArgs(mode, partPath)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, r.binary, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("recorder: ffmpeg stdin pipe: %w", err)
	}
	stderr := newLimitedTailBuffer(maxStderrCaptureBytes)
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("recorder: start ffmpeg: %w", err)
	}
	return &execFFmpegProcess{
		cmd:    cmd,
		stdin:  stdin,
		stderr: stderr,
	}, nil
}

type execFFmpegProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *limitedTailBuffer
}

func (p *execFFmpegProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *execFFmpegProcess) Wait() error           { return p.cmd.Wait() }
func (p *execFFmpegProcess) StderrTail() string    { return p.stderr.String() }

// limitedTailBuffer retains at most the last max bytes written.
type limitedTailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newLimitedTailBuffer(maxBytes int) *limitedTailBuffer {
	return &limitedTailBuffer{max: maxBytes}
}

func (b *limitedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.max <= 0 || n == 0 {
		return n, nil
	}
	if n >= b.max {
		b.buf = append(b.buf[:0], p[n-b.max:]...)
		return n, nil
	}
	if overflow := len(b.buf) + n - b.max; overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

func (b *limitedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

// Option customizes a Manager constructed with NewManager.
type Option func(*managerOptions)

type managerOptions struct {
	clk                   clock.Clock
	logger                *slog.Logger
	dir                   string
	maxDuration           time.Duration
	fileTTL               time.Duration
	firstMediaTimeout     time.Duration
	sweepInterval         time.Duration
	sweepIntervalExplicit bool
	maxConcurrentActive   int
	packetQueueCap        int
	ffmpegFinalizeTimeout time.Duration
	ffmpegPath            string
	runner                FFmpegRunner
	randReader            io.Reader
}

// WithClock overrides the clock used for monotonic timeouts, artifact TTLs, and sweeping.
func WithClock(clk clock.Clock) Option {
	return func(o *managerOptions) {
		if clk != nil {
			o.clk = clk
		}
	}
}

// WithLogger overrides the structured logger used for server-side diagnostics.
func WithLogger(logger *slog.Logger) Option {
	return func(o *managerOptions) {
		if logger != nil {
			o.logger = logger
		}
	}
}

// WithDir configures an explicit base directory for the manager's per-process
// recording subdirectory. If non-empty and creating the subdirectory fails,
// NewManager fails fast without falling back to /tmp.
func WithDir(dir string) Option {
	return func(o *managerOptions) {
		o.dir = dir
	}
}

// WithMaxDuration overrides the maximum recording duration (default 30m).
func WithMaxDuration(d time.Duration) Option {
	return func(o *managerOptions) {
		if d > 0 {
			o.maxDuration = d
		}
	}
}

// WithFileTTL overrides the finalized recording retention TTL (default 30m).
func WithFileTTL(d time.Duration) Option {
	return func(o *managerOptions) {
		if d > 0 {
			o.fileTTL = d
		}
	}
}

// WithFirstMediaTimeout overrides the timeout waiting for initial media (default 20s).
func WithFirstMediaTimeout(d time.Duration) Option {
	return func(o *managerOptions) {
		if d > 0 {
			o.firstMediaTimeout = d
		}
	}
}

// WithSweepInterval explicitly overrides the TTL sweep interval.
func WithSweepInterval(d time.Duration) Option {
	return func(o *managerOptions) {
		if d > 0 {
			o.sweepInterval = d
			o.sweepIntervalExplicit = true
		}
	}
}

// WithMaxConcurrentActive overrides the manager-wide active recording cap (default 4).
func WithMaxConcurrentActive(n int) Option {
	return func(o *managerOptions) {
		if n > 0 {
			o.maxConcurrentActive = n
		}
	}
}

// WithPacketQueueCap overrides the per-session bounded packet queue capacity (default 128).
func WithPacketQueueCap(n int) Option {
	return func(o *managerOptions) {
		if n > 0 {
			o.packetQueueCap = n
		}
	}
}

// WithFFmpegFinalizeTimeout overrides the post-EOF FFmpeg finalization timeout (default 30s).
func WithFFmpegFinalizeTimeout(d time.Duration) Option {
	return func(o *managerOptions) {
		if d > 0 {
			o.ffmpegFinalizeTimeout = d
		}
	}
}

// WithFFmpegPath overrides the ffmpeg binary name or absolute path (default "ffmpeg").
func WithFFmpegPath(path string) Option {
	return func(o *managerOptions) {
		if path != "" {
			o.ffmpegPath = path
		}
	}
}

// WithFFmpegRunner injects a custom FFmpegRunner seam (primarily for tests).
func WithFFmpegRunner(r FFmpegRunner) Option {
	return func(o *managerOptions) {
		if r != nil {
			o.runner = r
		}
	}
}

type storedArtifact struct {
	meta         ArtifactMeta
	path         string
	owner        string
	requiredPerm config.PermissionSet
}

// Manager coordinates active FFmpeg recording sessions, finalized artifact
// storage, access control, TTL expiration, and deterministic shutdown cleanup.
type Manager struct {
	clk                   clock.Clock
	logger                *slog.Logger
	recDir                string
	maxDuration           time.Duration
	fileTTL               time.Duration
	firstMediaTimeout     time.Duration
	sweepInterval         time.Duration
	maxConcurrentActive   int
	packetQueueCap        int
	ffmpegFinalizeTimeout time.Duration
	runner                FFmpegRunner
	randReader            io.Reader

	ctx    context.Context
	cancel context.CancelFunc

	mu          sync.Mutex
	closed      bool
	active      map[ID]*recordingSession
	artifacts   map[ID]*storedArtifact
	wg          sync.WaitGroup
	sweepStop   chan struct{}
	sweeperDone chan struct{}
	closeOnce   sync.Once
	closeDone   chan struct{}
	closeErr    error
}

// NewManager creates a Manager with a dedicated per-process 0700 recording
// directory and starts its background TTL sweeper.
func NewManager(opts ...Option) (*Manager, error) {
	cfg := managerOptions{
		clk:                   clock.Real(),
		logger:                slog.Default(),
		maxDuration:           DefaultMaxDuration,
		fileTTL:               DefaultFileTTL,
		firstMediaTimeout:     DefaultFirstMediaTimeout,
		sweepInterval:         DefaultSweepInterval,
		maxConcurrentActive:   DefaultMaxConcurrentActive,
		packetQueueCap:        DefaultPacketQueueCap,
		ffmpegFinalizeTimeout: DefaultFFmpegFinalizeTimeout,
		ffmpegPath:            defaultFFmpegBinary,
		randReader:            rand.Reader,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.runner == nil {
		cfg.runner = &execFFmpegRunner{binary: cfg.ffmpegPath}
	}
	if !cfg.sweepIntervalExplicit {
		cfg.sweepInterval = computeAutoSweepInterval(cfg.fileTTL)
	}

	recDir, err := resolveRecDir(cfg.dir)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		clk:                   cfg.clk,
		logger:                cfg.logger,
		recDir:                recDir,
		maxDuration:           cfg.maxDuration,
		fileTTL:               cfg.fileTTL,
		firstMediaTimeout:     cfg.firstMediaTimeout,
		sweepInterval:         cfg.sweepInterval,
		maxConcurrentActive:   cfg.maxConcurrentActive,
		packetQueueCap:        cfg.packetQueueCap,
		ffmpegFinalizeTimeout: cfg.ffmpegFinalizeTimeout,
		runner:                cfg.runner,
		randReader:            cfg.randReader,
		ctx:                   ctx,
		cancel:                cancel,
		active:                make(map[ID]*recordingSession),
		artifacts:             make(map[ID]*storedArtifact),
		sweepStop:             make(chan struct{}),
		sweeperDone:           make(chan struct{}),
		closeDone:             make(chan struct{}),
	}

	go m.runSweeper()
	return m, nil
}

func computeAutoSweepInterval(fileTTL time.Duration) time.Duration {
	interval := DefaultSweepInterval
	if half := fileTTL / 2; half < interval {
		interval = half
	}
	if interval < minAutoSweepInterval {
		interval = minAutoSweepInterval
	}
	return interval
}

func resolveRecDir(configuredDir string) (string, error) {
	if configuredDir != "" {
		dir, err := os.MkdirTemp(configuredDir, "tplink-rtc-rec-*")
		if err != nil {
			return "", fmt.Errorf("recorder: create recording dir in %q: %w", configuredDir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("recorder: chmod recording dir %q: %w", dir, err)
		}
		return dir, nil
	}

	dir, err := os.MkdirTemp("/var/tmp", "tplink-rtc-rec-*")
	if err != nil {
		dir, err = os.MkdirTemp("", "tplink-rtc-rec-*")
		if err != nil {
			return "", fmt.Errorf("recorder: create temp recording dir: %w", err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("recorder: chmod recording dir %q: %w", dir, err)
	}
	return dir, nil
}

// Start validates opts, synchronously checks FFmpeg availability, reserves an
// active slot, and starts a new recording session goroutine.
func (m *Manager) Start(opts StartOptions) (Session, error) {
	if !opts.Mode.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidMode, opts.Mode)
	}
	if err := m.runner.Check(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrManagerClosed
	}
	if len(m.active) >= m.maxConcurrentActive {
		m.mu.Unlock()
		return nil, ErrTooManyActive
	}

	id, err := newRandomID(m.randReader)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}

	ts := opts.FilenameTimestamp
	if ts.IsZero() {
		ts = m.clk.Now()
	}
	filename := buildRecordingFilename(opts.Camera, opts.SourceKind, opts.Mode, ts)
	ext := opts.Mode.FileExt()
	finalPath := filepath.Join(m.recDir, string(id)+ext)
	partPath := finalPath + ".part"

	sess := &recordingSession{
		mgr:        m,
		id:         id,
		opts:       opts,
		filename:   filename,
		mimeType:   opts.Mode.ContentType(),
		partPath:   partPath,
		finalPath:  finalPath,
		pktCh:      make(chan packetItem, m.packetQueueCap),
		stopCh:     make(chan struct{}),
		cancelCh:   make(chan struct{}),
		overflowCh: make(chan struct{}),
		doneCh:     make(chan struct{}),
	}

	m.active[id] = sess
	m.wg.Add(1)
	m.mu.Unlock()

	go sess.run()
	return sess, nil
}

// OpenArtifact validates access control and TTL expiration for id and returns a
// read-only *os.File alongside ArtifactMeta. Ownership mismatches and expired or
// unknown IDs all return ErrNotFound; revoked permissions return ErrForbidden.
func (m *Manager) OpenArtifact(id ID, authEnabled bool, owner string, perms config.PermissionSet) (*os.File, ArtifactMeta, error) {
	if _, err := ParseID(string(id)); err != nil {
		return nil, ArtifactMeta{}, ErrNotFound
	}

	var expiredPath string
	var openPath string
	var meta ArtifactMeta

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ArtifactMeta{}, ErrNotFound
	}
	art, ok := m.artifacts[id]
	if !ok {
		m.mu.Unlock()
		return nil, ArtifactMeta{}, ErrNotFound
	}
	if isExpired(m.clk.Now(), art.meta.ExpiresAt) {
		delete(m.artifacts, id)
		expiredPath = art.path
		m.mu.Unlock()
		_ = os.Remove(expiredPath)
		return nil, ArtifactMeta{}, ErrNotFound
	}
	if authEnabled && art.owner != owner {
		m.mu.Unlock()
		return nil, ArtifactMeta{}, ErrNotFound
	}
	if art.requiredPerm != 0 && !perms.Has(art.requiredPerm) {
		m.mu.Unlock()
		return nil, ArtifactMeta{}, ErrForbidden
	}
	openPath = art.path
	meta = art.meta
	m.mu.Unlock()

	f, err := os.Open(openPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ArtifactMeta{}, ErrNotFound
		}
		return nil, ArtifactMeta{}, fmt.Errorf("recorder: open artifact %s: %w", id, err)
	}
	return f, meta, nil
}

// Close cancels all active recordings, waits for every active recording and the
// TTL sweeper to exit, and removes ONLY the manager's per-process recording
// subdirectory. Close is idempotent and safe for concurrent callers.
func (m *Manager) Close() error {
	m.closeOnce.Do(func() {
		defer close(m.closeDone)

		m.mu.Lock()
		m.closed = true
		activeCopy := make([]*recordingSession, 0, len(m.active))
		for _, s := range m.active {
			activeCopy = append(activeCopy, s)
		}
		m.mu.Unlock()

		m.cancel()
		close(m.sweepStop)
		for _, s := range activeCopy {
			s.Cancel()
		}

		m.wg.Wait()
		<-m.sweeperDone

		m.mu.Lock()
		clear(m.artifacts)
		m.mu.Unlock()

		m.closeErr = os.RemoveAll(m.recDir)
	})
	<-m.closeDone
	return m.closeErr
}

func (m *Manager) runSweeper() {
	defer close(m.sweeperDone)
	ticker := m.clk.NewTicker(m.sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.sweepStop:
			return
		case <-ticker.C():
			m.sweepExpired()
		}
	}
}

func (m *Manager) sweepExpired() {
	now := m.clk.Now()
	var expiredPaths []string

	m.mu.Lock()
	for id, art := range m.artifacts {
		if isExpired(now, art.meta.ExpiresAt) {
			expiredPaths = append(expiredPaths, art.path)
			delete(m.artifacts, id)
		}
	}
	m.mu.Unlock()

	for _, p := range expiredPaths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.logger.Warn("failed to remove expired recording", "path", p, "error", err)
		}
	}
}

func (m *Manager) releaseActive(id ID) {
	m.mu.Lock()
	delete(m.active, id)
	m.mu.Unlock()
}

func isExpired(now, expiresAt time.Time) bool {
	return !now.Before(expiresAt)
}

type packetKind uint8

const (
	pktVideo packetKind = iota
	pktAudio
	pktDiscontinuity
)

type packetItem struct {
	kind  packetKind
	au    h265.AccessUnit
	audio []byte
}

type sessionAbortReason uint8

const (
	abortNone sessionAbortReason = iota
	abortCancelled
	abortOverflowed
)

type recordingSession struct {
	mgr       *Manager
	id        ID
	opts      StartOptions
	filename  string
	mimeType  string
	partPath  string
	finalPath string

	pktCh      chan packetItem
	stopCh     chan struct{}
	cancelCh   chan struct{}
	overflowCh chan struct{}
	doneCh     chan struct{}

	closedOrStopping atomic.Bool

	cancelMu     sync.Mutex
	stopping     bool
	cancelled    bool
	overflowed   bool
	ffmpegCancel context.CancelFunc
}

func (s *recordingSession) PushVideo(au h265.AccessUnit) {
	if s.opts.Mode == ModeAudioOnly || s.closedOrStopping.Load() {
		return
	}
	select {
	case s.pktCh <- packetItem{kind: pktVideo, au: au}:
	default:
		s.triggerOverflow()
	}
}

func (s *recordingSession) PushAudio(ulaw16k []byte) {
	if s.opts.Mode == ModeVideoOnly || len(ulaw16k) == 0 || s.closedOrStopping.Load() {
		return
	}
	select {
	case s.pktCh <- packetItem{kind: pktAudio, audio: ulaw16k}:
	default:
		s.triggerOverflow()
	}
}

func (s *recordingSession) MarkDiscontinuity() {
	if s.opts.Mode == ModeAudioOnly || s.closedOrStopping.Load() {
		return
	}
	select {
	case s.pktCh <- packetItem{kind: pktDiscontinuity}:
	default:
		s.triggerOverflow()
	}
}

func (s *recordingSession) Stop() {
	s.cancelMu.Lock()
	if s.stopping || s.cancelled || s.overflowed {
		s.cancelMu.Unlock()
		return
	}
	s.stopping = true
	s.closedOrStopping.Store(true)
	s.cancelMu.Unlock()
	close(s.stopCh)
}

func (s *recordingSession) Cancel() {
	s.cancelMu.Lock()
	if s.cancelled {
		s.cancelMu.Unlock()
		return
	}
	s.cancelled = true
	s.closedOrStopping.Store(true)
	fn := s.ffmpegCancel
	s.cancelMu.Unlock()
	if fn != nil {
		fn()
	}
	close(s.cancelCh)
}

func (s *recordingSession) Done() <-chan struct{} {
	return s.doneCh
}

func (s *recordingSession) isCancelled() bool {
	select {
	case <-s.cancelCh:
		return true
	default:
		return false
	}
}

func (s *recordingSession) isOverflowed() bool {
	select {
	case <-s.overflowCh:
		return true
	default:
		return false
	}
}

func (s *recordingSession) triggerOverflow() {
	s.cancelMu.Lock()
	if s.stopping || s.cancelled || s.overflowed {
		s.cancelMu.Unlock()
		return
	}
	s.overflowed = true
	s.closedOrStopping.Store(true)
	fn := s.ffmpegCancel
	s.cancelMu.Unlock()
	if fn != nil {
		fn()
	}
	close(s.overflowCh)
}

func (s *recordingSession) emit(u StatusUpdate) {
	if s.opts.OnState != nil {
		s.opts.OnState(u)
	}
}

func (s *recordingSession) emitTerminalError(msg string) {
	s.cancelMu.Lock()
	s.stopping = true
	s.closedOrStopping.Store(true)
	s.cancelMu.Unlock()
	s.mgr.releaseActive(s.id)
	s.emit(StatusUpdate{
		State: StateError,
		Mode:  s.opts.Mode,
		ID:    s.id,
		Error: msg,
	})
}

func (s *recordingSession) emitTerminalCancelled() {
	s.cancelMu.Lock()
	s.stopping = true
	s.closedOrStopping.Store(true)
	s.cancelMu.Unlock()
	s.mgr.releaseActive(s.id)
	s.emit(StatusUpdate{
		State: StateCancelled,
		Mode:  s.opts.Mode,
		ID:    s.id,
	})
}

func (s *recordingSession) registerFFmpegCancel(cancel context.CancelFunc) sessionAbortReason {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if s.cancelled {
		return abortCancelled
	}
	if s.overflowed {
		return abortOverflowed
	}
	s.ffmpegCancel = cancel
	return abortNone
}

func (s *recordingSession) beginFinalizing() sessionAbortReason {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if s.cancelled {
		return abortCancelled
	}
	if s.overflowed {
		return abortOverflowed
	}
	s.stopping = true
	s.closedOrStopping.Store(true)
	return abortNone
}

func (s *recordingSession) run() {
	defer func() {
		s.closedOrStopping.Store(true)
		s.mgr.releaseActive(s.id)
		s.mgr.wg.Done()
		close(s.doneCh)
	}()

	if s.isCancelled() {
		return
	}

	s.emit(StatusUpdate{
		State: StateWaitingKeyframe,
		Mode:  s.opts.Mode,
		ID:    s.id,
	})

	// Phase 1: Wait for first valid media (keyframe with valid PS for video modes,
	// or first non-empty audio chunk for audio_only).
	firstTimer := s.mgr.clk.NewTimer(s.mgr.firstMediaTimeout)
	var firstAU h265.AccessUnit
	var firstAudio []byte
	gotFirst := false

	for !gotFirst {
		// Prioritize Cancel/Overflow/Stop over queued media packets.
		select {
		case <-s.cancelCh:
			firstTimer.Stop()
			return
		case <-s.overflowCh:
			firstTimer.Stop()
			s.emitTerminalError("recording writer too slow")
			return
		case <-s.stopCh:
			firstTimer.Stop()
			s.emitTerminalCancelled()
			return
		default:
		}

		select {
		case <-s.cancelCh:
			firstTimer.Stop()
			return
		case <-s.stopCh:
			firstTimer.Stop()
			s.emitTerminalCancelled()
			return
		case <-s.overflowCh:
			firstTimer.Stop()
			s.emitTerminalError("recording writer too slow")
			return
		case <-firstTimer.C():
			s.emitTerminalError("timed out waiting for media")
			return
		case pkt := <-s.pktCh:
			switch s.opts.Mode {
			case ModeAudioOnly:
				if pkt.kind == pktAudio && len(pkt.audio) > 0 {
					firstAudio = pkt.audio
					gotFirst = true
				}
			case ModeBoth, ModeVideoOnly:
				if pkt.kind == pktVideo && pkt.au.IsKeyframe && pkt.au.ParameterSets.Valid() {
					firstAU = pkt.au
					gotFirst = true
				}
			}
		}
	}
	firstTimer.Stop()

	// Phase 2: Validate HEVC parameter sets (before launching FFmpeg) and start FFmpeg.
	var (
		hvcc                []byte
		spsInfo             SPSInfo
		firstSample         []byte
		initialPS           h265.ParameterSets
		lastVideoTS         uint32
		unwrappedVideoTicks int64
		totalAudioSamples   int64
		rearmKeyframeGate   bool
		mkv                 *MKVWriter
		pcmScratch          []byte
	)

	if s.opts.Mode != ModeAudioOnly {
		var err error
		hvcc, spsInfo, err = BuildHVCC(firstAU.ParameterSets)
		if err != nil {
			s.mgr.logger.Warn("recorder rejected invalid HEVC parameter sets", "camera", s.opts.Camera, "error", err)
			s.emitTerminalError("invalid video stream parameters")
			return
		}
		firstSample = PackHVCCSample(firstAU.NALUs)
		if len(firstSample) == 0 {
			s.emitTerminalError("keyframe contains no video slices")
			return
		}
		initialPS = firstAU.ParameterSets.Clone()
	}

	ffmpegCtx, ffmpegCancel := context.WithCancel(s.mgr.ctx)
	switch s.registerFFmpegCancel(ffmpegCancel) {
	case abortCancelled:
		ffmpegCancel()
		return
	case abortOverflowed:
		ffmpegCancel()
		s.emitTerminalError("recording writer too slow")
		return
	}
	defer ffmpegCancel()

	proc, err := s.mgr.runner.Start(ffmpegCtx, s.opts.Mode, s.partPath)
	if err != nil {
		if s.isCancelled() {
			return
		}
		if s.isOverflowed() {
			s.emitTerminalError("recording writer too slow")
			return
		}
		s.mgr.logger.Warn("recorder failed to start ffmpeg", "camera", s.opts.Camera, "mode", s.opts.Mode, "error", err)
		s.emitTerminalError("failed to start recorder")
		return
	}

	abortProc := func() {
		ffmpegCancel()
		_ = proc.Stdin().Close()
		_ = proc.Wait()
		_ = os.Remove(s.partPath)
	}

	handleWriteError := func(stage string, err error) {
		abortProc()
		if s.isCancelled() {
			return
		}
		if s.isOverflowed() {
			s.emitTerminalError("recording writer too slow")
			return
		}
		s.mgr.logger.Warn("recorder write failed", "camera", s.opts.Camera, "stage", stage, "error", err, "stderr", proc.StderrTail())
		s.emitTerminalError("recording writer failed")
	}

	if s.opts.Mode == ModeAudioOnly {
		pcmScratch = decodeULawToS16LE(firstAudio, pcmScratch)
		if _, err := proc.Stdin().Write(pcmScratch); err != nil {
			handleWriteError("initial_audio", err)
			return
		}
		totalAudioSamples = int64(len(firstAudio))
	} else {
		mkv = NewMKVWriter(proc.Stdin())
		if err := mkv.WriteHeader(hvcc, spsInfo.Width, spsInfo.Height, s.opts.Mode == ModeBoth); err != nil {
			handleWriteError("mkv_header", err)
			return
		}
		if err := mkv.WriteVideo(0, firstSample, true); err != nil {
			handleWriteError("initial_keyframe", err)
			return
		}
		lastVideoTS = firstAU.Timestamp
	}

	if s.isCancelled() {
		abortProc()
		return
	}
	if s.isOverflowed() {
		abortProc()
		s.emitTerminalError("recording writer too slow")
		return
	}

	// Phase 3: Active recording loop bounded by monotonic maxDuration timer.
	maxDurTimer := s.mgr.clk.NewTimer(s.mgr.maxDuration)
	defer maxDurTimer.Stop()

	s.emit(StatusUpdate{
		State:    StateRecording,
		Mode:     s.opts.Mode,
		ID:       s.id,
		Filename: s.filename,
		MimeType: s.mimeType,
	})

	computeDurationMS := func() int64 {
		videoMS := (unwrappedVideoTicks * 1000) / videoClockRate
		audioMS := (totalAudioSamples * 1000) / audioSampleRate
		switch s.opts.Mode {
		case ModeAudioOnly:
			return audioMS
		case ModeVideoOnly:
			return videoMS
		default:
			if audioMS > videoMS {
				return audioMS
			}
			return videoMS
		}
	}

	processPacket := func(pkt packetItem) (wantFinalize bool, fatal bool) {
		if s.opts.Mode == ModeAudioOnly {
			if pkt.kind != pktAudio || len(pkt.audio) == 0 {
				return false, false
			}
			pcmScratch = decodeULawToS16LE(pkt.audio, pcmScratch)
			if _, err := proc.Stdin().Write(pcmScratch); err != nil {
				handleWriteError("audio", err)
				return false, true
			}
			totalAudioSamples += int64(len(pkt.audio))
			return false, false
		}

		switch pkt.kind {
		case pktDiscontinuity:
			rearmKeyframeGate = true

		case pktVideo:
			au := pkt.au
			if au.IsKeyframe && au.ParameterSets.Valid() && !au.ParameterSets.Equal(initialPS) {
				return true, false
			}
			sample := PackHVCCSample(au.NALUs)
			if len(sample) == 0 {
				return false, false
			}
			if rearmKeyframeGate {
				if !au.IsKeyframe || !au.ParameterSets.Valid() {
					return false, false
				}
				rearmKeyframeGate = false
				unwrappedVideoTicks += discontinuityStepTicks
				lastVideoTS = au.Timestamp
			} else {
				delta := uint32(au.Timestamp - lastVideoTS)
				if delta > maxNormalDeltaTicks {
					if au.IsKeyframe && au.ParameterSets.Valid() {
						unwrappedVideoTicks += discontinuityStepTicks
						lastVideoTS = au.Timestamp
					} else {
						rearmKeyframeGate = true
						return false, false
					}
				} else if delta == 0 {
					unwrappedVideoTicks++
				} else {
					unwrappedVideoTicks += int64(delta)
					lastVideoTS = au.Timestamp
				}
			}

			ptsMs := (unwrappedVideoTicks * 1000) / videoClockRate
			if err := mkv.WriteVideo(ptsMs, sample, au.IsKeyframe); err != nil {
				handleWriteError("video", err)
				return false, true
			}

		case pktAudio:
			if s.opts.Mode != ModeBoth || rearmKeyframeGate || len(pkt.audio) == 0 {
				return false, false
			}
			ptsMs := (totalAudioSamples * 1000) / audioSampleRate
			pcmScratch = decodeULawToS16LE(pkt.audio, pcmScratch)
			if err := mkv.WriteAudio(ptsMs, pcmScratch); err != nil {
				handleWriteError("audio", err)
				return false, true
			}
			totalAudioSamples += int64(len(pkt.audio))
		}
		return false, false
	}

	drainQueuedOnStop := func() bool {
		for {
			if s.isCancelled() {
				abortProc()
				return false
			}
			select {
			case pkt := <-s.pktCh:
				wantFinalize, fatal := processPacket(pkt)
				if fatal {
					return false
				}
				if wantFinalize {
					return true
				}
			default:
				return true
			}
		}
	}

	finalizeRequested := false
	for !finalizeRequested {
		// Prioritize Cancel and Overflow (both already killed ffmpegCtx) over Stop/MaxDuration.
		select {
		case <-s.cancelCh:
			abortProc()
			return
		case <-s.overflowCh:
			abortProc()
			s.emitTerminalError("recording writer too slow")
			return
		case <-maxDurTimer.C():
			finalizeRequested = true
			continue
		default:
		}

		select {
		case <-s.cancelCh:
			abortProc()
			return
		case <-s.overflowCh:
			abortProc()
			s.emitTerminalError("recording writer too slow")
			return
		case <-s.stopCh:
			if !drainQueuedOnStop() {
				return
			}
			finalizeRequested = true
		case <-maxDurTimer.C():
			finalizeRequested = true
		case pkt := <-s.pktCh:
			wantFinalize, fatal := processPacket(pkt)
			if fatal {
				return
			}
			if wantFinalize {
				finalizeRequested = true
			}
		}
	}

	// Atomically claim Phase 4 finalization under cancelMu so a late overflow
	// can never kill FFmpeg once finalization begins.
	switch s.beginFinalizing() {
	case abortCancelled:
		abortProc()
		return
	case abortOverflowed:
		abortProc()
		s.emitTerminalError("recording writer too slow")
		return
	}

	// Phase 4: Finalization — close FFmpeg stdin, wait with finalize timeout and
	// live Cancel() responsiveness, atomically rename .part -> final, register artifact.
	durationMS := computeDurationMS()
	s.emit(StatusUpdate{
		State:      StateFinalizing,
		Mode:       s.opts.Mode,
		ID:         s.id,
		Filename:   s.filename,
		MimeType:   s.mimeType,
		DurationMS: durationMS,
	})

	_ = proc.Stdin().Close()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- proc.Wait()
	}()

	finTimer := s.mgr.clk.NewTimer(s.mgr.ffmpegFinalizeTimeout)
	var waitErr error
	timedOut := false

	select {
	case waitErr = <-waitDone:
		finTimer.Stop()
	case <-finTimer.C():
		timedOut = true
		ffmpegCancel()
		waitErr = <-waitDone
	case <-s.cancelCh:
		finTimer.Stop()
		ffmpegCancel()
		<-waitDone
		_ = os.Remove(s.partPath)
		return
	}

	if s.isCancelled() {
		_ = os.Remove(s.partPath)
		return
	}

	if waitErr != nil {
		_ = os.Remove(s.partPath)
		s.mgr.logger.Warn("ffmpeg finalize failed",
			"camera", s.opts.Camera,
			"mode", s.opts.Mode,
			"timed_out", timedOut,
			"error", waitErr,
			"stderr", proc.StderrTail(),
		)
		if timedOut {
			s.emitTerminalError("recording finalization timed out")
		} else {
			s.emitTerminalError("recording encoder failed")
		}
		return
	}

	fi, err := os.Stat(s.partPath)
	if err != nil || fi.Size() <= 0 {
		_ = os.Remove(s.partPath)
		s.emitTerminalError("recording produced empty file")
		return
	}

	if err := os.Rename(s.partPath, s.finalPath); err != nil {
		_ = os.Remove(s.partPath)
		s.mgr.logger.Warn("failed to finalize recording file", "camera", s.opts.Camera, "error", err)
		s.emitTerminalError("failed to save recording")
		return
	}

	now := s.mgr.clk.Now()
	expiresAt := now.Add(s.mgr.fileTTL)

	s.mgr.mu.Lock()
	if mClosed := s.mgr.closed; mClosed {
		delete(s.mgr.active, s.id)
		s.mgr.mu.Unlock()
		_ = os.Remove(s.finalPath)
		return
	}
	s.mgr.artifacts[s.id] = &storedArtifact{
		meta: ArtifactMeta{
			ID:          s.id,
			ContentType: s.mimeType,
			Filename:    s.filename,
			FinalizedAt: now,
			ExpiresAt:   expiresAt,
			Bytes:       fi.Size(),
			Mode:        s.opts.Mode,
		},
		path:         s.finalPath,
		owner:        s.opts.Owner,
		requiredPerm: s.opts.RequiredPerm,
	}
	delete(s.mgr.active, s.id)
	s.mgr.mu.Unlock()

	s.emit(StatusUpdate{
		State:      StateReady,
		Mode:       s.opts.Mode,
		ID:         s.id,
		Filename:   s.filename,
		MimeType:   s.mimeType,
		DurationMS: durationMS,
		Bytes:      fi.Size(),
		ExpiresAt:  expiresAt.Unix(),
	})
}

func decodeULawToS16LE(ulaw []byte, dst []byte) []byte {
	need := len(ulaw) * 2
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	for i, u := range ulaw {
		binary.LittleEndian.PutUint16(dst[i*2:], uint16(audio.DecodeULawSample(u)))
	}
	return dst
}

func buildRecordingFilename(cam config.CameraName, sourceKind string, mode Mode, ts time.Time) string {
	camPart := sanitizeFilename(string(cam))
	if camPart == "" {
		camPart = "camera"
	}
	kindPart := sanitizeFilename(sourceKind)
	if kindPart == "" {
		kindPart = "live"
	}
	return fmt.Sprintf("%s_%s_%s%s", camPart, kindPart, ts.Format("20060102_150405"), mode.FileExt())
}

// FormatContentDisposition formats an RFC 6266 / RFC 5987 Content-Disposition
// attachment header with both a safe ASCII fallback filename and a UTF-8
// percent-encoded filename* parameter.
func FormatContentDisposition(filename string) string {
	sanitized := sanitizeFilename(filename)
	if sanitized == "" {
		sanitized = "recording.mp4"
	}
	asciiFallback := buildASCIIFallbackFilename(sanitized)
	encoded := rfc5987Encode(sanitized)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, asciiFallback, encoded)
}

func sanitizeFilename(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		if r == '/' || r == '\\' || r == '"' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func buildASCIIFallbackFilename(sanitized string) string {
	ext := ""
	stem := sanitized
	if idx := strings.LastIndexByte(sanitized, '.'); idx >= 0 {
		candidateExt := sanitized[idx:]
		if isSafeASCIIExt(candidateExt) {
			ext = candidateExt
			stem = sanitized[:idx]
		}
	}

	var b strings.Builder
	b.Grow(len(stem))
	for i := range len(stem) {
		c := stem[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('_')
		}
	}

	asciiStem := b.String()
	// If non-ASCII leading characters (e.g. "厨房_live_20260401_120000") were stripped
	// leaving a leading underscore, prepend "recording" so the fallback reads
	// "recording_live_20260401_120000.mp4".
	if strings.HasPrefix(asciiStem, "_") {
		asciiStem = "recording" + asciiStem
	}
	asciiStem = strings.Trim(asciiStem, ".")
	if !hasASCIIAlphaNum(asciiStem) {
		asciiStem = "recording"
	}
	return asciiStem + ext
}

func isSafeASCIIExt(ext string) bool {
	if len(ext) < 2 || len(ext) > 10 || ext[0] != '.' {
		return false
	}
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func hasASCIIAlphaNum(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			return true
		}
	}
	return false
}

// rfc5987Encode percent-encodes s strictly according to RFC 5987 §3.2.1 attr-char.
func rfc5987Encode(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i := range len(s) {
		c := s[i]
		if isRFC5987AttrChar(c) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
		}
	}
	return b.String()
}

func isRFC5987AttrChar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '!', '#', '$', '&', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}
