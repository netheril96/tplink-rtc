package rtc

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/nack"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

const testRTCTimeout = 15 * time.Second

func TestEngineEphemeralModeAndICEServersCopy(t *testing.T) {
	t.Parallel()

	cfg := config.WebRTCConfig{
		Listen: "",
		ICEServers: []config.ICEServer{
			{
				URLs:       []string{"stun:stun.cloudflare.com:3478"},
				Username:   "user1",
				Credential: config.NewSecretString("cred1"),
			},
		},
	}

	eng, err := NewEngine(cfg, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine ephemeral failed: %v", err)
	}

	servers := eng.ICEServers()
	if len(servers) != 1 || len(servers[0].URLs) != 1 || servers[0].URLs[0] != "stun:stun.cloudflare.com:3478" {
		t.Fatalf("unexpected ICEServers: %+v", servers)
	}
	if servers[0].Username != "user1" || servers[0].Credential != "cred1" {
		t.Fatalf("unexpected ICE credentials: %+v", servers[0])
	}

	// Mutating returned slice must not affect engine state.
	servers[0].URLs[0] = "stun:mutated.example:3478"
	if got := eng.ICEServers()[0].URLs[0]; got != "stun:stun.cloudflare.com:3478" {
		t.Fatalf("ICEServers copy was mutated: got %q", got)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("first Close failed: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := eng.NewPeer(PeerCallbacks{}); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("NewPeer after Close: got %v, want ErrEngineClosed", err)
	}
}

func TestEngineDualStackBindAndClose(t *testing.T) {
	t.Parallel()

	t.Run("explicit IPv4 loopback bind and close", func(t *testing.T) {
		t.Parallel()
		eng, err := NewEngine(config.WebRTCConfig{Listen: "127.0.0.1:0"})
		if err != nil {
			t.Fatalf("NewEngine(127.0.0.1:0) failed: %v", err)
		}
		if len(eng.closers) != 2 {
			t.Fatalf("expected 2 mux closers (TCP+UDP), got %d", len(eng.closers))
		}
		if err := eng.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	})

	t.Run("explicit IPv6 loopback bind and close", func(t *testing.T) {
		t.Parallel()
		probe, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("IPv6 loopback unavailable in this environment: %v", err)
		}
		_ = probe.Close()

		eng, err := NewEngine(config.WebRTCConfig{Listen: net.JoinHostPort("::1", "0")})
		if err != nil {
			t.Fatalf("NewEngine([::1]:0) failed: %v", err)
		}
		if len(eng.closers) != 2 {
			t.Fatalf("expected 2 mux closers (TCP+UDP), got %d", len(eng.closers))
		}
		if err := eng.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	})

	t.Run("wildcard skips link-local and loopback and fails fast if none eligible", func(t *testing.T) {
		t.Parallel()
		eng, err := NewEngine(
			config.WebRTCConfig{Listen: ":0"},
			withInterfaceIPs(func() ([]net.IP, error) {
				return []net.IP{
					net.ParseIP("127.0.0.1"),
					net.ParseIP("::1"),
					net.ParseIP("fe80::1"),
					net.ParseIP("ff02::1"),
				}, nil
			}),
		)
		if err == nil {
			_ = eng.Close()
			t.Fatal("expected error when only loopback/link-local IPs exist")
		}
	})

	t.Run("multi-IP wildcard constructs MultiUDPMuxDefault and Close releases all sockets", func(t *testing.T) {
		t.Parallel()
		var boundAddrs []string
		var udpAddrs []string
		eng, err := NewEngine(
			config.WebRTCConfig{Listen: ":0"},
			withInterfaceIPs(func() ([]net.IP, error) {
				return []net.IP{
					net.ParseIP("127.0.0.1"),  // skipped
					net.ParseIP("fe80::1"),    // skipped
					net.ParseIP("192.0.2.10"), // eligible #1
					net.ParseIP("192.0.2.10"), // duplicate, skipped
					net.ParseIP("2001:db8::10"),
				}, nil
			}),
			withListenPacket(func(network, address string) (net.PacketConn, error) {
				boundAddrs = append(boundAddrs, address)
				pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					return nil, err
				}
				udpAddrs = append(udpAddrs, pc.LocalAddr().String())
				return pc, nil
			}),
		)
		if err != nil {
			t.Fatalf("NewEngine multi-IP failed: %v", err)
		}
		if len(boundAddrs) != 2 || boundAddrs[0] != "192.0.2.10:0" || boundAddrs[1] != "[2001:db8::10]:0" {
			_ = eng.Close()
			t.Fatalf("unexpected bound UDP addrs: %v", boundAddrs)
		}
		if _, ok := eng.closers[1].(*ice.MultiUDPMuxDefault); !ok {
			_ = eng.Close()
			t.Fatalf("expected *ice.MultiUDPMuxDefault, got %T", eng.closers[1])
		}
		if err := eng.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		for _, a := range udpAddrs {
			pc, err := net.ListenPacket("udp4", a)
			if err != nil {
				t.Fatalf("UDP socket %s remained bound after Engine.Close: %v", a, err)
			}
			_ = pc.Close()
		}
	})

	t.Run("partial per-IP UDP bind failure fails fast and closes prior UDP and TCP sockets", func(t *testing.T) {
		t.Parallel()
		// Find a free TCP port so we can verify TCP is also released on failure.
		probeTCP, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("probe tcp: %v", err)
		}
		_, tcpPort, err := net.SplitHostPort(probeTCP.Addr().String())
		if err != nil {
			_ = probeTCP.Close()
			t.Fatalf("split probe addr: %v", err)
		}
		_ = probeTCP.Close()

		var firstUDPAddr string
		call := 0
		eng, err := NewEngine(
			config.WebRTCConfig{Listen: ":" + tcpPort},
			withInterfaceIPs(func() ([]net.IP, error) {
				return []net.IP{
					net.ParseIP("192.0.2.20"),
					net.ParseIP("192.0.2.21"),
				}, nil
			}),
			withListenPacket(func(network, address string) (net.PacketConn, error) {
				call++
				if call == 1 {
					pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
					if err != nil {
						return nil, err
					}
					firstUDPAddr = pc.LocalAddr().String()
					return pc, nil
				}
				return nil, errors.New("simulated bind failure on second interface")
			}),
		)
		if err == nil {
			_ = eng.Close()
			t.Fatal("expected NewEngine to fail fast on partial per-IP UDP bind failure")
		}
		if firstUDPAddr == "" {
			t.Fatal("expected first UDP bind to have succeeded before second failed")
		}
		// Verify first UDP socket was closed (no FD leak).
		rebindUDP, err := net.ListenPacket("udp4", firstUDPAddr)
		if err != nil {
			t.Fatalf("first UDP socket %s leaked after partial bind failure: %v", firstUDPAddr, err)
		}
		_ = rebindUDP.Close()

		// Verify TCP listener opened before UDP bind failed was also closed.
		rebindTCP, err := net.Listen("tcp", ":"+tcpPort)
		if err != nil {
			t.Fatalf("TCP port %s leaked after partial UDP bind failure: %v", tcpPort, err)
		}
		_ = rebindTCP.Close()
	})
}

func TestEngineFailFastOnOccupiedPortNoFDLeak(t *testing.T) {
	t.Parallel()

	t.Run("malformed listen address", func(t *testing.T) {
		t.Parallel()
		if _, err := NewEngine(config.WebRTCConfig{Listen: "not-a-host-port"}); err == nil {
			t.Fatal("expected error for malformed listen address")
		}
	})

	t.Run("occupied TCP port fails fast", func(t *testing.T) {
		t.Parallel()
		tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp: %v", err)
		}
		defer tcpLn.Close()

		if eng, err := NewEngine(config.WebRTCConfig{Listen: tcpLn.Addr().String()}); err == nil {
			_ = eng.Close()
			t.Fatalf("expected NewEngine to fail on occupied TCP port %s", tcpLn.Addr())
		}
	})

	t.Run("occupied UDP port fails fast and closes already-bound TCP listener", func(t *testing.T) {
		t.Parallel()
		udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen udp: %v", err)
		}
		defer udpConn.Close()

		addr := udpConn.LocalAddr().String()
		if eng, err := NewEngine(config.WebRTCConfig{Listen: addr}); err == nil {
			_ = eng.Close()
			t.Fatalf("expected NewEngine to fail on occupied UDP port %s", addr)
		}

		// Verify TCP listener opened before UDP failed was closed (no FD leak).
		rebindTCP, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("TCP port %s remained bound after failed NewEngine (FD leak!): %v", addr, err)
		}
		_ = rebindTCP.Close()
	})
}

