package config

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	DefaultUnixMode             UnixMode      = 0o770
	DefaultCookieTTL            time.Duration = 8760 * time.Hour
	MinCookieSecretLen          int           = 32
	DefaultWebRTCListen         string        = ":8555"
	DefaultRecordingMaxDuration time.Duration = 30 * time.Minute
	DefaultRecordingFileTTL     time.Duration = 30 * time.Minute
	DefaultRTSPPort             int           = 554
	DefaultRTSPPath       string        = "/stream1"
	DefaultIdleGrace      time.Duration = 5 * time.Second
	DefaultTalkSampleRate SampleRate    = 32
	MinTalkSampleRate     SampleRate    = 16
	MaxTalkSampleRate     SampleRate    = 1000
	TalkAudioClockRate    int           = 16000
	DefaultPTZPort        int           = 2020
	MaxCameraNameLen      int           = 64

	maxConfigBytes      = 1 << 20 // 1 MiB
	redactedPlaceholder = "[REDACTED]"
)

// DefaultICEServers returns a fresh copy of the default STUN servers.
func DefaultICEServers() []ICEServer {
	return []ICEServer{
		{
			URLs: []string{
				"stun:stun.cloudflare.com:3478",
				"stun:stun.l.google.com:19302",
			},
		},
	}
}

// CameraName is a validated camera identifier safe for URL query parameters,
// map keys, and structured logs.
type CameraName string

// ParseCameraName validates a camera identifier.
func ParseCameraName(s string) (CameraName, error) {
	if s == "" {
		return "", errors.New("camera name must not be empty")
	}
	if len(s) > MaxCameraNameLen {
		return "", fmt.Errorf("camera name %q exceeds max length %d", s, MaxCameraNameLen)
	}
	if !utf8.ValidString(s) {
		return "", errors.New("camera name contains invalid UTF-8")
	}
	if s == "." || strings.Contains(s, "..") {
		return "", fmt.Errorf("camera name %q must not contain path traversal segments", s)
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("camera name %q must not contain whitespace or control characters", s)
		}
		if r == '/' || r == '\\' {
			return "", fmt.Errorf("camera name %q must not contain path separators", s)
		}
	}
	return CameraName(s), nil
}

func (n CameraName) String() string { return string(n) }

// UnixMode is a validated Unix socket permission mode in the range 0001..0777.
type UnixMode fs.FileMode

// ParseUnixMode parses an octal permission string in the range 0001..0777.
func ParseUnixMode(s string) (UnixMode, error) {
	if s == "" {
		return 0, errors.New("unix_mode must not be empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return 0, fmt.Errorf("unix_mode %q must be an octal permission string (0001..0777)", s)
		}
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("unix_mode %q: %w", s, err)
	}
	if v < 0o001 || v > 0o777 {
		return 0, fmt.Errorf("unix_mode %q out of range (must be 0001..0777)", s)
	}
	return UnixMode(v), nil
}

// FileMode returns the underlying fs.FileMode.
func (m UnixMode) FileMode() fs.FileMode { return fs.FileMode(m) }

func (m UnixMode) String() string { return fmt.Sprintf("%04o", uint32(m)) }

// CookieSecureMode controls when the Secure attribute is set on auth cookies.
type CookieSecureMode string

const (
	CookieSecureTrue  CookieSecureMode = "true"
	CookieSecureFalse CookieSecureMode = "false"
	CookieSecureAuto  CookieSecureMode = "auto"
)

// ParseCookieSecureMode validates the cookie_secure enum value.
func ParseCookieSecureMode(s string) (CookieSecureMode, error) {
	switch CookieSecureMode(s) {
	case CookieSecureTrue, CookieSecureFalse, CookieSecureAuto:
		return CookieSecureMode(s), nil
	default:
		return "", fmt.Errorf("cookie_secure %q must be \"true\", \"false\", or \"auto\"", s)
	}
}

// PermissionSet is a bitmask of granted feature-level permissions.
type PermissionSet uint8

const (
	PermLive PermissionSet = 1 << iota
	PermTalk
	PermPTZ
	PermPlayback
	PermMask

	PermAll = PermLive | PermTalk | PermPTZ | PermPlayback | PermMask
)

// Has reports whether s grants all permission bits set in p.
// A zero p fails closed and returns false.
func (s PermissionSet) Has(p PermissionSet) bool {
	return p != 0 && (s&p) == p
}

// String formats the granted permissions as a comma-separated list.
func (s PermissionSet) String() string {
	if s == 0 {
		return "none"
	}
	var parts []string
	if s.Has(PermLive) {
		parts = append(parts, "live")
	}
	if s.Has(PermTalk) {
		parts = append(parts, "talk")
	}
	if s.Has(PermPTZ) {
		parts = append(parts, "ptz")
	}
	if s.Has(PermPlayback) {
		parts = append(parts, "playback")
	}
	if s.Has(PermMask) {
		parts = append(parts, "mask")
	}
	if unknown := s &^ PermAll; unknown != 0 {
		parts = append(parts, fmt.Sprintf("unknown(0x%02x)", uint8(unknown)))
	}
	return strings.Join(parts, ",")
}

