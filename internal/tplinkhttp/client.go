package tplinkhttp

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
)

const (
	// DefaultTimeout is the default per-request HTTP timeout for Port 80 camera calls.
	DefaultTimeout = 5 * time.Second

	maxResponseBytes int64 = 2 << 20 // 2 MiB
	maxDateSpanDays        = 366
	maxEventWindow         = 48 * time.Hour

	eventPageSize = 100
	maxEventPages = 100

	errCodeUnauthorized = -40401

	authCooldownInitial      = 30 * time.Second
	authCooldownEscalated    = 5 * time.Minute
	authCooldownMaxFails     = 3
	authCooldownLowRemaining = 2

	dateCacheTTL         = 60 * time.Second
	pastEventCacheTTL    = time.Hour
	recentEventCacheTTL  = 15 * time.Second
	pastEventGraceWindow = 5 * time.Minute

	maxDateCacheEntries  = 16
	maxEventCacheEntries = 128

	redactedPlaceholder = "[REDACTED]"
)

var (
	// ErrCameraNotFound indicates the requested camera is not configured in the client.
	ErrCameraNotFound = errors.New("tplinkhttp: camera not found")
	// ErrUnsupportedAuth indicates the camera challenge did not advertise MD5 auth (md5_encrypt_type == 1 with nonce).
	ErrUnsupportedAuth = errors.New("tplinkhttp: unsupported camera auth")
	// ErrAuthCooldown indicates Port 80 authentication is paused to protect against camera lockout.
	ErrAuthCooldown = errors.New("tplinkhttp: camera auth in cooldown")
	// ErrRedirectBlocked indicates the camera attempted an HTTP 3xx redirect, which is refused.
	ErrRedirectBlocked = errors.New("tplinkhttp: redirect blocked")
	// ErrInvalidRange indicates a date or timestamp range failed validation.
	ErrInvalidRange = errors.New("tplinkhttp: invalid range")
	// ErrInvalidTimezone indicates a timezone offset failed validation.
	ErrInvalidTimezone = errors.New("tplinkhttp: invalid timezone")
	// ErrProtocol indicates an unexpected HTTP status, malformed JSON, or camera error_code.
	ErrProtocol = errors.New("tplinkhttp: protocol error")
)

// DateRange is a validated inclusive YYYYMMDD calendar range (start <= end, span <= 366 days).
type DateRange struct {
	start string
	end   string
}

// ParseDateRange parses and validates a YYYYMMDD date range.
func ParseDateRange(startYYYYMMDD, endYYYYMMDD string) (DateRange, error) {
	startTime, err := parseYYYYMMDD(startYYYYMMDD)
	if err != nil {
		return DateRange{}, fmt.Errorf("%w: start date %q: %v", ErrInvalidRange, startYYYYMMDD, err)
	}
	endTime, err := parseYYYYMMDD(endYYYYMMDD)
	if err != nil {
		return DateRange{}, fmt.Errorf("%w: end date %q: %v", ErrInvalidRange, endYYYYMMDD, err)
	}
	if endTime.Before(startTime) {
		return DateRange{}, fmt.Errorf("%w: start date %s is after end date %s", ErrInvalidRange, startYYYYMMDD, endYYYYMMDD)
	}
	if endTime.After(startTime.AddDate(0, 0, maxDateSpanDays)) {
		return DateRange{}, fmt.Errorf("%w: date range exceeds %d days", ErrInvalidRange, maxDateSpanDays)
	}
	return DateRange{start: startYYYYMMDD, end: endYYYYMMDD}, nil
}

// Start returns the validated start date in YYYYMMDD format.
func (r DateRange) Start() string { return r.start }

// End returns the validated end date in YYYYMMDD format.
func (r DateRange) End() string { return r.end }

func (r DateRange) isValid() bool {
	return r.start != "" && r.end != ""
}

func parseYYYYMMDD(s string) (time.Time, error) {
	if len(s) != 8 {
		return time.Time{}, errors.New("must be 8 ASCII digits YYYYMMDD")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return time.Time{}, errors.New("must be 8 ASCII digits YYYYMMDD")
		}
	}
	t, err := time.Parse("20060102", s)
	if err != nil {
		return time.Time{}, errors.New("invalid calendar date")
	}
	if t.Format("20060102") != s {
		return time.Time{}, errors.New("invalid calendar date")
	}
	return t.UTC(), nil
}

// TimezoneOffset is a validated GMT offset matching ^GMT[+-](0[0-9]|1[0-4]):(00|15|30|45)$.
type TimezoneOffset struct {
	raw string
}