func TestNackLimiterPerSeqAndByteBudget(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fakeNow := func() time.Time { return now }

	// Low byte cap (80 KiB/s -> 40 KiB per 500 ms window) and max 3 resends/seq.
	factory := newNackLimiter(80<<10, 3, fakeNow)
	ic, err := factory.NewInterceptor("test")
	if err != nil {
		t.Fatalf("NewInterceptor failed: %v", err)
	}
	lim := ic.(*nackLimiter)

	const ssrc uint32 = 0x11223344
	info := &interceptor.StreamInfo{SSRC: ssrc}
	writer := lim.BindLocalStream(info, interceptor.RTPWriterFunc(func(h *rtp.Header, p []byte, _ interceptor.Attributes) (int, error) {
		return h.MarshalSize() + len(p), nil
	}))

	// Send 50 packets of ~1200 bytes (~60 KiB total -> budget clamps to 40 KiB/window).
	payload := make([]byte, 1188)
	for seq := uint16(1); seq <= 50; seq++ {
		if _, err := writer.Write(&rtp.Header{Version: 2, SequenceNumber: seq, SSRC: ssrc}, payload, nil); err != nil {
			t.Fatalf("write rtp seq %d: %v", seq, err)
		}
	}
	// Simulate retransmission of seq 1 (must not inflate sent budget).
	if _, err := writer.Write(&rtp.Header{Version: 2, SequenceNumber: 1, SSRC: ssrc}, payload, nil); err != nil {
		t.Fatalf("retransmit write: %v", err)
	}

	readDatagrams := func(datagrams ...[]rtcp.Packet) ([]rtcp.Packet, []byte, error) {
		idx := 0
		reader := lim.BindRTCPReader(interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
			if idx >= len(datagrams) {
				return 0, nil, io.EOF
			}
			raw, err := rtcp.Marshal(datagrams[idx])
			idx++
			if err != nil {
				return 0, nil, err
			}
			n := copy(b, raw)
			return n, a, nil
		}))
		buf := make([]byte, 2048)
		n, attr, err := reader.Read(buf, nil)
		if err != nil {
			return nil, nil, err
		}
		gotPkts, err := attr.GetRTCPPackets(buf[:n])
		if err != nil {
			return nil, nil, err
		}
		return gotPkts, buf[:n], nil
	}

	// 1. Compound RTCP (unknown SSRC NACK + PLI): NACK stripped, fresh Attributes
	// parses ONLY the PLI (no stale cached emptied NACK).
	gotPkts, rawOut, err := readDatagrams([]rtcp.Packet{
		&rtcp.TransportLayerNack{MediaSSRC: 0xDEADBEEF, Nacks: rtcp.NackPairsFromSequenceNumbers([]uint16{1, 2})},
		&rtcp.PictureLossIndication{MediaSSRC: ssrc},
	})
	if err != nil {
		t.Fatalf("compound RTCP read failed: %v", err)
	}
	if len(gotPkts) != 1 {
		t.Fatalf("expected fresh attr.GetRTCPPackets to return only PLI, got %d packets (%T)", len(gotPkts), gotPkts)
	}
	if _, ok := gotPkts[0].(*rtcp.PictureLossIndication); !ok {
		t.Fatalf("expected PLI in attr.GetRTCPPackets, got %T", gotPkts[0])
	}
	unmarshaled, err := rtcp.Unmarshal(rawOut)
	if err != nil || len(unmarshaled) != 1 {
		t.Fatalf("unmarshal filtered compound RTCP: len=%d, err=%v", len(unmarshaled), err)
	}

	// 2. NACK-only datagram that is completely dropped is suppressed (loops to next datagram).
	gotPkts, _, err = readDatagrams(
		[]rtcp.Packet{&rtcp.TransportLayerNack{MediaSSRC: 0xDEADBEEF, Nacks: rtcp.NackPairsFromSequenceNumbers([]uint16{1})}},
		[]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}},
	)
	if err != nil {
		t.Fatalf("expected suppressed NACK to loop to next PLI datagram, got err=%v", err)
	}
	if len(gotPkts) != 1 {
		t.Fatalf("expected 1 surviving PLI packet, got %d", len(gotPkts))
	}
	if _, ok := gotPkts[0].(*rtcp.PictureLossIndication); !ok {
		t.Fatalf("expected PLI after suppressed NACK, got %T", gotPkts[0])
	}

	// 3. Per-sequence cap: seq 1 allowed 3 times, 4th datagram suppressed completely (hits EOF).
	for attempt := 1; attempt <= 4; attempt++ {
		pkts, _, err := readDatagrams([]rtcp.Packet{
			&rtcp.TransportLayerNack{
				MediaSSRC: ssrc,
				Nacks:     rtcp.NackPairsFromSequenceNumbers([]uint16{1}),
			},
		})
		if attempt <= 3 {
			if err != nil || len(pkts) != 1 || len(pkts[0].(*rtcp.TransportLayerNack).Nacks) == 0 {
				t.Fatalf("attempt %d for seq 1 unexpectedly blocked: pkts=%v err=%v", attempt, pkts, err)
			}
		} else if !errors.Is(err, io.EOF) {
			t.Fatalf("attempt 4 for seq 1 should have been suppressed to EOF, got pkts=%v err=%v", pkts, err)
		}
	}

	// 4. Window byte budget caps huge NACK burst across seq 2..50.
	seqs := make([]uint16, 0, 49)
	for s := uint16(2); s <= 50; s++ {
		seqs = append(seqs, s)
	}
	pkts, _, err := readDatagrams([]rtcp.Packet{
		&rtcp.TransportLayerNack{
			MediaSSRC: ssrc,
			Nacks:     rtcp.NackPairsFromSequenceNumbers(seqs),
		},
	})
	if err != nil {
		t.Fatalf("burst NACK read failed: %v", err)
	}
	allowedCount := 0
	for _, pair := range pkts[0].(*rtcp.TransportLayerNack).Nacks {
		pair.Range(func(uint16) bool {
			allowedCount++
			return true
		})
	}
	if allowedCount == 0 || allowedCount >= len(seqs) {
		t.Fatalf("expected partial budget-capped NACK allow count in (0, %d), got %d", len(seqs), allowedCount)
	}

	// 5. Backward wall-clock jump must NOT reset the resend budget or wipe sent bytes.
	now = now.Add(-10 * time.Second)
	_, _, err = readDatagrams([]rtcp.Packet{
		&rtcp.TransportLayerNack{
			MediaSSRC: ssrc,
			Nacks:     rtcp.NackPairsFromSequenceNumbers([]uint16{50}),
		},
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("backward clock jump should NOT replenish exhausted budget; expected EOF, got err=%v", err)
	}

	// 6. Advancing clock truly past nackWindow from start replenishes resend budget.
	now = time.Unix(1_700_000_000, 0).Add(nackWindow + 50*time.Millisecond)
	pkts, _, err = readDatagrams([]rtcp.Packet{
		&rtcp.TransportLayerNack{
			MediaSSRC: ssrc,
			Nacks:     rtcp.NackPairsFromSequenceNumbers([]uint16{50}),
		},
	})
	if err != nil || len(pkts[0].(*rtcp.TransportLayerNack).Nacks) == 0 {
		t.Fatalf("expected NACK budget to replenish after nackWindow, got pkts=%v err=%v", pkts, err)
	}

	lim.UnbindLocalStream(info)
	_, _, err = readDatagrams([]rtcp.Packet{
		&rtcp.TransportLayerNack{
			MediaSSRC: ssrc,
			Nacks:     rtcp.NackPairsFromSequenceNumbers([]uint16{50}),
		},
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected NACK for unbound SSRC to be suppressed to EOF, got err=%v", err)
	}
}

func TestNackLimiterChainWithResponderInterceptor(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	fakeNow := func() time.Time { return now }

	limFactory := newNackLimiter(80<<10, 2, fakeNow)
	respFactory, err := nack.NewResponderInterceptor(nack.ResponderSize(nackBufferSize))
	if err != nil {
		t.Fatalf("NewResponderInterceptor: %v", err)
	}

	limIC, err := limFactory.NewInterceptor("chain-test")
	if err != nil {
		t.Fatalf("lim NewInterceptor: %v", err)
	}
	respIC, err := respFactory.NewInterceptor("chain-test")
	if err != nil {
		t.Fatalf("resp NewInterceptor: %v", err)
	}
	chain := interceptor.NewChain([]interceptor.Interceptor{limIC, respIC})
	defer chain.Close()

	const ssrc uint32 = 0x55667788
	info := &interceptor.StreamInfo{
		SSRC:         ssrc,
		RTCPFeedback: []interceptor.RTCPFeedback{{Type: "nack"}},
	}

	var writeCount atomic.Int32
	resentCh := make(chan uint16, 8)
	rtpWriter := chain.BindLocalStream(info, interceptor.RTPWriterFunc(func(h *rtp.Header, p []byte, _ interceptor.Attributes) (int, error) {
		if writeCount.Add(1) > 1 {
			resentCh <- h.SequenceNumber
		}
		return h.MarshalSize() + len(p), nil
	}))
	defer chain.UnbindLocalStream(info)

	// Send original packet seq=10.
	if _, err := rtpWriter.Write(&rtp.Header{Version: 2, SequenceNumber: 10, SSRC: ssrc}, make([]byte, 200), nil); err != nil {
		t.Fatalf("original RTP write: %v", err)
	}

	// Deliver 4 NACKs for seq=10 spaced > 5 ms apart (clearing Pion's 5 ms
	// per-packet BeginResend debounce) followed by EOF through the chained RTCP
	// reader. Only the first 2 NACKs may pass the limiter and trigger resends.
	nackRaw, err := rtcp.Marshal([]rtcp.Packet{
		&rtcp.TransportLayerNack{
			MediaSSRC: ssrc,
			Nacks:     rtcp.NackPairsFromSequenceNumbers([]uint16{10}),
		},
	})
	if err != nil {
		t.Fatalf("marshal NACK: %v", err)
	}
	sent := 0
	var gotResends []uint16
	rtcpReader := chain.BindRTCPReader(interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		if sent >= 4 {
			return 0, nil, io.EOF
		}
		if sent == 1 || sent == 2 {
			// Wait for the previous allowed resend goroutine to actually execute
			// before spacing past Pion's 5 ms per-packet BeginResend debounce.
			select {
			case seq := <-resentCh:
				gotResends = append(gotResends, seq)
			case <-time.After(testRTCTimeout):
				return 0, nil, errors.New("timed out waiting for allowed resend")
			}
			time.Sleep(15 * time.Millisecond)
		}
		sent++
		n := copy(b, nackRaw)
		return n, a, nil
	}))

	buf := make([]byte, 1500)
	for {
		if _, _, err := rtcpReader.Read(buf, nil); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("rtcpReader.Read failed: %v", err)
			}
			break
		}
	}

	// Confirm exactly 2 retransmissions occur and 3rd/4th NACKs were blocked.
	if len(gotResends) != 2 || gotResends[0] != 10 || gotResends[1] != 10 {
		t.Fatalf("allowed resends = %v, want [10 10]", gotResends)
	}
	select {
	case extra := <-resentCh:
		t.Fatalf("unexpected extra resend for seq %d beyond maxResendsPerSeq=2", extra)
	case <-time.After(50 * time.Millisecond):
	}

	if got := writeCount.Load(); got != 3 {
		t.Fatalf("total RTP writes (1 original + max 2 resends) = %d, want 3", got)
	}
}