// ParsePermission parses a single feature permission name.
func ParsePermission(s string) (PermissionSet, error) {
	switch s {
	case "live":
		return PermLive, nil
	case "talk":
		return PermTalk, nil
	case "ptz":
		return PermPTZ, nil
	case "playback":
		return PermPlayback, nil
	case "mask":
		return PermMask, nil
	default:
		return 0, fmt.Errorf("unknown permission %q (must be \"live\", \"talk\", \"ptz\", \"playback\", or \"mask\")", s)
	}
}

// SampleRate is the validated MULTITRANS talk packet pacing rate (packets/sec).
// It is guaranteed to lie in [16, 1000] and evenly divide 16000.
type SampleRate int

// ParseSampleRate validates a MULTITRANS talk pacing rate.
func ParseSampleRate(v int) (SampleRate, error) {
	sr := SampleRate(v)
	if sr < MinTalkSampleRate || sr > MaxTalkSampleRate {
		return 0, fmt.Errorf("talk.sample_rate %d out of range [%d, %d]", v, MinTalkSampleRate, MaxTalkSampleRate)
	}
	if TalkAudioClockRate%v != 0 {
		return 0, fmt.Errorf("talk.sample_rate %d must evenly divide %d", v, TalkAudioClockRate)
	}
	return sr, nil
}

// ChunkSize returns the number of 16 kHz μ-law bytes sent per paced tick.
func (r SampleRate) ChunkSize() int {
	return TalkAudioClockRate / int(r)
}

// TickInterval returns the exact pacing duration between outbound talk packets.
func (r SampleRate) TickInterval() time.Duration {
	return time.Second / time.Duration(r)
}

// SecretBytes holds sensitive binary key material whose formatted and
// serialized representations are always redacted.
type SecretBytes struct {
	raw []byte
}