// ParseTimezoneOffset validates a camera timezone string such as "GMT+08:00".
func ParseTimezoneOffset(raw string) (TimezoneOffset, error) {
	if len(raw) != 9 || raw[:3] != "GMT" {
		return TimezoneOffset{}, fmt.Errorf("%w: %q", ErrInvalidTimezone, raw)
	}
	if raw[3] != '+' && raw[3] != '-' {
		return TimezoneOffset{}, fmt.Errorf("%w: %q", ErrInvalidTimezone, raw)
	}
	h0, h1 := raw[4], raw[5]
	validHour := (h0 == '0' && h1 >= '0' && h1 <= '9') || (h0 == '1' && h1 >= '0' && h1 <= '4')
	if !validHour || raw[6] != ':' {
		return TimezoneOffset{}, fmt.Errorf("%w: %q", ErrInvalidTimezone, raw)
	}
	switch raw[7:9] {
	case "00", "15", "30", "45":
	default:
		return TimezoneOffset{}, fmt.Errorf("%w: %q", ErrInvalidTimezone, raw)
	}
	return TimezoneOffset{raw: raw}, nil
}

// String returns the canonical GMT offset string.
func (tz TimezoneOffset) String() string { return tz.raw }

func (tz TimezoneOffset) isValid() bool { return tz.raw != "" }

// TimeRange is a validated Unix-second interval with 0 < start < end and end - start <= 48h.
type TimeRange struct {
	start int64
	end   int64
}

// ParseTimeRange validates a Unix-second query window for get_event_list.
func ParseTimeRange(startUnix, endUnix int64) (TimeRange, error) {
	if startUnix <= 0 {
		return TimeRange{}, fmt.Errorf("%w: start timestamp must be > 0", ErrInvalidRange)
	}
	if endUnix <= startUnix {
		return TimeRange{}, fmt.Errorf("%w: end timestamp must be > start timestamp", ErrInvalidRange)
	}
	if endUnix-startUnix > int64(maxEventWindow/time.Second) {
		return TimeRange{}, fmt.Errorf("%w: time window exceeds %s", ErrInvalidRange, maxEventWindow)
	}
	return TimeRange{start: startUnix, end: endUnix}, nil
}

// Start returns the validated start Unix timestamp in seconds.
func (r TimeRange) Start() int64 { return r.start }

// End returns the validated end Unix timestamp in seconds.
func (r TimeRange) End() int64 { return r.end }

func (r TimeRange) isValid() bool {
	return r.start > 0 && r.end > r.start
}

// EventType identifies a TP-Link recording/detection event category.
type EventType int

const (
	EventContinuous EventType = 1
	EventMotion     EventType = 2
	EventPerson     EventType = 26
)

// Event represents a single recorded segment or detection interval returned by get_event_list.
type Event struct {
	Start int64     `json:"start"`
	End   int64     `json:"end"`
	Type  EventType `json:"type"`
}

// Discoverer queries TP-Link Port 80 metadata for historic recording dates and timeline events.
type Discoverer interface {
	SearchDates(ctx context.Context, cam config.CameraName, dates DateRange, tz TimezoneOffset, bypassCache bool) ([]string, error)
	GetEvents(ctx context.Context, cam config.CameraName, window TimeRange, bypassCache bool) ([]Event, error)
}

// LensMaskController queries and toggles a TP-Link camera's lens mask
// via its Port 80 HTTP+JSON API.
type LensMaskController interface {
	GetLensMask(ctx context.Context, cam config.CameraName) (bool, error)
	SetLensMask(ctx context.Context, cam config.CameraName, enabled bool) error
}

// Option customizes a Client constructed with NewClient.
type Option func(*clientOptions)

type clientOptions struct {
	clk        clock.Clock
	rt         http.RoundTripper
	timeout    time.Duration
	timeoutSet bool
}

// WithClock overrides the clock used for timestamps, cache TTLs, and cooldown tracking.
func WithClock(clk clock.Clock) Option {
	return func(o *clientOptions) {
		if clk != nil {
			o.clk = clk
		}
	}
}

// WithRoundTripper overrides the underlying HTTP transport used by the client.
func WithRoundTripper(rt http.RoundTripper) Option {
	return func(o *clientOptions) {
		if rt != nil {
			o.rt = rt
		}
	}
}

// WithTimeout overrides the bounded per-request HTTP timeout (default 5s).
// Non-positive durations are ignored.
func WithTimeout(d time.Duration) Option {
	return func(o *clientOptions) {
		if d > 0 {
			o.timeout = d
			o.timeoutSet = true
		}
	}
}

// Client implements Discoverer and LensMaskController against TP-Link cameras'
// Port 80 HTTP+JSON API using MD5-only challenge-response login, per-camera
// singleflight stok caching, lockout cooldown protection, and bounded
// per-camera response caching.
type Client struct {
	clk        clock.Clock
	httpClient *http.Client
	cameras    map[config.CameraName]*cameraState

	// onAuthWait is an optional test hook invoked under cameraState.authMu
	// when a caller joins an in-flight singleflight login.
	onAuthWait func()
}

var (
	_ Discoverer         = (*Client)(nil)
	_ LensMaskController = (*Client)(nil)
)

type cameraState struct {
	name     config.CameraName
	baseURL  string
	user     string
	password config.SecretString

	authMu            sync.Mutex
	stok              string
	stokGen           uint64
	inFlight          *authFlight
	consecAuthFails   int
	authCooldownUntil time.Time

	cacheMu    sync.Mutex
	cacheSeq   uint64
	dateCache  map[dateCacheKey]dateCacheEntry
	eventCache map[eventCacheKey]eventCacheEntry
}