var testPCMUCodec = webrtc.RTPCodecParameters{
	RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypePCMU,
		ClockRate: 8000,
	},
	PayloadType: 0,
}

// newTestClientAPI creates a Pion WebRTC v4 client API advertising H265, PCMU,
// and Opus (mirroring Safari/Chrome browser capabilities) with loopback enabled.
func newTestClientAPI(t *testing.T, includeH265, includePCMU, includeOpus bool) *webrtc.API {
	t.Helper()
	m := &webrtc.MediaEngine{}
	if includeH265 {
		if err := m.RegisterCodec(h265Codec, webrtc.RTPCodecTypeVideo); err != nil {
			t.Fatalf("register client H265: %v", err)
		}
	} else {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
			PayloadType:        96,
		}, webrtc.RTPCodecTypeVideo); err != nil {
			t.Fatalf("register client VP8: %v", err)
		}
	}
	if includePCMU {
		if err := m.RegisterCodec(testPCMUCodec, webrtc.RTPCodecTypeAudio); err != nil {
			t.Fatalf("register client PCMU: %v", err)
		}
	}
	if includeOpus {
		if err := m.RegisterCodec(opusCodec, webrtc.RTPCodecTypeAudio); err != nil {
			t.Fatalf("register client Opus: %v", err)
		}
	}
	if !includePCMU && !includeOpus {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMA, ClockRate: 8000},
			PayloadType:        8,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			t.Fatalf("register client PCMA: %v", err)
		}
	}

	s := webrtc.SettingEngine{}
	s.SetDTLSInsecureSkipHelloVerify(true)
	s.SetIncludeLoopbackCandidate(true)
	return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(s))
}

// clientCandidateGate buffers server-side ICE candidates emitted during
// server.HandleOffer until client.SetRemoteDescription(answer) succeeds,
// preventing silent drops before the client has a remote description.
type clientCandidateGate struct {
	t *testing.T

	mu       sync.Mutex
	client   *webrtc.PeerConnection
	released bool
	closed   bool
	pending  []webrtc.ICECandidateInit
}

func newClientCandidateGate(t *testing.T) *clientCandidateGate {
	t.Helper()
	return &clientCandidateGate{t: t}
}

func (g *clientCandidateGate) emit(c webrtc.ICECandidateInit) {
	if c.Candidate == "" {
		return
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	if !g.released {
		g.pending = append(g.pending, c)
		g.mu.Unlock()
		return
	}
	client := g.client
	g.mu.Unlock()

	if err := client.AddICECandidate(c); err != nil {
		g.mu.Lock()
		closed := g.closed
		g.mu.Unlock()
		if !closed {
			g.t.Errorf("client.AddICECandidate: %v", err)
		}
	}
}

func (g *clientCandidateGate) release(client *webrtc.PeerConnection) {
	g.t.Helper()
	for {
		g.mu.Lock()
		if g.closed || g.released {
			g.mu.Unlock()
			return
		}
		if len(g.pending) == 0 {
			g.client = client
			g.released = true
			g.mu.Unlock()
			return
		}
		batch := g.pending
		g.pending = nil
		g.mu.Unlock()

		for _, c := range batch {
			if err := client.AddICECandidate(c); err != nil {
				g.t.Fatalf("client.AddICECandidate (buffered): %v", err)
			}
		}
	}
}

func (g *clientCandidateGate) close() {
	g.mu.Lock()
	g.closed = true
	g.pending = nil
	g.mu.Unlock()
}

func negotiate(t *testing.T, client *webrtc.PeerConnection, server *Peer, candGate *clientCandidateGate) string {
	t.Helper()
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatalf("client CreateOffer: %v", err)
	}
	if err := client.SetLocalDescription(offer); err != nil {
		t.Fatalf("client SetLocalDescription: %v", err)
	}
	answerSDP, err := server.HandleOffer(offer.SDP)
	if err != nil {
		t.Fatalf("server HandleOffer: %v", err)
	}
	if err := client.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  answerSDP,
	}); err != nil {
		t.Fatalf("client SetRemoteDescription: %v", err)
	}
	if candGate != nil {
		candGate.release(client)
	}
	return answerSDP
}

func assertAnswerCodecs(t *testing.T, answerSDP string, wantMicOpus bool) {
	t.Helper()
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(answerSDP); err != nil {
		t.Fatalf("unmarshal answer SDP: %v", err)
	}

	var videoFound, downlinkAudioFound, micAudioFound bool
	for _, md := range parsed.MediaDescriptions {
		dir := mediaDirection(md, &parsed)
		switch md.MediaName.Media {
		case "video":
			videoFound = true
			if !mediaOffersCodec(md, "H265", 90000) {
				t.Fatalf("answer video missing H265/90000")
			}
			if mediaOffersCodec(md, "H264", 90000) || mediaOffersCodec(md, "VP8", 90000) {
				t.Fatalf("answer video advertised unexpected codec")
			}
		case "audio":
			if !downlinkAudioFound {
				downlinkAudioFound = true
				if !mediaOffersCodec(md, "opus", 48000) {
					t.Fatalf("answer downlink audio missing opus/48000")
				}
				if mediaOffersCodec(md, "PCMU", 8000) {
					t.Fatalf("answer downlink audio must NOT negotiate PCMU!")
				}
			} else if dir == webrtc.RTPTransceiverDirectionRecvonly {
				micAudioFound = true
				if !mediaOffersCodec(md, "opus", 48000) {
					t.Fatalf("answer mic audio missing opus/48000")
				}
				if mediaOffersCodec(md, "PCMU", 8000) {
					t.Fatalf("answer mic audio must NOT negotiate PCMU!")
				}
			}
		}
	}

	if !videoFound || !downlinkAudioFound {
		t.Fatalf("answer missing video (%v) or downlink audio (%v)", videoFound, downlinkAudioFound)
	}
	if wantMicOpus && !micAudioFound {
		t.Fatalf("expected active recvonly Opus mic section in answer:\n%s", answerSDP)
	}
}

func waitConnected(t *testing.T, ch <-chan webrtc.PeerConnectionState) {
	t.Helper()
	timeout := time.After(testRTCTimeout)
	for {
		select {
		case st := <-ch:
			if st == webrtc.PeerConnectionStateConnected {
				return
			}
			if st == webrtc.PeerConnectionStateFailed {
				t.Fatal("PeerConnection reached Failed state")
			}
		case <-timeout:
			t.Fatal("timed out waiting for PeerConnection Connected state")
		}
	}
}

func TestPeerLoopbackDownlinkH265AndOpus(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	clientAPI := newTestClientAPI(t, true, true, true)
	client, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client NewPeerConnection: %v", err)
	}
	defer client.Close()

	candGate := newClientCandidateGate(t)
	defer candGate.close()

	serverStateCh := make(chan webrtc.PeerConnectionState, 16)
	clientVideoCh := make(chan []byte, 32)
	clientAudioCh := make(chan []byte, 32)
	clientVideoMime := make(chan string, 1)
	clientAudioMime := make(chan string, 1)

	client.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		mime := tr.Codec().MimeType
		if strings.EqualFold(mime, webrtc.MimeTypeH265) {
			select {
			case clientVideoMime <- mime:
			default:
			}
		} else if strings.EqualFold(mime, webrtc.MimeTypeOpus) {
			select {
			case clientAudioMime <- mime:
			default:
			}
		}
		buf := make([]byte, 2048)
		var pkt rtp.Packet
		for {
			n, _, err := tr.Read(buf)
			if err != nil {
				return
			}
			if err := pkt.Unmarshal(buf[:n]); err != nil {
				continue
			}
			cp := append([]byte(nil), pkt.Payload...)
			if tr.Kind() == webrtc.RTPCodecTypeVideo {
				select {
				case clientVideoCh <- cp:
				default:
				}
			} else {
				select {
				case clientAudioCh <- cp:
				default:
				}
			}
		}
	})

	server, err := eng.NewPeer(PeerCallbacks{
		OnICECandidate: candGate.emit,
		OnConnectionState: func(st webrtc.PeerConnectionState) {
			select {
			case serverStateCh <- st:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewPeer: %v", err)
	}
	defer server.Close()

	client.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			if err := server.AddICECandidate(c.ToJSON()); err != nil && !errors.Is(err, ErrPeerClosed) {
				t.Errorf("server.AddICECandidate: %v", err)
			}
		}
	})

	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add video transceiver: %v", err)
	}
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add audio transceiver: %v", err)
	}

	answerSDP := negotiate(t, client, server, candGate)
	assertAnswerCodecs(t, answerSDP, false)
	waitConnected(t, serverStateCh)

	wantVideo := []byte{0x26, 0x01, 0xAF, 0x01, 0x02, 0x03}
	wantAudio := []byte{0xF8, 0xFF, 0xFE, 0x11, 0x22, 0x33}

	stopSend := make(chan struct{})
	var sendWG sync.WaitGroup
	sendWG.Add(1)
	go func() {
		defer sendWG.Done()
		var vSeq, aSeq uint16 = 1, 1
		var vTS, aTS uint32 = 9000, 960
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSend:
				return
			case <-ticker.C:
				_ = server.WriteVideoRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: vSeq, Timestamp: vTS, Marker: true},
					Payload: wantVideo,
				})
				vSeq++
				vTS += 3000
				_ = server.WriteAudioRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: aSeq, Timestamp: aTS},
					Payload: wantAudio,
				})
				aSeq++
				aTS += 960
			}
		}
	}()
	defer func() {
		close(stopSend)
		sendWG.Wait()
	}()

	select {
	case got := <-clientVideoCh:
		if !bytes.Equal(got, wantVideo) {
			t.Fatalf("video payload mismatch: got %x, want %x", got, wantVideo)
		}
	case <-time.After(testRTCTimeout):
		t.Fatal("timed out waiting for H.265 RTP packet on client")
	}

	select {
	case got := <-clientAudioCh:
		if !bytes.Equal(got, wantAudio) {
			t.Fatalf("audio payload mismatch: got %x, want %x", got, wantAudio)
		}
	case <-time.After(testRTCTimeout):
		t.Fatal("timed out waiting for Opus RTP packet on client")
	}

	if gotMime := <-clientVideoMime; !strings.EqualFold(gotMime, webrtc.MimeTypeH265) {
		t.Fatalf("client video mime = %q, want %q", gotMime, webrtc.MimeTypeH265)
	}
	if gotMime := <-clientAudioMime; !strings.EqualFold(gotMime, webrtc.MimeTypeOpus) {
		t.Fatalf("client audio mime = %q, want %q", gotMime, webrtc.MimeTypeOpus)
	}
}

