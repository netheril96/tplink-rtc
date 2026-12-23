package ptz

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/use-go/onvif"
	"github.com/use-go/onvif/media"
	onvifptz "github.com/use-go/onvif/ptz"
	xsd "github.com/use-go/onvif/xsd/onvif"
)

const (
	// DefaultTimeout is the default bounded per-request timeout applied to
	// ONVIF HTTP exchanges when no explicit timeout is configured.
	DefaultTimeout = 5 * time.Second

	maxONVIFResponseBytes int64 = 1 << 20 // 1 MiB
	redactedPlaceholder         = "[REDACTED]"
)

var (
	// ErrCameraNotFound indicates the requested camera does not exist in the manager.
	ErrCameraNotFound = errors.New("ptz: camera not found")
	// ErrPTZDisabled indicates PTZ control is disabled for the requested camera.
	ErrPTZDisabled = errors.New("ptz: disabled for camera")
	// ErrInvalidMove indicates one or more pan/tilt/zoom coordinates are non-finite or out of [-1, 1].
	ErrInvalidMove = errors.New("ptz: invalid move coordinates")
)

// Controller issues relative PTZ moves to configured ONVIF cameras.
type Controller interface {
	Move(ctx context.Context, camera config.CameraName, pan, tilt, zoom float64) error
}

// Option customizes a Manager constructed with NewManager.
type Option func(*managerOptions)

type managerOptions struct {
	httpClient *http.Client
	timeout    time.Duration
	timeoutSet bool
}

// WithTimeout overrides the bounded per-request ONVIF HTTP timeout.
// Non-positive durations are ignored so timeouts remain strictly bounded.
func WithTimeout(d time.Duration) Option {
	return func(o *managerOptions) {
		if d > 0 {
			o.timeout = d
			o.timeoutSet = true
		}
	}
}

// WithHTTPClient provides a base HTTP client whose Transport, Jar, and
// (unless overridden by WithTimeout) positive Timeout are copied without
// mutating the caller's client. Non-2xx responses (including 3xx redirects)
// are rejected fail-closed at the transport boundary, so CheckRedirect is not
// used.
func WithHTTPClient(client *http.Client) Option {
	return func(o *managerOptions) {
		if client != nil {
			o.httpClient = client
		}
	}
}

// Manager implements Controller with lazy per-camera ONVIF device/profile
// caching, per-camera serialization, bounded timeouts, and automatic cache
// invalidation on transport or SOAP errors.
type Manager struct {
	cameras map[config.CameraName]*cameraEntry
}

var _ Controller = (*Manager)(nil)

type cameraEntry struct {
	enabled           bool
	xaddr             string
	user              string
	password          config.SecretString
	configuredProfile string

	// lock is a 1-buffered semaphore providing context-cancellable mutual
	// exclusion for this camera's ONVIF state and RoundTripper context.
	lock       chan struct{}
	rt         *onvifRoundTripper
	httpClient *http.Client

	dev     *onvif.Device
	profile xsd.ReferenceToken
}

func (e *cameraEntry) invalidate() {
	e.dev = nil
	e.profile = ""
}

// NewManager constructs a PTZ Manager by snapshotting the needed fields from
// cameras. No network connections are opened during construction; devices are
// initialized lazily on the first Move call for each camera.
func NewManager(cameras map[config.CameraName]config.CameraConfig, opts ...Option) *Manager {
	var cfg managerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	timeout := DefaultTimeout
	if cfg.httpClient != nil && cfg.httpClient.Timeout > 0 {
		timeout = cfg.httpClient.Timeout
	}
	if cfg.timeoutSet {
		timeout = cfg.timeout
	}

	baseTransport := http.DefaultTransport
	var jar http.CookieJar
	if cfg.httpClient != nil {
		if cfg.httpClient.Transport != nil {
			baseTransport = cfg.httpClient.Transport
		}
		jar = cfg.httpClient.Jar
	}

	entries := make(map[config.CameraName]*cameraEntry, len(cameras))
	for name, cam := range cameras {
		port := cam.PTZ.Port
		if port == 0 {
			port = config.DefaultPTZPort
		}
		rt := &onvifRoundTripper{
			base:    baseTransport,
			timeout: timeout,
		}
		entries[name] = &cameraEntry{
			enabled:           cam.PTZ.Enabled,
			xaddr:             net.JoinHostPort(cam.Host, strconv.Itoa(port)),
			user:              cam.User,
			password:          cam.Password,
			configuredProfile: cam.PTZ.Profile,
			lock:              make(chan struct{}, 1),
			rt:                rt,
			httpClient: &http.Client{
				Transport: rt,
				Jar:       jar,
			},
		}
	}

	return &Manager{cameras: entries}
}

