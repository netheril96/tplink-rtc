package rtsp

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/netheril96/tplink-rtc/internal/h265"
)

const maxSDPSize = 64 << 10 // 64 KiB cap for SDP bodies

// SessionDescription holds the validated aggregate control URL and H.265 video
// + PCMU/16000 audio tracks extracted from a TP-Link camera's RTSP SDP response.
type SessionDescription struct {
	ControlURL string
	Video      VideoTrack
	Audio      AudioTrack
}

// VideoTrack describes the validated H265/90000 video track.
type VideoTrack struct {
	PayloadType   uint8
	ClockRate     int
	ControlURL    string
	ParameterSets h265.ParameterSets
}

// AudioTrack describes the validated PCMU/16000 mono audio track.
type AudioTrack struct {
	PayloadType uint8
	ClockRate   int
	Channels    int
	ControlURL  string
}

type rtpmapEntry struct {
	encoding  string
	clockRate int
	channels  int
}

type mediaKind int

const (
	mediaNone mediaKind = iota
	mediaVideo
	mediaAudio
	mediaIgnored
)

type mediaSection struct {
	kind    mediaKind
	pts     []uint8
	rtpmap  map[uint8]rtpmapEntry
	fmtp    map[uint8]string
	control string
}

// ParseSDP parses and strictly validates a TP-Link camera SDP body against
// baseURL (Content-Base or the DESCRIBE request URL).
//
// It cleanly ignores application metadata tracks (including TP-Link's
// non-standard "m=application/TP-LINK 0 RTP/AVP smart/1/90000"), honors
// explicit a=rtpmap lines ahead of static payload types (preserving
// "a=rtpmap:0 PCMU/16000"), strips Annex-B start codes from sprop-*, and fails
// fast if the SDP lacks exactly one H265/90000 video track and one PCMU/16000
// audio track or advertises any unsupported video/audio/unknown media codec.
func ParseSDP(rawSDP []byte, baseURL *url.URL) (*SessionDescription, error) {
	if baseURL == nil || baseURL.Host == "" || !strings.EqualFold(baseURL.Scheme, "rtsp") {
		return nil, errors.New("rtsp: invalid base URL for SDP parsing")
	}
	if len(rawSDP) == 0 {
		return nil, errors.New("rtsp: empty SDP body")
	}
	if len(rawSDP) > maxSDPSize {
		return nil, fmt.Errorf("rtsp: SDP body too large (%d bytes, max %d)", len(rawSDP), maxSDPSize)
	}

	var (
		sessionControl string
		cur            *mediaSection
		videoSec       *mediaSection
		audioSec       *mediaSection
	)

	text := string(rawSDP)
	for rawLine := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" {
			continue
		}
		if len(line) < 2 || line[1] != '=' {
			return nil, fmt.Errorf("rtsp: malformed SDP line %q", truncateForError(line, 64))
		}

		key := line[0]
		val := line[2:]

		switch key {
		case 'm':
			sec, err := parseMediaLine(val)
			if err != nil {
				return nil, err
			}
			switch sec.kind {
			case mediaVideo:
				if videoSec != nil {
					return nil, errors.New("rtsp: duplicate video track in SDP")
				}
				videoSec = sec
			case mediaAudio:
				if audioSec != nil {
					return nil, errors.New("rtsp: duplicate audio track in SDP")
				}
				audioSec = sec
			}
			cur = sec

		case 'a':
			if cur == nil {
				if attr, ok := cutAttrPrefix(val, "control:"); ok {
					sessionControl = strings.TrimSpace(attr)
				}
				continue
			}
			if cur.kind == mediaIgnored {
				continue
			}
			if attr, ok := cutAttrPrefix(val, "rtpmap:"); ok {
				pt, entry, err := parseRTPMap(attr)
				if err != nil {
					return nil, err
				}
				cur.rtpmap[pt] = entry
			} else if attr, ok := cutAttrPrefix(val, "fmtp:"); ok {
				pt, params, err := parseFmtpAttr(attr)
				if err != nil {
					return nil, err
				}
				cur.fmtp[pt] = params
			} else if attr, ok := cutAttrPrefix(val, "control:"); ok {
				cur.control = strings.TrimSpace(attr)
			}
		}
	}

	// Resolve optional session-level a=control: against baseURL.
	effectiveBase := sanitizeURL(baseURL)
	if sessionControl != "" && sessionControl != "*" {
		resolved, err := resolveControlURL(effectiveBase, sessionControl)
		if err != nil {
			return nil, fmt.Errorf("rtsp: invalid session control URL: %w", err)
		}
		u, err := url.Parse(resolved)
		if err != nil {
			return nil, fmt.Errorf("rtsp: invalid resolved session control URL: %w", err)
		}
		effectiveBase = u
	}

	videoTrack, err := validateVideoTrack(videoSec, effectiveBase)
	if err != nil {
		return nil, err
	}
	audioTrack, err := validateAudioTrack(audioSec, effectiveBase)
	if err != nil {
		return nil, err
	}

	return &SessionDescription{
		ControlURL: effectiveBase.String(),
		Video:      videoTrack,
		Audio:      audioTrack,
	}, nil
}