func TestPeerLoopbackTalkOnOffOnRenegotiation(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	clientAPI := newTestClientAPI(t, true, true, true)
	client, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client NewPeerConnection: %v", err)
	}
	defer client.Close()

	candGate := newClientCandidateGate(t)
	defer candGate.close()

	serverStateCh := make(chan webrtc.PeerConnectionState, 16)
	talkStateCh := make(chan bool, 16)
	talkOpusCh := make(chan []byte, 64)
	talkErrCh := make(chan error, 8)
	var downlinkVideoCount atomic.Int64
	var downlinkAudioCount atomic.Int64

	client.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		buf := make([]byte, 2048)
		for {
			if _, _, err := tr.Read(buf); err != nil {
				return
			}
			if tr.Kind() == webrtc.RTPCodecTypeVideo {
				downlinkVideoCount.Add(1)
			} else {
				downlinkAudioCount.Add(1)
			}
		}
	})

	server, err := eng.NewPeer(PeerCallbacks{
		AllowTalk:      true,
		OnICECandidate: candGate.emit,
		OnConnectionState: func(st webrtc.PeerConnectionState) {
			select {
			case serverStateCh <- st:
			default:
			}
		},
		OnTalkActiveChange: func(active bool) {
			talkStateCh <- active
		},
		OnTalkOpus: func(payload []byte) {
			select {
			case talkOpusCh <- payload:
			default:
			}
		},
		OnTalkError: func(err error) {
			talkErrCh <- err
		},
	})
	if err != nil {
		t.Fatalf("NewPeer: %v", err)
	}
	defer server.Close()

	client.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			if err := server.AddICECandidate(c.ToJSON()); err != nil && !errors.Is(err, ErrPeerClosed) {
				t.Errorf("server.AddICECandidate: %v", err)
			}
		}
	})

	// Phase 1: Initial 3-transceiver setup (video H265 + downlink audio Opus +
	// uplink mic Opus sendonly) while the client MediaEngine advertises both
	// PCMU and Opus, then exercise Talk ON -> OFF -> ON -> OFF renegotiations
	// while downlink H265 + Opus flows continuously.
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add video transceiver: %v", err)
	}
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add audio transceiver: %v", err)
	}
	opusTrack1, err := webrtc.NewTrackLocalStaticRTP(opusCodec.RTPCodecCapability, "mic-1", "mic-stream")
	if err != nil {
		t.Fatalf("create opusTrack1: %v", err)
	}
	micTransceiver1, err := client.AddTransceiverFromTrack(opusTrack1, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	if err != nil {
		t.Fatalf("add mic transceiver: %v", err)
	}
	if err := micTransceiver1.SetCodecPreferences([]webrtc.RTPCodecParameters{opusCodec}); err != nil {
		t.Fatalf("set client mic1 codec prefs: %v", err)
	}

	ans1 := negotiate(t, client, server, candGate)
	assertAnswerCodecs(t, ans1, true)
	waitConnected(t, serverStateCh)

	// Continuous downlink H265 + Opus stream throughout all talk toggles.
	stopDownlink := make(chan struct{})
	var downlinkWG sync.WaitGroup
	downlinkWG.Add(1)
	go func() {
		defer downlinkWG.Done()
		var vSeq, aSeq uint16 = 1, 1
		var vTS, aTS uint32 = 9000, 960
		videoData := []byte{0x26, 0x01, 0xDE, 0xAD}
		audioData := []byte{0xF8, 0x55, 0x66, 0x77}
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopDownlink:
				return
			case <-ticker.C:
				_ = server.WriteVideoRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: vSeq, Timestamp: vTS, Marker: true},
					Payload: videoData,
				})
				vSeq++
				vTS += 3000
				_ = server.WriteAudioRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: aSeq, Timestamp: aTS},
					Payload: audioData,
				})
				aSeq++
				aTS += 960
			}
		}
	}()
	defer func() {
		close(stopDownlink)
		downlinkWG.Wait()
	}()

	waitForPayload := func(ch <-chan []byte, want []byte, label string) {
		t.Helper()
		deadline := time.After(testRTCTimeout)
		for {
			select {
			case got := <-ch:
				if bytes.Equal(got, want) {
					return
				}
			case err := <-talkErrCh:
				t.Fatalf("%s: unexpected OnTalkError: %v", label, err)
			case <-deadline:
				t.Fatalf("%s: timed out waiting for Opus payload %x", label, want)
			}
		}
	}

	waitForTalkState := func(want bool, label string) {
		t.Helper()
		select {
		case got := <-talkStateCh:
			if got != want {
				t.Fatalf("%s: OnTalkActiveChange = %v, want %v", label, got, want)
			}
		case <-time.After(testRTCTimeout):
			t.Fatalf("%s: timed out waiting for OnTalkActiveChange(%v)", label, want)
		}
	}

	assertDownlinkAdvances := func(label string) {
		t.Helper()
		v0 := downlinkVideoCount.Load()
		a0 := downlinkAudioCount.Load()
		deadline := time.Now().Add(testRTCTimeout)
		for time.Now().Before(deadline) {
			if downlinkVideoCount.Load() > v0 && downlinkAudioCount.Load() > a0 {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("%s: downlink did not advance (video %d->%d, audio %d->%d)",
			label, v0, downlinkVideoCount.Load(), a0, downlinkAudioCount.Load())
	}

	waitForTalkState(true, "phase1_on")
	assertDownlinkAdvances("phase1_initial")

	payload1 := []byte{0xF8, 0x01, 0xAA, 0xBB}
	stopMic1 := make(chan struct{})
	var mic1WG sync.WaitGroup
	mic1WG.Add(1)
	go func() {
		defer mic1WG.Done()
		var seq uint16 = 1
		var ts uint32 = 960
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopMic1:
				return
			case <-ticker.C:
				_ = opusTrack1.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts},
					Payload: payload1,
				})
				seq++
				ts += 960
			}
		}
	}()
	waitForPayload(talkOpusCh, payload1, "phase1_opus")
	close(stopMic1)
	mic1WG.Wait()

	// Phase 2: Talk OFF via explicit StopTalk() followed by inactive renegotiation.
	server.StopTalk()
	waitForTalkState(false, "phase2_stop_talk")

	// Packets arriving after StopTalk() but before renegotiation must be dropped.
	_ = opusTrack1.WriteRTP(&rtp.Packet{
		Header:  rtp.Header{Version: 2, SequenceNumber: 99, Timestamp: 95040},
		Payload: []byte{0xF8, 0xFF, 0x00, 0x00},
	})

	if err := client.RemoveTrack(micTransceiver1.Sender()); err != nil {
		t.Fatalf("RemoveTrack(mic1): %v", err)
	}
	ansOff := negotiate(t, client, server, candGate)
	assertAnswerCodecs(t, ansOff, false)

	// Ensure StopTalk + inactive renegotiation did NOT fire duplicate false.
	select {
	case dup := <-talkStateCh:
		t.Fatalf("unexpected duplicate OnTalkActiveChange(%v) after inactive renegotiation", dup)
	case <-time.After(50 * time.Millisecond):
	}
	assertDownlinkAdvances("phase2_off")

	// Phase 3: Talk back ON with a new Opus track + dynamic SetTalkSink swap.
	opusTrack2, err := webrtc.NewTrackLocalStaticRTP(opusCodec.RTPCodecCapability, "mic-2", "mic-stream-2")
	if err != nil {
		t.Fatalf("create opusTrack2: %v", err)
	}
	micTransceiver2, err := client.AddTransceiverFromTrack(opusTrack2, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	if err != nil {
		t.Fatalf("add mic2 transceiver: %v", err)
	}
	if err := micTransceiver2.SetCodecPreferences([]webrtc.RTPCodecParameters{opusCodec}); err != nil {
		t.Fatalf("set client mic2 codec prefs: %v", err)
	}

	ansOn2 := negotiate(t, client, server, candGate)
	assertAnswerCodecs(t, ansOn2, true)
	waitForTalkState(true, "phase3_reopen")

	payload2 := []byte{0xF8, 0x02, 0xCC, 0xDD}
	stopMic2 := make(chan struct{})
	var mic2WG sync.WaitGroup
	mic2WG.Add(1)
	go func() {
		defer mic2WG.Done()
		var seq uint16 = 100
		var ts uint32 = 96000
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopMic2:
				return
			case <-ticker.C:
				_ = opusTrack2.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts},
					Payload: payload2,
				})
				seq++
				ts += 960
			}
		}
	}()
	waitForPayload(talkOpusCh, payload2, "phase3_opus")

	// Verify dynamic SetTalkSink redirection while active.
	swappedCh := make(chan []byte, 32)
	server.SetTalkSink(func(p []byte) {
		select {
		case swappedCh <- p:
		default:
		}
	})
	waitForPayload(swappedCh, payload2, "phase3_swapped_sink")

	close(stopMic2)
	mic2WG.Wait()
	assertDownlinkAdvances("phase3_on")

	// Phase 4: Talk OFF via renegotiation alone (without prior StopTalk()).
	if err := client.RemoveTrack(micTransceiver2.Sender()); err != nil {
		t.Fatalf("RemoveTrack(mic2): %v", err)
	}
	ansOff2 := negotiate(t, client, server, candGate)
	assertAnswerCodecs(t, ansOff2, false)
	waitForTalkState(false, "phase4_off")
	assertDownlinkAdvances("phase4_off")
}