type authFlight struct {
	done              chan struct{}
	stok              string
	gen               uint64
	err               error
	leaderCtxCanceled bool
}

type dateCacheKey struct {
	start string
	end   string
	tz    string
}

type dateCacheEntry struct {
	dates     []string
	storedAt  time.Time
	expiresAt time.Time
	seq       uint64
}

type eventCacheKey struct {
	start int64
	end   int64
}

type eventCacheEntry struct {
	events    []Event
	storedAt  time.Time
	expiresAt time.Time
	seq       uint64
}

// NewClient constructs a Port 80 discovery Client by snapshotting the needed fields
// from cameras. No network calls are issued during construction.
func NewClient(cameras map[config.CameraName]config.CameraConfig, opts ...Option) *Client {
	var cfg clientOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	clk := cfg.clk
	if clk == nil {
		clk = clock.Real()
	}

	timeout := DefaultTimeout
	if cfg.timeoutSet {
		timeout = cfg.timeout
	}

	rt := cfg.rt
	if rt == nil {
		rt = http.DefaultTransport
	}

	httpClient := &http.Client{
		Transport: rt,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectBlocked
		},
	}

	states := make(map[config.CameraName]*cameraState, len(cameras))
	for name, cam := range cameras {
		states[name] = &cameraState{
			name:       name,
			baseURL:    "http://" + net.JoinHostPort(cam.Host, "80"),
			user:       cam.User,
			password:   cam.Password,
			dateCache:  make(map[dateCacheKey]dateCacheEntry),
			eventCache: make(map[eventCacheKey]eventCacheEntry),
		}
	}

	return &Client{
		clk:        clk,
		httpClient: httpClient,
		cameras:    states,
	}
}

// SearchDates returns the sorted, unique YYYYMMDD dates with recordings within dates.
func (c *Client) SearchDates(ctx context.Context, cam config.CameraName, dates DateRange, tz TimezoneOffset, bypassCache bool) ([]string, error) {
	if !dates.isValid() {
		return nil, fmt.Errorf("%w: date range not initialized", ErrInvalidRange)
	}
	if !tz.isValid() {
		return nil, fmt.Errorf("%w: timezone not initialized", ErrInvalidTimezone)
	}
	s, ok := c.cameras[cam]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrCameraNotFound, cam)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	key := dateCacheKey{
		start: dates.start,
		end:   dates.end,
		tz:    tz.raw,
	}
	if !bypassCache {
		if cached, hit := s.getCachedDates(key, c.clk.Now()); hit {
			return cached, nil
		}
	}

	reqBody := searchDatesRequest{
		Method: "do",
		Playback: searchDatesPlaybackReq{
			SearchYearUtility: searchYearUtilityReq{
				StartDate: dates.start,
				EndDate:   dates.end,
				Timezone:  tz.raw,
				Channel:   []int{0},
			},
		},
	}

	var resp searchDatesResponse
	if err := c.doDS(ctx, s, reqBody, &resp); err != nil {
		return nil, err
	}

	parsed, err := parseSearchDatesResult(resp)
	if err != nil {
		return nil, fmt.Errorf("%w: camera %q: %v", ErrProtocol, s.name, err)
	}

	s.putCachedDates(key, parsed, c.clk.Now())
	return slices.Clone(parsed), nil
}

// GetEvents fetches, deduplicates, and sorts timeline events within window via paginated get_event_list calls.
func (c *Client) GetEvents(ctx context.Context, cam config.CameraName, window TimeRange, bypassCache bool) ([]Event, error) {
	if !window.isValid() {
		return nil, fmt.Errorf("%w: time range not initialized", ErrInvalidRange)
	}
	s, ok := c.cameras[cam]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrCameraNotFound, cam)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	key := eventCacheKey{
		start: window.start,
		end:   window.end,
	}
	if !bypassCache {
		if cached, hit := s.getCachedEvents(key, c.clk.Now()); hit {
			return cached, nil
		}
	}

	clientID, err := newClientID()
	if err != nil {
		return nil, fmt.Errorf("tplinkhttp: generate client_id: %w", err)
	}
	tsMicro := strconv.FormatInt(c.clk.Now().UnixMicro(), 10)
	startStr := strconv.FormatInt(window.start, 10)
	endStr := strconv.FormatInt(window.end, 10)

	seen := make(map[Event]struct{})
	events := make([]Event, 0)

	for page := 0; page < maxEventPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		reqBody := getEventListRequest{
			Method: "do",
			Playback: getEventListPlaybackReq{
				GetEventList: getEventListParams{
					Channel:    []string{"0"},
					Timestamp:  tsMicro,
					StartIndex: strconv.Itoa(page * eventPageSize),
					MaxNum:     strconv.Itoa(eventPageSize),
					ClientID:   clientID,
					StartTime:  startStr,
					EndTime:    endStr,
				},
			},
		}

		var resp getEventListResponse
		if err := c.doDS(ctx, s, reqBody, &resp); err != nil {
			return nil, err
		}

		pageEvents, err := parseEventListPage(resp)
		if err != nil {
			return nil, fmt.Errorf("%w: camera %q: %v", ErrProtocol, s.name, err)
		}

		for _, ev := range pageEvents {
			if _, dup := seen[ev]; !dup {
				seen[ev] = struct{}{}
				events = append(events, ev)
			}
		}

		if len(pageEvents) < eventPageSize {
			break
		}
	}

	slices.SortFunc(events, compareEvent)

	s.putCachedEvents(key, events, window.end, c.clk.Now())
	return slices.Clone(events), nil
}

