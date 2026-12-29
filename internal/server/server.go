package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/netheril96/tplink-rtc/internal/auth"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/hub"
	"github.com/netheril96/tplink-rtc/internal/playback"
	"github.com/netheril96/tplink-rtc/internal/ptz"
	"github.com/netheril96/tplink-rtc/internal/recorder"
	"github.com/netheril96/tplink-rtc/internal/rtc"
	"github.com/netheril96/tplink-rtc/internal/server/www"
	"github.com/netheril96/tplink-rtc/internal/tplinkhttp"
	"github.com/pion/webrtc/v4"
)

const (
	httpReadHeaderTimeout      = 5 * time.Second
	httpIdleTimeout            = 60 * time.Second
	maxPTZBodyBytes            = 4 << 10   // 4 KiB
	maxWSMessageBytes          = 256 << 10 // 256 KiB
	wsWriteTimeout             = 5 * time.Second
	defaultPlaybackIdleTimeout = 30 * time.Minute
)

// umaskMu serializes process-wide syscall.Umask calls during UDS creation so
// concurrent tests or servers never race on the process umask.
var umaskMu sync.Mutex

// RecordingService coordinates server-side recording sessions and downloadable
// artifact retrieval. *recorder.Manager implements RecordingService directly.
type RecordingService interface {
	Start(opts recorder.StartOptions) (recorder.Session, error)
	OpenArtifact(id recorder.ID, authEnabled bool, owner string, perms config.PermissionSet) (*os.File, recorder.ArtifactMeta, error)
}

// Option customizes a Server constructed with New.
type Option func(*serverOptions)

type serverOptions struct {
	logger              *slog.Logger
	clk                 clock.Clock
	playbackIdleTimeout time.Duration
	recorder            RecordingService
	lensMaskCtrl        tplinkhttp.LensMaskController
}

// WithLogger overrides the structured logger used by Server.
func WithLogger(l *slog.Logger) Option {
	return func(o *serverOptions) {
		if l != nil {
			o.logger = l
		}
	}
}

// WithClock overrides the clock used for playback WS idle timers.
func WithClock(clk clock.Clock) Option {
	return func(o *serverOptions) {
		if clk != nil {
			o.clk = clk
		}
	}
}

// WithPlaybackIdleTimeout overrides the non-playing idle timeout for
// /api/playback/ws sessions (default 30m). Non-positive values are ignored.
func WithPlaybackIdleTimeout(d time.Duration) Option {
	return func(o *serverOptions) {
		if d > 0 {
			o.playbackIdleTimeout = d
		}
	}
}

// WithRecorder injects a RecordingService for WebSocket recording signaling and
// /api/recordings/{id} downloads.
func WithRecorder(rec RecordingService) Option {
	return func(o *serverOptions) {
		if rec != nil {
			o.recorder = rec
		}
	}
}

// WithLensMask injects a LensMaskController for GET/POST /api/lens-mask.
func WithLensMask(ctrl tplinkhttp.LensMaskController) Option {
	return func(o *serverOptions) {
		if ctrl != nil {
			o.lensMaskCtrl = ctrl
		}
	}
}

// Server serves the embedded PWA UI, auth endpoints, REST APIs, and canonical
// WebSocket WebRTC signaling over optional TCP and Unix Domain Socket listeners.
type Server struct {
	cfg                 *config.Config
	guard               *auth.Guard
	hub                 *hub.Hub
	rtcEngine           *rtc.Engine
	ptzCtrl             ptz.Controller
	discoverer          tplinkhttp.Discoverer
	lensMaskCtrl        tplinkhttp.LensMaskController
	playbackSvc         playback.Service
	rec                 RecordingService
	clk                 clock.Clock
	playbackIdleTimeout time.Duration
	logger              *slog.Logger
	handler             http.Handler

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu        sync.Mutex
	started   bool
	tcpLn     net.Listener
	tcpSrv    *http.Server
	unixLn    *net.UnixListener
	unixSrv   *http.Server
	unixPath  string
	unixStat  fs.FileInfo
	serveWG   sync.WaitGroup
	serveErrs chan error

	wsMu      sync.Mutex
	wsClosing bool
	wsWG      sync.WaitGroup

	shutdownOnce sync.Once
	shutdownErr  error
}

// New constructs a Server without opening any network listeners yet. Call Start
// to bind the configured TCP and/or Unix Domain Socket listeners.
func New(
	cfg *config.Config,
	guard *auth.Guard,
	h *hub.Hub,
	rtcEngine *rtc.Engine,
	ptzCtrl ptz.Controller,
	discoverer tplinkhttp.Discoverer,
	playbackSvc playback.Service,
	opts ...Option,
) (*Server, error) {
	if cfg == nil {
		return nil, errors.New("server: config is required")
	}
	if cfg.HTTP.Listen == "" && cfg.HTTP.UnixListen == "" {
		return nil, errors.New("server: at least one of http.listen or http.unix_listen must be configured")
	}
	if guard == nil {
		return nil, errors.New("server: auth guard is required")
	}
	if h == nil {
		return nil, errors.New("server: hub is required")
	}
	if rtcEngine == nil {
		return nil, errors.New("server: rtc engine is required")
	}
	if ptzCtrl == nil {
		return nil, errors.New("server: ptz controller is required")
	}
	if discoverer == nil {
		return nil, errors.New("server: discoverer is required")
	}
	if playbackSvc == nil {
		return nil, errors.New("server: playback service is required")
	}

	o := serverOptions{
		logger:              slog.Default(),
		clk:                 clock.Real(),
		playbackIdleTimeout: defaultPlaybackIdleTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	lensMaskCtrl := o.lensMaskCtrl
	if lensMaskCtrl == nil {
		if ctrl, ok := discoverer.(tplinkhttp.LensMaskController); ok {
			lensMaskCtrl = ctrl
		}
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:                 cfg,
		guard:               guard,
		hub:                 h,
		rtcEngine:           rtcEngine,
		ptzCtrl:             ptzCtrl,
		discoverer:          discoverer,
		lensMaskCtrl:        lensMaskCtrl,
		playbackSvc:         playbackSvc,
		rec:                 o.recorder,
		clk:                 o.clk,
		playbackIdleTimeout: o.playbackIdleTimeout,
		logger:              o.logger,
		rootCtx:             rootCtx,
		rootCancel:          rootCancel,
		serveErrs:           make(chan error, 2),
	}
	s.handler = s.buildHandler()
	return s, nil
}

// Handler returns the assembled HTTP handler (wrapped with auth middleware).
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Start binds all configured listeners (failing fast on any bind error and
// closing already-opened listeners on partial failure) and starts serving HTTP.
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.rootCtx.Err() != nil {
		return errors.New("server: already shut down")
	}
	if s.started {
		return errors.New("server: already started")
	}

	var (
		tcpLn    net.Listener
		unixLn   *net.UnixListener
		unixStat fs.FileInfo
		err      error
	)

	if s.cfg.HTTP.Listen != "" {
		tcpLn, err = net.Listen("tcp", s.cfg.HTTP.Listen)
		if err != nil {
			return fmt.Errorf("server: listen tcp %q: %w", s.cfg.HTTP.Listen, err)
		}
	}

	if s.cfg.HTTP.UnixListen != "" {
		mode := s.cfg.HTTP.UnixMode
		if mode == 0 {
			mode = config.DefaultUnixMode
		}
		unixLn, unixStat, err = listenUnixSafe(s.cfg.HTTP.UnixListen, mode.FileMode())
		if err != nil {
			if tcpLn != nil {
				_ = tcpLn.Close()
			}
			return fmt.Errorf("server: listen unix %q: %w", s.cfg.HTTP.UnixListen, err)
		}
	}

	s.tcpLn = tcpLn
	s.unixLn = unixLn
	s.unixPath = s.cfg.HTTP.UnixListen
	s.unixStat = unixStat
	s.started = true

	if tcpLn != nil {
		srv := &http.Server{
			Handler:           s.handler,
			ReadHeaderTimeout: httpReadHeaderTimeout,
			IdleTimeout:       httpIdleTimeout,
		}
		s.tcpSrv = srv
		s.serveWG.Add(1)
		go func() {
			defer s.serveWG.Done()
			if err := srv.Serve(tcpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.recordServeErr(fmt.Errorf("tcp serve: %w", err))
			}
		}()
	}

	if unixLn != nil {
		srv := &http.Server{
			Handler:           s.handler,
			ReadHeaderTimeout: httpReadHeaderTimeout,
			IdleTimeout:       httpIdleTimeout,
			ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
				return auth.ContextWithUnixTransport(ctx)
			},
		}
		s.unixSrv = srv
		s.serveWG.Add(1)
		go func() {
			defer s.serveWG.Done()
			if err := srv.Serve(unixLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.recordServeErr(fmt.Errorf("unix serve: %w", err))
			}
		}()
	}

	return nil
}