// Move issues an ONVIF RelativeMove to the named camera. Coordinates pan, tilt,
// and zoom must be finite values in [-1, 1].
func (m *Manager) Move(ctx context.Context, camera config.CameraName, pan, tilt, zoom float64) error {
	if err := validateMove(pan, tilt, zoom); err != nil {
		return err
	}

	entry, ok := m.cameras[camera]
	if !ok {
		return fmt.Errorf("%w: %q", ErrCameraNotFound, camera)
	}
	if !entry.enabled {
		return fmt.Errorf("%w: %q", ErrPTZDisabled, camera)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ptz: camera %q: %w", camera, err)
	}

	select {
	case entry.lock <- struct{}{}:
		defer func() { <-entry.lock }()
	case <-ctx.Done():
		return fmt.Errorf("ptz: camera %q: %w", camera, ctx.Err())
	}

	// Re-check context after acquiring the lock so a cancellation that arrived
	// while queued does not start new network I/O or invalidate cached state.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ptz: camera %q: %w", camera, err)
	}

	secret := entry.password.Value()
	entry.rt.setContext(ctx)
	defer entry.rt.setContext(nil)

	if entry.dev == nil {
		dev, err := onvif.NewDevice(onvif.DeviceParams{
			Xaddr:      entry.xaddr,
			Username:   entry.user,
			Password:   secret,
			HttpClient: entry.httpClient,
		})
		if err != nil {
			if rtErr := entry.rt.takeLastErr(); rtErr != nil {
				err = rtErr
			}
			return sanitizeError(camera, "connect", err, secret)
		}
		entry.dev = dev
	}

	profile := entry.profile
	if profile == "" {
		if entry.configuredProfile != "" {
			profile = xsd.ReferenceToken(entry.configuredProfile)
		} else {
			resp, err := callGetProfiles(entry.dev)
			if err != nil {
				entry.invalidate()
				if rtErr := entry.rt.takeLastErr(); rtErr != nil {
					err = rtErr
				}
				return sanitizeError(camera, "get profiles", err, secret)
			}
			if len(resp.Profiles) == 0 || resp.Profiles[0].Token == "" {
				entry.invalidate()
				return fmt.Errorf("ptz: camera %q: no ONVIF media profiles found", camera)
			}
			profile = resp.Profiles[0].Token
		}
		entry.profile = profile
	}

	relMove := onvifptz.RelativeMove{
		ProfileToken: profile,
		Translation: xsd.PTZVector{
			PanTilt: xsd.Vector2D{
				X: normalizeZero(pan),
				Y: normalizeZero(tilt),
			},
			Zoom: xsd.Vector1D{
				X: normalizeZero(zoom),
			},
		},
	}

	if err := callRelativeMove(entry.dev, relMove); err != nil {
		entry.invalidate()
		if rtErr := entry.rt.takeLastErr(); rtErr != nil {
			err = rtErr
		}
		return sanitizeError(camera, "relative move", err, secret)
	}

	return nil
}

type getProfilesEnvelope struct {
	XMLName xml.Name `xml:"Envelope"`
	Body    struct {
		GetProfilesResponse *media.GetProfilesResponse `xml:"GetProfilesResponse"`
	} `xml:"Body"`
}

func callGetProfiles(dev *onvif.Device) (media.GetProfilesResponse, error) {
	resp, err := dev.CallMethod(media.GetProfiles{})
	if err != nil {
		return media.GetProfilesResponse{}, err
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxONVIFResponseBytes)
	if err != nil {
		return media.GetProfilesResponse{}, err
	}

	var env getProfilesEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		return media.GetProfilesResponse{}, fmt.Errorf("decode GetProfiles SOAP envelope: %w", err)
	}
	if env.Body.GetProfilesResponse == nil {
		return media.GetProfilesResponse{}, errors.New("missing GetProfilesResponse in ONVIF SOAP envelope")
	}
	return *env.Body.GetProfilesResponse, nil
}

type relativeMoveEnvelope struct {
	XMLName xml.Name `xml:"Envelope"`
	Body    struct {
		RelativeMoveResponse *struct{} `xml:"RelativeMoveResponse"`
	} `xml:"Body"`
}

