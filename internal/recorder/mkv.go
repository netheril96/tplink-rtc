package recorder

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

const (
	mkvTrackVideo uint8 = 1
	mkvTrackAudio uint8 = 2

	mkvTrackTypeVideo uint64 = 1
	mkvTrackTypeAudio uint64 = 2

	mkvTimestampScale       uint64 = 1_000_000 // 1 ms
	mkvAudioSampleRateHz           = 16000.0
	mkvAudioChannels        uint64 = 1
	mkvAudioBitDepth        uint64 = 16
	mkvMaxClusterDurationMs int64  = 30_000
	mkvMinBlockRelMs        int64  = math.MinInt16 // -32768
	mkvMaxBlockRelMs        int64  = math.MaxInt16 // +32767
)

var (
	ebmlIDHeader             = []byte{0x1A, 0x45, 0xDF, 0xA3}
	ebmlIDEBMLVersion        = []byte{0x42, 0x86}
	ebmlIDEBMLReadVersion    = []byte{0x42, 0xF7}
	ebmlIDEBMLMaxIDLength    = []byte{0x42, 0xF2}
	ebmlIDEBMLMaxSizeLength  = []byte{0x42, 0xF3}
	ebmlIDDocType            = []byte{0x42, 0x82}
	ebmlIDDocTypeVersion     = []byte{0x42, 0x87}
	ebmlIDDocTypeReadVersion = []byte{0x42, 0x85}

	ebmlIDSegment        = []byte{0x18, 0x53, 0x80, 0x67}
	ebmlIDInfo           = []byte{0x15, 0x49, 0xA9, 0x66}
	ebmlIDTimestampScale = []byte{0x2A, 0xD7, 0xB1}
	ebmlIDMuxingApp      = []byte{0x4D, 0x80}
	ebmlIDWritingApp     = []byte{0x57, 0x41}

	ebmlIDTracks            = []byte{0x16, 0x54, 0xAE, 0x6B}
	ebmlIDTrackEntry        = []byte{0xAE}
	ebmlIDTrackNumber       = []byte{0xD7}
	ebmlIDTrackUID          = []byte{0x73, 0xC5}
	ebmlIDTrackType         = []byte{0x83}
	ebmlIDFlagLacing        = []byte{0x9C}
	ebmlIDCodecID           = []byte{0x86}
	ebmlIDCodecPrivate      = []byte{0x63, 0xA2}
	ebmlIDVideo             = []byte{0xE0}
	ebmlIDPixelWidth        = []byte{0xB0}
	ebmlIDPixelHeight       = []byte{0xBA}
	ebmlIDAudio             = []byte{0xE1}
	ebmlIDSamplingFrequency = []byte{0xB5}
	ebmlIDChannels          = []byte{0x9F}
	ebmlIDBitDepth          = []byte{0x62, 0x64}

	ebmlIDCluster          = []byte{0x1F, 0x43, 0xB6, 0x75}
	ebmlIDClusterTimestamp = []byte{0xE7}
	ebmlIDSimpleBlock      = []byte{0xA3}

	// RFC 8794 unknown-size 8-byte VINT (all data bits set to 1).
	ebmlUnknownSize = []byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
)

// MKVWriter writes a streaming, non-seeking Matroska (EBML) byte stream with
// unknown-size Segment and Cluster elements suitable for piping directly to
// FFmpeg stdin. It is single-owner and not safe for concurrent use.
type MKVWriter struct {
	w             io.Writer
	headerWritten bool
	withAudio     bool
	hasCluster    bool
	clusterTS     int64
	scratch       bytes.Buffer
}

// NewMKVWriter constructs a streaming Matroska writer targeting w.
func NewMKVWriter(w io.Writer) *MKVWriter {
	return &MKVWriter{w: w}
}