// GetLensMask queries the live lens mask state ("on" -> true, "off" -> false)
// directly from the camera without caching.
func (c *Client) GetLensMask(ctx context.Context, cam config.CameraName) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s, ok := c.cameras[cam]
	if !ok {
		return false, fmt.Errorf("%w: %q", ErrCameraNotFound, cam)
	}

	reqBody := getLensMaskRequest{
		Method:   "get",
		LensMask: lensMaskGetSection{Name: "lens_mask_info"},
	}

	var resp getLensMaskResponse
	if err := c.doDS(ctx, s, reqBody, &resp); err != nil {
		return false, err
	}
	if resp.LensMask == nil || resp.LensMask.LensMaskInfo == nil || resp.LensMask.LensMaskInfo.Enabled == nil {
		return false, fmt.Errorf("%w: camera %q missing lens_mask_info.enabled", ErrProtocol, cam)
	}

	switch v := *resp.LensMask.LensMaskInfo.Enabled; v {
	case "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("%w: camera %q unexpected lens_mask enabled value %q", ErrProtocol, cam, v)
	}
}

// SetLensMask enables or disables the camera's lens mask via Port 80 HTTP+JSON API.
func (c *Client) SetLensMask(ctx context.Context, cam config.CameraName, enabled bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s, ok := c.cameras[cam]
	if !ok {
		return fmt.Errorf("%w: %q", ErrCameraNotFound, cam)
	}

	val := "off"
	if enabled {
		val = "on"
	}
	reqBody := setLensMaskRequest{
		Method: "set",
		LensMask: lensMaskSetSection{
			LensMaskInfo: lensMaskSetInfo{Enabled: val},
		},
	}

	var resp setLensMaskResponse
	return c.doDS(ctx, s, reqBody, &resp)
}

func compareEvent(a, b Event) int {
	if a.Start != b.Start {
		if a.Start < b.Start {
			return -1
		}
		return 1
	}
	if a.End != b.End {
		if a.End < b.End {
			return -1
		}
		return 1
	}
	if a.Type != b.Type {
		if a.Type < b.Type {
			return -1
		}
		return 1
	}
	return 0
}

func (s *cameraState) getCachedDates(key dateCacheKey, now time.Time) ([]string, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	entry, ok := s.dateCache[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		delete(s.dateCache, key)
		return nil, false
	}
	return slices.Clone(entry.dates), true
}

func (s *cameraState) putCachedDates(key dateCacheKey, dates []string, now time.Time) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	if _, exists := s.dateCache[key]; !exists && len(s.dateCache) >= maxDateCacheEntries {
		// Evict expired entries first.
		for k, v := range s.dateCache {
			if !now.Before(v.expiresAt) {
				delete(s.dateCache, k)
			}
		}
		// If still full, evict the entry with the oldest storedAt (FIFO tie-break).
		if len(s.dateCache) >= maxDateCacheEntries {
			var (
				oldestKey   dateCacheKey
				oldestEntry dateCacheEntry
				hasOldest   bool
			)
			for k, v := range s.dateCache {
				if !hasOldest ||
					v.storedAt.Before(oldestEntry.storedAt) ||
					(v.storedAt.Equal(oldestEntry.storedAt) && v.seq < oldestEntry.seq) {
					oldestKey = k
					oldestEntry = v
					hasOldest = true
				}
			}
			if hasOldest {
				delete(s.dateCache, oldestKey)
			}
		}
	}

	s.cacheSeq++
	s.dateCache[key] = dateCacheEntry{
		dates:     slices.Clone(dates),
		storedAt:  now,
		expiresAt: now.Add(dateCacheTTL),
		seq:       s.cacheSeq,
	}
}

func (s *cameraState) getCachedEvents(key eventCacheKey, now time.Time) ([]Event, bool) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	entry, ok := s.eventCache[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		delete(s.eventCache, key)
		return nil, false
	}
	return slices.Clone(entry.events), true
}