// NewSecretBytes constructs a SecretBytes holding a defensive copy of b.
func NewSecretBytes(b []byte) SecretBytes {
	if len(b) == 0 {
		return SecretBytes{}
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return SecretBytes{raw: cp}
}

// Bytes returns a fresh copy of the secret bytes so callers cannot mutate
// internal state.
func (s SecretBytes) Bytes() []byte {
	if len(s.raw) == 0 {
		return nil
	}
	cp := make([]byte, len(s.raw))
	copy(cp, s.raw)
	return cp
}

// Len returns the number of secret bytes.
func (s SecretBytes) Len() int { return len(s.raw) }

// IsZero reports whether no secret bytes are stored.
func (s SecretBytes) IsZero() bool { return len(s.raw) == 0 }

// Equal compares two SecretBytes values in constant time.
func (s SecretBytes) Equal(other SecretBytes) bool {
	return subtle.ConstantTimeCompare(s.raw, other.raw) == 1
}

func (SecretBytes) String() string                  { return redactedPlaceholder }
func (SecretBytes) GoString() string                { return "SecretBytes(" + redactedPlaceholder + ")" }
func (SecretBytes) MarshalJSON() ([]byte, error)    { return []byte(`"` + redactedPlaceholder + `"`), nil }
func (SecretBytes) MarshalText() ([]byte, error)    { return []byte(redactedPlaceholder), nil }
func (SecretBytes) MarshalYAML() (any, error)       { return redactedPlaceholder, nil }
func (SecretBytes) LogValue() slog.Value            { return slog.StringValue(redactedPlaceholder) }

// SecretString holds a sensitive string (such as a password or TURN credential)
// whose formatted and serialized representations are always redacted.
type SecretString struct {
	raw string
}

// NewSecretString constructs a SecretString.
func NewSecretString(s string) SecretString { return SecretString{raw: s} }

// Value returns the raw secret string for explicit use at protocol boundaries.
func (s SecretString) Value() string { return s.raw }

// Len returns the byte length of the secret string.
func (s SecretString) Len() int { return len(s.raw) }

// IsEmpty reports whether the secret string is empty.
func (s SecretString) IsEmpty() bool { return s.raw == "" }

func (SecretString) String() string                  { return redactedPlaceholder }
func (SecretString) GoString() string                { return "SecretString(" + redactedPlaceholder + ")" }
func (SecretString) MarshalJSON() ([]byte, error)    { return []byte(`"` + redactedPlaceholder + `"`), nil }
func (SecretString) MarshalText() ([]byte, error)    { return []byte(redactedPlaceholder), nil }
func (SecretString) MarshalYAML() (any, error)       { return redactedPlaceholder, nil }
func (SecretString) LogValue() slog.Value            { return slog.StringValue(redactedPlaceholder) }

// Config is the validated, immutable-by-convention server configuration.
type Config struct {
	HTTP      HTTPConfig
	Auth      *AuthConfig
	WebRTC    WebRTCConfig
	Recording RecordingConfig
	Cameras   map[CameraName]CameraConfig
}

type HTTPConfig struct {
	Listen               string
	UnixListen           string
	UnixMode             UnixMode
	AllowedOrigins       []string
	AllowMissingWSOrigin bool
}

// AuthUser defines a single static user and its granted feature permissions.
type AuthUser struct {
	Username    string
	Password    SecretString
	Permissions PermissionSet
}

// Validate checks all invariants on an AuthUser.
func (u AuthUser) Validate() error {
	if u.Username == "" {
		return errors.New("username must not be empty")
	}
	if !utf8.ValidString(u.Username) {
		return errors.New("username contains invalid UTF-8")
	}
	if hasWhitespaceOrControl(u.Username) || strings.ContainsRune(u.Username, ':') {
		return errors.New("username must not contain ':', whitespace, or control characters")
	}
	if u.Password.IsEmpty() {
		return errors.New("password must not be empty")
	}
	if !utf8.ValidString(u.Password.Value()) {
		return errors.New("password contains invalid UTF-8")
	}
	if hasControlChar(u.Password.Value()) {
		return errors.New("password must not contain control characters")
	}
	if u.Permissions == 0 {
		return errors.New("permissions must not be empty")
	}
	if u.Permissions&^PermAll != 0 {
		return fmt.Errorf("permissions contains unknown bits 0x%02x", uint8(u.Permissions&^PermAll))
	}
	if (u.Permissions.Has(PermTalk) || u.Permissions.Has(PermPTZ)) && !u.Permissions.Has(PermLive) {
		return errors.New("talk and ptz permissions require live permission")
	}
	return nil
}

type AuthConfig struct {
	Users        []AuthUser
	CookieSecret SecretBytes
	CookieSecure CookieSecureMode
	CookieTTL    time.Duration
}

type WebRTCConfig struct {
	Listen     string
	ICEServers []ICEServer
}

// RecordingConfig configures server-side recording duration caps, finalized
// artifact retention TTL, and optional storage base directory.
type RecordingConfig struct {
	MaxDuration time.Duration
	FileTTL     time.Duration
	Dir         string // "" means auto (/var/tmp with os.TempDir() fallback)
}

type ICEServer struct {
	URLs       []string
	Username   string
	Credential SecretString
}

type CameraConfig struct {
	Host      string
	RTSPPort  int
	RTSPPath  string
	User      string
	Password  SecretString
	IdleGrace time.Duration
	Talk      TalkConfig
	PTZ       PTZConfig
}

type TalkConfig struct {
	Enabled    bool
	Port       int
	SampleRate SampleRate
}

type PTZConfig struct {
	Enabled bool
	Port    int
	Profile string
}

// Raw YAML structs mirror the exact schema using pointers where omitted vs
// explicitly set values carry distinct semantics.
type rawConfig struct {
	HTTP           rawHTTPConfig               `yaml:"http"`
	Auth           *rawAuthConfig              `yaml:"auth"`
	WebRTC         *rawWebRTCConfig            `yaml:"webrtc"`
	Recording      *rawRecordingConfig         `yaml:"recording"`
	CameraDefaults *rawCameraDefaults          `yaml:"camera_defaults"`
	Cameras        map[string]*rawCameraConfig `yaml:"cameras"`
}

type rawRecordingConfig struct {
	MaxDuration *string `yaml:"max_duration"`
	FileTTL     *string `yaml:"file_ttl"`
	Dir         *string `yaml:"dir"`
}

type rawCameraDefaults struct {
	User     *string `yaml:"user"`
	Password *string `yaml:"password"`
}

type rawHTTPConfig struct {
	Listen               string   `yaml:"listen"`
	UnixListen           string   `yaml:"unix_listen"`
	UnixMode             *string  `yaml:"unix_mode"`
	AllowedOrigins       []string `yaml:"allowed_origins"`
	AllowMissingWSOrigin bool     `yaml:"allow_missing_ws_origin"`
}

type rawAuthConfig struct {
	hasKeys      bool
	Users        *[]rawAuthUser `yaml:"users"`
	CookieSecret *string        `yaml:"cookie_secret"`
	CookieSecure *string        `yaml:"cookie_secure"`
	CookieTTL    *string        `yaml:"cookie_ttl"`
}

type rawAuthUser struct {
	Username    string   `yaml:"username"`
	Password    string   `yaml:"password"`
	Permissions []string `yaml:"permissions"`
}

var (
	allowedAuthConfigKeys = map[string]struct{}{
		"users":         {},
		"cookie_secret": {},
		"cookie_secure": {},
		"cookie_ttl":    {},
	}
	allowedAuthUserKeys = map[string]struct{}{
		"username":    {},
		"password":    {},
		"permissions": {},
	}
)

func (a *rawAuthConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.AliasNode && value.Alias != nil {
		value = value.Alias
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: auth must be a YAML mapping", value.Line)
	}
	if len(value.Content) == 0 {
		a.hasKeys = false
		return nil
	}

	if err := validateYAMLMappingKeys(value, allowedAuthConfigKeys, "auth"); err != nil {
		return err
	}

	for i := 0; i+1 < len(value.Content); i += 2 {
		if value.Content[i].Value != "users" {
			continue
		}
		v := value.Content[i+1]
		if v.Kind == yaml.AliasNode && v.Alias != nil {
			v = v.Alias
		}
		if v.Kind == yaml.ScalarNode && v.Tag == "!!null" {
			continue
		}
		if v.Kind != yaml.SequenceNode {
			return fmt.Errorf("line %d: auth.users must be a YAML sequence", v.Line)
		}
		for idx, elem := range v.Content {
			if err := validateYAMLMappingKeys(elem, allowedAuthUserKeys, fmt.Sprintf("auth.users[%d]", idx)); err != nil {
				return err
			}
		}
	}

	type rawAuthConfigAlias struct {
		Users        *[]rawAuthUser `yaml:"users"`
		CookieSecret *string        `yaml:"cookie_secret"`
		CookieSecure *string        `yaml:"cookie_secure"`
		CookieTTL    *string        `yaml:"cookie_ttl"`
	}
	var alias rawAuthConfigAlias
	if err := value.Decode(&alias); err != nil {
		return err
	}

	a.hasKeys = true
	a.Users = alias.Users
	a.CookieSecret = alias.CookieSecret
	a.CookieSecure = alias.CookieSecure
	a.CookieTTL = alias.CookieTTL
	return nil
}

func validateYAMLMappingKeys(node *yaml.Node, allowed map[string]struct{}, ctxName string) error {
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: %s must be a YAML mapping", node.Line, ctxName)
	}
	seen := make(map[string]struct{}, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		k := node.Content[i]
		if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
			return fmt.Errorf("line %d: %s key must be a string", k.Line, ctxName)
		}
		if _, ok := allowed[k.Value]; !ok {
			return fmt.Errorf("line %d: field %s not found in %s", k.Line, k.Value, ctxName)
		}
		if _, dup := seen[k.Value]; dup {
			return fmt.Errorf("line %d: mapping key %q already defined in %s", k.Line, k.Value, ctxName)
		}
		seen[k.Value] = struct{}{}
	}
	return nil
}