// WriteHeader emits the EBML header, unknown-size Segment, Info, and Tracks
// elements (Track 1: HEVC video with hvcC CodecPrivate; optional Track 2:
// 16 kHz mono 16-bit little-endian PCM audio).
func (m *MKVWriter) WriteHeader(hvcc []byte, width, height int, withAudio bool) error {
	if m.w == nil {
		return errors.New("recorder: mkv writer has nil underlying writer")
	}
	if m.headerWritten {
		return errors.New("recorder: mkv header already written")
	}
	if len(hvcc) == 0 {
		return errors.New("recorder: mkv header requires non-empty hvcC CodecPrivate")
	}
	if width <= 0 || height <= 0 {
		return fmt.Errorf("recorder: mkv invalid video dimensions %dx%d", width, height)
	}

	var ebmlBody bytes.Buffer
	writeEBMLUint(&ebmlBody, ebmlIDEBMLVersion, 1)
	writeEBMLUint(&ebmlBody, ebmlIDEBMLReadVersion, 1)
	writeEBMLUint(&ebmlBody, ebmlIDEBMLMaxIDLength, 4)
	writeEBMLUint(&ebmlBody, ebmlIDEBMLMaxSizeLength, 8)
	writeEBMLString(&ebmlBody, ebmlIDDocType, "matroska")
	writeEBMLUint(&ebmlBody, ebmlIDDocTypeVersion, 4)
	writeEBMLUint(&ebmlBody, ebmlIDDocTypeReadVersion, 2)

	var infoBody bytes.Buffer
	writeEBMLUint(&infoBody, ebmlIDTimestampScale, mkvTimestampScale)
	writeEBMLString(&infoBody, ebmlIDMuxingApp, "tplink-rtc")
	writeEBMLString(&infoBody, ebmlIDWritingApp, "tplink-rtc")

	var videoSettings bytes.Buffer
	writeEBMLUint(&videoSettings, ebmlIDPixelWidth, uint64(width))
	writeEBMLUint(&videoSettings, ebmlIDPixelHeight, uint64(height))

	var videoTrack bytes.Buffer
	writeEBMLUint(&videoTrack, ebmlIDTrackNumber, uint64(mkvTrackVideo))
	writeEBMLUint(&videoTrack, ebmlIDTrackUID, uint64(mkvTrackVideo))
	writeEBMLUint(&videoTrack, ebmlIDTrackType, mkvTrackTypeVideo)
	writeEBMLUint(&videoTrack, ebmlIDFlagLacing, 0)
	writeEBMLString(&videoTrack, ebmlIDCodecID, "V_MPEGH/ISO/HEVC")
	writeEBMLBinary(&videoTrack, ebmlIDCodecPrivate, hvcc)
	writeEBMLMaster(&videoTrack, ebmlIDVideo, videoSettings.Bytes())

	var tracksBody bytes.Buffer
	writeEBMLMaster(&tracksBody, ebmlIDTrackEntry, videoTrack.Bytes())

	if withAudio {
		var audioSettings bytes.Buffer
		writeEBMLFloat64(&audioSettings, ebmlIDSamplingFrequency, mkvAudioSampleRateHz)
		writeEBMLUint(&audioSettings, ebmlIDChannels, mkvAudioChannels)
		writeEBMLUint(&audioSettings, ebmlIDBitDepth, mkvAudioBitDepth)

		var audioTrack bytes.Buffer
		writeEBMLUint(&audioTrack, ebmlIDTrackNumber, uint64(mkvTrackAudio))
		writeEBMLUint(&audioTrack, ebmlIDTrackUID, uint64(mkvTrackAudio))
		writeEBMLUint(&audioTrack, ebmlIDTrackType, mkvTrackTypeAudio)
		writeEBMLUint(&audioTrack, ebmlIDFlagLacing, 0)
		writeEBMLString(&audioTrack, ebmlIDCodecID, "A_PCM/INT/LIT")
		writeEBMLMaster(&audioTrack, ebmlIDAudio, audioSettings.Bytes())

		writeEBMLMaster(&tracksBody, ebmlIDTrackEntry, audioTrack.Bytes())
	}

	m.scratch.Reset()
	writeEBMLMaster(&m.scratch, ebmlIDHeader, ebmlBody.Bytes())
	m.scratch.Write(ebmlIDSegment)
	m.scratch.Write(ebmlUnknownSize)
	writeEBMLMaster(&m.scratch, ebmlIDInfo, infoBody.Bytes())
	writeEBMLMaster(&m.scratch, ebmlIDTracks, tracksBody.Bytes())

	if _, err := m.w.Write(m.scratch.Bytes()); err != nil {
		return fmt.Errorf("recorder: write mkv header: %w", err)
	}
	m.headerWritten = true
	m.withAudio = withAudio
	return nil
}

// WriteVideo writes one hvcC-formatted HEVC sample to Track 1 at ptsMs.
func (m *MKVWriter) WriteVideo(ptsMs int64, hvccSample []byte, keyframe bool) error {
	if !m.headerWritten {
		return errors.New("recorder: mkv header not written")
	}
	if len(hvccSample) == 0 {
		return errors.New("recorder: empty video sample")
	}
	return m.writeSimpleBlock(mkvTrackVideo, ptsMs, hvccSample, keyframe, keyframe)
}