func (s *cameraState) putCachedEvents(key eventCacheKey, events []Event, windowEndUnix int64, now time.Time) {
	ttl := recentEventCacheTTL
	if windowEndUnix < now.Add(-pastEventGraceWindow).Unix() {
		ttl = pastEventCacheTTL
	}

	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	if _, exists := s.eventCache[key]; !exists && len(s.eventCache) >= maxEventCacheEntries {
		// Evict expired entries first.
		for k, v := range s.eventCache {
			if !now.Before(v.expiresAt) {
				delete(s.eventCache, k)
			}
		}
		// If still full, evict the entry with the oldest storedAt (FIFO tie-break).
		if len(s.eventCache) >= maxEventCacheEntries {
			var (
				oldestKey   eventCacheKey
				oldestEntry eventCacheEntry
				hasOldest   bool
			)
			for k, v := range s.eventCache {
				if !hasOldest ||
					v.storedAt.Before(oldestEntry.storedAt) ||
					(v.storedAt.Equal(oldestEntry.storedAt) && v.seq < oldestEntry.seq) {
					oldestKey = k
					oldestEntry = v
					hasOldest = true
				}
			}
			if hasOldest {
				delete(s.eventCache, oldestKey)
			}
		}
	}

	s.cacheSeq++
	s.eventCache[key] = eventCacheEntry{
		events:    slices.Clone(events),
		storedAt:  now,
		expiresAt: now.Add(ttl),
		seq:       s.cacheSeq,
	}
}

func (c *Client) doDS(ctx context.Context, s *cameraState, reqPayload any, out any) error {
	payloadBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return fmt.Errorf("tplinkhttp: marshal request: %w", err)
	}

	stok, gen, err := c.ensureAuth(ctx, s, 0)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 2; attempt++ {
		if stok == "" {
			return fmt.Errorf("%w: camera %q: empty stok", ErrProtocol, s.name)
		}

		encodedStok := encodeURIComponent(stok)
		dsURL := s.baseURL + "/stok=" + encodedStok + "/ds"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, dsURL, bytes.NewReader(payloadBytes))
		if err != nil {
			return sanitizeHTTPError(err, stok, encodedStok, s.password.Value())
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return sanitizeHTTPError(err, stok, encodedStok, s.password.Value())
		}

		body, readErr := readLimitedBody(resp.Body, maxResponseBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return sanitizeHTTPError(readErr, stok, encodedStok, s.password.Value())
		}

		var env dsEnvelope
		unmarshalErr := json.Unmarshal(body, &env)

		isExpired := resp.StatusCode == http.StatusUnauthorized ||
			(unmarshalErr == nil && env.ErrorCode != nil && *env.ErrorCode == errCodeUnauthorized)
		if isExpired {
			if attempt == 0 {
				stok, gen, err = c.ensureAuth(ctx, s, gen)
				if err != nil {
					return err
				}
				continue
			}
			code := 0
			if env.ErrorCode != nil {
				code = *env.ErrorCode
			}
			return fmt.Errorf("%w: camera %q: unauthorized after token refresh (status=%d, error_code=%d)", ErrProtocol, s.name, resp.StatusCode, code)
		}

		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%w: camera %q: unexpected HTTP status %d", ErrProtocol, s.name, resp.StatusCode)
		}
		if unmarshalErr != nil {
			return fmt.Errorf("%w: camera %q: invalid JSON response", ErrProtocol, s.name)
		}
		if env.ErrorCode == nil {
			return fmt.Errorf("%w: camera %q: missing error_code in response", ErrProtocol, s.name)
		}
		if *env.ErrorCode != 0 {
			return fmt.Errorf("%w: camera %q: camera returned error_code %d", ErrProtocol, s.name, *env.ErrorCode)
		}
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("%w: camera %q: decode response payload", ErrProtocol, s.name)
		}
		return nil
	}

	return fmt.Errorf("%w: camera %q: exhausted auth retries", ErrProtocol, s.name)
}

// ensureAuth returns a non-empty stok whose generation differs from failedGen,
// coalescing concurrent logins per camera and enforcing the lockout circuit breaker.
func (c *Client) ensureAuth(ctx context.Context, s *cameraState, failedGen uint64) (string, uint64, error) {
	for {
		s.authMu.Lock()

		// Invalidate the cached token if we are reporting that this exact generation expired.
		if failedGen != 0 && s.stokGen == failedGen {
			s.stok = ""
		}

		// Reuse an existing valid token (including one already rotated by another caller).
		if s.stok != "" && s.stokGen != failedGen {
			stok, gen := s.stok, s.stokGen
			s.authMu.Unlock()
			return stok, gen, nil
		}

		// Enforce lockout cooldown before hitting the camera.
		if c.clk.Now().Before(s.authCooldownUntil) {
			s.authMu.Unlock()
			return "", 0, fmt.Errorf("%w: camera %q", ErrAuthCooldown, s.name)
		}

		// Join an in-flight login if one is already running.
		if s.inFlight != nil {
			flight := s.inFlight
			if c.onAuthWait != nil {
				c.onAuthWait()
			}
			s.authMu.Unlock()

			select {
			case <-ctx.Done():
				return "", 0, ctx.Err()
			case <-flight.done:
				if flight.err == nil && flight.stok != "" && flight.gen != failedGen {
					return flight.stok, flight.gen, nil
				}
				if flight.err != nil {
					// If the leader's context was canceled while ours is still active, retry.
					if flight.leaderCtxCanceled && ctx.Err() == nil {
						continue
					}
					return "", 0, flight.err
				}
				continue
			}
		}

		if err := ctx.Err(); err != nil {
			s.authMu.Unlock()
			return "", 0, err
		}

		// Become the singleflight login leader for this camera.
		flight := &authFlight{done: make(chan struct{})}
		s.inFlight = flight
		s.authMu.Unlock()

		stok, gen, err := c.runLeaderLogin(ctx, s, flight)
		return stok, gen, err
	}
}

