package rtc

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

const (
	maxPendingICECandidates = 128
	rtcpDrainBufSize        = 1500
	remoteRTPReadBufSize    = 4096
)

var (
	// ErrPeerClosed indicates the Peer has already been closed.
	ErrPeerClosed = errors.New("rtc: peer is closed")
	// ErrUnsupportedCodec indicates an SDP offer or incoming track does not match required codecs.
	ErrUnsupportedCodec = errors.New("rtc: unsupported codec")
	// ErrInvalidOffer indicates an SDP offer is malformed or missing required media sections.
	ErrInvalidOffer = errors.New("rtc: invalid sdp offer")
	// ErrTalkForbidden indicates an SDP offer attempted to negotiate uplink talk when AllowTalk is false.
	ErrTalkForbidden = errors.New("rtc: talk not allowed")
	// ErrTooManyPendingCandidates indicates too many ICE candidates arrived before the initial offer.
	ErrTooManyPendingCandidates = errors.New("rtc: too many pending ICE candidates")
)

// PeerCallbacks receives asynchronous lifecycle and media events from a Peer.
// All callbacks are optional (nil callbacks are ignored).
//
// OnTalkActiveChange notifications are strictly serialized and guaranteed never
// to be invoked after Close() returns. Callers may safely invoke SetTalkSink
// from inside OnTalkActiveChange, but must not call Close() or StopTalk()
// synchronously from inside OnTalkActiveChange.
type PeerCallbacks struct {
	AllowTalk          bool
	OnICECandidate     func(cand webrtc.ICECandidateInit)
	OnConnectionState  func(state webrtc.PeerConnectionState)
	OnTalkActiveChange func(active bool)
	OnTalkOpus         func(payload []byte)
	OnTalkError        func(err error)
}

// Peer wraps a Pion WebRTC v4 PeerConnection configured for 3-transceiver
// operation: H265/90000 downlink video, PCMU/8000 downlink audio, and an
// optional renegotiable opus/48000/2 uplink microphone track.
type Peer struct {
	pc        *webrtc.PeerConnection
	callbacks PeerCallbacks

	videoTrack *webrtc.TrackLocalStaticRTP
	audioTrack *webrtc.TrackLocalStaticRTP

	// Lock ordering hierarchy (strictly acyclic):
	//   signalingMu -> talkNotifyMu -> talkMu
	//   wgMu is an independent leaf lock.
	signalingMu       sync.Mutex
	downlinkAttached  bool
	negotiated        bool
	remoteDescSet     bool
	videoMid          string
	audioMid          string
	pendingCandidates []webrtc.ICECandidateInit

	talkNotifyMu sync.Mutex

	talkMu     sync.RWMutex
	talkActive bool
	talkClosed bool
	talkSink   func([]byte)

	wgMu      sync.Mutex
	closing   bool
	wg        sync.WaitGroup
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// NewPeer constructs a new Peer bound to the Engine's shared WebRTC API and
// ICE server configuration.
func (e *Engine) NewPeer(callbacks PeerCallbacks) (*Peer, error) {
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}

	pc, err := e.api.NewPeerConnection(webrtc.Configuration{
		ICEServers: e.ICEServers(),
	})
	if err != nil {
		return nil, fmt.Errorf("rtc: new peer connection: %w", err)
	}

	videoTrack, err := webrtc.NewTrackLocalStaticRTP(
		h265Codec.RTPCodecCapability,
		"video",
		"tplink-rtc",
	)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("rtc: create video track: %w", err)
	}

	audioTrack, err := webrtc.NewTrackLocalStaticRTP(
		pcmuCodec.RTPCodecCapability,
		"audio",
		"tplink-rtc",
	)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("rtc: create audio track: %w", err)
	}

	var talkSink func([]byte)
	if callbacks.AllowTalk {
		talkSink = callbacks.OnTalkOpus
	}

	p := &Peer{
		pc:         pc,
		callbacks:  callbacks,
		videoTrack: videoTrack,
		audioTrack: audioTrack,
		talkSink:   talkSink,
	}

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || p.closed.Load() {
			return
		}
		if p.callbacks.OnICECandidate != nil {
			p.callbacks.OnICECandidate(c.ToJSON())
		}
	})

	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if p.callbacks.OnConnectionState != nil {
			p.callbacks.OnConnectionState(state)
		}
	})

	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if !p.callbacks.AllowTalk {
			return
		}
		p.spawn(func() {
			p.readRemoteTrack(remote)
		})
	})

	return p, nil
}