type rawWebRTCConfig struct {
	Listen     *string         `yaml:"listen"`
	ICEServers *[]rawICEServer `yaml:"ice_servers"`
}

type rawICEServer struct {
	URLs       []string `yaml:"urls"`
	Username   string   `yaml:"username"`
	Credential string   `yaml:"credential"`
}

type rawCameraConfig struct {
	Host      string         `yaml:"host"`
	RTSPPort  *int           `yaml:"rtsp_port"`
	RTSPPath  *string        `yaml:"rtsp_path"`
	User      *string        `yaml:"user"`
	Password  *string        `yaml:"password"`
	IdleGrace *string        `yaml:"idle_grace"`
	Talk      *rawTalkConfig `yaml:"talk"`
	PTZ       *rawPTZConfig  `yaml:"ptz"`
}

type rawTalkConfig struct {
	Enabled    *bool `yaml:"enabled"`
	Port       *int  `yaml:"port"`
	SampleRate *int  `yaml:"sample_rate"`
}

type rawPTZConfig struct {
	Enabled *bool  `yaml:"enabled"`
	Port    *int   `yaml:"port"`
	Profile string `yaml:"profile"`
}

// LoadFile opens and parses a YAML configuration file strictly.
func LoadFile(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("config: open %q: %w", path, err)
	}
	defer f.Close()

	cfg, err := Parse(f)
	if err != nil {
		return nil, fmt.Errorf("config: load %q: %w", path, err)
	}
	return cfg, nil
}

// Parse strictly decodes YAML from r (rejecting unknown fields, trailing
// documents/garbage, and invalid UTF-8), applies defaults, and validates every
// invariant.
func Parse(r io.Reader) (*Config, error) {
	return parseWithRand(r, rand.Reader)
}

func parseWithRand(r io.Reader, randReader io.Reader) (*Config, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxConfigBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if len(data) > maxConfigBytes {
		return nil, fmt.Errorf("config exceeds maximum size of %d bytes", maxConfigBytes)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("config contains invalid UTF-8")
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var raw rawConfig
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config is empty")
		}
		return nil, fmt.Errorf("decode yaml: %w", err)
	}

	// Reject any trailing YAML documents or trailing garbage.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("unexpected trailing YAML document")
		}
		return nil, fmt.Errorf("trailing YAML content: %w", err)
	}

	httpCfg, err := validateHTTP(raw.HTTP)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}

	authCfg, err := validateAuth(raw.Auth, randReader)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	webrtcCfg, err := validateWebRTC(raw.WebRTC)
	if err != nil {
		return nil, fmt.Errorf("webrtc: %w", err)
	}

	recordingCfg, err := validateRecording(raw.Recording)
	if err != nil {
		return nil, fmt.Errorf("recording: %w", err)
	}

	camDefaults, err := validateCameraDefaults(raw.CameraDefaults)
	if err != nil {
		return nil, fmt.Errorf("camera_defaults: %w", err)
	}

	cameras, err := validateCameras(raw.Cameras, camDefaults)
	if err != nil {
		return nil, fmt.Errorf("cameras: %w", err)
	}

	return &Config{
		HTTP:      httpCfg,
		Auth:      authCfg,
		WebRTC:    webrtcCfg,
		Recording: recordingCfg,
		Cameras:   cameras,
	}, nil
}