func (c *Client) runLeaderLogin(ctx context.Context, s *cameraState, flight *authFlight) (stok string, gen uint64, err error) {
	var (
		isAuthFail    bool
		remainingTime *int
		completed     bool
	)

	defer func() {
		s.authMu.Lock()
		if !completed {
			// Panic safety: never leave waiters blocked on flight.done.
			flight.err = fmt.Errorf("%w: camera %q: login aborted", ErrProtocol, s.name)
		} else if err == nil {
			s.stok = stok
			s.stokGen++
			gen = s.stokGen
			s.consecAuthFails = 0
			s.authCooldownUntil = time.Time{}
			flight.stok = s.stok
			flight.gen = s.stokGen
		} else {
			if isAuthFail {
				s.consecAuthFails++
				cooldown := authCooldownInitial
				if s.consecAuthFails >= authCooldownMaxFails ||
					(remainingTime != nil && *remainingTime <= authCooldownLowRemaining) {
					cooldown = authCooldownEscalated
				}
				s.authCooldownUntil = c.clk.Now().Add(cooldown)
			}
			flight.err = err
			flight.leaderCtxCanceled = ctx.Err() != nil &&
				(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
		}
		s.inFlight = nil
		close(flight.done)
		s.authMu.Unlock()
	}()

	stok, isAuthFail, remainingTime, err = c.performMD5Login(ctx, s)
	completed = true
	return stok, 0, err
}

func (c *Client) performMD5Login(ctx context.Context, s *cameraState) (stok string, isAuthFail bool, remainingTime *int, err error) {
	// Step 1: Challenge probe.
	challengeURL := s.baseURL + "/"
	challengePayload := []byte(`{"method":"do","login":{}}`)
	req1, err := http.NewRequestWithContext(ctx, http.MethodPost, challengeURL, bytes.NewReader(challengePayload))
	if err != nil {
		return "", false, nil, sanitizeHTTPError(err, s.password.Value())
	}
	req1.Header.Set("Content-Type", "application/json")

	resp1, err := c.httpClient.Do(req1)
	if err != nil {
		if resp1 != nil && resp1.Body != nil {
			_ = resp1.Body.Close()
		}
		return "", false, nil, sanitizeHTTPError(err, s.password.Value())
	}
	body1, readErr := readLimitedBody(resp1.Body, maxResponseBytes)
	_ = resp1.Body.Close()
	if readErr != nil {
		return "", false, nil, sanitizeHTTPError(readErr, s.password.Value())
	}

	if resp1.StatusCode != http.StatusUnauthorized && resp1.StatusCode != http.StatusOK {
		return "", false, nil, fmt.Errorf("%w: camera %q: login challenge returned HTTP %d", ErrProtocol, s.name, resp1.StatusCode)
	}

	var challenge loginChallengeResponse
	if err := json.Unmarshal(body1, &challenge); err != nil {
		return "", false, nil, fmt.Errorf("%w: camera %q: invalid login challenge JSON", ErrProtocol, s.name)
	}
	if challenge.Data.Nonce == "" || challenge.Data.MD5EncryptType == nil || *challenge.Data.MD5EncryptType != 1 {
		return "", false, nil, fmt.Errorf("%w: camera %q requires MD5 auth (md5_encrypt_type=1) with non-empty nonce", ErrUnsupportedAuth, s.name)
	}

	// Step 2: MD5 challenge-response login (NO RSA / orgAuthPwd fallback).
	sum := md5.Sum([]byte(s.password.Value() + ":" + challenge.Data.Nonce))
	passwordHex := hex.EncodeToString(sum[:])

	loginReqBody, err := json.Marshal(loginSubmitRequest{
		Method: "do",
		Login: loginSubmitParams{
			Username:       s.user,
			Password:       passwordHex,
			EncryptType:    "2",
			MD5EncryptType: "1",
		},
	})
	if err != nil {
		return "", false, nil, fmt.Errorf("tplinkhttp: marshal login request: %w", err)
	}

	req2, err := http.NewRequestWithContext(ctx, http.MethodPost, challengeURL, bytes.NewReader(loginReqBody))
	if err != nil {
		return "", false, nil, sanitizeHTTPError(err, s.password.Value(), passwordHex)
	}
	req2.Header.Set("Content-Type", "application/json")

	resp2, err := c.httpClient.Do(req2)
	if err != nil {
		if resp2 != nil && resp2.Body != nil {
			_ = resp2.Body.Close()
		}
		return "", false, nil, sanitizeHTTPError(err, s.password.Value(), passwordHex)
	}
	body2, readErr := readLimitedBody(resp2.Body, maxResponseBytes)
	_ = resp2.Body.Close()
	if readErr != nil {
		return "", false, nil, sanitizeHTTPError(readErr, s.password.Value(), passwordHex)
	}

	var loginResp loginSubmitResponse
	unmarshalErr := json.Unmarshal(body2, &loginResp)

	if resp2.StatusCode == http.StatusUnauthorized || (unmarshalErr == nil && loginResp.ErrorCode == errCodeUnauthorized) {
		var rem *int
		if unmarshalErr == nil && loginResp.Data.Time != nil {
			v := *loginResp.Data.Time
			rem = &v
		}
		return "", true, rem, fmt.Errorf("%w: camera %q: login rejected (status=%d, error_code=%d)", ErrProtocol, s.name, resp2.StatusCode, loginResp.ErrorCode)
	}

	if resp2.StatusCode != http.StatusOK {
		return "", false, nil, fmt.Errorf("%w: camera %q: login returned HTTP %d", ErrProtocol, s.name, resp2.StatusCode)
	}
	if unmarshalErr != nil {
		return "", false, nil, fmt.Errorf("%w: camera %q: invalid login response JSON", ErrProtocol, s.name)
	}
	if loginResp.ErrorCode != 0 {
		return "", false, nil, fmt.Errorf("%w: camera %q: login returned error_code %d", ErrProtocol, s.name, loginResp.ErrorCode)
	}
	if loginResp.Stok == "" {
		return "", false, nil, fmt.Errorf("%w: camera %q: login returned empty stok", ErrProtocol, s.name)
	}

	return loginResp.Stok, false, nil, nil
}

// encodeURIComponent matches JavaScript's encodeURIComponent (ECMA-262):
// leaves A-Z a-z 0-9 - _ . ! ~ * ' ( ) unescaped and percent-encodes all other UTF-8 bytes in uppercase hex.
func encodeURIComponent(s string) string {
	const upperHex = "0123456789ABCDEF"

	needsEscape := false
	for i := 0; i < len(s); i++ {
		if !isURIComponentUnescaped(s[i]) {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + 16)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isURIComponentUnescaped(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0f])
	}
	return b.String()
}

