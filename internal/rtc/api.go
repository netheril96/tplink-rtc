package rtc

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/webrtc/v4"
)

const tcpMuxReadBufferSize = 8

// ErrEngineClosed is returned when NewPeer is called on a closed Engine.
var ErrEngineClosed = errors.New("rtc: engine is closed")

var (
	videoRTCPFeedback = []webrtc.RTCPFeedback{
		{Type: "goog-remb"},
		{Type: "ccm", Parameter: "fir"},
		{Type: "nack"},
		{Type: "nack", Parameter: "pli"},
	}

	h265Codec = webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeH265,
			ClockRate:    90000,
			RTCPFeedback: videoRTCPFeedback,
		},
		PayloadType: 100,
	}

	pcmuCodec = webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypePCMU,
			ClockRate: 8000,
		},
		PayloadType: 0,
	}

	opusCodec = webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: 111,
	}
)

// EngineOption customizes a WebRTC Engine constructed with NewEngine.
type EngineOption func(*engineOptions)

type engineOptions struct {
	includeLoopback bool
	interfaceIPs    func() ([]net.IP, error)
	listenPacket    func(network, address string) (net.PacketConn, error)
}

// WithIncludeLoopback controls whether loopback ICE candidates are gathered.
// Production defaults to false; in-process loopback tests set true.
func WithIncludeLoopback(include bool) EngineOption {
	return func(o *engineOptions) {
		o.includeLoopback = include
	}
}

// withInterfaceIPs injects interface IP enumeration for deterministic testing.
func withInterfaceIPs(fn func() ([]net.IP, error)) EngineOption {
	return func(o *engineOptions) {
		o.interfaceIPs = fn
	}
}

// withListenPacket injects UDP packet socket creation for deterministic testing.
func withListenPacket(fn func(network, address string) (net.PacketConn, error)) EngineOption {
	return func(o *engineOptions) {
		o.listenPacket = fn
	}
}

// Engine owns the shared Pion WebRTC v4 API, codecs, interceptors, ICE servers,
// and optional dual-stack TCP/UDP mux listeners.
type Engine struct {
	api        *webrtc.API
	iceServers []webrtc.ICEServer
	closers    []io.Closer

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// NewEngine initializes the Pion WebRTC v4 engine with only the three required
// codecs (H265/90000, PCMU/8000, opus/48000/2), NACK rate limiting ahead of
// Pion's NACK responder, and fail-fast dual-stack TCP/UDP muxing when
// cfg.Listen is non-empty.
func NewEngine(cfg config.WebRTCConfig, opts ...EngineOption) (*Engine, error) {
	var o engineOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.interfaceIPs == nil {
		o.interfaceIPs = enumerateHostIPs
	}
	if o.listenPacket == nil {
		o.listenPacket = net.ListenPacket
	}

	m := &webrtc.MediaEngine{}
	if err := registerCodecs(m); err != nil {
		return nil, fmt.Errorf("rtc: register codecs: %w", err)
	}

	ir := &interceptor.Registry{}
	if err := registerInterceptors(m, ir); err != nil {
		return nil, fmt.Errorf("rtc: register interceptors: %w", err)
	}

	s := webrtc.SettingEngine{}
	// Safari / Pion DTLS interop fix.
	s.SetDTLSInsecureSkipHelloVerify(true)
	s.SetNetworkTypes([]webrtc.NetworkType{
		webrtc.NetworkTypeUDP4,
		webrtc.NetworkTypeUDP6,
		webrtc.NetworkTypeTCP4,
		webrtc.NetworkTypeTCP6,
	})
	s.SetIncludeLoopbackCandidate(o.includeLoopback)

	var closers []io.Closer
	closeAll := func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}

	if cfg.Listen != "" {
		host, port, err := net.SplitHostPort(cfg.Listen)
		if err != nil {
			return nil, fmt.Errorf("rtc: parse listen address %q: %w", cfg.Listen, err)
		}

		tcpLn, err := net.Listen("tcp", cfg.Listen)
		if err != nil {
			return nil, fmt.Errorf("rtc: listen tcp %q: %w", cfg.Listen, err)
		}
		tcpMux := webrtc.NewICETCPMux(nil, tcpLn, tcpMuxReadBufferSize)
		closers = append(closers, tcpMux)

		udpMux, err := bindUDPMux(host, port, o.interfaceIPs, o.listenPacket)
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("rtc: listen udp %q: %w", cfg.Listen, err)
		}
		closers = append(closers, udpMux)

		s.SetICETCPMux(tcpMux)
		s.SetICEUDPMux(udpMux)
	}

	api := webrtc.NewAPI(
		webrtc.WithMediaEngine(m),
		webrtc.WithInterceptorRegistry(ir),
		webrtc.WithSettingEngine(s),
	)

	return &Engine{
		api:        api,
		iceServers: convertICEServers(cfg.ICEServers),
		closers:    closers,
	}, nil
}