// TCPAddr returns the bound TCP address, or "" if TCP listening is not enabled.
func (s *Server) TCPAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tcpLn == nil {
		return ""
	}
	return s.tcpLn.Addr().String()
}

// UnixPath returns the bound UDS socket path, or "" if UDS listening is not enabled.
func (s *Server) UnixPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unixLn == nil {
		return ""
	}
	return s.unixPath
}

// Errors returns a channel that receives unexpected fatal listener serve errors.
func (s *Server) Errors() <-chan error {
	return s.serveErrs
}

// Shutdown gracefully stops all HTTP listeners, closes all active WebSocket
// sessions and their WebRTC peers/hub handles, and safely removes the UDS
// socket only if os.SameFile confirms it is still the socket we created.
// Shutdown is idempotent.
func (s *Server) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.shutdownOnce.Do(func() {
		s.wsMu.Lock()
		s.wsClosing = true
		s.wsMu.Unlock()

		s.rootCancel()

		s.mu.Lock()
		tcpSrv := s.tcpSrv
		unixSrv := s.unixSrv
		unixPath := s.unixPath
		unixStat := s.unixStat
		s.mu.Unlock()

		var errs []error
		if tcpSrv != nil {
			if err := tcpSrv.Shutdown(ctx); err != nil {
				errs = append(errs, err)
				_ = tcpSrv.Close()
			}
		}
		if unixSrv != nil {
			if err := unixSrv.Shutdown(ctx); err != nil {
				errs = append(errs, err)
				_ = unixSrv.Close()
			}
		}

		s.serveWG.Wait()
		s.wsWG.Wait()

		if unixPath != "" && unixStat != nil {
			if curStat, err := os.Lstat(unixPath); err == nil && os.SameFile(unixStat, curStat) {
				if rmErr := os.Remove(unixPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					errs = append(errs, rmErr)
				}
			}
		}

		s.shutdownErr = errors.Join(errs...)
	})
	return s.shutdownErr
}

func (s *Server) recordServeErr(err error) {
	select {
	case s.serveErrs <- err:
	default:
	}
}

// listenUnixSafe checks Lstat (refusing to unlink non-socket files/symlinks),
// removes a stale socket if present, eliminates the pre-chmod race window via
// serialized umask(0077) -> bind -> chmod -> restore, disables automatic unlink
// on close, and captures the created socket's FileInfo for SameFile shutdown.
func listenUnixSafe(path string, mode fs.FileMode) (*net.UnixListener, fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, nil, fmt.Errorf("existing path %q is not a Unix socket (mode %s)", path, info.Mode())
		}
		if err := os.Remove(path); err != nil {
			return nil, nil, fmt.Errorf("remove stale socket %q: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("lstat %q: %w", path, err)
	}

	var (
		uln         *net.UnixListener
		createdStat fs.FileInfo
	)
	err = func() error {
		umaskMu.Lock()
		defer umaskMu.Unlock()

		oldMask := syscall.Umask(0o077)
		defer syscall.Umask(oldMask)

		ln, listenErr := net.Listen("unix", path)
		if listenErr != nil {
			return listenErr
		}

		var ok bool
		uln, ok = ln.(*net.UnixListener)
		if !ok {
			_ = ln.Close()
			return errors.New("unexpected non-UnixListener from unix listen")
		}
		uln.SetUnlinkOnClose(false)

		if chmodErr := os.Chmod(path, mode); chmodErr != nil {
			_ = uln.Close()
			_ = os.Remove(path)
			return fmt.Errorf("chmod %q to %04o: %w", path, mode, chmodErr)
		}

		var statErr error
		createdStat, statErr = os.Lstat(path)
		if statErr != nil {
			_ = uln.Close()
			_ = os.Remove(path)
			return fmt.Errorf("lstat created socket %q: %w", path, statErr)
		}
		return nil
	}()
	if err != nil {
		return nil, nil, err
	}
	return uln, createdStat, nil
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/login", s.guard.HandleLogin)
	mux.HandleFunc("/logout", s.guard.HandleLogout)
	mux.Handle("/api/streams", s.requireAnyPermission(config.PermAll, http.HandlerFunc(s.handleStreams)))
	mux.Handle("/api/lens-mask", s.requireAnyPermission(config.PermAll, http.HandlerFunc(s.handleLensMask)))
	mux.Handle("/api/webrtc/ice", s.requireAnyPermission(config.PermLive|config.PermPlayback, http.HandlerFunc(s.handleWebRTCICE)))
	mux.Handle("/api/ptz", s.guard.RequirePermission(config.PermPTZ, http.HandlerFunc(s.handlePTZ)))
	mux.Handle("/api/ptz/zoom", s.guard.RequirePermission(config.PermPTZ, http.HandlerFunc(s.handlePTZZoom)))
	mux.Handle("/api/ws", s.guard.RequirePermission(config.PermLive, http.HandlerFunc(s.handleWS)))
	mux.Handle("/api/playback/dates", s.guard.RequirePermission(config.PermPlayback, http.HandlerFunc(s.handlePlaybackDates)))
	mux.Handle("/api/playback/events", s.guard.RequirePermission(config.PermPlayback, http.HandlerFunc(s.handlePlaybackEvents)))
	mux.Handle("/api/playback/ws", s.guard.RequirePermission(config.PermPlayback, http.HandlerFunc(s.handlePlaybackWS)))
	mux.Handle("/api/recordings/", s.requireAnyPermission(config.PermLive|config.PermPlayback, http.HandlerFunc(s.handleRecordingDownload)))
	mux.HandleFunc("/", s.handleStatic)
	return s.guard.Middleware(mux)
}