func isURIComponentUnescaped(b byte) bool {
	if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '-', '_', '.', '!', '~', '*', '\'', '(', ')':
		return true
	default:
		return false
	}
}

func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: response body exceeds %d bytes", ErrProtocol, limit)
	}
	return data, nil
}

// sanitizeHTTPError strips *url.Error.URL so sensitive tokens in /stok=<token>/ds
// can never leak into returned errors or logs, while preserving underlying sentinel errors.
func sanitizeHTTPError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}

	op := ""
	inner := err
	for {
		var uerr *url.Error
		if !errors.As(inner, &uerr) {
			break
		}
		if op == "" && uerr.Op != "" {
			op = strings.ToLower(uerr.Op)
		}
		if uerr.Err == nil {
			inner = errors.New("request failed")
			break
		}
		inner = uerr.Err
	}

	if errors.Is(inner, ErrRedirectBlocked) {
		return ErrRedirectBlocked
	}

	if errorChainContainsAny(inner, secrets) {
		cleanMsg := redactAll(inner.Error(), secrets)
		if op != "" {
			cleanMsg = fmt.Sprintf("tplinkhttp: http %s: %s", op, cleanMsg)
		} else {
			cleanMsg = "tplinkhttp: " + cleanMsg
		}
		switch {
		case errors.Is(inner, context.DeadlineExceeded):
			return &sanitizedErr{msg: cleanMsg, wrap: context.DeadlineExceeded}
		case errors.Is(inner, context.Canceled):
			return &sanitizedErr{msg: cleanMsg, wrap: context.Canceled}
		case errors.Is(inner, ErrProtocol):
			return &sanitizedErr{msg: cleanMsg, wrap: ErrProtocol}
		default:
			return errors.New(cleanMsg)
		}
	}

	if op != "" {
		return fmt.Errorf("tplinkhttp: http %s: %w", op, inner)
	}
	return inner
}

type sanitizedErr struct {
	msg  string
	wrap error
}

func (e *sanitizedErr) Error() string { return e.msg }
func (e *sanitizedErr) Unwrap() error { return e.wrap }

func errorChainContainsAny(err error, secrets []string) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(msg, secret) {
			return true
		}
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return errorChainContainsAny(u.Unwrap(), secrets)
	case interface{ Unwrap() []error }:
		for _, child := range u.Unwrap() {
			if errorChainContainsAny(child, secrets) {
				return true
			}
		}
	}
	return false
}

func redactAll(msg string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, redactedPlaceholder)
		}
	}
	return msg
}