func TestPeerLoopbackInitialOfferWithMicrophone(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	clientAPI := newTestClientAPI(t, true, true, true)
	client, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client NewPeerConnection: %v", err)
	}
	defer client.Close()

	candGate := newClientCandidateGate(t)
	defer candGate.close()

	serverStateCh := make(chan webrtc.PeerConnectionState, 16)
	talkStateCh := make(chan bool, 4)
	talkOpusCh := make(chan []byte, 32)

	server, err := eng.NewPeer(PeerCallbacks{
		AllowTalk:      true,
		OnICECandidate: candGate.emit,
		OnConnectionState: func(st webrtc.PeerConnectionState) {
			select {
			case serverStateCh <- st:
			default:
			}
		},
		OnTalkActiveChange: func(active bool) {
			talkStateCh <- active
		},
		OnTalkOpus: func(payload []byte) {
			select {
			case talkOpusCh <- payload:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewPeer: %v", err)
	}
	defer server.Close()

	client.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			if err := server.AddICECandidate(c.ToJSON()); err != nil && !errors.Is(err, ErrPeerClosed) {
				t.Errorf("server.AddICECandidate: %v", err)
			}
		}
	})

	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add video transceiver: %v", err)
	}
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add downlink audio transceiver: %v", err)
	}
	opusTrack, err := webrtc.NewTrackLocalStaticRTP(opusCodec.RTPCodecCapability, "init-mic", "mic-stream")
	if err != nil {
		t.Fatalf("create opus track: %v", err)
	}
	if _, err := client.AddTransceiverFromTrack(opusTrack, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	}); err != nil {
		t.Fatalf("add mic transceiver: %v", err)
	}

	ans := negotiate(t, client, server, candGate)
	assertAnswerCodecs(t, ans, true)

	select {
	case active := <-talkStateCh:
		if !active {
			t.Fatal("expected initial OnTalkActiveChange(true)")
		}
	case <-time.After(testRTCTimeout):
		t.Fatal("timed out waiting for initial OnTalkActiveChange(true)")
	}

	waitConnected(t, serverStateCh)

	want := []byte{0xF8, 0x99, 0x11, 0x22}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var seq uint16 = 1
		var ts uint32 = 960
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = opusTrack.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts},
					Payload: want,
				})
				seq++
				ts += 960
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	select {
	case got := <-talkOpusCh:
		if !bytes.Equal(got, want) {
			t.Fatalf("initial mic payload = %x, want %x", got, want)
		}
	case <-time.After(testRTCTimeout):
		t.Fatal("timed out waiting for initial mic Opus packet")
	}
}

func TestPeerNegativeOffersEarlyCandidatesAndClose(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	makeOffer := func(t *testing.T, includeH265, includePCMU, includeOpus, addVideo, addDownlinkAudio, addMic bool) string {
		t.Helper()
		api := newTestClientAPI(t, includeH265, includePCMU, includeOpus)
		pc, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		defer pc.Close()
		if addVideo {
			if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
				Direction: webrtc.RTPTransceiverDirectionRecvonly,
			}); err != nil {
				t.Fatalf("add video: %v", err)
			}
		}
		if addDownlinkAudio {
			if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
				Direction: webrtc.RTPTransceiverDirectionRecvonly,
			}); err != nil {
				t.Fatalf("add audio: %v", err)
			}
		}
		if addMic {
			if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
				Direction: webrtc.RTPTransceiverDirectionSendonly,
			}); err != nil {
				t.Fatalf("add mic: %v", err)
			}
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		return offer.SDP
	}

	t.Run("offer missing H265 fails fast", func(t *testing.T) {
		t.Parallel()
		p, err := eng.NewPeer(PeerCallbacks{})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		sdpStr := makeOffer(t, false, true, true, true, true, false)
		if _, err := p.HandleOffer(sdpStr); !errors.Is(err, ErrUnsupportedCodec) {
			t.Fatalf("got %v, want ErrUnsupportedCodec", err)
		}
	})

	t.Run("offer missing Opus on downlink audio fails fast", func(t *testing.T) {
		t.Parallel()
		p, err := eng.NewPeer(PeerCallbacks{})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		// Advertises H265 + PCMU only (no opus/48000): must reject with ErrUnsupportedCodec.
		sdpStr := makeOffer(t, true, true, false, true, true, false)
		if _, err := p.HandleOffer(sdpStr); !errors.Is(err, ErrUnsupportedCodec) {
			t.Fatalf("got %v, want ErrUnsupportedCodec", err)
		}
	})

	t.Run("mic offer without Opus fails fast", func(t *testing.T) {
		t.Parallel()
		p, err := eng.NewPeer(PeerCallbacks{AllowTalk: true})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		api := newTestClientAPI(t, true, true, true)
		pc, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		defer pc.Close()
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add video: %v", err)
		}
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add downlink audio: %v", err)
		}
		micTr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		})
		if err != nil {
			t.Fatalf("add mic: %v", err)
		}
		if err := micTr.SetCodecPreferences([]webrtc.RTPCodecParameters{testPCMUCodec}); err != nil {
			t.Fatalf("restrict mic to PCMU: %v", err)
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		if _, err := p.HandleOffer(offer.SDP); !errors.Is(err, ErrUnsupportedCodec) {
			t.Fatalf("got %v, want ErrUnsupportedCodec", err)
		}
	})

	t.Run("malformed and incomplete offers fail fast", func(t *testing.T) {
		t.Parallel()
		p, err := eng.NewPeer(PeerCallbacks{})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		if _, err := p.HandleOffer("not-valid-sdp"); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("malformed SDP: got %v, want ErrInvalidOffer", err)
		}
		noVideo := makeOffer(t, true, true, true, false, true, false)
		if _, err := p.HandleOffer(noVideo); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("missing video: got %v, want ErrInvalidOffer", err)
		}
		noAudio := makeOffer(t, true, true, true, true, false, false)
		if _, err := p.HandleOffer(noAudio); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("missing downlink audio: got %v, want ErrInvalidOffer", err)
		}
	})

	t.Run("early ICE candidates buffer and flush after HandleOffer", func(t *testing.T) {
		t.Parallel()
		clientAPI := newTestClientAPI(t, true, true, true)
		client, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("client NewPeerConnection: %v", err)
		}
		defer client.Close()

		server, err := eng.NewPeer(PeerCallbacks{})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer server.Close()

		candCh := make(chan webrtc.ICECandidateInit, 16)
		client.OnICECandidate(func(c *webrtc.ICECandidate) {
			if c != nil {
				select {
				case candCh <- c.ToJSON():
				default:
				}
			}
		})

		if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add video: %v", err)
		}
		if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add audio: %v", err)
		}

		offer, err := client.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		if err := client.SetLocalDescription(offer); err != nil {
			t.Fatalf("SetLocalDescription: %v", err)
		}

		// Wait for at least one candidate and deliver it BEFORE HandleOffer!
		select {
		case earlyCand := <-candCh:
			if err := server.AddICECandidate(earlyCand); err != nil {
				t.Fatalf("AddICECandidate before HandleOffer failed: %v", err)
			}
		case <-time.After(testRTCTimeout):
			t.Fatal("timed out gathering client candidate")
		}

		if _, err := server.HandleOffer(offer.SDP); err != nil {
			t.Fatalf("HandleOffer with buffered candidate failed: %v", err)
		}
		server.signalingMu.Lock()
		remaining := len(server.pendingCandidates)
		server.signalingMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected buffered candidates to be flushed, %d remaining", remaining)
		}
	})

	t.Run("excessive pending candidates before offer rejected", func(t *testing.T) {
		t.Parallel()
		p, err := eng.NewPeer(PeerCallbacks{})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		for i := range maxPendingICECandidates {
			if err := p.AddICECandidate(webrtc.ICECandidateInit{Candidate: "candidate:" + strconv.Itoa(i)}); err != nil {
				t.Fatalf("candidate %d failed unexpectedly: %v", i, err)
			}
		}
		if err := p.AddICECandidate(webrtc.ICECandidateInit{Candidate: "overflow"}); !errors.Is(err, ErrTooManyPendingCandidates) {
			t.Fatalf("expected ErrTooManyPendingCandidates, got %v", err)
		}
	})

	t.Run("nil packets and closed peer errors", func(t *testing.T) {
		t.Parallel()
		p, err := eng.NewPeer(PeerCallbacks{})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}

		if err := p.WriteVideoRTP(nil); err == nil {
			t.Fatal("expected error for nil video RTP packet")
		}
		if err := p.WriteAudioRTP(nil); err == nil {
			t.Fatal("expected error for nil audio RTP packet")
		}

		if err := p.Close(); err != nil {
			t.Fatalf("first Close failed: %v", err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("second Close failed: %v", err)
		}

		if _, err := p.HandleOffer("v=0\r\n"); !errors.Is(err, ErrPeerClosed) {
			t.Fatalf("HandleOffer after Close: got %v, want ErrPeerClosed", err)
		}
		if err := p.AddICECandidate(webrtc.ICECandidateInit{}); !errors.Is(err, ErrPeerClosed) {
			t.Fatalf("AddICECandidate after Close: got %v, want ErrPeerClosed", err)
		}
		if err := p.WriteVideoRTP(&rtp.Packet{}); !errors.Is(err, ErrPeerClosed) {
			t.Fatalf("WriteVideoRTP after Close: got %v, want ErrPeerClosed", err)
		}
		if err := p.WriteAudioRTP(&rtp.Packet{}); !errors.Is(err, ErrPeerClosed) {
			t.Fatalf("WriteAudioRTP after Close: got %v, want ErrPeerClosed", err)
		}
	})
}