func (s *Server) requireAnyPermission(mask config.PermissionSet, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perms := auth.IdentityFromContext(r.Context()).Permissions
		if mask == 0 || (perms&mask) == 0 {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type permissionsResponse struct {
	Live     bool `json:"live"`
	Talk     bool `json:"talk"`
	PTZ      bool `json:"ptz"`
	Playback bool `json:"playback"`
	Mask     bool `json:"mask"`
}

type streamCameraInfo struct {
	Talk     bool `json:"talk"`
	PTZ      bool `json:"ptz"`
	Playback bool `json:"playback"`
}

type streamsResponse struct {
	AuthEnabled bool                                   `json:"auth_enabled"`
	Username    string                                 `json:"username,omitempty"`
	Permissions permissionsResponse                    `json:"permissions"`
	Cameras     map[config.CameraName]streamCameraInfo `json:"cameras"`
}

func (s *Server) handleStreams(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	id := auth.IdentityFromContext(r.Context())
	perms := id.Permissions
	canLive := perms.Has(config.PermLive)
	canTalk := perms.Has(config.PermTalk)
	canPTZ := perms.Has(config.PermPTZ)
	canPlayback := perms.Has(config.PermPlayback)
	canMask := perms.Has(config.PermMask)

	rawStreams := s.hub.Streams()
	cameras := make(map[config.CameraName]streamCameraInfo, len(rawStreams))
	for name, info := range rawStreams {
		cameras[name] = streamCameraInfo{
			Talk:     info.Talk && canTalk,
			PTZ:      info.PTZ && canPTZ,
			Playback: canPlayback,
		}
	}

	writeJSON(w, r, http.StatusOK, streamsResponse{
		AuthEnabled: s.guard.Enabled(),
		Username:    id.Username,
		Permissions: permissionsResponse{
			Live:     canLive,
			Talk:     canTalk,
			PTZ:      canPTZ,
			Playback: canPlayback,
			Mask:     canMask,
		},
		Cameras: cameras,
	})
}

type lensMaskRequest struct {
	Name    string `json:"name"`
	Enabled *bool  `json:"enabled"`
}

type lensMaskResponse struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) handleLensMask(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	switch r.Method {
	case http.MethodGet:
		camName, err := config.ParseCameraName(r.URL.Query().Get("src"))
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if _, ok := s.cfg.Cameras[camName]; !ok {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		if s.lensMaskCtrl == nil {
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}

		enabled, err := s.lensMaskCtrl.GetLensMask(r.Context(), camName)
		if err != nil {
			s.writeLensMaskError(w, r, camName, "get", err)
			return
		}
		writeJSON(w, r, http.StatusOK, lensMaskResponse{Enabled: enabled})

	case http.MethodPost:
		if !auth.IdentityFromContext(r.Context()).Permissions.Has(config.PermMask) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if err := s.guard.CheckMutationOrigin(r); err != nil {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxPTZBodyBytes)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()

		var req lensMaskRequest
		if err := dec.Decode(&req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if req.Enabled == nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}

		camName, err := config.ParseCameraName(req.Name)
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if _, ok := s.cfg.Cameras[camName]; !ok {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		if s.lensMaskCtrl == nil {
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
			return
		}

		if err := s.lensMaskCtrl.SetLensMask(r.Context(), camName, *req.Enabled); err != nil {
			s.writeLensMaskError(w, r, camName, "set", err)
			return
		}
		writeJSON(w, r, http.StatusOK, lensMaskResponse{Enabled: *req.Enabled})

	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) writeLensMaskError(w http.ResponseWriter, r *http.Request, cam config.CameraName, op string, err error) {
	switch {
	case errors.Is(err, tplinkhttp.ErrCameraNotFound):
		http.Error(w, "Not Found", http.StatusNotFound)
	case errors.Is(err, tplinkhttp.ErrAuthCooldown):
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
	default:
		if !(errors.Is(err, context.Canceled) && r.Context().Err() != nil) {
			s.logger.Warn("lens mask request failed", "op", op, "camera", cam, "err", err)
		}
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
	}
}

type iceServerJSON struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

func (s *Server) handleWebRTCICE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	servers := s.rtcEngine.ICEServers()
	out := make([]iceServerJSON, 0, len(servers))
	for _, srv := range servers {
		cred, _ := srv.Credential.(string)
		out = append(out, iceServerJSON{
			URLs:       srv.URLs,
			Username:   srv.Username,
			Credential: cred,
		})
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	writeJSON(w, r, http.StatusOK, out)
}

type ptzRequest struct {
	Name string  `json:"name"`
	P    float64 `json:"p"`
	T    float64 `json:"t"`
	Z    float64 `json:"z"`
}

func (s *Server) handlePTZ(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	if err := s.guard.CheckMutationOrigin(r); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxPTZBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	var req ptzRequest
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	camName, err := config.ParseCameraName(req.Name)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	if err := s.ptzCtrl.Move(r.Context(), camName, req.P, req.T, req.Z); err != nil {
		switch {
		case errors.Is(err, ptz.ErrCameraNotFound):
			http.Error(w, "Not Found", http.StatusNotFound)
		case errors.Is(err, ptz.ErrPTZDisabled), errors.Is(err, ptz.ErrInvalidMove):
			http.Error(w, "Bad Request", http.StatusBadRequest)
		default:
			s.logger.Warn("ptz move failed", "camera", camName, "err", err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		}
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

type ptzZoomRequest struct {
	Name      string `json:"name"`
	Direction string `json:"direction"`
}

type ptzZoomResponse struct {
	Zoom     float64 `json:"zoom"`
	Level    int     `json:"level"`
	MaxLevel int     `json:"max_level"`
}

func (s *Server) handlePTZZoom(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	switch r.Method {
	case http.MethodGet:
		camName, err := config.ParseCameraName(r.URL.Query().Get("src"))
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		status, err := s.ptzCtrl.GetZoom(r.Context(), camName)
		if err != nil {
			s.writePTZZoomError(w, camName, "get", err)
			return
		}
		writeJSON(w, r, http.StatusOK, ptzZoomResponse{
			Zoom:     status.Zoom,
			Level:    status.Level,
			MaxLevel: status.MaxLevel,
		})

	case http.MethodPost:
		if err := s.guard.CheckMutationOrigin(r); err != nil {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxPTZBodyBytes)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()

		var req ptzZoomRequest
		if err := dec.Decode(&req); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}

		camName, err := config.ParseCameraName(req.Name)
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		dir, err := ptz.ParseZoomDirection(req.Direction)
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}

		status, err := s.ptzCtrl.StepZoom(r.Context(), camName, dir)
		if err != nil {
			s.writePTZZoomError(w, camName, "step", err)
			return
		}
		writeJSON(w, r, http.StatusOK, ptzZoomResponse{
			Zoom:     status.Zoom,
			Level:    status.Level,
			MaxLevel: status.MaxLevel,
		})

	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) writePTZZoomError(w http.ResponseWriter, cam config.CameraName, op string, err error) {
	switch {
	case errors.Is(err, ptz.ErrCameraNotFound):
		http.Error(w, "Not Found", http.StatusNotFound)
	case errors.Is(err, ptz.ErrPTZDisabled), errors.Is(err, ptz.ErrInvalidZoomDirection):
		http.Error(w, "Bad Request", http.StatusBadRequest)
	default:
		s.logger.Warn("ptz zoom failed", "op", op, "camera", cam, "err", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
	}
}

type playbackDatesResponse struct {
	Dates []string `json:"dates"`
}

func (s *Server) handlePlaybackDates(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	q := r.URL.Query()
	camName, err := config.ParseCameraName(q.Get("src"))
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	dates, err := tplinkhttp.ParseDateRange(q.Get("start"), q.Get("end"))
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	tz, err := tplinkhttp.ParseTimezoneOffset(q.Get("tz"))
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	bypassCache, err := parseBoolQueryParam(q.Get("refresh"))
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if _, ok := s.cfg.Cameras[camName]; !ok {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	found, err := s.discoverer.SearchDates(r.Context(), camName, dates, tz, bypassCache)
	if err != nil {
		s.writeDiscoveryError(w, camName, "dates", err)
		return
	}
	if found == nil {
		found = []string{}
	}
	writeJSON(w, r, http.StatusOK, playbackDatesResponse{Dates: found})
}

type playbackEventsResponse struct {
	Events []tplinkhttp.Event `json:"events"`
}

func (s *Server) handlePlaybackEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	q := r.URL.Query()
	camName, err := config.ParseCameraName(q.Get("src"))
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	startUnix, err := strconv.ParseInt(q.Get("start"), 10, 64)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	endUnix, err := strconv.ParseInt(q.Get("end"), 10, 64)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	window, err := tplinkhttp.ParseTimeRange(startUnix, endUnix)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	bypassCache, err := parseBoolQueryParam(q.Get("refresh"))
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if _, ok := s.cfg.Cameras[camName]; !ok {
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	events, err := s.discoverer.GetEvents(r.Context(), camName, window, bypassCache)
	if err != nil {
		s.writeDiscoveryError(w, camName, "events", err)
		return
	}
	if events == nil {
		events = []tplinkhttp.Event{}
	}
	writeJSON(w, r, http.StatusOK, playbackEventsResponse{Events: events})
}

func parseBoolQueryParam(raw string) (bool, error) {
	switch raw {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	default:
		return false, fmt.Errorf("invalid boolean query parameter %q", raw)
	}
}

func (s *Server) handleRecordingDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Cache-Control", "private, no-store")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	rawID := strings.TrimPrefix(r.URL.Path, "/api/recordings/")
	id, err := recorder.ParseID(rawID)
	if err != nil {
		w.Header().Set("Cache-Control", "private, no-store")
		http.NotFound(w, r)
		return
	}

	if s.rec == nil {
		w.Header().Set("Cache-Control", "private, no-store")
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}

	identity := auth.IdentityFromContext(r.Context())
	file, meta, err := s.rec.OpenArtifact(id, s.guard.Enabled(), identity.Username, identity.Permissions)
	if err != nil {
		w.Header().Set("Cache-Control", "private, no-store")
		switch {
		case errors.Is(err, recorder.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, recorder.ErrForbidden):
			http.Error(w, "Forbidden", http.StatusForbidden)
		default:
			s.logger.Warn("failed to open recording artifact", "id", id, "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}
		return
	}
	defer func() { _ = file.Close() }()

	w.Header().Set("Content-Type", meta.ContentType)
	w.Header().Set("Content-Disposition", recorder.FormatContentDisposition(meta.Filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, meta.Filename, meta.FinalizedAt, file)
}

func (s *Server) writeDiscoveryError(w http.ResponseWriter, cam config.CameraName, op string, err error) {
	switch {
	case errors.Is(err, tplinkhttp.ErrInvalidRange), errors.Is(err, tplinkhttp.ErrInvalidTimezone):
		http.Error(w, "Bad Request", http.StatusBadRequest)
	case errors.Is(err, tplinkhttp.ErrCameraNotFound):
		http.Error(w, "Not Found", http.StatusNotFound)
	case errors.Is(err, tplinkhttp.ErrAuthCooldown):
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
	default:
		s.logger.Warn("playback discovery failed", "op", op, "camera", cam, "err", err)
		http.Error(w, "Bad Gateway", http.StatusBadGateway)
	}
}

type staticAsset struct {
	file            string
	contentType     string
	cacheControl    string
	requiredPerm    config.PermissionSet
	requiredAnyPerm config.PermissionSet
	exempt          bool
}

var staticAssets = map[string]staticAsset{
	"/":                     {file: "index.html", contentType: "text/html; charset=utf-8", cacheControl: "no-cache"},
	"/index.html":           {file: "index.html", contentType: "text/html; charset=utf-8", cacheControl: "no-cache"},
	"/app.css":              {file: "app.css", contentType: "text/css; charset=utf-8", cacheControl: "no-cache"},
	"/app.js":               {file: "app.js", contentType: "text/javascript; charset=utf-8", cacheControl: "no-cache"},
	"/capture.js":           {file: "capture.js", contentType: "text/javascript; charset=utf-8", cacheControl: "no-cache", requiredAnyPerm: config.PermLive | config.PermPlayback},
	"/live_view.js":         {file: "live_view.js", contentType: "text/javascript; charset=utf-8", cacheControl: "no-cache", requiredPerm: config.PermLive},
	"/playback_view.js":     {file: "playback_view.js", contentType: "text/javascript; charset=utf-8", cacheControl: "no-cache", requiredPerm: config.PermPlayback},
	"/manifest.webmanifest": {file: "manifest.webmanifest", contentType: "application/manifest+json", cacheControl: "no-cache", exempt: true},
	"/icon.svg":             {file: "icon.svg", contentType: "image/svg+xml", cacheControl: "public, max-age=86400", exempt: true},
	"/icon-180.png":         {file: "icon-180.png", contentType: "image/png", cacheControl: "public, max-age=86400", exempt: true},
	"/icon-192.png":         {file: "icon-192.png", contentType: "image/png", cacheControl: "public, max-age=86400", exempt: true},
	"/icon-512.png":         {file: "icon-512.png", contentType: "image/png", cacheControl: "public, max-age=86400", exempt: true},
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	asset, ok := staticAssets[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !asset.exempt {
		perms := auth.IdentityFromContext(r.Context()).Permissions
		if asset.requiredPerm != 0 && !perms.Has(asset.requiredPerm) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if asset.requiredAnyPerm != 0 && (perms&asset.requiredAnyPerm) == 0 {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if asset.requiredPerm == 0 && asset.requiredAnyPerm == 0 && perms == 0 {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	data, err := fs.ReadFile(www.FS, asset.file)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", asset.contentType)
	w.Header().Set("Cache-Control", asset.cacheControl)
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// --- WebSocket Signaling ---

type wsInboundMsg struct {
	Type          string  `json:"type"`
	SDP           string  `json:"sdp,omitempty"`
	Candidate     string  `json:"candidate,omitempty"`
	SDPMid        *string `json:"sdpMid,omitempty"`
	SDPMLineIndex *uint16 `json:"sdpMLineIndex,omitempty"`
	Mode          string  `json:"mode,omitempty"`
}

type wsAnswerMsg struct {
	Type string `json:"type"`
	SDP  string `json:"sdp"`
}

type wsCandidateMsg struct {
	Type          string  `json:"type"`
	Candidate     string  `json:"candidate"`
	SDPMid        *string `json:"sdpMid,omitempty"`
	SDPMLineIndex *uint16 `json:"sdpMLineIndex,omitempty"`
}

type wsTalkStateMsg struct {
	Type   string         `json:"type"`
	Active bool           `json:"active"`
	Reason hub.TalkReason `json:"reason"`
	Error  string         `json:"error,omitempty"`
}

type wsRecordStateMsg struct {
	Type       string         `json:"type"`
	State      recorder.State `json:"state"`
	Mode       recorder.Mode  `json:"mode,omitempty"`
	ID         recorder.ID    `json:"id,omitempty"`
	Filename   string         `json:"filename,omitempty"`
	MimeType   string         `json:"mime_type,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
	Bytes      int64          `json:"bytes,omitempty"`
	ExpiresAt  int64          `json:"expires_at,omitempty"`
	Error      string         `json:"error,omitempty"`
}

type wsErrorMsg struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

var (
	errRecordingAlreadyActive = errors.New("recording already in progress")
	errRecordingSessionClosed = errors.New("recording session closed")
	errPlaybackNotPlaying     = errors.New("playback must be playing to start recording")
	errPlaybackSpeedChanged   = errors.New("playback speed changed while starting recording")
)

type activeWSRecording struct {
	sess            recorder.Session
	detachFn        func()
	detached        bool
	stopRequested   bool
	cancelRequested bool
	terminated      bool
}

func (a *activeWSRecording) takeDetachLocked() func() {
	a.detached = true
	fn := a.detachFn
	a.detachFn = nil
	return fn
}

// wsRecordingCoordinator owns at most one active server-side recording per
// WebSocket connection. Its mutex is a leaf lock and is never held across
// startFn, media-tap detach, recorder Stop/Cancel, or WebSocket JSON writes.
type wsRecordingCoordinator struct {
	writer wsJSONWriter

	mu     sync.Mutex
	active *activeWSRecording
	closed bool
	wg     sync.WaitGroup
}

func newWSRecordingCoordinator(writer wsJSONWriter) *wsRecordingCoordinator {
	return &wsRecordingCoordinator{writer: writer}
}

func (c *wsRecordingCoordinator) Start(
	startFn func(onState func(recorder.StatusUpdate)) (recorder.Session, func(), error),
) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errRecordingSessionClosed
	}
	if c.active != nil {
		c.mu.Unlock()
		return errRecordingAlreadyActive
	}
	entry := &activeWSRecording{}
	c.active = entry
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()

	onState := func(st recorder.StatusUpdate) {
		var detachFn func()
		c.mu.Lock()
		if st.State == recorder.StateFinalizing || st.State.IsTerminal() {
			detachFn = entry.takeDetachLocked()
		}
		suppressEmit := c.closed || entry.cancelRequested
		c.mu.Unlock()

		// Detach the media tap before releasing c.active so a subsequent
		// recording on the same WS can never race with this detach.
		if detachFn != nil {
			detachFn()
		}

		if st.State.IsTerminal() {
			c.mu.Lock()
			entry.terminated = true
			if c.active == entry {
				c.active = nil
			}
			suppressEmit = suppressEmit || c.closed || entry.cancelRequested
			c.mu.Unlock()
		}

		if suppressEmit {
			return
		}
		_ = c.writer.writeJSON(wsRecordStateMsg{
			Type:       "record/state",
			State:      st.State,
			Mode:       st.Mode,
			ID:         st.ID,
			Filename:   st.Filename,
			MimeType:   st.MimeType,
			DurationMS: st.DurationMS,
			Bytes:      st.Bytes,
			ExpiresAt:  st.ExpiresAt,
			Error:      st.Error,
		})
	}

	sess, detach, err := startFn(onState)
	if err != nil {
		c.mu.Lock()
		entry.terminated = true
		entry.detached = true
		if c.active == entry {
			c.active = nil
		}
		c.mu.Unlock()
		if detach != nil {
			detach()
		}
		return err
	}

	var (
		callDetach func()
		doCancel   bool
		doStop     bool
	)
	c.mu.Lock()
	entry.sess = sess
	if entry.detached || entry.terminated || entry.cancelRequested || entry.stopRequested || c.closed {
		entry.detached = true
		callDetach = detach
	} else {
		entry.detachFn = detach
	}
	if c.closed || entry.cancelRequested {
		doCancel = true
		if c.active == entry {
			c.active = nil
		}
	} else if entry.stopRequested && !entry.terminated {
		doStop = true
		c.wg.Add(1)
	}
	c.mu.Unlock()

	if callDetach != nil {
		callDetach()
	}
	if doCancel {
		sess.Cancel()
		<-sess.Done()
		return errRecordingSessionClosed
	}
	if doStop {
		go func() {
			defer c.wg.Done()
			sess.Stop()
		}()
	}
	return nil
}

func (c *wsRecordingCoordinator) Stop() {
	c.mu.Lock()
	if c.closed || c.active == nil {
		c.mu.Unlock()
		return
	}
	entry := c.active
	if entry.stopRequested || entry.cancelRequested || entry.terminated {
		c.mu.Unlock()
		return
	}
	entry.stopRequested = true
	detachFn := entry.takeDetachLocked()
	sess := entry.sess
	if sess != nil {
		c.wg.Add(1)
	}
	c.mu.Unlock()

	if detachFn != nil {
		detachFn()
	}
	if sess != nil {
		go func() {
			defer c.wg.Done()
			sess.Stop()
		}()
	}
}

func (c *wsRecordingCoordinator) CancelAndWait() {
	c.mu.Lock()
	c.closed = true
	entry := c.active
	c.active = nil
	var detachFn func()
	var sess recorder.Session
	if entry != nil {
		entry.cancelRequested = true
		detachFn = entry.takeDetachLocked()
		sess = entry.sess
	}
	c.mu.Unlock()

	if detachFn != nil {
		detachFn()
	}
	if sess != nil {
		sess.Cancel()
		<-sess.Done()
	}
	c.wg.Wait()
}

type playbackSinkGuard struct {
	pbSess  playback.Session
	mu      sync.Mutex
	current recorder.Session
}

func (g *playbackSinkGuard) attach(sess recorder.Session) {
	g.mu.Lock()
	g.current = sess
	g.pbSess.SetRawMediaSink(sess)
	g.mu.Unlock()
}

func (g *playbackSinkGuard) detach(sess recorder.Session) {
	g.mu.Lock()
	if g.current == sess {
		g.current = nil
		g.pbSess.SetRawMediaSink(nil)
	}
	g.mu.Unlock()
}

func clientRecordStartError(err error) string {
	switch {
	case errors.Is(err, errRecordingAlreadyActive):
		return errRecordingAlreadyActive.Error()
	case errors.Is(err, errPlaybackNotPlaying):
		return errPlaybackNotPlaying.Error()
	case errors.Is(err, errPlaybackSpeedChanged):
		return errPlaybackSpeedChanged.Error()
	case errors.Is(err, recorder.ErrFFmpegMissing):
		return "recorder unavailable (ffmpeg missing)"
	case errors.Is(err, recorder.ErrTooManyActive):
		return "too many concurrent recordings"
	case errors.Is(err, recorder.ErrManagerClosed):
		return "recording unavailable"
	case errors.Is(err, recorder.ErrInvalidMode):
		return err.Error()
	default:
		return "failed to start recording"
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := s.guard.CheckWSOrigin(r); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	rawSrc := r.URL.Query().Get("src")
	camName, err := config.ParseCameraName(rawSrc)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.hub.Streams()[camName]; !ok {
		http.NotFound(w, r)
		return
	}

	s.wsMu.Lock()
	if s.wsClosing {
		s.wsMu.Unlock()
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	s.wsWG.Add(1)
	s.wsMu.Unlock()

	upgrader := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(req *http.Request) bool {
			return s.guard.CheckWSOrigin(req) == nil
		},
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.wsWG.Done()
		return
	}

	identity := auth.IdentityFromContext(r.Context())
	allowTalk := identity.Permissions.Has(config.PermTalk)

	defer s.wsWG.Done()
	s.serveWS(conn, camName, allowTalk, identity.Username)
}

type wsWriter struct {
	conn      *websocket.Conn
	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
}

func (w *wsWriter) writeJSON(v any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return net.ErrClosed
	}
	_ = w.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	return w.conn.WriteJSON(v)
}

func (w *wsWriter) close() {
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		_ = w.conn.Close()
	})
}

const maxPendingServerCandidates = 128

type wsJSONWriter interface {
	writeJSON(v any) error
}

type candidateGatePhase uint8

const (
	candidateGateBuffering candidateGatePhase = iota
	candidateGateFlushing
	candidateGateOpen
	candidateGateClosed
)

// wsCandidateGate buffers server-side trickle ICE candidates gathered during
// the initial HandleOffer until the initial webrtc/answer has been written to
// the WebSocket, then flushes buffered candidates in FIFO order before opening
// direct pass-through. Its mutex is a leaf lock and is never held across
// writeJSON.
type wsCandidateGate struct {
	writer wsJSONWriter

	mu    sync.Mutex
	phase candidateGatePhase
	buf   []wsCandidateMsg
}

func newWSCandidateGate(writer wsJSONWriter) *wsCandidateGate {
	return &wsCandidateGate{
		writer: writer,
		phase:  candidateGateBuffering,
	}
}

func (g *wsCandidateGate) emit(cand wsCandidateMsg) {
	g.mu.Lock()
	switch g.phase {
	case candidateGateClosed:
		g.mu.Unlock()
		return
	case candidateGateBuffering, candidateGateFlushing:
		if len(g.buf) < maxPendingServerCandidates {
			g.buf = append(g.buf, cand)
		}
		g.mu.Unlock()
		return
	case candidateGateOpen:
		g.mu.Unlock()
		_ = g.writer.writeJSON(cand)
	}
}

func (g *wsCandidateGate) sendAnswerAndFlush(answer wsAnswerMsg) error {
	g.mu.Lock()
	switch g.phase {
	case candidateGateClosed:
		g.mu.Unlock()
		return net.ErrClosed
	case candidateGateFlushing:
		g.mu.Unlock()
		return errors.New("server: concurrent sendAnswerAndFlush while flushing")
	case candidateGateOpen:
		g.mu.Unlock()
		if err := g.writer.writeJSON(answer); err != nil {
			g.close()
			return err
		}
		return nil
	case candidateGateBuffering:
		g.phase = candidateGateFlushing
		g.mu.Unlock()
	}

	if err := g.writer.writeJSON(answer); err != nil {
		g.close()
		return err
	}

	for {
		g.mu.Lock()
		if g.phase == candidateGateClosed {
			g.mu.Unlock()
			return net.ErrClosed
		}
		if len(g.buf) == 0 {
			g.phase = candidateGateOpen
			g.mu.Unlock()
			return nil
		}
		batch := g.buf
		g.buf = nil
		g.mu.Unlock()

		for _, cand := range batch {
			if g.isClosed() {
				return net.ErrClosed
			}
			if err := g.writer.writeJSON(cand); err != nil {
				g.close()
				return err
			}
		}
	}
}

func (g *wsCandidateGate) close() {
	g.mu.Lock()
	g.phase = candidateGateClosed
	g.buf = nil
	g.mu.Unlock()
}

func (g *wsCandidateGate) isClosed() bool {
	g.mu.Lock()
	closed := g.phase == candidateGateClosed
	g.mu.Unlock()
	return closed
}

// talkCoordinator coalesces rapid talk start/stop transitions onto a single
// worker goroutine, cancels any in-flight MULTITRANS dial immediately on stop
// without blocking the WS read loop, and prevents misleading error/stopped
// transitions when talk is stopped mid-dial or torn down due to OnTalkError.
type talkCoordinator struct {
	mu           sync.Mutex
	desired      bool
	hasDesired   bool
	closed       bool
	dialCancel   context.CancelFunc
	abortedByUsr bool
	suppressStop bool
	signal       chan struct{}
}

func newTalkCoordinator() *talkCoordinator {
	return &talkCoordinator{signal: make(chan struct{}, 1)}
}

func (tc *talkCoordinator) wake() {
	select {
	case tc.signal <- struct{}{}:
	default:
	}
}

func (tc *talkCoordinator) setDesired(active bool) {
	tc.mu.Lock()
	if tc.closed {
		tc.mu.Unlock()
		return
	}
	tc.desired = active
	tc.hasDesired = true
	if active {
		tc.suppressStop = false
	} else if tc.dialCancel != nil {
		tc.abortedByUsr = true
		tc.dialCancel()
	}
	tc.mu.Unlock()
	tc.wake()
}

func (tc *talkCoordinator) stopForError() {
	tc.mu.Lock()
	if tc.closed {
		tc.mu.Unlock()
		return
	}
	tc.desired = false
	tc.hasDesired = true
	tc.suppressStop = true
	if tc.dialCancel != nil {
		tc.abortedByUsr = true
		tc.dialCancel()
	}
	tc.mu.Unlock()
	tc.wake()
}

func (tc *talkCoordinator) beginDial(cancel context.CancelFunc) bool {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.closed || !tc.desired {
		return false
	}
	tc.abortedByUsr = false
	tc.dialCancel = cancel
	return true
}

func (tc *talkCoordinator) endDial(succeeded bool) {
	tc.mu.Lock()
	tc.dialCancel = nil
	if succeeded {
		tc.abortedByUsr = false
	}
	tc.mu.Unlock()
}

func (tc *talkCoordinator) takeAbortedByUser() bool {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if !tc.abortedByUsr {
		return false
	}
	tc.abortedByUsr = false
	return true
}

func (tc *talkCoordinator) takeSuppressStop() bool {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if !tc.suppressStop {
		return false
	}
	tc.suppressStop = false
	return true
}

func (tc *talkCoordinator) close() {
	tc.mu.Lock()
	if tc.closed {
		tc.mu.Unlock()
		return
	}
	tc.closed = true
	if tc.dialCancel != nil {
		tc.dialCancel()
	}
	tc.mu.Unlock()
	tc.wake()
}

func (tc *talkCoordinator) nextDesired() (bool, bool) {
	for {
		tc.mu.Lock()
		if tc.closed {
			tc.mu.Unlock()
			return false, false
		}
		if tc.hasDesired {
			active := tc.desired
			tc.hasDesired = false
			tc.mu.Unlock()
			return active, true
		}
		tc.mu.Unlock()
		<-tc.signal
	}
}

func (s *Server) serveWS(conn *websocket.Conn, cam config.CameraName, allowTalk bool, owner string) {
	conn.SetReadLimit(maxWSMessageBytes)
	writer := &wsWriter{conn: conn}
	candGate := newWSCandidateGate(writer)
	defer candGate.close()
	recCoord := newWSRecordingCoordinator(writer)

	sessCtx, sessCancel := context.WithCancel(s.rootCtx)
	defer sessCancel()

	// Ensure server shutdown or peer failure immediately unblocks ReadMessage.
	ctxWatchDone := make(chan struct{})
	go func() {
		defer close(ctxWatchDone)
		<-sessCtx.Done()
		candGate.close()
		writer.close()
	}()
	defer func() {
		sessCancel()
		candGate.close()
		writer.close()
		<-ctxWatchDone
	}()

	var (
		peerPtr   atomic.Pointer[rtc.Peer]
		talkCoord *talkCoordinator
	)

	peerCallbacks := rtc.PeerCallbacks{
		AllowTalk: allowTalk,
		OnICECandidate: func(cand webrtc.ICECandidateInit) {
			if cand.Candidate == "" {
				return
			}
			candGate.emit(wsCandidateMsg{
				Type:          "webrtc/candidate",
				Candidate:     cand.Candidate,
				SDPMid:        cand.SDPMid,
				SDPMLineIndex: cand.SDPMLineIndex,
			})
		},
		OnConnectionState: func(state webrtc.PeerConnectionState) {
			if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
				sessCancel()
			}
		},
	}

	if allowTalk {
		talkCoord = newTalkCoordinator()
		peerCallbacks.OnTalkActiveChange = func(active bool) {
			talkCoord.setDesired(active)
		}
		peerCallbacks.OnTalkError = func(talkErr error) {
			talkCoord.stopForError()
			if p := peerPtr.Load(); p != nil {
				p.StopTalk()
			}
			_ = writer.writeJSON(wsTalkStateMsg{
				Type:   "talk/state",
				Active: false,
				Reason: hub.TalkReasonError,
				Error:  talkErr.Error(),
			})
		}
	}

	peer, err := s.rtcEngine.NewPeer(peerCallbacks)
	if err != nil {
		_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "failed to initialize WebRTC peer"})
		return
	}
	peerPtr.Store(peer)

	var onTalkState func(hub.TalkState)
	if allowTalk {
		onTalkState = func(st hub.TalkState) {
			if !st.Active {
				if st.Reason == hub.TalkReasonError && talkCoord.takeAbortedByUser() {
					// User cancelled an in-flight dial via talk/stop or OnTalkError.
					if talkCoord.takeSuppressStop() {
						return
					}
					st = hub.TalkState{Active: false, Reason: hub.TalkReasonStopped}
				} else if st.Reason == hub.TalkReasonStopped && talkCoord.takeSuppressStop() {
					return
				} else if st.Reason == hub.TalkReasonPreempted || st.Reason == hub.TalkReasonError {
					peer.StopTalk()
				}
			}
			_ = writer.writeJSON(wsTalkStateMsg{
				Type:   "talk/state",
				Active: st.Active,
				Reason: st.Reason,
				Error:  st.Error,
			})
		}
	}

	vh, err := s.hub.AddViewer(
		cam,
		peer,
		func() {
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "viewer too slow"})
			sessCancel()
		},
		onTalkState,
	)
	if err != nil {
		_ = peer.Close()
		_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "camera unavailable"})
		return
	}

	var talkWG sync.WaitGroup
	if allowTalk {
		// Wire talk Opus sink once immediately: both Peer.talkActive and
		// Hub.writeTalkOpus gate packet delivery cleanly, preventing initial Opus
		// drops and preemption races.
		peer.SetTalkSink(vh.WriteTalkOpus)

		talkWG.Add(1)
		go func() {
			defer talkWG.Done()
			for {
				active, ok := talkCoord.nextDesired()
				if !ok || sessCtx.Err() != nil {
					return
				}
				if active {
					dialCtx, dialCancel := context.WithCancel(sessCtx)
					if !talkCoord.beginDial(dialCancel) {
						dialCancel()
						continue
					}
					err := vh.StartTalk(dialCtx)
					talkCoord.endDial(err == nil)
					dialCancel()
					if err != nil {
						peer.StopTalk()
					}
				} else {
					vh.StopTalk()
				}
			}
		}()
	}

	// Deterministic teardown order (LIFO relative to earlier defers):
	// 1. Cancel sessCtx + close WS (aborts any in-flight StartTalk dial)
	// 2. Cancel active recording (detaches hub tap, stops ffmpeg, waits)
	// 3. Close peer (stops OnTrack + OnTalkActiveChange callbacks)
	// 4. Stop and join talk worker (if started)
	// 5. Close ViewerHandle (removes viewer from hub + stops talk if held)
	defer func() {
		sessCancel()
		candGate.close()
		writer.close()
		recCoord.CancelAndWait()
		_ = peer.Close()
		if talkCoord != nil {
			talkCoord.close()
			talkWG.Wait()
		}
		vh.Close()
	}()

	offerNegotiated := false
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if msgType != websocket.TextMessage {
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "unsupported WebSocket frame type"})
			return
		}

		var msg wsInboundMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "malformed signaling JSON"})
			return
		}

		switch msg.Type {
		case "webrtc/offer":
			if msg.SDP == "" {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "empty SDP offer"})
				if !offerNegotiated {
					return
				}
				continue
			}
			answerSDP, err := peer.HandleOffer(msg.SDP)
			if err != nil {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: err.Error()})
				if !offerNegotiated {
					return
				}
				continue
			}
			offerNegotiated = true
			if err := candGate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: answerSDP}); err != nil {
				return
			}

		case "webrtc/candidate":
			if msg.Candidate == "" {
				continue
			}
			if err := peer.AddICECandidate(webrtc.ICECandidateInit{
				Candidate:     msg.Candidate,
				SDPMid:        msg.SDPMid,
				SDPMLineIndex: msg.SDPMLineIndex,
			}); err != nil {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: err.Error()})
			}

		case "talk/stop":
			if talkCoord == nil {
				continue
			}
			// Non-blocking: cancels any in-flight dial immediately and schedules
			// teardown on the talk worker without stalling the WS read loop.
			talkCoord.setDesired(false)
			peer.StopTalk()

		case "record/start":
			if s.rec == nil {
				_ = writer.writeJSON(wsRecordStateMsg{
					Type:  "record/state",
					State: recorder.StateError,
					Error: "recording unavailable",
				})
				continue
			}
			mode, err := recorder.ParseMode(msg.Mode)
			if err != nil {
				_ = writer.writeJSON(wsRecordStateMsg{
					Type:  "record/state",
					State: recorder.StateError,
					Error: err.Error(),
				})
				continue
			}
			if err := recCoord.Start(func(onState func(recorder.StatusUpdate)) (recorder.Session, func(), error) {
				sess, startErr := s.rec.Start(recorder.StartOptions{
					Camera:       cam,
					SourceKind:   "live",
					Owner:        owner,
					RequiredPerm: config.PermLive,
					Mode:         mode,
					OnState:      onState,
				})
				if startErr != nil {
					return nil, nil, startErr
				}
				recHandle, addErr := s.hub.AddRecorder(cam, sess)
				if addErr != nil {
					sess.Cancel()
					<-sess.Done()
					return nil, nil, addErr
				}
				return sess, recHandle.Close, nil
			}); err != nil && !errors.Is(err, errRecordingSessionClosed) {
				clientErr := clientRecordStartError(err)
				if clientErr == "failed to start recording" {
					s.logger.Warn("failed to start live recording", "camera", cam, "mode", mode, "err", err)
				}
				_ = writer.writeJSON(wsRecordStateMsg{
					Type:  "record/state",
					State: recorder.StateError,
					Mode:  mode,
					Error: clientErr,
				})
			}

		case "record/stop":
			recCoord.Stop()

		default:
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: fmt.Sprintf("unknown message type %q", msg.Type)})
			return
		}
	}
}

// --- Playback WebSocket Signaling ---

type playbackWSInboundMsg struct {
	Type          string  `json:"type"`
	SDP           string  `json:"sdp,omitempty"`
	Candidate     string  `json:"candidate,omitempty"`
	SDPMid        *string `json:"sdpMid,omitempty"`
	SDPMLineIndex *uint16 `json:"sdpMLineIndex,omitempty"`
	Start         int64   `json:"start,omitempty"`
	End           int64   `json:"end,omitempty"`
	Scale         string  `json:"scale,omitempty"`
	Gen           uint64  `json:"gen,omitempty"`
	Mode          string  `json:"mode,omitempty"`
}

type wsPlaybackStateMsg struct {
	Type  string         `json:"type"`
	State playback.State `json:"state"`
	Time  int64          `json:"time,omitempty"`
	Scale playback.Scale `json:"scale,omitempty"`
	Gen   uint64         `json:"gen,omitempty"`
	Error string         `json:"error,omitempty"`
}

type playbackCmdKind uint8

const (
	playbackCmdNone playbackCmdKind = iota
	playbackCmdPlay
	playbackCmdPause
)

type playbackCmd struct {
	kind playbackCmdKind
	play playback.PlayRequest
	gen  uint64
}

// playbackCommandCoordinator serializes playback/play and playback/pause calls
// off the WS read loop, retaining only the latest pending command and cancelling
// any superseded in-flight dial/command so the WS remains responsive.
type playbackCommandCoordinator struct {
	mu             sync.Mutex
	pending        *playbackCmd
	inFlightCancel context.CancelFunc
	superseded     bool
	closed         bool
	signal         chan struct{}
}

func newPlaybackCommandCoordinator() *playbackCommandCoordinator {
	return &playbackCommandCoordinator{signal: make(chan struct{}, 1)}
}

func (c *playbackCommandCoordinator) wake() {
	select {
	case c.signal <- struct{}{}:
	default:
	}
}

func (c *playbackCommandCoordinator) enqueue(cmd playbackCmd) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	copied := cmd
	c.pending = &copied
	if c.inFlightCancel != nil {
		c.superseded = true
		c.inFlightCancel()
	}
	c.mu.Unlock()
	c.wake()
}

func (c *playbackCommandCoordinator) next() (playbackCmd, bool) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return playbackCmd{}, false
		}
		if c.pending != nil {
			cmd := *c.pending
			c.pending = nil
			c.mu.Unlock()
			return cmd, true
		}
		c.mu.Unlock()
		<-c.signal
	}
}

func (c *playbackCommandCoordinator) beginCmd(cancel context.CancelFunc) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.pending != nil {
		return false
	}
	c.superseded = false
	c.inFlightCancel = cancel
	return true
}

func (c *playbackCommandCoordinator) endCmd() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inFlightCancel = nil
	superseded := c.superseded
	c.superseded = false
	return superseded
}

func (c *playbackCommandCoordinator) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.pending = nil
	if c.inFlightCancel != nil {
		c.inFlightCancel()
	}
	c.mu.Unlock()
	c.wake()
}

// playbackIdleWatcher enforces the non-playing WS idle timeout. The timer is
// armed in Idle/Paused/Finished/Error states, suspended while State == Playing,
// and reset on inbound WS messages or transitions out of Playing. It also
// tracks failed command generations so stale asynchronous StatePlaying
// notifications cannot falsely suspend the idle timer or confuse the client.
type playbackIdleWatcher struct {
	clk     clock.Clock
	timeout time.Duration
	onIdle  func()

	mu           sync.Mutex
	timer        clock.Timer
	deadline     time.Time
	playing      bool
	armed        bool
	closed       bool
	hasFailedGen bool
	failedGen    uint64

	stopCh chan struct{}
	done   chan struct{}
}

func newPlaybackIdleWatcher(clk clock.Clock, timeout time.Duration, onIdle func()) *playbackIdleWatcher {
	deadline := clk.Now().Add(timeout)
	w := &playbackIdleWatcher{
		clk:      clk,
		timeout:  timeout,
		onIdle:   onIdle,
		timer:    clk.NewTimer(timeout),
		deadline: deadline,
		armed:    true,
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *playbackIdleWatcher) run() {
	defer close(w.done)
	for {
		select {
		case <-w.stopCh:
			return
		case <-w.timer.C():
			w.mu.Lock()
			fire := false
			if !w.closed && !w.playing && w.armed {
				if remaining := w.deadline.Sub(w.clk.Now()); remaining > 0 {
					w.timer.Stop()
					drainClockTimer(w.timer)
					w.timer.Reset(remaining)
				} else {
					w.armed = false
					fire = true
				}
			}
			w.mu.Unlock()
			if fire {
				w.onIdle()
				return
			}
		}
	}
}

func drainClockTimer(t clock.Timer) {
	select {
	case <-t.C():
	default:
	}
}

func (w *playbackIdleWatcher) touch() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.playing {
		return
	}
	w.timer.Stop()
	drainClockTimer(w.timer)
	w.deadline = w.clk.Now().Add(w.timeout)
	w.timer.Reset(w.timeout)
	w.armed = true
}

func (w *playbackIdleWatcher) setPlayingLocked(playing bool) {
	if playing {
		w.playing = true
		if w.armed {
			w.timer.Stop()
			drainClockTimer(w.timer)
			w.armed = false
		}
		return
	}
	wasPlaying := w.playing
	w.playing = false
	if wasPlaying || !w.armed {
		w.timer.Stop()
		drainClockTimer(w.timer)
		w.deadline = w.clk.Now().Add(w.timeout)
		w.timer.Reset(w.timeout)
		w.armed = true
	}
}

func (w *playbackIdleWatcher) recordCommandFailure(gen uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if !w.hasFailedGen || gen > w.failedGen {
		w.failedGen = gen
		w.hasFailedGen = true
	}
	w.setPlayingLocked(false)
}

func (w *playbackIdleWatcher) applyStateUpdate(st playback.StateUpdate) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return false
	}
	if w.hasFailedGen {
		if st.Gen < w.failedGen || (st.State == playback.StatePlaying && st.Gen <= w.failedGen) {
			return false
		}
		if st.Gen > w.failedGen {
			w.hasFailedGen = false
		}
	}
	w.setPlayingLocked(st.State == playback.StatePlaying)
	return true
}

func (w *playbackIdleWatcher) close() {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		w.armed = false
		w.timer.Stop()
		close(w.stopCh)
	}
	w.mu.Unlock()
	<-w.done
}

func (s *Server) handlePlaybackWS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := s.guard.CheckWSOrigin(r); err != nil {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	camName, err := config.ParseCameraName(r.URL.Query().Get("src"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.cfg.Cameras[camName]; !ok {
		http.NotFound(w, r)
		return
	}

	s.wsMu.Lock()
	if s.wsClosing {
		s.wsMu.Unlock()
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	s.wsWG.Add(1)
	s.wsMu.Unlock()

	upgrader := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin: func(req *http.Request) bool {
			return s.guard.CheckWSOrigin(req) == nil
		},
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.wsWG.Done()
		return
	}

	identity := auth.IdentityFromContext(r.Context())

	defer s.wsWG.Done()
	s.servePlaybackWS(conn, camName, identity.Username)
}

func (s *Server) servePlaybackWS(conn *websocket.Conn, cam config.CameraName, owner string) {
	conn.SetReadLimit(maxWSMessageBytes)
	writer := &wsWriter{conn: conn}
	candGate := newWSCandidateGate(writer)
	defer candGate.close()
	recCoord := newWSRecordingCoordinator(writer)

	sessCtx, sessCancel := context.WithCancel(s.rootCtx)
	defer sessCancel()

	// Ensure server shutdown, peer failure, or idle timeout immediately unblocks ReadMessage.
	ctxWatchDone := make(chan struct{})
	go func() {
		defer close(ctxWatchDone)
		<-sessCtx.Done()
		candGate.close()
		writer.close()
	}()
	defer func() {
		sessCancel()
		candGate.close()
		writer.close()
		<-ctxWatchDone
	}()

	idleWatcher := newPlaybackIdleWatcher(s.clk, s.playbackIdleTimeout, func() {
		sessCancel()
	})
	defer idleWatcher.close()

	peer, err := s.rtcEngine.NewPeer(rtc.PeerCallbacks{
		AllowTalk: false,
		OnICECandidate: func(cand webrtc.ICECandidateInit) {
			if cand.Candidate == "" {
				return
			}
			candGate.emit(wsCandidateMsg{
				Type:          "webrtc/candidate",
				Candidate:     cand.Candidate,
				SDPMid:        cand.SDPMid,
				SDPMLineIndex: cand.SDPMLineIndex,
			})
		},
		OnConnectionState: func(state webrtc.PeerConnectionState) {
			if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
				sessCancel()
			}
		},
	})
	if err != nil {
		_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "failed to initialize WebRTC peer"})
		return
	}

	pbSess, err := s.playbackSvc.Open(cam, peer, playback.SessionCallbacks{
		OnStateChange: func(st playback.StateUpdate) {
			if !idleWatcher.applyStateUpdate(st) {
				return
			}
			if st.State == playback.StateFinished || st.State == playback.StateError || st.State == playback.StatePaused {
				recCoord.Stop()
			}
			clientErr := st.Error
			if st.State == playback.StateError {
				s.logger.Warn("playback stream failed", "camera", cam, "gen", st.Gen, "err", st.Error)
				clientErr = "playback failed"
			}
			_ = writer.writeJSON(wsPlaybackStateMsg{
				Type:  "playback/state",
				State: st.State,
				Time:  st.Time,
				Scale: st.Scale,
				Gen:   st.Gen,
				Error: clientErr,
			})
		},
	})
	if err != nil {
		_ = peer.Close()
		_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "playback unavailable"})
		return
	}
	sinkGuard := &playbackSinkGuard{pbSess: pbSess}

	cmdCoord := newPlaybackCommandCoordinator()
	var cmdWG sync.WaitGroup
	cmdWG.Add(1)
	go func() {
		defer cmdWG.Done()
		for {
			cmd, ok := cmdCoord.next()
			if !ok || sessCtx.Err() != nil {
				return
			}
			cmdCtx, cmdCancel := context.WithCancel(sessCtx)
			if !cmdCoord.beginCmd(cmdCancel) {
				cmdCancel()
				continue
			}

			switch cmd.kind {
			case playbackCmdPlay:
				err := pbSess.Play(cmdCtx, cmd.play)
				superseded := cmdCoord.endCmd()
				cmdCancel()
				if err != nil {
					if sessCtx.Err() != nil || errors.Is(err, playback.ErrSessionClosed) || (superseded && errors.Is(err, context.Canceled)) {
						continue
					}
					errMsg := "playback failed"
					if errors.Is(err, playback.ErrTooManySessions) {
						errMsg = "too many playback sessions"
					} else {
						s.logger.Warn("playback play failed", "camera", cam, "err", err)
					}
					idleWatcher.recordCommandFailure(cmd.play.Gen)
					recCoord.Stop()
					_ = writer.writeJSON(wsPlaybackStateMsg{
						Type:  "playback/state",
						State: playback.StateError,
						Gen:   cmd.play.Gen,
						Error: errMsg,
					})
				}

			case playbackCmdPause:
				err := pbSess.Pause(cmdCtx, cmd.gen)
				superseded := cmdCoord.endCmd()
				cmdCancel()
				if err != nil {
					if sessCtx.Err() != nil || errors.Is(err, playback.ErrSessionClosed) || (superseded && errors.Is(err, context.Canceled)) {
						continue
					}
					s.logger.Warn("playback pause failed", "camera", cam, "err", err)
					idleWatcher.recordCommandFailure(cmd.gen)
					recCoord.Stop()
					_ = writer.writeJSON(wsPlaybackStateMsg{
						Type:  "playback/state",
						State: playback.StateError,
						Gen:   cmd.gen,
						Error: "playback pause failed",
					})
				}

			default:
				cmdCoord.endCmd()
				cmdCancel()
			}
		}
	}()

	// Deterministic teardown order (LIFO relative to earlier defers):
	// 1. Cancel sessCtx + close WS
	// 2. Stop idle watcher + close command coordinator (cancels any in-flight command)
	// 3. Cancel active recording (detaches playback raw sink, kills ffmpeg, waits)
	// 4. Close playback.Session (stops RTP writes and unblocks active Play/Pause)
	// 5. Close rtc.Peer
	// 6. Wait for command worker goroutine
	defer func() {
		sessCancel()
		candGate.close()
		writer.close()
		idleWatcher.close()
		cmdCoord.close()
		recCoord.CancelAndWait()
		_ = pbSess.Close()
		_ = peer.Close()
		cmdWG.Wait()
	}()

	offerNegotiated := false
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		idleWatcher.touch()

		if msgType != websocket.TextMessage {
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "unsupported WebSocket frame type"})
			return
		}

		var msg playbackWSInboundMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "malformed signaling JSON"})
			return
		}

		switch msg.Type {
		case "webrtc/offer":
			if msg.SDP == "" {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "empty SDP offer"})
				if !offerNegotiated {
					return
				}
				continue
			}
			answerSDP, err := peer.HandleOffer(msg.SDP)
			if err != nil {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: err.Error()})
				if !offerNegotiated {
					return
				}
				continue
			}
			offerNegotiated = true
			if err := candGate.sendAnswerAndFlush(wsAnswerMsg{Type: "webrtc/answer", SDP: answerSDP}); err != nil {
				return
			}

		case "webrtc/candidate":
			if msg.Candidate == "" {
				continue
			}
			if err := peer.AddICECandidate(webrtc.ICECandidateInit{
				Candidate:     msg.Candidate,
				SDPMid:        msg.SDPMid,
				SDPMLineIndex: msg.SDPMLineIndex,
			}); err != nil {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: err.Error()})
			}

		case "playback/play":
			if !offerNegotiated {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: "webrtc offer must be negotiated before playback"})
				continue
			}
			req, err := playback.ParsePlayRequest(msg.Start, msg.End, msg.Scale, msg.Gen)
			if err != nil {
				_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: err.Error()})
				continue
			}
			recCoord.Stop()
			cmdCoord.enqueue(playbackCmd{
				kind: playbackCmdPlay,
				play: req,
			})

		case "playback/pause":
			recCoord.Stop()
			cmdCoord.enqueue(playbackCmd{
				kind: playbackCmdPause,
				gen:  msg.Gen,
			})

		case "record/start":
			if s.rec == nil {
				_ = writer.writeJSON(wsRecordStateMsg{
					Type:  "record/state",
					State: recorder.StateError,
					Error: "recording unavailable",
				})
				continue
			}
			mode, err := recorder.ParseMode(msg.Mode)
			if err != nil {
				_ = writer.writeJSON(wsRecordStateMsg{
					Type:  "record/state",
					State: recorder.StateError,
					Error: err.Error(),
				})
				continue
			}
			pbState, pbScale, pbTime := pbSess.CurrentPlaybackInfo()
			if pbState != playback.StatePlaying {
				_ = writer.writeJSON(wsRecordStateMsg{
					Type:  "record/state",
					State: recorder.StateError,
					Mode:  mode,
					Error: "playback must be playing to start recording",
				})
				continue
			}
			effectiveMode := mode
			if pbScale != playback.Scale1x {
				if mode == recorder.ModeAudioOnly {
					_ = writer.writeJSON(wsRecordStateMsg{
						Type:  "record/state",
						State: recorder.StateError,
						Mode:  mode,
						Error: "audio-only recording is unavailable at fast playback speeds",
					})
					continue
				}
				if mode == recorder.ModeBoth {
					effectiveMode = recorder.ModeVideoOnly
				}
			}
			var filenameTS time.Time
			if pbTime > 0 {
				filenameTS = time.Unix(pbTime, 0)
			}
			if err := recCoord.Start(func(onState func(recorder.StatusUpdate)) (recorder.Session, func(), error) {
				sess, startErr := s.rec.Start(recorder.StartOptions{
					Camera:            cam,
					SourceKind:        "playback",
					Owner:             owner,
					RequiredPerm:      config.PermPlayback,
					Mode:              effectiveMode,
					FilenameTimestamp: filenameTS,
					OnState:           onState,
				})
				if startErr != nil {
					return nil, nil, startErr
				}
				sinkGuard.attach(sess)
				// Re-check live state and scale after attaching so a stream that finished
				// or switched playback speed in the narrow window between CurrentPlaybackInfo()
				// and attach() cancels cleanly instead of attaching a mismatched recorder.
				curState, curScale, _ := pbSess.CurrentPlaybackInfo()
				if curState != playback.StatePlaying || curScale != pbScale {
					sinkGuard.detach(sess)
					sess.Cancel()
					<-sess.Done()
					if curState != playback.StatePlaying {
						return nil, nil, errPlaybackNotPlaying
					}
					return nil, nil, errPlaybackSpeedChanged
				}
				return sess, func() { sinkGuard.detach(sess) }, nil
			}); err != nil && !errors.Is(err, errRecordingSessionClosed) {
				clientErr := clientRecordStartError(err)
				if clientErr == "failed to start recording" {
					s.logger.Warn("failed to start playback recording", "camera", cam, "mode", effectiveMode, "err", err)
				}
				_ = writer.writeJSON(wsRecordStateMsg{
					Type:  "record/state",
					State: recorder.StateError,
					Mode:  effectiveMode,
					Error: clientErr,
				})
			}

		case "record/stop":
			recCoord.Stop()

		default:
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: fmt.Sprintf("unknown message type %q", msg.Type)})
			return
		}
	}
}