func validateHTTP(raw rawHTTPConfig) (HTTPConfig, error) {
	if raw.Listen == "" && raw.UnixListen == "" {
		return HTTPConfig{}, errors.New("at least one of listen or unix_listen must be configured")
	}

	if raw.Listen != "" {
		if err := validateHostPort(raw.Listen); err != nil {
			return HTTPConfig{}, fmt.Errorf("listen %q: %w", raw.Listen, err)
		}
	}

	if raw.UnixListen != "" {
		if strings.TrimSpace(raw.UnixListen) == "" {
			return HTTPConfig{}, errors.New("unix_listen must not be whitespace-only")
		}
		if hasControlChar(raw.UnixListen) {
			return HTTPConfig{}, errors.New("unix_listen must not contain control characters")
		}
	}

	mode := DefaultUnixMode
	if raw.UnixMode != nil {
		var err error
		mode, err = ParseUnixMode(*raw.UnixMode)
		if err != nil {
			return HTTPConfig{}, err
		}
	}

	var origins []string
	if len(raw.AllowedOrigins) > 0 {
		origins = make([]string, len(raw.AllowedOrigins))
		for i, origin := range raw.AllowedOrigins {
			if err := validateOrigin(origin); err != nil {
				return HTTPConfig{}, fmt.Errorf("allowed_origins[%d] %q: %w", i, origin, err)
			}
			origins[i] = origin
		}
	}

	return HTTPConfig{
		Listen:               raw.Listen,
		UnixListen:           raw.UnixListen,
		UnixMode:             mode,
		AllowedOrigins:       origins,
		AllowMissingWSOrigin: raw.AllowMissingWSOrigin,
	}, nil
}

