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
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/netheril96/tplink-rtc/internal/auth"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/hub"
	"github.com/netheril96/tplink-rtc/internal/ptz"
	"github.com/netheril96/tplink-rtc/internal/rtc"
	"github.com/netheril96/tplink-rtc/internal/server/www"
	"github.com/pion/webrtc/v4"
)

const (
	httpReadHeaderTimeout = 5 * time.Second
	httpIdleTimeout       = 60 * time.Second
	maxPTZBodyBytes       = 4 << 10   // 4 KiB
	maxWSMessageBytes     = 256 << 10 // 256 KiB
	wsWriteTimeout        = 5 * time.Second
)

// umaskMu serializes process-wide syscall.Umask calls during UDS creation so
// concurrent tests or servers never race on the process umask.
var umaskMu sync.Mutex

// Option customizes a Server constructed with New.
type Option func(*serverOptions)

type serverOptions struct {
	logger *slog.Logger
}

// WithLogger overrides the structured logger used by Server.
func WithLogger(l *slog.Logger) Option {
	return func(o *serverOptions) {
		if l != nil {
			o.logger = l
		}
	}
}

// Server serves the embedded PWA UI, auth endpoints, REST APIs, and canonical
// WebSocket WebRTC signaling over optional TCP and Unix Domain Socket listeners.
type Server struct {
	cfg       *config.Config
	guard     *auth.Guard
	hub       *hub.Hub
	rtcEngine *rtc.Engine
	ptzCtrl   ptz.Controller
	logger    *slog.Logger
	handler   http.Handler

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

	o := serverOptions{logger: slog.Default()}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:        cfg,
		guard:      guard,
		hub:        h,
		rtcEngine:  rtcEngine,
		ptzCtrl:    ptzCtrl,
		logger:     o.logger,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		serveErrs:  make(chan error, 2),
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
	mux.HandleFunc("/api/streams", s.handleStreams)
	mux.HandleFunc("/api/webrtc/ice", s.handleWebRTCICE)
	mux.HandleFunc("/api/ptz", s.handlePTZ)
	mux.HandleFunc("/api/ws", s.handleWS)
	mux.HandleFunc("/", s.handleStatic)
	return s.guard.Middleware(mux)
}

type streamsResponse struct {
	AuthEnabled bool                                `json:"auth_enabled"`
	Cameras     map[config.CameraName]hub.StreamInfo `json:"cameras"`
}

func (s *Server) handleStreams(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, r, http.StatusOK, streamsResponse{
		AuthEnabled: s.guard.Enabled(),
		Cameras:     s.hub.Streams(),
	})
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

type staticAsset struct {
	file         string
	contentType  string
	cacheControl string
}

var staticAssets = map[string]staticAsset{
	"/":                     {file: "index.html", contentType: "text/html; charset=utf-8", cacheControl: "no-cache"},
	"/index.html":           {file: "index.html", contentType: "text/html; charset=utf-8", cacheControl: "no-cache"},
	"/stream.html":          {file: "stream.html", contentType: "text/html; charset=utf-8", cacheControl: "no-cache"},
	"/player.js":            {file: "player.js", contentType: "text/javascript; charset=utf-8", cacheControl: "no-cache"},
	"/manifest.webmanifest": {file: "manifest.webmanifest", contentType: "application/manifest+json", cacheControl: "no-cache"},
	"/icon.svg":             {file: "icon.svg", contentType: "image/svg+xml", cacheControl: "public, max-age=86400"},
	"/icon-180.png":         {file: "icon-180.png", contentType: "image/png", cacheControl: "public, max-age=86400"},
	"/icon-192.png":         {file: "icon-192.png", contentType: "image/png", cacheControl: "public, max-age=86400"},
	"/icon-512.png":         {file: "icon-512.png", contentType: "image/png", cacheControl: "public, max-age=86400"},
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	asset, ok := staticAssets[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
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

type wsErrorMsg struct {
	Type    string `json:"type"`
	Message string `json:"message"`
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

	allowTalk := auth.IdentityFromContext(r.Context()).Permissions.Has(config.PermTalk)

	defer s.wsWG.Done()
	s.serveWS(conn, camName, allowTalk)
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

func (s *Server) serveWS(conn *websocket.Conn, cam config.CameraName, allowTalk bool) {
	conn.SetReadLimit(maxWSMessageBytes)
	writer := &wsWriter{conn: conn}

	sessCtx, sessCancel := context.WithCancel(s.rootCtx)
	defer sessCancel()

	// Ensure server shutdown or peer failure immediately unblocks ReadMessage.
	ctxWatchDone := make(chan struct{})
	go func() {
		defer close(ctxWatchDone)
		<-sessCtx.Done()
		writer.close()
	}()
	defer func() {
		sessCancel()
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
			_ = writer.writeJSON(wsCandidateMsg{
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
	// 2. Close peer (stops OnTrack + OnTalkActiveChange callbacks)
	// 3. Stop and join talk worker (if started)
	// 4. Close ViewerHandle (removes viewer from hub + stops talk if held)
	defer func() {
		sessCancel()
		writer.close()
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
			if err := writer.writeJSON(wsAnswerMsg{Type: "webrtc/answer", SDP: answerSDP}); err != nil {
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

		default:
			_ = writer.writeJSON(wsErrorMsg{Type: "error", Message: fmt.Sprintf("unknown message type %q", msg.Type)})
			return
		}
	}
}