func setMidDirectionInSDP(t *testing.T, rawSDP, targetMid, newDir string) string {
	t.Helper()
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(rawSDP); err != nil {
		t.Fatalf("unmarshal SDP: %v", err)
	}
	found := false
	for _, md := range parsed.MediaDescriptions {
		mid, _ := md.Attribute("mid")
		if mid != targetMid {
			continue
		}
		found = true
		filtered := make([]sdp.Attribute, 0, len(md.Attributes)+1)
		for _, a := range md.Attributes {
			if _, isDir := parseDirectionAttr(a.Key); isDir {
				continue
			}
			filtered = append(filtered, a)
		}
		filtered = append(filtered, sdp.Attribute{Key: newDir})
		md.Attributes = filtered
	}
	if !found {
		t.Fatalf("mid %q not found in SDP", targetMid)
	}
	out, err := parsed.Marshal()
	if err != nil {
		t.Fatalf("marshal SDP: %v", err)
	}
	return string(out)
}

func TestPeerTwoToThreeTransceiverAndSameMidReactivation(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	var transitions []bool
	var mu sync.Mutex
	server, err := eng.NewPeer(PeerCallbacks{
		AllowTalk: true,
		OnTalkActiveChange: func(active bool) {
			mu.Lock()
			transitions = append(transitions, active)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewPeer: %v", err)
	}
	defer server.Close()

	// Build a pure 2-transceiver Offer 0 that advertises H265 + Opus downlink (no mic).
	pc2API := newTestClientAPI(t, true, false, true)
	pc2, err := pc2API.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("pc2 NewPeerConnection: %v", err)
	}
	defer pc2.Close()
	if _, err := pc2.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("pc2 add video: %v", err)
	}
	if _, err := pc2.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("pc2 add audio: %v", err)
	}
	offer0, err := pc2.CreateOffer(nil)
	if err != nil {
		t.Fatalf("pc2 CreateOffer: %v", err)
	}

	ans0, err := server.HandleOffer(offer0.SDP)
	if err != nil {
		t.Fatalf("HandleOffer(offer0): %v", err)
	}
	assertAnswerCodecs(t, ans0, false)

	// Build a 3-transceiver Offer 1 adding mid=2 sendonly Opus (matching real browser renegotiation).
	pc3API := newTestClientAPI(t, true, true, true)
	pc3, err := pc3API.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("pc3 NewPeerConnection: %v", err)
	}
	defer pc3.Close()
	if _, err := pc3.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("pc3 add video: %v", err)
	}
	if _, err := pc3.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("pc3 add audio: %v", err)
	}
	if _, err := pc3.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	}); err != nil {
		t.Fatalf("pc3 add mic: %v", err)
	}
	offer1, err := pc3.CreateOffer(nil)
	if err != nil {
		t.Fatalf("pc3 CreateOffer: %v", err)
	}
	// Preserve ICE credentials and origin from offer0 so this is a clean renegotiation.
	offer1SDP := copySessionHeaders(t, offer0.SDP, offer1.SDP, 2)

	ans1, err := server.HandleOffer(offer1SDP)
	if err != nil {
		t.Fatalf("HandleOffer(offer1 add mic): %v", err)
	}
	assertAnswerCodecs(t, ans1, true)

	// Offer 2: flip mid=2 to inactive.
	offer2SDP := setMidDirectionInSDP(t, copySessionHeaders(t, offer0.SDP, offer1.SDP, 3), "2", sdp.AttrKeyInactive)
	ans2, err := server.HandleOffer(offer2SDP)
	if err != nil {
		t.Fatalf("HandleOffer(offer2 inactive): %v", err)
	}
	assertAnswerCodecs(t, ans2, false)

	// Offer 3: flip the SAME mid=2 back to sendonly.
	offer3SDP := setMidDirectionInSDP(t, copySessionHeaders(t, offer0.SDP, offer1.SDP, 4), "2", sdp.AttrKeySendOnly)
	ans3, err := server.HandleOffer(offer3SDP)
	if err != nil {
		t.Fatalf("HandleOffer(offer3 reactivate same mid): %v", err)
	}
	assertAnswerCodecs(t, ans3, true)

	mu.Lock()
	got := append([]bool(nil), transitions...)
	mu.Unlock()
	want := []bool{true, false, true}
	if len(got) != len(want) {
		t.Fatalf("OnTalkActiveChange transitions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("transition[%d] = %v, want %v (full=%v)", i, got[i], want[i], got)
		}
	}
}

func copySessionHeaders(t *testing.T, baseSDP, targetSDP string, version uint64) string {
	t.Helper()
	var base, target sdp.SessionDescription
	if err := base.UnmarshalString(baseSDP); err != nil {
		t.Fatalf("unmarshal base SDP: %v", err)
	}
	if err := target.UnmarshalString(targetSDP); err != nil {
		t.Fatalf("unmarshal target SDP: %v", err)
	}
	target.Origin = base.Origin
	target.Origin.SessionVersion = version

	// Copy ICE ufrag, pwd, and fingerprint from base media section 0 to all target media sections.
	var ufrag, pwd, fp string
	for _, a := range base.MediaDescriptions[0].Attributes {
		switch a.Key {
		case "ice-ufrag":
			ufrag = a.Value
		case "ice-pwd":
			pwd = a.Value
		case "fingerprint":
			fp = a.Value
		}
	}
	for _, md := range target.MediaDescriptions {
		for i := range md.Attributes {
			switch md.Attributes[i].Key {
			case "ice-ufrag":
				if ufrag != "" {
					md.Attributes[i].Value = ufrag
				}
			case "ice-pwd":
				if pwd != "" {
					md.Attributes[i].Value = pwd
				}
			case "fingerprint":
				if fp != "" {
					md.Attributes[i].Value = fp
				}
			}
		}
	}
	out, err := target.Marshal()
	if err != nil {
		t.Fatalf("marshal updated SDP: %v", err)
	}
	return string(out)
}

func TestSDPInspectionEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("static PT 0 without rtpmap does not match PCMU or Opus", func(t *testing.T) {
		t.Parallel()
		md := &sdp.MediaDescription{
			MediaName: sdp.MediaName{Media: "audio", Formats: []string{"0"}},
		}
		if mediaOffersCodec(md, "PCMU", 8000) {
			t.Fatal("static PT 0 without rtpmap must NOT match after retiring PCMU fallback")
		}
		if mediaOffersCodec(md, "opus", 48000) {
			t.Fatal("static PT 0 without rtpmap must NOT match opus/48000")
		}
	})

	t.Run("explicit rtpmap with wrong clock rate or unlisted PT does not match", func(t *testing.T) {
		t.Parallel()
		mdWrongRate := &sdp.MediaDescription{
			MediaName: sdp.MediaName{Media: "audio", Formats: []string{"111"}},
			Attributes: []sdp.Attribute{
				{Key: "rtpmap", Value: "111 opus/16000"},
			},
		}
		if mediaOffersCodec(mdWrongRate, "opus", 48000) {
			t.Fatal("expected rtpmap:111 opus/16000 NOT to match opus/48000")
		}
		mdUnlisted := &sdp.MediaDescription{
			MediaName: sdp.MediaName{Media: "audio", Formats: []string{"0"}},
			Attributes: []sdp.Attribute{
				{Key: "rtpmap", Value: "111 opus/48000/2"},
			},
		}
		if mediaOffersCodec(mdUnlisted, "opus", 48000) {
			t.Fatal("expected unlisted PT 111 NOT to match opus/48000")
		}
	})

	t.Run("port-0 rejected video section fails initial offer while bundle-only passes", func(t *testing.T) {
		t.Parallel()
		makeSD := func(bundleOnly bool) *sdp.SessionDescription {
			videoAttrs := []sdp.Attribute{
				{Key: "mid", Value: "0"},
				{Key: "recvonly"},
				{Key: "rtpmap", Value: "100 H265/90000"},
			}
			if bundleOnly {
				videoAttrs = append(videoAttrs, sdp.Attribute{Key: "bundle-only"})
			}
			return &sdp.SessionDescription{
				MediaDescriptions: []*sdp.MediaDescription{
					{
						MediaName:  sdp.MediaName{Media: "video", Port: sdp.RangedPort{Value: 0}, Formats: []string{"100"}},
						Attributes: videoAttrs,
					},
					{
						MediaName: sdp.MediaName{Media: "audio", Port: sdp.RangedPort{Value: 9}, Formats: []string{"111"}},
						Attributes: []sdp.Attribute{
							{Key: "mid", Value: "1"},
							{Key: "recvonly"},
							{Key: "rtpmap", Value: "111 opus/48000/2"},
						},
					},
				},
			}
		}

		if _, err := inspectOffer(makeSD(false), false, "", "", false); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("port-0 non-bundle video: got %v, want ErrInvalidOffer", err)
		}
		if _, err := inspectOffer(makeSD(true), false, "", "", false); err != nil {
			t.Fatalf("port-0 bundle-only video failed unexpectedly: %v", err)
		}
	})

	t.Run("StopTalk when already inactive is a silent no-op", func(t *testing.T) {
		t.Parallel()
		eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer eng.Close()

		var calls atomic.Int32
		p, err := eng.NewPeer(PeerCallbacks{
			OnTalkActiveChange: func(bool) { calls.Add(1) },
		})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		p.StopTalk()
		p.StopTalk()
		if got := calls.Load(); got != 0 {
			t.Fatalf("expected 0 OnTalkActiveChange calls on inactive StopTalk, got %d", got)
		}
	})
}