func callRelativeMove(dev *onvif.Device, req onvifptz.RelativeMove) error {
	resp, err := dev.CallMethod(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := readLimitedBody(resp.Body, maxONVIFResponseBytes)
	if err != nil {
		return err
	}

	var env relativeMoveEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("decode RelativeMove SOAP envelope: %w", err)
	}
	if env.Body.RelativeMoveResponse == nil {
		return errors.New("missing RelativeMoveResponse in ONVIF SOAP envelope")
	}
	return nil
}

func validateMove(pan, tilt, zoom float64) error {
	if !isValidCoordinate(pan) || !isValidCoordinate(tilt) || !isValidCoordinate(zoom) {
		return fmt.Errorf("%w: pan, tilt, and zoom must be finite values in [-1, 1]", ErrInvalidMove)
	}
	return nil
}

func isValidCoordinate(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= -1 && v <= 1
}

func normalizeZero(v float64) float64 {
	if v == 0 {
		return 0
	}
	return v
}

// onvifRoundTripper bridges use-go/onvif's context-unaware http.Client.Post
// calls to the active caller context and bounded per-request timeout, rejects
// non-2xx HTTP statuses fail-closed before reading response bodies, bounds
// response body size, closes underlying response bodies deterministically, and
// turns SOAP faults into explicit errors.
type onvifRoundTripper struct {
	base    http.RoundTripper
	timeout time.Duration

	mu        sync.Mutex
	activeCtx context.Context
	lastErr   error
}

func (rt *onvifRoundTripper) setContext(ctx context.Context) {
	rt.mu.Lock()
	rt.activeCtx = ctx
	rt.lastErr = nil
	rt.mu.Unlock()
}

func (rt *onvifRoundTripper) takeLastErr() error {
	rt.mu.Lock()
	err := rt.lastErr
	rt.lastErr = nil
	rt.mu.Unlock()
	return err
}

func (rt *onvifRoundTripper) recordErr(err error) {
	rt.mu.Lock()
	rt.lastErr = err
	rt.mu.Unlock()
}

func (rt *onvifRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	ctx := rt.activeCtx
	rt.mu.Unlock()
	if ctx == nil {
		ctx = req.Context()
	}

	var cancel context.CancelFunc
	if rt.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, rt.timeout)
		defer cancel()
	}

	clonedReq := req.Clone(ctx)
	resp, err := rt.base.RoundTrip(clonedReq)
	if err != nil {
		rt.recordErr(err)
		return nil, err
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_ = resp.Body.Close()
		statusErr := fmt.Errorf("onvif HTTP status %d", resp.StatusCode)
		rt.recordErr(statusErr)
		return nil, statusErr
	}

	body, readErr := readLimitedBody(resp.Body, maxONVIFResponseBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		rt.recordErr(readErr)
		return nil, readErr
	}

	if isSOAPFault(body) {
		faultErr := errors.New("onvif SOAP fault")
		rt.recordErr(faultErr)
		return nil, faultErr
	}

	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("onvif response exceeds %d bytes", limit)
	}
	return data, nil
}

type soapFaultEnvelope struct {
	XMLName xml.Name `xml:"Envelope"`
	Body    struct {
		Fault *struct {
			XMLName xml.Name
		} `xml:"Fault"`
	} `xml:"Body"`
}

func isSOAPFault(body []byte) bool {
	var env soapFaultEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		return false
	}
	return env.Body.Fault != nil
}

type sanitizedErr struct {
	msg  string
	wrap error
}

func (e *sanitizedErr) Error() string { return e.msg }
func (e *sanitizedErr) Unwrap() error { return e.wrap }

func sanitizeError(camera config.CameraName, op string, err error, secret string) error {
	rawMsg := err.Error()
	tainted := errorChainContainsSecret(err, secret)
	cleanMsg := rawMsg
	if tainted {
		cleanMsg = strings.ReplaceAll(rawMsg, secret, redactedPlaceholder)
	}

	msg := fmt.Sprintf("ptz: camera %q: %s: %s", camera, op, cleanMsg)
	if !tainted {
		return &sanitizedErr{msg: msg, wrap: err}
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &sanitizedErr{msg: msg, wrap: context.DeadlineExceeded}
	case errors.Is(err, context.Canceled):
		return &sanitizedErr{msg: msg, wrap: context.Canceled}
	default:
		return errors.New(msg)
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