// HandleOffer validates the incoming SDP offer against our strict 3-transceiver
// codec contract, attaches or updates transceivers preserving the browser's
// negotiated dynamic payload types and fmtp lines, flushes any buffered remote
// ICE candidates, and returns the SDP answer.
func (p *Peer) HandleOffer(offerSDP string) (string, error) {
	p.signalingMu.Lock()

	if p.closed.Load() {
		p.signalingMu.Unlock()
		return "", ErrPeerClosed
	}

	var parsed sdp.SessionDescription
	if err := parsed.UnmarshalString(offerSDP); err != nil {
		p.signalingMu.Unlock()
		return "", fmt.Errorf("%w: parse sdp: %v", ErrInvalidOffer, err)
	}

	plan, err := inspectOffer(&parsed, p.negotiated, p.videoMid, p.audioMid, p.callbacks.AllowTalk)
	if err != nil {
		p.signalingMu.Unlock()
		return "", err
	}

	if !p.downlinkAttached {
		vt, err := p.pc.AddTransceiverFromTrack(p.videoTrack, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		})
		if err != nil {
			p.signalingMu.Unlock()
			return "", fmt.Errorf("rtc: add video transceiver: %w", err)
		}
		if err := vt.SetMid(plan.videoMid); err != nil {
			p.signalingMu.Unlock()
			return "", fmt.Errorf("rtc: bind video mid %q: %w", plan.videoMid, err)
		}

		at, err := p.pc.AddTransceiverFromTrack(p.audioTrack, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		})
		if err != nil {
			p.signalingMu.Unlock()
			return "", fmt.Errorf("rtc: add audio transceiver: %w", err)
		}
		if err := at.SetMid(plan.audioMid); err != nil {
			p.signalingMu.Unlock()
			return "", fmt.Errorf("rtc: bind audio mid %q: %w", plan.audioMid, err)
		}

		p.downlinkAttached = true
		p.spawn(func() { drainSenderRTCP(vt.Sender()) })
		p.spawn(func() { drainSenderRTCP(at.Sender()) })
	}

	// Let Pion auto-create bound recvonly transceivers for any new active
	// sendonly/sendrecv mic m-lines during SetRemoteDescription (avoiding
	// orphaned pre-created transceivers on SetRemoteDescription errors).
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  offerSDP,
	}); err != nil {
		p.signalingMu.Unlock()
		return "", fmt.Errorf("rtc: set remote description: %w", err)
	}

	// Enforce per-transceiver codec preferences AFTER SetRemoteDescription using
	// Pion's negotiated codec list so the browser's exact dynamic payload types
	// and fmtp parameters (e.g. Chrome/Safari H.265 profile-id/level-id/tx-mode
	// and dynamic Opus PT) are preserved verbatim in the SDP answer.
	activeMicSet := make(map[string]struct{}, len(plan.activeMicMids))
	for _, mid := range plan.activeMicMids {
		activeMicSet[mid] = struct{}{}
	}
	for _, t := range p.pc.GetTransceivers() {
		mid := t.Mid()
		switch {
		case mid == plan.videoMid:
			if plan.videoActive {
				if err := restrictTransceiverCodec(t, webrtc.MimeTypeH265); err != nil {
					p.signalingMu.Unlock()
					return "", fmt.Errorf("rtc: restrict video transceiver to H265: %w", err)
				}
			}
		case mid == plan.audioMid:
			if plan.audioActive {
				if err := restrictTransceiverCodec(t, webrtc.MimeTypePCMU); err != nil {
					p.signalingMu.Unlock()
					return "", fmt.Errorf("rtc: restrict downlink audio transceiver to PCMU: %w", err)
				}
			}
		default:
			if _, isActiveMic := activeMicSet[mid]; isActiveMic {
				if err := restrictTransceiverCodec(t, webrtc.MimeTypeOpus); err != nil {
					p.signalingMu.Unlock()
					return "", fmt.Errorf("rtc: restrict mic transceiver to Opus: %w", err)
				}
			}
		}
	}

	p.remoteDescSet = true
	if !p.negotiated {
		p.videoMid = plan.videoMid
		p.audioMid = plan.audioMid
		p.negotiated = true
	}

	if len(p.pendingCandidates) > 0 {
		pending := p.pendingCandidates
		p.pendingCandidates = nil
		for _, cand := range pending {
			if err := p.pc.AddICECandidate(cand); err != nil {
				p.signalingMu.Unlock()
				return "", fmt.Errorf("rtc: add buffered ice candidate: %w", err)
			}
		}
	}

	answer, err := p.pc.CreateAnswer(nil)
	if err != nil {
		p.signalingMu.Unlock()
		return "", fmt.Errorf("rtc: create answer: %w", err)
	}
	if err := p.pc.SetLocalDescription(answer); err != nil {
		p.signalingMu.Unlock()
		return "", fmt.Errorf("rtc: set local description: %w", err)
	}

	offerTalkActive := len(plan.activeMicMids) > 0

	// Lock hand-over-hand (signalingMu -> talkNotifyMu -> unlock signalingMu)
	// guarantees OnTalkActiveChange delivery preserves exact signaling order,
	// never races with StopTalk(), and never fires after Close() returns.
	p.talkNotifyMu.Lock()
	p.signalingMu.Unlock()
	defer p.talkNotifyMu.Unlock()

	p.talkMu.Lock()
	if p.talkClosed || p.closed.Load() {
		p.talkMu.Unlock()
		return "", ErrPeerClosed
	}
	talkChanged := p.talkActive != offerTalkActive
	p.talkActive = offerTalkActive
	p.talkMu.Unlock()

	if talkChanged && p.callbacks.OnTalkActiveChange != nil {
		p.callbacks.OnTalkActiveChange(offerTalkActive)
	}

	return answer.SDP, nil
}