func validateAuth(raw *rawAuthConfig, randReader io.Reader) (*AuthConfig, error) {
	// Omitted auth block or completely empty mapping (`auth: {}`) disables auth.
	if raw == nil || !raw.hasKeys {
		return nil, nil
	}

	if raw.Users == nil || len(*raw.Users) == 0 {
		return nil, errors.New("users must be non-empty when auth is configured")
	}

	rawUsers := *raw.Users
	users := make([]AuthUser, len(rawUsers))
	seenUsers := make(map[string]struct{}, len(rawUsers))
	for i, ru := range rawUsers {
		if len(ru.Permissions) == 0 {
			return nil, fmt.Errorf("users[%d]: permissions must not be empty", i)
		}
		var perms PermissionSet
		for j, p := range ru.Permissions {
			bit, err := ParsePermission(p)
			if err != nil {
				return nil, fmt.Errorf("users[%d].permissions[%d]: %w", i, j, err)
			}
			if perms.Has(bit) {
				return nil, fmt.Errorf("users[%d].permissions[%d]: duplicate permission %q", i, j, p)
			}
			perms |= bit
		}

		user := AuthUser{
			Username:    ru.Username,
			Password:    NewSecretString(ru.Password),
			Permissions: perms,
		}
		if err := user.Validate(); err != nil {
			return nil, fmt.Errorf("users[%d]: %w", i, err)
		}
		if _, dup := seenUsers[user.Username]; dup {
			return nil, fmt.Errorf("users[%d]: duplicate username %q", i, user.Username)
		}
		seenUsers[user.Username] = struct{}{}
		users[i] = user
	}

	ttl := DefaultCookieTTL
	if raw.CookieTTL != nil {
		d, err := time.ParseDuration(*raw.CookieTTL)
		if err != nil {
			return nil, fmt.Errorf("cookie_ttl %q: %w", *raw.CookieTTL, err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("cookie_ttl %q must be > 0", *raw.CookieTTL)
		}
		ttl = d
	}

	secureMode := CookieSecureAuto
	if raw.CookieSecure != nil {
		var err error
		secureMode, err = ParseCookieSecureMode(*raw.CookieSecure)
		if err != nil {
			return nil, err
		}
	}

	var secret SecretBytes
	if raw.CookieSecret == nil || *raw.CookieSecret == "" {
		buf := make([]byte, MinCookieSecretLen)
		if _, err := io.ReadFull(randReader, buf); err != nil {
			return nil, fmt.Errorf("generate cookie_secret: %w", err)
		}
		secret = NewSecretBytes(buf)
	} else {
		var err error
		secret, err = parseCookieSecret(*raw.CookieSecret)
		if err != nil {
			return nil, fmt.Errorf("cookie_secret: %w", err)
		}
	}

	return &AuthConfig{
		Users:        users,
		CookieSecret: secret,
		CookieSecure: secureMode,
		CookieTTL:    ttl,
	}, nil
}

func parseCookieSecret(raw string) (SecretBytes, error) {
	var (
		decoded []byte
		err     error
	)

	switch {
	case strings.HasPrefix(raw, "hex:"):
		payload := strings.TrimPrefix(raw, "hex:")
		decoded, err = hex.DecodeString(payload)
		if err != nil {
			return SecretBytes{}, fmt.Errorf("invalid hex encoding: %w", err)
		}
	case strings.HasPrefix(raw, "base64:"):
		payload := strings.TrimPrefix(raw, "base64:")
		decoded, err = decodeBase64Strict(payload)
		if err != nil {
			return SecretBytes{}, fmt.Errorf("invalid base64 encoding: %w", err)
		}
	case strings.HasPrefix(raw, "raw:"):
		decoded = []byte(strings.TrimPrefix(raw, "raw:"))
	default:
		return SecretBytes{}, errors.New(`must use an explicit "hex:", "base64:", or "raw:" prefix`)
	}

	if len(decoded) < MinCookieSecretLen {
		return SecretBytes{}, fmt.Errorf("decoded length %d is less than minimum %d bytes", len(decoded), MinCookieSecretLen)
	}
	return NewSecretBytes(decoded), nil
}

func decodeBase64Strict(s string) ([]byte, error) {
	if s == "" {
		return nil, errors.New("empty base64 payload")
	}
	if hasWhitespaceOrControl(s) {
		return nil, errors.New("base64 payload must not contain whitespace or control characters")
	}

	isURLSafe := strings.ContainsAny(s, "-_")
	isPadded := strings.ContainsRune(s, '=')

	var enc *base64.Encoding
	switch {
	case isURLSafe && isPadded:
		enc = base64.URLEncoding.Strict()
	case isURLSafe && !isPadded:
		enc = base64.RawURLEncoding.Strict()
	case !isURLSafe && isPadded:
		enc = base64.StdEncoding.Strict()
	default:
		enc = base64.RawStdEncoding.Strict()
	}
	return enc.DecodeString(s)
}

func validateWebRTC(raw *rawWebRTCConfig) (WebRTCConfig, error) {
	cfg := WebRTCConfig{
		Listen:     DefaultWebRTCListen,
		ICEServers: DefaultICEServers(),
	}
	if raw == nil {
		return cfg, nil
	}

	if raw.Listen != nil {
		cfg.Listen = *raw.Listen
		if cfg.Listen != "" {
			if err := validateHostPort(cfg.Listen); err != nil {
				return WebRTCConfig{}, fmt.Errorf("listen %q: %w", cfg.Listen, err)
			}
		}
	}

	if raw.ICEServers != nil {
		servers := make([]ICEServer, len(*raw.ICEServers))
		for i, srv := range *raw.ICEServers {
			if len(srv.URLs) == 0 {
				return WebRTCConfig{}, fmt.Errorf("ice_servers[%d].urls must not be empty", i)
			}
			urls := make([]string, len(srv.URLs))
			for j, u := range srv.URLs {
				if err := validateICEURL(u); err != nil {
					return WebRTCConfig{}, fmt.Errorf("ice_servers[%d].urls[%d] %q: %w", i, j, u, err)
				}
				urls[j] = u
			}
			if hasControlChar(srv.Username) {
				return WebRTCConfig{}, fmt.Errorf("ice_servers[%d].username must not contain control characters", i)
			}
			if hasControlChar(srv.Credential) {
				return WebRTCConfig{}, fmt.Errorf("ice_servers[%d].credential must not contain control characters", i)
			}
			servers[i] = ICEServer{
				URLs:       urls,
				Username:   srv.Username,
				Credential: NewSecretString(srv.Credential),
			}
		}
		cfg.ICEServers = servers
	}

	return cfg, nil
}

func validateRecording(raw *rawRecordingConfig) (RecordingConfig, error) {
	cfg := RecordingConfig{
		MaxDuration: DefaultRecordingMaxDuration,
		FileTTL:     DefaultRecordingFileTTL,
	}
	if raw == nil {
		return cfg, nil
	}

	if raw.MaxDuration != nil {
		if *raw.MaxDuration == "" {
			return RecordingConfig{}, errors.New("max_duration must not be empty")
		}
		d, err := time.ParseDuration(*raw.MaxDuration)
		if err != nil {
			return RecordingConfig{}, fmt.Errorf("max_duration %q: %w", *raw.MaxDuration, err)
		}
		if d <= 0 {
			return RecordingConfig{}, fmt.Errorf("max_duration %q must be > 0", *raw.MaxDuration)
		}
		cfg.MaxDuration = d
	}

	if raw.FileTTL != nil {
		if *raw.FileTTL == "" {
			return RecordingConfig{}, errors.New("file_ttl must not be empty")
		}
		d, err := time.ParseDuration(*raw.FileTTL)
		if err != nil {
			return RecordingConfig{}, fmt.Errorf("file_ttl %q: %w", *raw.FileTTL, err)
		}
		if d <= 0 {
			return RecordingConfig{}, fmt.Errorf("file_ttl %q must be > 0", *raw.FileTTL)
		}
		cfg.FileTTL = d
	}

	if raw.Dir != nil {
		dir := *raw.Dir
		if strings.TrimSpace(dir) == "" {
			return RecordingConfig{}, errors.New("dir must not be empty")
		}
		if !utf8.ValidString(dir) {
			return RecordingConfig{}, errors.New("dir contains invalid UTF-8")
		}
		if hasControlChar(dir) {
			return RecordingConfig{}, errors.New("dir must not contain control characters")
		}
		if !filepath.IsAbs(dir) {
			return RecordingConfig{}, fmt.Errorf("dir %q must be an absolute path", dir)
		}
		cfg.Dir = filepath.Clean(dir)
	}

	return cfg, nil
}

type resolvedCameraDefaults struct {
	user     string
	password string
}

func validateCameraDefaults(raw *rawCameraDefaults) (resolvedCameraDefaults, error) {
	var out resolvedCameraDefaults
	if raw == nil {
		return out, nil
	}
	if raw.User != nil {
		if *raw.User == "" {
			return resolvedCameraDefaults{}, errors.New("user must not be empty")
		}
		if hasControlChar(*raw.User) {
			return resolvedCameraDefaults{}, errors.New("user must not contain control characters")
		}
		out.user = *raw.User
	}
	if raw.Password != nil {
		if *raw.Password == "" {
			return resolvedCameraDefaults{}, errors.New("password must not be empty")
		}
		if hasControlChar(*raw.Password) {
			return resolvedCameraDefaults{}, errors.New("password must not contain control characters")
		}
		out.password = *raw.Password
	}
	return out, nil
}

func validateCameras(raw map[string]*rawCameraConfig, defaults resolvedCameraDefaults) (map[CameraName]CameraConfig, error) {
	if len(raw) == 0 {
		return nil, errors.New("at least one camera must be configured")
	}

	out := make(map[CameraName]CameraConfig, len(raw))
	for rawName, rc := range raw {
		name, err := ParseCameraName(rawName)
		if err != nil {
			return nil, err
		}
		if rc == nil {
			return nil, fmt.Errorf("camera %q: empty camera configuration", name)
		}

		cam, err := validateCamera(rc, defaults)
		if err != nil {
			return nil, fmt.Errorf("camera %q: %w", name, err)
		}
		out[name] = cam
	}
	return out, nil
}

func validateCamera(raw *rawCameraConfig, defaults resolvedCameraDefaults) (CameraConfig, error) {
	if err := validateCameraHost(raw.Host); err != nil {
		return CameraConfig{}, fmt.Errorf("host: %w", err)
	}

	var user string
	if raw.User != nil {
		user = *raw.User
	} else {
		user = defaults.user
	}
	if user == "" {
		return CameraConfig{}, errors.New("user must not be empty")
	}
	if hasControlChar(user) {
		return CameraConfig{}, errors.New("user must not contain control characters")
	}

	var password string
	if raw.Password != nil {
		password = *raw.Password
	} else {
		password = defaults.password
	}
	if password == "" {
		return CameraConfig{}, errors.New("password must not be empty")
	}
	if hasControlChar(password) {
		return CameraConfig{}, errors.New("password must not contain control characters")
	}

	rtspPort := DefaultRTSPPort
	if raw.RTSPPort != nil {
		if err := validatePortInt(*raw.RTSPPort); err != nil {
			return CameraConfig{}, fmt.Errorf("rtsp_port: %w", err)
		}
		rtspPort = *raw.RTSPPort
	}

	rtspPath := DefaultRTSPPath
	if raw.RTSPPath != nil {
		if err := validateRTSPPath(*raw.RTSPPath); err != nil {
			return CameraConfig{}, fmt.Errorf("rtsp_path: %w", err)
		}
		rtspPath = *raw.RTSPPath
	}

	idleGrace := DefaultIdleGrace
	if raw.IdleGrace != nil {
		d, err := time.ParseDuration(*raw.IdleGrace)
		if err != nil {
			return CameraConfig{}, fmt.Errorf("idle_grace %q: %w", *raw.IdleGrace, err)
		}
		if d < 0 {
			return CameraConfig{}, fmt.Errorf("idle_grace %q must be >= 0", *raw.IdleGrace)
		}
		idleGrace = d
	}

	talkCfg := TalkConfig{
		Enabled:    true,
		Port:       rtspPort,
		SampleRate: DefaultTalkSampleRate,
	}
	if raw.Talk != nil {
		if raw.Talk.Enabled != nil {
			talkCfg.Enabled = *raw.Talk.Enabled
		}
		if raw.Talk.Port != nil {
			if err := validatePortInt(*raw.Talk.Port); err != nil {
				return CameraConfig{}, fmt.Errorf("talk.port: %w", err)
			}
			talkCfg.Port = *raw.Talk.Port
		}
		if raw.Talk.SampleRate != nil {
			sr, err := ParseSampleRate(*raw.Talk.SampleRate)
			if err != nil {
				return CameraConfig{}, err
			}
			talkCfg.SampleRate = sr
		}
	}

	ptzCfg := PTZConfig{
		Enabled: true,
		Port:    DefaultPTZPort,
	}
	if raw.PTZ != nil {
		if raw.PTZ.Enabled != nil {
			ptzCfg.Enabled = *raw.PTZ.Enabled
		}
		if raw.PTZ.Port != nil {
			if err := validatePortInt(*raw.PTZ.Port); err != nil {
				return CameraConfig{}, fmt.Errorf("ptz.port: %w", err)
			}
			ptzCfg.Port = *raw.PTZ.Port
		}
		if hasControlChar(raw.PTZ.Profile) {
			return CameraConfig{}, errors.New("ptz.profile must not contain control characters")
		}
		ptzCfg.Profile = raw.PTZ.Profile
	}

	return CameraConfig{
		Host:      raw.Host,
		RTSPPort:  rtspPort,
		RTSPPath:  rtspPath,
		User:      user,
		Password:  NewSecretString(password),
		IdleGrace: idleGrace,
		Talk:      talkCfg,
		PTZ:       ptzCfg,
	}, nil
}

func validateCameraHost(host string) error {
	if host == "" {
		return errors.New("must not be empty")
	}
	if hasWhitespaceOrControl(host) {
		return errors.New("must not contain whitespace or control characters")
	}
	if strings.ContainsAny(host, "/?#[]@\\") {
		return fmt.Errorf("%q must be a bare IP address or hostname", host)
	}
	// Bare IPv6 addresses contain ':', whereas host:port does not parse as an IP.
	if strings.ContainsRune(host, ':') {
		if err := validateIPv6Addr(host); err != nil {
			return fmt.Errorf("%q must be a bare IP address or hostname without port", host)
		}
	}
	return nil
}

func validateIPv6Addr(s string) error {
	addr, err := netip.ParseAddr(s)
	if err != nil || !addr.Is6() || addr.Zone() != "" {
		return fmt.Errorf("invalid IPv6 address %q", s)
	}
	return nil
}

func validateRTSPPath(p string) error {
	if p == "" || p[0] != '/' {
		return fmt.Errorf("%q must start with '/'", p)
	}
	if hasWhitespaceOrControl(p) {
		return fmt.Errorf("%q must not contain whitespace or control characters", p)
	}
	return nil
}

func validateHostPort(addr string) error {
	if hasWhitespaceOrControl(addr) {
		return errors.New("must not contain whitespace or control characters")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if strings.HasPrefix(addr, "[") {
		if err := validateIPv6Addr(host); err != nil {
			return fmt.Errorf("invalid bracketed host %q: %w", host, err)
		}
	} else if host != "" && strings.ContainsAny(host, "/?#@\\[]") {
		return fmt.Errorf("invalid host %q", host)
	}
	return validatePortString(portStr)
}

func validatePortInt(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port %d out of range [1, 65535]", port)
	}
	return nil
}

func validatePortString(s string) error {
	if s == "" {
		return errors.New("port must not be empty")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return fmt.Errorf("port %q must be numeric (1..65535)", s)
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return fmt.Errorf("port %q: %w", s, err)
	}
	return validatePortInt(v)
}

func validateOrigin(raw string) error {
	if raw == "" {
		return errors.New("must not be empty")
	}
	if hasWhitespaceOrControl(raw) {
		return errors.New("must not contain whitespace or control characters")
	}
	if strings.ContainsRune(raw, '#') {
		return errors.New("must not contain fragment")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme %q must be http or https", u.Scheme)
	}
	if u.User != nil {
		return errors.New("must not contain userinfo")
	}
	if u.Host == "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return errors.New("must contain a non-empty host and valid port")
	}
	if strings.HasPrefix(u.Host, "[") {
		if err := validateIPv6Addr(u.Hostname()); err != nil {
			return fmt.Errorf("invalid bracketed host %q: %w", u.Host, err)
		}
	} else if strings.ContainsAny(u.Hostname(), "@\\[]") || strings.ContainsAny(u.Host, "@\\[]") {
		return fmt.Errorf("invalid host %q", u.Host)
	}
	if u.Port() != "" {
		if err := validatePortString(u.Port()); err != nil {
			return err
		}
	}
	if u.Path != "" || u.RawPath != "" {
		return errors.New("must not contain a path (remove trailing '/')")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return errors.New("must not contain a query string")
	}
	if u.Fragment != "" {
		return errors.New("must not contain a fragment")
	}
	return nil
}

