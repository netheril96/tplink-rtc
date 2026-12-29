package h265

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
)

// HEVC / RFC 7798 NAL unit type constants.
const (
	NALUTypePFrame     uint8 = 1
	NALUTypeIDR_W_RADL uint8 = 19
	NALUTypeIDR_N_LP   uint8 = 20
	NALUTypeCRA        uint8 = 21
	NALUTypeVPS        uint8 = 32
	NALUTypeSPS        uint8 = 33
	NALUTypePPS        uint8 = 34
	NALUTypePrefixSEI  uint8 = 39
	NALUTypeSuffixSEI  uint8 = 40
	NALUTypeAP         uint8 = 48
	NALUTypeFU         uint8 = 49
	NALUTypePACI       uint8 = 50
)

const (
	naluHeaderSize = 2
	fuHeaderSize   = 1
)

// NALUType returns the 6-bit HEVC NAL unit type from a raw NAL unit (without
// Annex-B start code or AVCC length prefix). It returns 0xFF if nalu is shorter
// than the 2-byte HEVC NAL unit header.
func NALUType(nalu []byte) uint8 {
	if len(nalu) < naluHeaderSize {
		return 0xFF
	}
	return (nalu[0] >> 1) & 0x3F
}

// IsVCL reports whether naluType is a Video Coding Layer (picture) NAL unit (0..31).
func IsVCL(naluType uint8) bool {
	return naluType < 32
}

// IsIRAP reports whether naluType is an IDR or CRA keyframe NAL unit (19, 20, or 21).
func IsIRAP(naluType uint8) bool {
	return naluType >= NALUTypeIDR_W_RADL && naluType <= NALUTypeCRA
}

// StripAnnexBStartCode strips a single leading 4-byte (00 00 00 01) or 3-byte
// (00 00 01) Annex-B start code prefix from b if present.
func StripAnnexBStartCode(b []byte) []byte {
	if len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 1 {
		return b[4:]
	}
	if len(b) >= 3 && b[0] == 0 && b[1] == 0 && b[2] == 1 {
		return b[3:]
	}
	return b
}

// ParameterSets holds raw HEVC VPS, SPS, and PPS NAL units without Annex-B start codes.
type ParameterSets struct {
	VPS []byte
	SPS []byte
	PPS []byte
}

// Valid reports whether all three parameter sets are present and carry their
// expected HEVC NAL unit types (VPS=32, SPS=33, PPS=34).
func (p ParameterSets) Valid() bool {
	return NALUType(p.VPS) == NALUTypeVPS &&
		NALUType(p.SPS) == NALUTypeSPS &&
		NALUType(p.PPS) == NALUTypePPS
}

// Clone returns a deep copy of the parameter sets.
func (p ParameterSets) Clone() ParameterSets {
	return ParameterSets{
		VPS: bytes.Clone(p.VPS),
		SPS: bytes.Clone(p.SPS),
		PPS: bytes.Clone(p.PPS),
	}
}

// Equal reports whether p and other contain byte-identical VPS, SPS, and PPS slices.
func (p ParameterSets) Equal(other ParameterSets) bool {
	return bytes.Equal(p.VPS, other.VPS) &&
		bytes.Equal(p.SPS, other.SPS) &&
		bytes.Equal(p.PPS, other.PPS)
}

// ParseSpropFmtp parses sprop-vps, sprop-sps, and sprop-pps parameters from an
// SDP a=fmtp line (with or without a leading payload type). Any non-standard
// leading Annex-B start codes (00 00 00 01 or 00 00 01) are stripped, and each
// decoded NALU is validated against its expected HEVC NALU type (32, 33, or 34).
//
// If none of the sprop-* parameters are present, ParseSpropFmtp returns an
// empty ParameterSets and a nil error.
func ParseSpropFmtp(fmtp string) (ParameterSets, error) {
	var ps ParameterSets
	if strings.TrimSpace(fmtp) == "" {
		return ps, nil
	}

	for part := range strings.SplitSeq(fmtp, ";") {
		part = strings.Trim(part, " \t\r\n")
		if part == "" {
			continue
		}

		key, val, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}

		key = strings.Trim(key, " \t")
		// Handle an optional leading RTP payload type in "96 sprop-vps=...".
		if idx := strings.LastIndexAny(key, " \t"); idx >= 0 {
			prefix := strings.TrimSpace(key[:idx])
			if isAllDigits(prefix) {
				key = key[idx+1:]
			}
		}
		val = strings.Trim(val, " \t")

		switch strings.ToLower(key) {
		case "sprop-vps":
			nalu, err := decodeSpropParam("sprop-vps", val, NALUTypeVPS)
			if err != nil {
				return ParameterSets{}, err
			}
			ps.VPS = nalu
		case "sprop-sps":
			nalu, err := decodeSpropParam("sprop-sps", val, NALUTypeSPS)
			if err != nil {
				return ParameterSets{}, err
			}
			ps.SPS = nalu
		case "sprop-pps":
			nalu, err := decodeSpropParam("sprop-pps", val, NALUTypePPS)
			if err != nil {
				return ParameterSets{}, err
			}
			ps.PPS = nalu
		}
	}

	return ps, nil
}

func decodeSpropParam(name, val string, wantType uint8) ([]byte, error) {
	if val == "" {
		return nil, fmt.Errorf("h265: %s has empty value", name)
	}

	// RFC 7798 §7.1 allows comma-separated base64 NALUs; validate every entry
	// and retain the first decoded NALU.
	var first []byte
	for item := range strings.SplitSeq(val, ",") {
		item = strings.Trim(item, " \t")
		if item == "" {
			return nil, fmt.Errorf("h265: %s contains empty base64 entry", name)
		}
		raw, err := base64.StdEncoding.DecodeString(item)
		if err != nil {
			return nil, fmt.Errorf("h265: %s invalid base64: %w", name, err)
		}
		nalu := StripAnnexBStartCode(raw)
		if len(nalu) < naluHeaderSize {
			return nil, fmt.Errorf("h265: %s decoded NALU too short (%d bytes)", name, len(nalu))
		}
		if gotType := NALUType(nalu); gotType != wantType {
			return nil, fmt.Errorf("h265: %s unexpected NALU type %d (want %d)", name, gotType, wantType)
		}
		if first == nil {
			// Clone so the returned slice does not retain stripped start-code bytes.
			first = bytes.Clone(nalu)
		}
	}

	return first, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