// restrictTransceiverCodec resets transceiver codec preferences so Pion exposes
// the full remote-negotiated codec set (carrying the offer's exact dynamic
// PayloadType and SDPFmtpLine), filters to mimeType, and reapplies the filtered
// list.
func restrictTransceiverCodec(t *webrtc.RTPTransceiver, mimeType string) error {
	if err := t.SetCodecPreferences(nil); err != nil {
		return err
	}

	var negotiated []webrtc.RTPCodecParameters
	if sender := t.Sender(); sender != nil {
		negotiated = sender.GetParameters().Codecs
	} else if receiver := t.Receiver(); receiver != nil {
		negotiated = receiver.GetParameters().Codecs
	}

	filtered := make([]webrtc.RTPCodecParameters, 0, len(negotiated))
	for _, c := range negotiated {
		if strings.EqualFold(c.MimeType, mimeType) {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return fmt.Errorf("%w: negotiated transceiver lacks %s", ErrUnsupportedCodec, mimeType)
	}
	return t.SetCodecPreferences(filtered)
}

// AddICECandidate adds a trickle ICE candidate, buffering it safely if it
// arrives before the initial HandleOffer call completes SetRemoteDescription.
func (p *Peer) AddICECandidate(cand webrtc.ICECandidateInit) error {
	p.signalingMu.Lock()
	defer p.signalingMu.Unlock()

	if p.closed.Load() {
		return ErrPeerClosed
	}
	if !p.remoteDescSet {
		if len(p.pendingCandidates) >= maxPendingICECandidates {
			return ErrTooManyPendingCandidates
		}
		p.pendingCandidates = append(p.pendingCandidates, cand)
		return nil
	}
	if err := p.pc.AddICECandidate(cand); err != nil {
		return fmt.Errorf("rtc: add ice candidate: %w", err)
	}
	return nil
}

// WriteVideoRTP writes a packetized H.265 RTP packet to this viewer's video
// track.
func (p *Peer) WriteVideoRTP(pkt *rtp.Packet) error {
	if pkt == nil {
		return errors.New("rtc: nil video RTP packet")
	}
	if p.closed.Load() {
		return ErrPeerClosed
	}
	return p.videoTrack.WriteRTP(pkt)
}

// WriteAudioRTP writes a packetized PCMU/8000 RTP packet to this viewer's
// downlink audio track.
func (p *Peer) WriteAudioRTP(pkt *rtp.Packet) error {
	if pkt == nil {
		return errors.New("rtc: nil audio RTP packet")
	}
	if p.closed.Load() {
		return ErrPeerClosed
	}
	return p.audioTrack.WriteRTP(pkt)
}

// SetTalkSink replaces the callback receiving uplink Opus RTP payloads while
// talk is active. Passing nil drops incoming Opus payloads without stopping the
// long-lived TrackRemote reader.
func (p *Peer) SetTalkSink(sink func([]byte)) {
	if !p.callbacks.AllowTalk {
		return
	}
	p.talkMu.Lock()
	if !p.talkClosed {
		p.talkSink = sink
	}
	p.talkMu.Unlock()
}

// StopTalk immediately marks talk inactive and drops subsequent uplink Opus
// payloads without waiting for SDP renegotiation. If talk transitioned from
// active to inactive, OnTalkActiveChange(false) is invoked once in serialized
// order. Future Talk ON renegotiations remain fully supported.
func (p *Peer) StopTalk() {
	p.talkNotifyMu.Lock()
	defer p.talkNotifyMu.Unlock()

	p.talkMu.Lock()
	if p.talkClosed || p.closed.Load() {
		p.talkMu.Unlock()
		return
	}
	wasActive := p.talkActive
	p.talkActive = false
	p.talkMu.Unlock()

	if wasActive && p.callbacks.OnTalkActiveChange != nil {
		p.callbacks.OnTalkActiveChange(false)
	}
}

// Close terminates the underlying PeerConnection, waits for all RTCP drain and
// OnTrack reader goroutines to exit, and ensures no OnTalkActiveChange callback
// can run after Close returns. It is idempotent and concurrency-safe.
func (p *Peer) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(true)

		p.talkMu.Lock()
		p.talkClosed = true
		p.talkActive = false
		p.talkSink = nil
		p.talkMu.Unlock()

		p.wgMu.Lock()
		p.closing = true
		p.wgMu.Unlock()

		p.closeErr = p.pc.Close()
		p.wg.Wait()

		// Barrier: wait for any in-flight OnTalkActiveChange callback that began
		// before talkClosed=true to complete before Close() returns.
		p.talkNotifyMu.Lock()
		p.talkNotifyMu.Unlock()
	})
	return p.closeErr
}