func parseMediaLine(val string) (*mediaSection, error) {
	fields := strings.Fields(val)
	if len(fields) < 4 {
		return nil, fmt.Errorf("rtsp: malformed SDP media line %q", truncateForError(val, 64))
	}

	mediaType := strings.ToLower(fields[0])
	switch {
	case mediaType == "application" || strings.HasPrefix(mediaType, "application/"):
		// Cleanly ignore metadata tracks such as TP-Link's "application/TP-LINK".
		return &mediaSection{kind: mediaIgnored}, nil
	case mediaType == "video":
		pts, err := parsePayloadTypes(fields[3:])
		if err != nil {
			return nil, fmt.Errorf("rtsp: video track: %w", err)
		}
		return &mediaSection{
			kind:   mediaVideo,
			pts:    pts,
			rtpmap: make(map[uint8]rtpmapEntry),
			fmtp:   make(map[uint8]string),
		}, nil
	case mediaType == "audio":
		pts, err := parsePayloadTypes(fields[3:])
		if err != nil {
			return nil, fmt.Errorf("rtsp: audio track: %w", err)
		}
		return &mediaSection{
			kind:   mediaAudio,
			pts:    pts,
			rtpmap: make(map[uint8]rtpmapEntry),
			fmtp:   make(map[uint8]string),
		}, nil
	default:
		return nil, fmt.Errorf("rtsp: unsupported media type %q in SDP", fields[0])
	}
}

func parsePayloadTypes(fields []string) ([]uint8, error) {
	pts := make([]uint8, 0, len(fields))
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 || n > 127 {
			return nil, fmt.Errorf("invalid RTP payload type %q", f)
		}
		pts = append(pts, uint8(n))
	}
	return pts, nil
}