func validateICEURL(raw string) error {
	if raw == "" {
		return errors.New("must not be empty")
	}
	if hasWhitespaceOrControl(raw) {
		return errors.New("must not contain whitespace or control characters")
	}
	if strings.ContainsRune(raw, '#') {
		return errors.New("must not contain fragment")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return err
	}

	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "stun", "stuns", "turn", "turns":
	default:
		return fmt.Errorf("scheme %q must be stun, stuns, turn, or turns", u.Scheme)
	}

	if u.User != nil {
		return errors.New("must not contain userinfo")
	}
	if u.Host != "" {
		return errors.New(`must use RFC 7064/7065 format without "//" (e.g. "stun:host:3478")`)
	}
	if u.Opaque == "" {
		return errors.New("missing host")
	}
	if strings.ContainsRune(u.Opaque, '/') {
		return errors.New("must not contain a path")
	}

	// Validate host[:port] in Opaque.
	if host, portStr, err := net.SplitHostPort(u.Opaque); err == nil {
		if host == "" {
			return errors.New("missing host")
		}
		if strings.HasPrefix(u.Opaque, "[") {
			if err := validateIPv6Addr(host); err != nil {
				return fmt.Errorf("invalid bracketed host %q: %w", u.Opaque, err)
			}
		} else if strings.ContainsAny(host, "@\\[]") {
			return fmt.Errorf("invalid host %q", host)
		}
		if err := validatePortString(portStr); err != nil {
			return err
		}
	} else {
		// No port: either bracketed IPv6 literal or bare hostname without ':'.
		if strings.HasPrefix(u.Opaque, "[") && strings.HasSuffix(u.Opaque, "]") {
			inner := u.Opaque[1 : len(u.Opaque)-1]
			if err := validateIPv6Addr(inner); err != nil {
				return fmt.Errorf("invalid IPv6 host %q", u.Opaque)
			}
		} else if strings.ContainsAny(u.Opaque, ":[]@\\") {
			return fmt.Errorf("invalid host:port %q", u.Opaque)
		}
	}

	if u.RawQuery != "" || u.ForceQuery {
		if scheme == "stun" || scheme == "stuns" {
			return errors.New("STUN URLs must not contain query parameters")
		}
		if u.RawQuery == "" {
			return errors.New("TURN query string must not be empty")
		}
		for seg := range strings.SplitSeq(u.RawQuery, "&") {
			if seg == "" {
				return errors.New("TURN query string contains empty segment")
			}
		}
		vals, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return fmt.Errorf("invalid query: %w", err)
		}
		if len(vals) != 1 {
			return errors.New("TURN query must contain only a single transport parameter")
		}
		vs, ok := vals["transport"]
		if !ok || len(vs) != 1 || (vs[0] != "udp" && vs[0] != "tcp") {
			return errors.New(`TURN query must specify transport=udp or transport=tcp`)
		}
	}

	return nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