func (p *Peer) spawn(fn func()) bool {
	p.wgMu.Lock()
	if p.closing {
		p.wgMu.Unlock()
		return false
	}
	p.wg.Add(1)
	p.wgMu.Unlock()

	go func() {
		defer p.wg.Done()
		fn()
	}()
	return true
}

func (p *Peer) readRemoteTrack(remote *webrtc.TrackRemote) {
	codec := remote.Codec()
	if !strings.EqualFold(codec.MimeType, webrtc.MimeTypeOpus) {
		if !p.closed.Load() && p.callbacks.OnTalkError != nil {
			p.callbacks.OnTalkError(fmt.Errorf("%w: incoming talk track %q, expected %s",
				ErrUnsupportedCodec, codec.MimeType, webrtc.MimeTypeOpus))
		}
		return
	}

	buf := make([]byte, remoteRTPReadBufSize)
	var pkt rtp.Packet
	for {
		n, _, err := remote.Read(buf)
		if err != nil {
			return
		}
		if err := pkt.Unmarshal(buf[:n]); err != nil {
			continue
		}
		if len(pkt.Payload) == 0 {
			continue
		}

		p.talkMu.RLock()
		active := p.talkActive
		sink := p.talkSink
		p.talkMu.RUnlock()

		if active && sink != nil {
			payload := make([]byte, len(pkt.Payload))
			copy(payload, pkt.Payload)
			sink(payload)
		}
	}
}

func drainSenderRTCP(sender *webrtc.RTPSender) {
	if sender == nil {
		return
	}
	buf := make([]byte, rtcpDrainBufSize)
	for {
		if _, _, err := sender.Read(buf); err != nil {
			return
		}
	}
}

type offerPlan struct {
	videoMid      string
	videoActive   bool
	audioMid      string
	audioActive   bool
	activeMicMids []string
}