func TestPeerLoopbackPreservesDynamicPTAndFMTP(t *testing.T) {
	t.Parallel()

	const (
		clientH265PT   webrtc.PayloadType = 118
		clientH265FMTP                    = "profile-id=1;tier-flag=0;level-id=93;tx-mode=SRST"
		clientOpusPT   webrtc.PayloadType = 109
		clientOpusFMTP                    = "minptime=10;useinbandfec=1"
	)

	eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// Build a browser-like client offering VP8 on PT 100 (colliding with server's
	// default H.265 PT!), H.265 on dynamic PT 118 with realistic Chrome/Safari
	// fmtp, PCMU on PT 0, and Opus on dynamic PT 109 (colliding with server's
	// default Opus PT 111!).
	cm := &webrtc.MediaEngine{}
	if err := cm.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
		PayloadType:        100,
	}, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatalf("register client VP8: %v", err)
	}
	clientH265 := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:     webrtc.MimeTypeH265,
			ClockRate:    90000,
			SDPFmtpLine:  clientH265FMTP,
			RTCPFeedback: videoRTCPFeedback,
		},
		PayloadType: clientH265PT,
	}
	if err := cm.RegisterCodec(clientH265, webrtc.RTPCodecTypeVideo); err != nil {
		t.Fatalf("register client H265: %v", err)
	}
	if err := cm.RegisterCodec(testPCMUCodec, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatalf("register client PCMU: %v", err)
	}
	clientOpus := webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType:    webrtc.MimeTypeOpus,
			ClockRate:   48000,
			Channels:    2,
			SDPFmtpLine: clientOpusFMTP,
		},
		PayloadType: clientOpusPT,
	}
	if err := cm.RegisterCodec(clientOpus, webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatalf("register client Opus: %v", err)
	}

	cs := webrtc.SettingEngine{}
	cs.SetDTLSInsecureSkipHelloVerify(true)
	cs.SetIncludeLoopbackCandidate(true)
	clientAPI := webrtc.NewAPI(webrtc.WithMediaEngine(cm), webrtc.WithSettingEngine(cs))

	client, err := clientAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client NewPeerConnection: %v", err)
	}
	defer client.Close()

	candGate := newClientCandidateGate(t)
	defer candGate.close()

	serverStateCh := make(chan webrtc.PeerConnectionState, 16)
	talkOpusCh := make(chan []byte, 32)
	clientVideoPTCh := make(chan webrtc.PayloadType, 8)
	clientAudioPTCh := make(chan webrtc.PayloadType, 8)

	client.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		buf := make([]byte, 2048)
		var pkt rtp.Packet
		for {
			n, _, err := tr.Read(buf)
			if err != nil {
				return
			}
			if err := pkt.Unmarshal(buf[:n]); err != nil {
				continue
			}
			if tr.Kind() == webrtc.RTPCodecTypeVideo {
				select {
				case clientVideoPTCh <- webrtc.PayloadType(pkt.PayloadType):
				default:
				}
			} else {
				select {
				case clientAudioPTCh <- webrtc.PayloadType(pkt.PayloadType):
				default:
				}
			}
		}
	})

	server, err := eng.NewPeer(PeerCallbacks{
		AllowTalk:      true,
		OnICECandidate: candGate.emit,
		OnConnectionState: func(st webrtc.PeerConnectionState) {
			select {
			case serverStateCh <- st:
			default:
			}
		},
		OnTalkOpus: func(payload []byte) {
			select {
			case talkOpusCh <- payload:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewPeer: %v", err)
	}
	defer server.Close()

	client.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			if err := server.AddICECandidate(c.ToJSON()); err != nil && !errors.Is(err, ErrPeerClosed) {
				t.Errorf("server.AddICECandidate: %v", err)
			}
		}
	})

	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add video transceiver: %v", err)
	}
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionRecvonly,
	}); err != nil {
		t.Fatalf("add downlink audio transceiver: %v", err)
	}
	opusTrack, err := webrtc.NewTrackLocalStaticRTP(clientOpus.RTPCodecCapability, "dyn-mic", "mic-stream")
	if err != nil {
		t.Fatalf("create opusTrack: %v", err)
	}
	if _, err := client.AddTransceiverFromTrack(opusTrack, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	}); err != nil {
		t.Fatalf("add mic transceiver: %v", err)
	}

	ansSDP := negotiate(t, client, server, candGate)
	assertAnswerCodecs(t, ansSDP, true)

	// Verify SDP answer preserved exact dynamic PTs (118 for H265, 109 for both
	// downlink Opus and uplink mic Opus) and exact Chrome/Safari H.265 fmtp line!
	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(ansSDP); err != nil {
		t.Fatalf("unmarshal answer SDP: %v", err)
	}
	var gotVideoPT, gotVideoFMTP, gotDownlinkAudioPT, gotMicPT string
	audioIdx := 0
	for _, md := range parsed.MediaDescriptions {
		switch md.MediaName.Media {
		case "video":
			for _, attr := range md.Attributes {
				if attr.Key == "rtpmap" && strings.Contains(strings.ToUpper(attr.Value), "H265/90000") {
					gotVideoPT = strings.Fields(attr.Value)[0]
				}
				if attr.Key == "fmtp" && strings.HasPrefix(attr.Value, strconv.Itoa(int(clientH265PT))+" ") {
					gotVideoFMTP = strings.TrimPrefix(attr.Value, strconv.Itoa(int(clientH265PT))+" ")
				}
			}
		case "audio":
			audioIdx++
			for _, attr := range md.Attributes {
				if attr.Key == "rtpmap" && strings.Contains(strings.ToLower(attr.Value), "opus/48000") {
					if audioIdx == 1 {
						gotDownlinkAudioPT = strings.Fields(attr.Value)[0]
					} else if audioIdx == 2 {
						gotMicPT = strings.Fields(attr.Value)[0]
					}
				}
			}
		}
	}
	if gotVideoPT != strconv.Itoa(int(clientH265PT)) {
		t.Fatalf("answer video H265 PT = %q, want %d\nSDP:\n%s", gotVideoPT, clientH265PT, ansSDP)
	}
	if gotVideoFMTP != clientH265FMTP {
		t.Fatalf("answer video H265 fmtp = %q, want %q\nSDP:\n%s", gotVideoFMTP, clientH265FMTP, ansSDP)
	}
	if gotDownlinkAudioPT != strconv.Itoa(int(clientOpusPT)) {
		t.Fatalf("answer downlink Opus PT = %q, want %d\nSDP:\n%s", gotDownlinkAudioPT, clientOpusPT, ansSDP)
	}
	if gotMicPT != strconv.Itoa(int(clientOpusPT)) {
		t.Fatalf("answer mic Opus PT = %q, want %d\nSDP:\n%s", gotMicPT, clientOpusPT, ansSDP)
	}

	waitConnected(t, serverStateCh)

	// Verify real RTP flows in all 3 directions using the negotiated dynamic PTs!
	wantOpus := []byte{0xF8, 0x11, 0x22, 0x33}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var vSeq, aSeq, mSeq uint16 = 1, 1, 1
		var vTS, aTS, mTS uint32 = 9000, 960, 960
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_ = server.WriteVideoRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: vSeq, Timestamp: vTS, Marker: true},
					Payload: []byte{0x26, 0x01, 0xAA},
				})
				vSeq++
				vTS += 3000
				_ = server.WriteAudioRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: aSeq, Timestamp: aTS},
					Payload: []byte{0xF8, 0xAA, 0xBB, 0xCC},
				})
				aSeq++
				aTS += 960
				_ = opusTrack.WriteRTP(&rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: mSeq, Timestamp: mTS},
					Payload: wantOpus,
				})
				mSeq++
				mTS += 960
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
	}()

	select {
	case pt := <-clientVideoPTCh:
		if pt != clientH265PT {
			t.Fatalf("received video RTP PT = %d, want %d", pt, clientH265PT)
		}
	case <-time.After(testRTCTimeout):
		t.Fatal("timed out waiting for dynamic-PT H.265 video RTP")
	}

	select {
	case pt := <-clientAudioPTCh:
		if pt != clientOpusPT {
			t.Fatalf("received downlink audio RTP PT = %d, want %d (dynamic Opus)", pt, clientOpusPT)
		}
	case <-time.After(testRTCTimeout):
		t.Fatal("timed out waiting for downlink dynamic-PT Opus audio RTP")
	}

	select {
	case got := <-talkOpusCh:
		if !bytes.Equal(got, wantOpus) {
			t.Fatalf("received dynamic-PT Opus payload = %x, want %x", got, wantOpus)
		}
	case <-time.After(testRTCTimeout):
		t.Fatal("timed out waiting for dynamic-PT Opus uplink RTP")
	}
}