// WriteAudio writes one 16 kHz mono signed 16-bit little-endian PCM chunk to
// Track 2 at ptsMs.
func (m *MKVWriter) WriteAudio(ptsMs int64, pcmLE []byte) error {
	if !m.headerWritten {
		return errors.New("recorder: mkv header not written")
	}
	if !m.withAudio {
		return errors.New("recorder: mkv audio track not enabled")
	}
	if len(pcmLE) == 0 {
		return errors.New("recorder: empty audio sample")
	}
	if len(pcmLE)%2 != 0 {
		return fmt.Errorf("recorder: odd PCM byte length %d", len(pcmLE))
	}
	return m.writeSimpleBlock(mkvTrackAudio, ptsMs, pcmLE, false, true)
}

func (m *MKVWriter) writeSimpleBlock(trackNum uint8, ptsMs int64, payload []byte, isVideoKeyframe, blockKeyframe bool) error {
	if ptsMs < 0 {
		return fmt.Errorf("recorder: negative mkv timestamp %d ms", ptsMs)
	}

	m.scratch.Reset()

	openNewCluster := !m.hasCluster ||
		(isVideoKeyframe && ptsMs >= m.clusterTS) ||
		(ptsMs-m.clusterTS >= mkvMaxClusterDurationMs)

	nextClusterTS := m.clusterTS
	if openNewCluster {
		nextClusterTS = ptsMs
	}

	rel := ptsMs - nextClusterTS
	if rel < mkvMinBlockRelMs || rel > mkvMaxBlockRelMs {
		return fmt.Errorf("recorder: mkv block timestamp %d ms out of int16 range relative to cluster %d ms (delta=%d)", ptsMs, nextClusterTS, rel)
	}

	if openNewCluster {
		m.scratch.Write(ebmlIDCluster)
		m.scratch.Write(ebmlUnknownSize)
		writeEBMLUint(&m.scratch, ebmlIDClusterTimestamp, uint64(nextClusterTS))
	}

	// SimpleBlock: 1-byte track VINT + 2-byte big-endian int16 relTS + 1-byte flags + payload.
	blockLen := uint64(4 + len(payload))
	m.scratch.Write(ebmlIDSimpleBlock)
	writeEBMLDataSize(&m.scratch, blockLen)

	var hdr [4]byte
	hdr[0] = 0x80 | trackNum
	binary.BigEndian.PutUint16(hdr[1:3], uint16(int16(rel)))
	if blockKeyframe {
		hdr[3] = 0x80
	}
	m.scratch.Write(hdr[:])
	m.scratch.Write(payload)

	if _, err := m.w.Write(m.scratch.Bytes()); err != nil {
		return fmt.Errorf("recorder: write mkv block: %w", err)
	}
	if openNewCluster {
		m.hasCluster = true
		m.clusterTS = nextClusterTS
	}
	return nil
}

func writeEBMLMaster(buf *bytes.Buffer, id, body []byte) {
	buf.Write(id)
	writeEBMLDataSize(buf, uint64(len(body)))
	buf.Write(body)
}

func writeEBMLBinary(buf *bytes.Buffer, id, data []byte) {
	buf.Write(id)
	writeEBMLDataSize(buf, uint64(len(data)))
	buf.Write(data)
}

func writeEBMLString(buf *bytes.Buffer, id []byte, s string) {
	buf.Write(id)
	writeEBMLDataSize(buf, uint64(len(s)))
	buf.WriteString(s)
}

func writeEBMLUint(buf *bytes.Buffer, id []byte, v uint64) {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	start := 0
	for start < 7 && tmp[start] == 0 {
		start++
	}
	encoded := tmp[start:]
	buf.Write(id)
	writeEBMLDataSize(buf, uint64(len(encoded)))
	buf.Write(encoded)
}

func writeEBMLFloat64(buf *bytes.Buffer, id []byte, v float64) {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], math.Float64bits(v))
	buf.Write(id)
	writeEBMLDataSize(buf, 8)
	buf.Write(tmp[:])
}

// writeEBMLDataSize writes n as a minimal EBML VINT data size, reserving the
// all-ones value at every width for unknown size per RFC 8794 §6.
func writeEBMLDataSize(buf *bytes.Buffer, n uint64) {
	for width := uint(1); width <= 8; width++ {
		maxVal := (uint64(1) << (7 * width)) - 2
		if n <= maxVal {
			marker := uint64(1) << (7 * width)
			encoded := marker | n
			var tmp [8]byte
			binary.BigEndian.PutUint64(tmp[:], encoded)
			buf.Write(tmp[8-width:])
			return
		}
	}
	// Values >= 2^56 - 1 cannot occur for in-memory Go slices.
	buf.Write(ebmlUnknownSize)
}