func parseRTPMap(attr string) (uint8, rtpmapEntry, error) {
	fields := strings.Fields(attr)
	if len(fields) != 2 {
		return 0, rtpmapEntry{}, fmt.Errorf("rtsp: malformed a=rtpmap:%s", truncateForError(attr, 64))
	}
	ptNum, err := strconv.Atoi(fields[0])
	if err != nil || ptNum < 0 || ptNum > 127 {
		return 0, rtpmapEntry{}, fmt.Errorf("rtsp: invalid payload type in a=rtpmap:%s", truncateForError(attr, 64))
	}

	parts := strings.Split(fields[1], "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" {
		return 0, rtpmapEntry{}, fmt.Errorf("rtsp: malformed encoding in a=rtpmap:%s", truncateForError(attr, 64))
	}
	clockRate, err := strconv.Atoi(parts[1])
	if err != nil || clockRate <= 0 {
		return 0, rtpmapEntry{}, fmt.Errorf("rtsp: invalid clock rate in a=rtpmap:%s", truncateForError(attr, 64))
	}
	channels := 1
	if len(parts) == 3 {
		channels, err = strconv.Atoi(parts[2])
		if err != nil || channels <= 0 {
			return 0, rtpmapEntry{}, fmt.Errorf("rtsp: invalid channel count in a=rtpmap:%s", truncateForError(attr, 64))
		}
	}

	return uint8(ptNum), rtpmapEntry{
		encoding:  parts[0],
		clockRate: clockRate,
		channels:  channels,
	}, nil
}

func parseFmtpAttr(attr string) (uint8, string, error) {
	attr = strings.TrimSpace(attr)
	ptStr, params, ok := strings.Cut(attr, " ")
	if !ok {
		ptStr, params, ok = strings.Cut(attr, "\t")
	}
	if !ok {
		return 0, "", fmt.Errorf("rtsp: malformed a=fmtp:%s", truncateForError(attr, 64))
	}
	ptNum, err := strconv.Atoi(ptStr)
	if err != nil || ptNum < 0 || ptNum > 127 {
		return 0, "", fmt.Errorf("rtsp: invalid payload type in a=fmtp:%s", truncateForError(attr, 64))
	}
	return uint8(ptNum), strings.TrimSpace(params), nil
}

func validateVideoTrack(sec *mediaSection, baseURL *url.URL) (VideoTrack, error) {
	if sec == nil {
		return VideoTrack{}, errors.New("rtsp: SDP missing required H265/90000 video track")
	}
	if sec.control == "" {
		return VideoTrack{}, errors.New("rtsp: video track missing a=control attribute")
	}

	var matchedPT uint8
	var matched bool
	for _, pt := range sec.pts {
		entry, ok := sec.rtpmap[pt]
		if !ok {
			if staticEntry, okStatic := staticVideoRTPMap(pt); okStatic {
				return VideoTrack{}, fmt.Errorf("rtsp: unsupported video codec %s/%d (require H265/90000)", staticEntry.encoding, staticEntry.clockRate)
			}
			return VideoTrack{}, fmt.Errorf("rtsp: video payload type %d missing a=rtpmap (require H265/90000)", pt)
		}
		if !strings.EqualFold(entry.encoding, "H265") || entry.clockRate != 90000 {
			return VideoTrack{}, fmt.Errorf("rtsp: unsupported video codec %s/%d (require H265/90000)", entry.encoding, entry.clockRate)
		}
		if !matched {
			matchedPT = pt
			matched = true
		}
	}
	if !matched {
		return VideoTrack{}, errors.New("rtsp: video track does not advertise H265/90000")
	}

	var ps h265.ParameterSets
	if fmtp, ok := sec.fmtp[matchedPT]; ok {
		var err error
		ps, err = h265.ParseSpropFmtp(fmtp)
		if err != nil {
			return VideoTrack{}, fmt.Errorf("rtsp: video fmtp: %w", err)
		}
	}

	controlURL, err := resolveControlURL(baseURL, sec.control)
	if err != nil {
		return VideoTrack{}, fmt.Errorf("rtsp: video control URL: %w", err)
	}

	return VideoTrack{
		PayloadType:   matchedPT,
		ClockRate:     90000,
		ControlURL:    controlURL,
		ParameterSets: ps,
	}, nil
}

func validateAudioTrack(sec *mediaSection, baseURL *url.URL) (AudioTrack, error) {
	if sec == nil {
		return AudioTrack{}, errors.New("rtsp: SDP missing required PCMU/16000 audio track")
	}
	if sec.control == "" {
		return AudioTrack{}, errors.New("rtsp: audio track missing a=control attribute")
	}

	var matchedPT uint8
	var matched bool
	for _, pt := range sec.pts {
		// Always check explicit a=rtpmap BEFORE static RFC 3551 fallback so
		// TP-Link's "a=rtpmap:0 PCMU/16000" overrides static PT 0 (PCMU/8000).
		entry, ok := sec.rtpmap[pt]
		if !ok {
			entry, ok = staticAudioRTPMap(pt)
			if !ok {
				return AudioTrack{}, fmt.Errorf("rtsp: audio payload type %d missing a=rtpmap (require PCMU/16000)", pt)
			}
		}
		if !strings.EqualFold(entry.encoding, "PCMU") || entry.clockRate != 16000 || entry.channels != 1 {
			return AudioTrack{}, fmt.Errorf("rtsp: unsupported audio codec %s/%d/%d (require PCMU/16000/1)",
				entry.encoding, entry.clockRate, entry.channels)
		}
		if !matched {
			matchedPT = pt
			matched = true
		}
	}
	if !matched {
		return AudioTrack{}, errors.New("rtsp: audio track does not advertise PCMU/16000")
	}

	controlURL, err := resolveControlURL(baseURL, sec.control)
	if err != nil {
		return AudioTrack{}, fmt.Errorf("rtsp: audio control URL: %w", err)
	}

	return AudioTrack{
		PayloadType: matchedPT,
		ClockRate:   16000,
		Channels:    1,
		ControlURL:  controlURL,
	}, nil
}

func staticVideoRTPMap(pt uint8) (rtpmapEntry, bool) {
	switch pt {
	case 26:
		return rtpmapEntry{encoding: "JPEG", clockRate: 90000, channels: 1}, true
	default:
		return rtpmapEntry{}, false
	}
}

func staticAudioRTPMap(pt uint8) (rtpmapEntry, bool) {
	switch pt {
	case 0:
		return rtpmapEntry{encoding: "PCMU", clockRate: 8000, channels: 1}, true
	case 8:
		return rtpmapEntry{encoding: "PCMA", clockRate: 8000, channels: 1}, true
	default:
		return rtpmapEntry{}, false
	}
}

// resolveControlURL resolves an RTSP a=control attribute against baseURL
// following RTSP camera conventions (RFC 2326 §C.1.1): relative segments such as
// "track1" are appended beneath baseURL.Path (inserting '/' if needed) rather
// than replacing the final path segment. Credentials are always stripped.
func resolveControlURL(baseURL *url.URL, control string) (string, error) {
	if control == "" {
		return "", errors.New("empty control URL")
	}
	for i := range len(control) {
		b := control[i]
		if b <= 0x20 || b == 0x7f {
			return "", fmt.Errorf("control URL contains invalid character 0x%02X", b)
		}
	}

	base := sanitizeURL(baseURL)
	if control == "*" {
		return base.String(), nil
	}

	if strings.Contains(control, "://") {
		u, err := url.Parse(control)
		if err != nil {
			return "", err
		}
		if !strings.EqualFold(u.Scheme, "rtsp") || u.Host == "" {
			return "", fmt.Errorf("unsupported control URL scheme or host in %q", control)
		}
		return sanitizeURL(u).String(), nil
	}

	if strings.HasPrefix(control, "//") {
		return "", fmt.Errorf("scheme-relative control URL %q is not allowed", control)
	}

	ref, err := url.Parse(control)
	if err != nil {
		return "", err
	}
	if ref.Scheme != "" || ref.Host != "" {
		return "", fmt.Errorf("invalid relative control URL %q", control)
	}

	if strings.HasPrefix(control, "/") {
		b := *base
		b.RawQuery = ""
		b.Fragment = ""
		return b.ResolveReference(ref).String(), nil
	}

	b := *base
	b.RawQuery = ""
	b.Fragment = ""
	if !strings.HasSuffix(b.Path, "/") {
		b.Path += "/"
	}
	return b.ResolveReference(ref).String(), nil
}

func sanitizeURL(u *url.URL) *url.URL {
	clone := *u
	clone.User = nil
	return &clone
}

func cutAttrPrefix(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", false
	}
	return s[len(prefix):], true
}

func truncateForError(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