func inspectOffer(sd *sdp.SessionDescription, negotiated bool, knownVideoMid, knownAudioMid string, allowTalk bool) (offerPlan, error) {
	var (
		plan       offerPlan
		foundVideo bool
		foundAudio bool
	)

	for _, md := range sd.MediaDescriptions {
		mid, ok := md.Attribute("mid")
		if !ok || mid == "" {
			return offerPlan{}, fmt.Errorf("%w: media section %q missing mid attribute", ErrInvalidOffer, md.MediaName.Media)
		}
		dir := mediaDirection(md, sd)
		_, isBundleOnly := md.Attribute("bundle-only")
		if md.MediaName.Port.Value == 0 && !isBundleOnly {
			dir = webrtc.RTPTransceiverDirectionInactive
		}

		switch md.MediaName.Media {
		case "video":
			isTarget := (!negotiated && !foundVideo) || (negotiated && mid == knownVideoMid)
			if !isTarget {
				continue
			}
			if !negotiated && dir != webrtc.RTPTransceiverDirectionRecvonly && dir != webrtc.RTPTransceiverDirectionSendrecv {
				return offerPlan{}, fmt.Errorf("%w: video section must accept downlink video (got %s)", ErrInvalidOffer, dir)
			}
			if dir != webrtc.RTPTransceiverDirectionInactive && !mediaOffersCodec(md, "H265", 90000) {
				return offerPlan{}, fmt.Errorf("%w: video offer does not advertise H265/90000", ErrUnsupportedCodec)
			}
			plan.videoMid = mid
			plan.videoActive = dir != webrtc.RTPTransceiverDirectionInactive
			foundVideo = true

		case "audio":
			if negotiated {
				if mid == knownAudioMid {
					if dir != webrtc.RTPTransceiverDirectionInactive && !mediaOffersCodec(md, "PCMU", 8000) {
						return offerPlan{}, fmt.Errorf("%w: downlink audio offer does not advertise PCMU/8000", ErrUnsupportedCodec)
					}
					plan.audioMid = mid
					plan.audioActive = dir != webrtc.RTPTransceiverDirectionInactive
					foundAudio = true
					continue
				}
				if dir == webrtc.RTPTransceiverDirectionSendonly || dir == webrtc.RTPTransceiverDirectionSendrecv {
					if !allowTalk {
						return offerPlan{}, ErrTalkForbidden
					}
					if !mediaOffersCodec(md, "opus", 48000) {
						return offerPlan{}, fmt.Errorf("%w: microphone offer does not advertise opus/48000", ErrUnsupportedCodec)
					}
					plan.activeMicMids = append(plan.activeMicMids, mid)
				}
				continue
			}

			// Initial offer: first recvonly audio section is downlink PCMU;
			// any sendonly/sendrecv audio section is uplink mic Opus.
			if !foundAudio && dir == webrtc.RTPTransceiverDirectionRecvonly {
				if !mediaOffersCodec(md, "PCMU", 8000) {
					return offerPlan{}, fmt.Errorf("%w: downlink audio offer does not advertise PCMU/8000", ErrUnsupportedCodec)
				}
				plan.audioMid = mid
				plan.audioActive = true
				foundAudio = true
				continue
			}
			if dir == webrtc.RTPTransceiverDirectionSendonly || dir == webrtc.RTPTransceiverDirectionSendrecv {
				if !allowTalk {
					return offerPlan{}, ErrTalkForbidden
				}
				if !mediaOffersCodec(md, "opus", 48000) {
					return offerPlan{}, fmt.Errorf("%w: microphone offer does not advertise opus/48000", ErrUnsupportedCodec)
				}
				plan.activeMicMids = append(plan.activeMicMids, mid)
			}
		}
	}

	if !foundVideo {
		return offerPlan{}, fmt.Errorf("%w: offer missing video section", ErrInvalidOffer)
	}
	if !foundAudio {
		return offerPlan{}, fmt.Errorf("%w: offer missing downlink audio section", ErrInvalidOffer)
	}

	return plan, nil
}

func mediaDirection(md *sdp.MediaDescription, sd *sdp.SessionDescription) webrtc.RTPTransceiverDirection {
	for _, attr := range md.Attributes {
		if dir, ok := parseDirectionAttr(attr.Key); ok {
			return dir
		}
	}
	for _, attr := range sd.Attributes {
		if dir, ok := parseDirectionAttr(attr.Key); ok {
			return dir
		}
	}
	return webrtc.RTPTransceiverDirectionSendrecv
}

func parseDirectionAttr(key string) (webrtc.RTPTransceiverDirection, bool) {
	switch key {
	case sdp.AttrKeySendRecv:
		return webrtc.RTPTransceiverDirectionSendrecv, true
	case sdp.AttrKeySendOnly:
		return webrtc.RTPTransceiverDirectionSendonly, true
	case sdp.AttrKeyRecvOnly:
		return webrtc.RTPTransceiverDirectionRecvonly, true
	case sdp.AttrKeyInactive:
		return webrtc.RTPTransceiverDirectionInactive, true
	default:
		return webrtc.RTPTransceiverDirectionUnknown, false
	}
}

func mediaOffersCodec(md *sdp.MediaDescription, wantCodec string, wantClock int) bool {
	formats := make(map[string]struct{}, len(md.MediaName.Formats))
	for _, f := range md.MediaName.Formats {
		formats[f] = struct{}{}
	}

	ptMapped := make(map[string]bool)
	for _, attr := range md.Attributes {
		if attr.Key != "rtpmap" {
			continue
		}
		fields := strings.Fields(attr.Value)
		if len(fields) < 2 {
			continue
		}
		pt := fields[0]
		ptMapped[pt] = true
		if _, listed := formats[pt]; !listed {
			continue
		}
		parts := strings.Split(fields[1], "/")
		if len(parts) < 2 {
			continue
		}
		rate, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		if strings.EqualFold(parts[0], wantCodec) && rate == wantClock {
			return true
		}
	}

	// RFC 3551 static PT 0 fallback for PCMU/8000 when no explicit a=rtpmap:0
	// overrides it.
	if strings.EqualFold(wantCodec, "PCMU") && wantClock == 8000 {
		if _, listed := formats["0"]; listed && !ptMapped["0"] {
			return true
		}
	}

	return false
}