func TestPeerTalkNotificationSerializationAndCloseBarrier(t *testing.T) {
	t.Parallel()

	makeMicOffer := func(t *testing.T) string {
		t.Helper()
		api := newTestClientAPI(t, true, true, true)
		pc, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		defer pc.Close()
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add video: %v", err)
		}
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add audio: %v", err)
		}
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		}); err != nil {
			t.Fatalf("add mic: %v", err)
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		return offer.SDP
	}

	t.Run("StopTalk never reorders ahead of in-flight HandleOffer notification", func(t *testing.T) {
		t.Parallel()
		eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer eng.Close()

		enteredTrue := make(chan struct{})
		releaseTrue := make(chan struct{})
		var (
			mu         sync.Mutex
			events     []bool
			concurrent atomic.Int32
			overlap    atomic.Bool
		)

		p, err := eng.NewPeer(PeerCallbacks{
			AllowTalk: true,
			OnTalkActiveChange: func(active bool) {
				if concurrent.Add(1) > 1 {
					overlap.Store(true)
				}
				defer concurrent.Add(-1)

				mu.Lock()
				events = append(events, active)
				mu.Unlock()

				if active {
					close(enteredTrue)
					<-releaseTrue
				}
			},
		})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		offerSDP := makeMicOffer(t)
		offerDone := make(chan error, 1)
		go func() {
			_, err := p.HandleOffer(offerSDP)
			offerDone <- err
		}()

		select {
		case <-enteredTrue:
		case <-time.After(testRTCTimeout):
			t.Fatal("OnTalkActiveChange(true) did not start")
		}

		// Call StopTalk concurrently while OnTalkActiveChange(true) is blocked.
		stopDone := make(chan struct{})
		go func() {
			p.StopTalk()
			close(stopDone)
		}()

		// StopTalk must wait for OnTalkActiveChange(true) to finish before emitting false.
		select {
		case <-stopDone:
			t.Fatal("StopTalk completed while OnTalkActiveChange(true) was still executing")
		case <-time.After(40 * time.Millisecond):
		}

		close(releaseTrue)
		if err := <-offerDone; err != nil {
			t.Fatalf("HandleOffer failed: %v", err)
		}
		<-stopDone

		if overlap.Load() {
			t.Fatal("OnTalkActiveChange callbacks executed concurrently")
		}
		mu.Lock()
		got := append([]bool(nil), events...)
		mu.Unlock()
		if len(got) != 2 || !got[0] || got[1] {
			t.Fatalf("expected strictly ordered [true, false], got %v", got)
		}
	})

	t.Run("Close waits for in-flight OnTalkActiveChange and suppresses callbacks afterward", func(t *testing.T) {
		t.Parallel()
		eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer eng.Close()

		entered := make(chan struct{})
		release := make(chan struct{})
		var closedReturned atomic.Bool
		var firedAfterClose atomic.Bool

		p, err := eng.NewPeer(PeerCallbacks{
			AllowTalk: true,
			OnTalkActiveChange: func(active bool) {
				if closedReturned.Load() {
					firedAfterClose.Store(true)
				}
				if active {
					close(entered)
					<-release
				}
				if closedReturned.Load() {
					firedAfterClose.Store(true)
				}
			},
		})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}

		offerSDP := makeMicOffer(t)
		offerDone := make(chan error, 1)
		go func() {
			_, err := p.HandleOffer(offerSDP)
			offerDone <- err
		}()

		select {
		case <-entered:
		case <-time.After(testRTCTimeout):
			t.Fatal("OnTalkActiveChange(true) did not start")
		}

		closeDone := make(chan error, 1)
		go func() {
			err := p.Close()
			closedReturned.Store(true)
			closeDone <- err
		}()

		// Close must not return while OnTalkActiveChange(true) is still running.
		select {
		case err := <-closeDone:
			t.Fatalf("Close returned prematurely while OnTalkActiveChange was in flight (err=%v)", err)
		case <-time.After(40 * time.Millisecond):
		}

		close(release)
		if err := <-closeDone; err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		_ = <-offerDone

		// Calling StopTalk after Close must not fire OnTalkActiveChange.
		p.StopTalk()

		if firedAfterClose.Load() {
			t.Fatal("OnTalkActiveChange executed after Close() returned")
		}
	})
}

func TestPeerAllowTalkFailClosed(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(config.WebRTCConfig{Listen: ""}, WithIncludeLoopback(true))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	makeOffer := func(t *testing.T, micHasOpus bool, micDir webrtc.RTPTransceiverDirection) string {
		t.Helper()
		api := newTestClientAPI(t, true, true, true)
		pc, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatalf("NewPeerConnection: %v", err)
		}
		defer pc.Close()
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add video: %v", err)
		}
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			t.Fatalf("add audio: %v", err)
		}
		if micDir != webrtc.RTPTransceiverDirectionUnknown {
			micTr, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
				Direction: micDir,
			})
			if err != nil {
				t.Fatalf("add mic: %v", err)
			}
			if !micHasOpus {
				if err := micTr.SetCodecPreferences([]webrtc.RTPCodecParameters{testPCMUCodec}); err != nil {
					t.Fatalf("restrict mic to PCMU: %v", err)
				}
			}
		}
		offer, err := pc.CreateOffer(nil)
		if err != nil {
			t.Fatalf("CreateOffer: %v", err)
		}
		return offer.SDP
	}

	t.Run("initial offers with Opus or non-Opus mic rejected with ErrTalkForbidden", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			includeOpus bool
			micDir      webrtc.RTPTransceiverDirection
		}{
			{"opus_sendonly", true, webrtc.RTPTransceiverDirectionSendonly},
			{"opus_sendrecv", true, webrtc.RTPTransceiverDirectionSendrecv},
			{"non_opus_sendonly", false, webrtc.RTPTransceiverDirectionSendonly},
			{"non_opus_sendrecv", false, webrtc.RTPTransceiverDirectionSendrecv},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var talkCallbacks atomic.Int32
				// Zero PeerCallbacks defaults AllowTalk to false (fail-closed).
				p, err := eng.NewPeer(PeerCallbacks{
					OnTalkActiveChange: func(bool) { talkCallbacks.Add(1) },
				})
				if err != nil {
					t.Fatalf("NewPeer: %v", err)
				}
				defer p.Close()

				offerSDP := makeOffer(t, tc.includeOpus, tc.micDir)
				if _, err := p.HandleOffer(offerSDP); !errors.Is(err, ErrTalkForbidden) {
					t.Fatalf("HandleOffer(%s) err = %v, want ErrTalkForbidden", tc.name, err)
				}
				// Verify rejection happened before SetRemoteDescription or downlink attachment.
				p.signalingMu.Lock()
				remoteSet := p.remoteDescSet
				attached := p.downlinkAttached
				p.signalingMu.Unlock()
				if remoteSet || attached {
					t.Fatalf("expected no PC mutation on ErrTalkForbidden (remoteDescSet=%v downlinkAttached=%v)", remoteSet, attached)
				}
				if talkCallbacks.Load() != 0 {
					t.Fatalf("OnTalkActiveChange fired %d times, want 0", talkCallbacks.Load())
				}
			})
		}
	})

	t.Run("downlink-only offer succeeds and subsequent mic renegotiations fail with ErrTalkForbidden without corrupting peer", func(t *testing.T) {
		t.Parallel()
		var talkCallbacks atomic.Int32
		p, err := eng.NewPeer(PeerCallbacks{
			OnTalkActiveChange: func(bool) { talkCallbacks.Add(1) },
		})
		if err != nil {
			t.Fatalf("NewPeer: %v", err)
		}
		defer p.Close()

		offer0 := makeOffer(t, false, webrtc.RTPTransceiverDirectionUnknown)
		ans0, err := p.HandleOffer(offer0)
		if err != nil {
			t.Fatalf("downlink-only HandleOffer failed: %v", err)
		}
		assertAnswerCodecs(t, ans0, false)

		// Renegotiation adding Opus sendonly mic fails with ErrTalkForbidden.
		renegOpus := copySessionHeaders(t, offer0, makeOffer(t, true, webrtc.RTPTransceiverDirectionSendonly), 2)
		if _, err := p.HandleOffer(renegOpus); !errors.Is(err, ErrTalkForbidden) {
			t.Fatalf("renegotiation Opus mic err = %v, want ErrTalkForbidden", err)
		}

		// Renegotiation adding non-Opus sendonly mic also fails with ErrTalkForbidden (before codec check).
		renegPCMU := copySessionHeaders(t, offer0, makeOffer(t, false, webrtc.RTPTransceiverDirectionSendonly), 3)
		if _, err := p.HandleOffer(renegPCMU); !errors.Is(err, ErrTalkForbidden) {
			t.Fatalf("renegotiation non-Opus mic err = %v, want ErrTalkForbidden", err)
		}

		// Peer remains healthy for subsequent downlink-only renegotiation.
		renegDownlink := copySessionHeaders(t, offer0, offer0, 4)
		ans2, err := p.HandleOffer(renegDownlink)
		if err != nil {
			t.Fatalf("subsequent downlink-only renegotiation failed: %v", err)
		}
		assertAnswerCodecs(t, ans2, false)

		if talkCallbacks.Load() != 0 {
			t.Fatalf("OnTalkActiveChange fired %d times, want 0", talkCallbacks.Load())
		}
	})
}