// ICEServers returns a defensive copy of the configured WebRTC ICE servers.
func (e *Engine) ICEServers() []webrtc.ICEServer {
	out := make([]webrtc.ICEServer, len(e.iceServers))
	for i, srv := range e.iceServers {
		urls := make([]string, len(srv.URLs))
		copy(urls, srv.URLs)
		out[i] = webrtc.ICEServer{
			URLs:           urls,
			Username:       srv.Username,
			Credential:     srv.Credential,
			CredentialType: srv.CredentialType,
		}
	}
	return out
}

// Close releases all bound TCP and UDP mux listeners. It is safe to call
// multiple times.
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		var errs []error
		for _, c := range e.closers {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		e.closeErr = errors.Join(errs...)
	})
	return e.closeErr
}

func registerCodecs(m *webrtc.MediaEngine) error {
	if err := m.RegisterCodec(h265Codec, webrtc.RTPCodecTypeVideo); err != nil {
		return err
	}
	if err := m.RegisterCodec(pcmuCodec, webrtc.RTPCodecTypeAudio); err != nil {
		return err
	}
	if err := m.RegisterCodec(opusCodec, webrtc.RTPCodecTypeAudio); err != nil {
		return err
	}
	return nil
}

func registerInterceptors(m *webrtc.MediaEngine, ir *interceptor.Registry) error {
	// NACK limiter MUST be registered before the NACK responder so it filters
	// incoming RTCP NACKs before Pion's responder processes them.
	ir.Add(newNackLimiter(nackMaxResendBytesPerSec, nackMaxResendsPerSeq, time.Now))

	if err := webrtc.ConfigureNackWithOptions(m, ir, nil, nack.ResponderSize(nackBufferSize)); err != nil {
		return err
	}
	if err := webrtc.ConfigureRTCPReports(ir); err != nil {
		return err
	}
	if err := webrtc.ConfigureStatsInterceptor(ir); err != nil {
		return err
	}
	return webrtc.ConfigureTWCCSender(m, ir)
}

func convertICEServers(in []config.ICEServer) []webrtc.ICEServer {
	if len(in) == 0 {
		return nil
	}
	out := make([]webrtc.ICEServer, len(in))
	for i, srv := range in {
		urls := make([]string, len(srv.URLs))
		copy(urls, srv.URLs)
		ws := webrtc.ICEServer{
			URLs:     urls,
			Username: srv.Username,
		}
		if !srv.Credential.IsEmpty() {
			ws.Credential = srv.Credential.Value()
			ws.CredentialType = webrtc.ICECredentialTypePassword
		}
		out[i] = ws
	}
	return out
}

func bindUDPMux(
	host, port string,
	enumIPs func() ([]net.IP, error),
	listenPacket func(network, address string) (net.PacketConn, error),
) (ice.UDPMux, error) {
	if host != "" {
		addr := net.JoinHostPort(host, port)
		conn, err := listenPacket("udp", addr)
		if err != nil {
			return nil, err
		}
		return webrtc.NewICEUDPMux(nil, conn), nil
	}

	ips, err := enumIPs()
	if err != nil {
		return nil, fmt.Errorf("enumerate interface IPs: %w", err)
	}
	if len(ips) == 0 {
		return nil, errors.New("no eligible non-loopback interface IPs found")
	}

	var (
		muxes []ice.UDPMux
		seen  = make(map[string]struct{}, len(ips))
	)
	closeMuxes := func() {
		for _, m := range muxes {
			_ = m.Close()
		}
	}

	for _, ip := range ips {
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			continue
		}
		key := ip.String()
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		addr := net.JoinHostPort(key, port)
		conn, bindErr := listenPacket("udp", addr)
		if bindErr != nil {
			closeMuxes()
			return nil, fmt.Errorf("bind %s: %w", addr, bindErr)
		}
		muxes = append(muxes, webrtc.NewICEUDPMux(nil, conn))
	}

	if len(muxes) == 0 {
		return nil, errors.New("no eligible interface IPs could bind UDP mux")
	}
	if len(muxes) == 1 {
		return muxes[0], nil
	}
	return ice.NewMultiUDPMuxDefault(muxes...), nil
}

func enumerateHostIPs() ([]net.IP, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ip := ipFromAddr(addr)
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			ips = append(ips, ip)
		}
	}
	return ips, nil
}

func ipFromAddr(addr net.Addr) net.IP {
	switch a := addr.(type) {
	case *net.IPNet:
		return a.IP
	case *net.IPAddr:
		return a.IP
	default:
		return nil
	}
}