func newClientID() (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40 // UUID version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// Wire JSON types for TP-Link Port 80 HTTP+JSON API.

type dsEnvelope struct {
	ErrorCode *int `json:"error_code"`
}

type loginChallengeResponse struct {
	ErrorCode int `json:"error_code"`
	Data      struct {
		Code           int      `json:"code"`
		EncryptType    []string `json:"encrypt_type"`
		Nonce          string   `json:"nonce"`
		MD5EncryptType *int     `json:"md5_encrypt_type"`
		Time           *int     `json:"time"`
		MaxTime        *int     `json:"max_time"`
	} `json:"data"`
}

type loginSubmitRequest struct {
	Method string            `json:"method"`
	Login  loginSubmitParams `json:"login"`
}

type loginSubmitParams struct {
	Username       string `json:"username"`
	Password       string `json:"password"`
	EncryptType    string `json:"encrypt_type"`
	MD5EncryptType string `json:"md5_encrypt_type"`
}

type loginSubmitResponse struct {
	UserGroup string `json:"user_group"`
	Stok      string `json:"stok"`
	ErrorCode int    `json:"error_code"`
	Data      struct {
		Code    int  `json:"code"`
		Time    *int `json:"time"`
		MaxTime *int `json:"max_time"`
	} `json:"data"`
}

type searchDatesRequest struct {
	Method   string                 `json:"method"`
	Playback searchDatesPlaybackReq `json:"playback"`
}

type searchDatesPlaybackReq struct {
	SearchYearUtility searchYearUtilityReq `json:"search_year_utility"`
}

type searchYearUtilityReq struct {
	StartDate string `json:"start_date"`
	EndDate   string `json:"end_date"`
	Timezone  string `json:"timezone"`
	Channel   []int  `json:"channel"`
}

type searchDatesResponse struct {
	ErrorCode int `json:"error_code"`
	Playback  *struct {
		SearchResults []map[string]struct {
			Date string `json:"date"`
		} `json:"search_results"`
	} `json:"playback"`
}

func parseSearchDatesResult(resp searchDatesResponse) ([]string, error) {
	if resp.Playback == nil || len(resp.Playback.SearchResults) == 0 {
		return []string{}, nil
	}

	dates := make([]string, 0, len(resp.Playback.SearchResults))
	for _, entry := range resp.Playback.SearchResults {
		for _, item := range entry {
			if _, err := parseYYYYMMDD(item.Date); err != nil {
				return nil, fmt.Errorf("invalid date %q in search_results: %v", item.Date, err)
			}
			dates = append(dates, item.Date)
		}
	}

	slices.Sort(dates)
	dates = slices.Compact(dates)
	return dates, nil
}

type getEventListRequest struct {
	Method   string                  `json:"method"`
	Playback getEventListPlaybackReq `json:"playback"`
}

type getEventListPlaybackReq struct {
	GetEventList getEventListParams `json:"get_event_list"`
}

type getEventListParams struct {
	Channel    []string `json:"channel"`
	Timestamp  string   `json:"timestamp"`
	StartIndex string   `json:"start_index"`
	MaxNum     string   `json:"max_num"`
	ClientID   string   `json:"client_id"`
	StartTime  string   `json:"start_time"`
	EndTime    string   `json:"end_time"`
}

type getEventListResponse struct {
	ErrorCode int `json:"error_code"`
	Playback  *struct {
		EventList *struct {
			StartTime []string `json:"start_time"`
			EndTime   []string `json:"end_time"`
			EventType []string `json:"event_type"`
		} `json:"event_list"`
	} `json:"playback"`
}

func parseEventListPage(resp getEventListResponse) ([]Event, error) {
	if resp.Playback == nil || resp.Playback.EventList == nil {
		return nil, nil
	}
	el := resp.Playback.EventList
	n := len(el.StartTime)
	if len(el.EndTime) != n || len(el.EventType) != n {
		return nil, fmt.Errorf("mismatched event_list array lengths (start_time=%d, end_time=%d, event_type=%d)",
			len(el.StartTime), len(el.EndTime), len(el.EventType))
	}
	if n == 0 {
		return nil, nil
	}

	events := make([]Event, 0, n)
	for i := 0; i < n; i++ {
		startSec, err := strconv.ParseInt(el.StartTime[i], 10, 64)
		if err != nil || startSec <= 0 {
			return nil, fmt.Errorf("invalid start_time[%d] %q", i, el.StartTime[i])
		}
		endSec, err := strconv.ParseInt(el.EndTime[i], 10, 64)
		if err != nil || endSec < startSec {
			return nil, fmt.Errorf("invalid end_time[%d] %q (start=%d)", i, el.EndTime[i], startSec)
		}
		evType, err := strconv.Atoi(el.EventType[i])
		if err != nil || evType <= 0 {
			return nil, fmt.Errorf("invalid event_type[%d] %q", i, el.EventType[i])
		}
		events = append(events, Event{
			Start: startSec,
			End:   endSec,
			Type:  EventType(evType),
		})
	}
	return events, nil
}

type getLensMaskRequest struct {
	Method   string             `json:"method"`
	LensMask lensMaskGetSection `json:"lens_mask"`
}

type lensMaskGetSection struct {
	Name string `json:"name"`
}

type getLensMaskResponse struct {
	LensMask *struct {
		LensMaskInfo *struct {
			Enabled *string `json:"enabled"`
		} `json:"lens_mask_info"`
	} `json:"lens_mask"`
}

type setLensMaskRequest struct {
	Method   string             `json:"method"`
	LensMask lensMaskSetSection `json:"lens_mask"`
}

type lensMaskSetSection struct {
	LensMaskInfo lensMaskSetInfo `json:"lens_mask_info"`
}

type lensMaskSetInfo struct {
	Enabled string `json:"enabled"`
}

type setLensMaskResponse struct{}
