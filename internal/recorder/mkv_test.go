package recorder

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
)

type ebmlElement struct {
	id          []byte
	unknownSize bool
	data        []byte
}

func readEBMLVINTID(b []byte) (id []byte, rest []byte, err error) {
	if len(b) == 0 {
		return nil, nil, io.EOF
	}
	first := b[0]
	width := 0
	for mask := byte(0x80); mask != 0; mask >>= 1 {
		width++
		if first&mask != 0 {
			break
		}
	}
	if width == 0 || width > 4 || len(b) < width {
		return nil, nil, errors.New("invalid EBML ID")
	}
	return b[:width], b[width:], nil
}

func readEBMLVINTSize(b []byte) (size uint64, unknown bool, rest []byte, err error) {
	if len(b) == 0 {
		return 0, false, nil, io.EOF
	}
	first := b[0]
	width := 0
	var mask byte
	for mask = 0x80; mask != 0; mask >>= 1 {
		width++
		if first&mask != 0 {
			break
		}
	}
	if width == 0 || width > 8 || len(b) < width {
		return 0, false, nil, errors.New("invalid EBML size")
	}
	val := uint64(first &^ mask)
	for i := 1; i < width; i++ {
		val = (val << 8) | uint64(b[i])
	}
	allOnes := (uint64(1) << (7 * uint(width))) - 1
	if val == allOnes {
		return 0, true, b[width:], nil
	}
	return val, false, b[width:], nil
}

func parseEBMLElements(b []byte) ([]ebmlElement, error) {
	var elems []ebmlElement
	for len(b) > 0 {
		id, rest, err := readEBMLVINTID(b)
		if err != nil {
			return nil, err
		}
		sz, unknown, rest, err := readEBMLVINTSize(rest)
		if err != nil {
			return nil, err
		}
		if unknown {
			elems = append(elems, ebmlElement{id: id, unknownSize: true, data: rest})
			return elems, nil
		}
		if uint64(len(rest)) < sz {
			return nil, errors.New("truncated EBML element")
		}
		elems = append(elems, ebmlElement{id: id, data: rest[:sz]})
		b = rest[sz:]
	}
	return elems, nil
}

func decodeEBMLUint(b []byte) uint64 {
	var v uint64
	for _, x := range b {
		v = (v << 8) | uint64(x)
	}
	return v
}

func findElem(t *testing.T, elems []ebmlElement, id []byte) ebmlElement {
	t.Helper()
	for _, e := range elems {
		if bytes.Equal(e.id, id) {
			return e
		}
	}
	t.Fatalf("EBML element %x not found", id)
	return ebmlElement{}
}

func TestMKVWriterHeaderWithAndWithoutAudio(t *testing.T) {
	t.Parallel()

	ps := tpLinkParameterSets(t)
	hvcc, sps, err := BuildHVCC(ps)
	if err != nil {
		t.Fatalf("BuildHVCC: %v", err)
	}

	for _, withAudio := range []bool{false, true} {
		name := "video_only"
		if withAudio {
			name = "video_and_audio"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			w := NewMKVWriter(&buf)
			if err := w.WriteHeader(hvcc, sps.Width, sps.Height, withAudio); err != nil {
				t.Fatalf("WriteHeader: %v", err)
			}

			top, err := parseEBMLElements(buf.Bytes())
			if err != nil {
				t.Fatalf("parse top-level EBML: %v", err)
			}
			if len(top) != 2 {
				t.Fatalf("top-level element count = %d, want 2 (EBML, Segment)", len(top))
			}

			// Verify EBML header.
			if !bytes.Equal(top[0].id, ebmlIDHeader) {
				t.Fatalf("top[0].id = %x, want EBML header", top[0].id)
			}
			hdrElems, err := parseEBMLElements(top[0].data)
			if err != nil {
				t.Fatalf("parse EBML header: %v", err)
			}
			if got := string(findElem(t, hdrElems, ebmlIDDocType).data); got != "matroska" {
				t.Fatalf("DocType = %q, want matroska", got)
			}
			if got := decodeEBMLUint(findElem(t, hdrElems, ebmlIDDocTypeVersion).data); got != 4 {
				t.Fatalf("DocTypeVersion = %d, want 4", got)
			}
			if got := decodeEBMLUint(findElem(t, hdrElems, ebmlIDDocTypeReadVersion).data); got != 2 {
				t.Fatalf("DocTypeReadVersion = %d, want 2", got)
			}

			// Verify unknown-size Segment.
			if !bytes.Equal(top[1].id, ebmlIDSegment) || !top[1].unknownSize {
				t.Fatalf("top[1] = (id=%x unknown=%v), want unknown-size Segment", top[1].id, top[1].unknownSize)
			}
			segElems, err := parseEBMLElements(top[1].data)
			if err != nil {
				t.Fatalf("parse Segment children: %v", err)
			}

			// Verify Info.
			infoElems, err := parseEBMLElements(findElem(t, segElems, ebmlIDInfo).data)
			if err != nil {
				t.Fatalf("parse Info: %v", err)
			}
			if got := decodeEBMLUint(findElem(t, infoElems, ebmlIDTimestampScale).data); got != 1_000_000 {
				t.Fatalf("TimestampScale = %d, want 1000000", got)
			}

			// Verify Tracks.
			tracksElems, err := parseEBMLElements(findElem(t, segElems, ebmlIDTracks).data)
			if err != nil {
				t.Fatalf("parse Tracks: %v", err)
			}
			wantTracks := 1
			if withAudio {
				wantTracks = 2
			}
			if len(tracksElems) != wantTracks {
				t.Fatalf("track count = %d, want %d", len(tracksElems), wantTracks)
			}

			// Track 1: Video.
			vElems, err := parseEBMLElements(tracksElems[0].data)
			if err != nil {
				t.Fatalf("parse video TrackEntry: %v", err)
			}
			if got := decodeEBMLUint(findElem(t, vElems, ebmlIDTrackNumber).data); got != 1 {
				t.Fatalf("video TrackNumber = %d, want 1", got)
			}
			if got := decodeEBMLUint(findElem(t, vElems, ebmlIDTrackUID).data); got != 1 {
				t.Fatalf("video TrackUID = %d, want 1", got)
			}
			if got := decodeEBMLUint(findElem(t, vElems, ebmlIDTrackType).data); got != 1 {
				t.Fatalf("video TrackType = %d, want 1", got)
			}
			if got := string(findElem(t, vElems, ebmlIDCodecID).data); got != "V_MPEGH/ISO/HEVC" {
				t.Fatalf("video CodecID = %q, want V_MPEGH/ISO/HEVC", got)
			}
			if got := findElem(t, vElems, ebmlIDCodecPrivate).data; !bytes.Equal(got, hvcc) {
				t.Fatalf("CodecPrivate mismatch")
			}
			vSettings, err := parseEBMLElements(findElem(t, vElems, ebmlIDVideo).data)
			if err != nil {
				t.Fatalf("parse Video settings: %v", err)
			}
			if got := decodeEBMLUint(findElem(t, vSettings, ebmlIDPixelWidth).data); got != 2880 {
				t.Fatalf("PixelWidth = %d, want 2880", got)
			}
			if got := decodeEBMLUint(findElem(t, vSettings, ebmlIDPixelHeight).data); got != 1620 {
				t.Fatalf("PixelHeight = %d, want 1620", got)
			}

			// Track 2: Audio (if enabled).
			if withAudio {
				aElems, err := parseEBMLElements(tracksElems[1].data)
				if err != nil {
					t.Fatalf("parse audio TrackEntry: %v", err)
				}
				if got := decodeEBMLUint(findElem(t, aElems, ebmlIDTrackNumber).data); got != 2 {
					t.Fatalf("audio TrackNumber = %d, want 2", got)
				}
				if got := decodeEBMLUint(findElem(t, aElems, ebmlIDTrackUID).data); got != 2 {
					t.Fatalf("audio TrackUID = %d, want 2", got)
				}
				if got := decodeEBMLUint(findElem(t, aElems, ebmlIDTrackType).data); got != 2 {
					t.Fatalf("audio TrackType = %d, want 2", got)
				}
				if got := string(findElem(t, aElems, ebmlIDCodecID).data); got != "A_PCM/INT/LIT" {
					t.Fatalf("audio CodecID = %q, want A_PCM/INT/LIT", got)
				}
				aSettings, err := parseEBMLElements(findElem(t, aElems, ebmlIDAudio).data)
				if err != nil {
					t.Fatalf("parse Audio settings: %v", err)
				}
				freqBytes := findElem(t, aSettings, ebmlIDSamplingFrequency).data
				if len(freqBytes) != 8 {
					t.Fatalf("SamplingFrequency len = %d, want 8", len(freqBytes))
				}
				if freq := math.Float64frombits(binary.BigEndian.Uint64(freqBytes)); freq != 16000.0 {
					t.Fatalf("SamplingFrequency = %v, want 16000.0", freq)
				}
				if got := decodeEBMLUint(findElem(t, aSettings, ebmlIDChannels).data); got != 1 {
					t.Fatalf("Channels = %d, want 1", got)
				}
				if got := decodeEBMLUint(findElem(t, aSettings, ebmlIDBitDepth).data); got != 16 {
					t.Fatalf("BitDepth = %d, want 16", got)
				}
			}
		})
	}
}

type parsedCluster struct {
	ts     int64
	blocks []parsedBlock
}

type parsedBlock struct {
	track   uint8
	relTS   int16
	flags   byte
	payload []byte
}

func parseClusters(t *testing.T, stream []byte) []parsedCluster {
	t.Helper()
	// Skip EBML + Segment(unknown) + Info + Tracks.
	top, err := parseEBMLElements(stream)
	if err != nil {
		t.Fatalf("parse top: %v", err)
	}
	b := top[1].data

	var clusters []parsedCluster
	var cur *parsedCluster

	for len(b) > 0 {
		id, rest, err := readEBMLVINTID(b)
		if err != nil {
			t.Fatalf("read ID: %v", err)
		}
		sz, unknown, rest, err := readEBMLVINTSize(rest)
		if err != nil {
			t.Fatalf("read size: %v", err)
		}
		if bytes.Equal(id, ebmlIDCluster) {
			if !unknown {
				t.Fatalf("expected unknown-size Cluster")
			}
			clusters = append(clusters, parsedCluster{})
			cur = &clusters[len(clusters)-1]
			b = rest
			continue
		}
		if unknown {
			t.Fatalf("unexpected unknown size on element %x", id)
		}
		data := rest[:sz]
		b = rest[sz:]
		if bytes.Equal(id, ebmlIDInfo) || bytes.Equal(id, ebmlIDTracks) {
			continue
		}
		if cur == nil {
			t.Fatalf("element %x outside Cluster", id)
		}
		switch {
		case bytes.Equal(id, ebmlIDClusterTimestamp):
			cur.ts = int64(decodeEBMLUint(data))
		case bytes.Equal(id, ebmlIDSimpleBlock):
			if len(data) < 4 {
				t.Fatalf("SimpleBlock too short: %d", len(data))
			}
			cur.blocks = append(cur.blocks, parsedBlock{
				track:   data[0] & 0x7F,
				relTS:   int16(binary.BigEndian.Uint16(data[1:3])),
				flags:   data[3],
				payload: data[4:],
			})
		default:
			t.Fatalf("unexpected cluster child element %x", id)
		}
	}
	return clusters
}

func TestMKVWriterClusterMonotonicityAndSplitting(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	w := NewMKVWriter(&buf)
	if err := w.WriteHeader([]byte{0x01, 0x02, 0x03}, 1920, 1080, true); err != nil {
		t.Fatalf("WriteHeader: %v", err)
	}

	// 1. Keyframe at 0 ms -> Cluster(0)
	if err := w.WriteVideo(0, []byte{1, 2, 3, 4}, true); err != nil {
		t.Fatalf("WriteVideo(0): %v", err)
	}
	// 2. P-frame at 40 ms -> stays in Cluster(0), rel=+40, flags=0x00
	if err := w.WriteVideo(40, []byte{5, 6}, false); err != nil {
		t.Fatalf("WriteVideo(40): %v", err)
	}
	// 3. Keyframe at 2000 ms -> Cluster(2000), rel=0, flags=0x80
	if err := w.WriteVideo(2000, []byte{7, 8}, true); err != nil {
		t.Fatalf("WriteVideo(2000): %v", err)
	}
	// 4. Interleaved audio at 1980 ms (< clusterTS 2000) -> stays in Cluster(2000), rel=-20
	if err := w.WriteAudio(1980, []byte{0x10, 0x20, 0x30, 0x40}); err != nil {
		t.Fatalf("WriteAudio(1980): %v", err)
	}
	// 5. Interleaved video keyframe at 1990 ms (< clusterTS 2000) -> must NOT emit non-monotonic Cluster!
	if err := w.WriteVideo(1990, []byte{9, 10}, true); err != nil {
		t.Fatalf("WriteVideo(1990): %v", err)
	}
	// 6. P-frame at 31999 ms (29999 ms after Cluster 2000) -> stays in Cluster(2000), rel=+29999
	if err := w.WriteVideo(31999, []byte{11}, false); err != nil {
		t.Fatalf("WriteVideo(31999): %v", err)
	}
	// 7. P-frame at 32000 ms (30000 ms after Cluster 2000) -> opens Cluster(32000), rel=0
	if err := w.WriteVideo(32000, []byte{12}, false); err != nil {
		t.Fatalf("WriteVideo(32000): %v", err)
	}
	// 8. Exact minimum signed int16 boundary: Cluster(32768), audio at 0 ms -> rel=-32768
	if err := w.WriteVideo(32768, []byte{13}, true); err != nil {
		t.Fatalf("WriteVideo(32768): %v", err)
	}
	if err := w.WriteAudio(0, []byte{0xAA, 0xBB}); err != nil {
		t.Fatalf("WriteAudio(0) at rel=-32768: %v", err)
	}

	// 9. Out-of-range negative offset (< -32768) must fail closed!
	if err := w.WriteVideo(32769, []byte{14}, true); err != nil {
		t.Fatalf("WriteVideo(32769): %v", err)
	}
	if err := w.WriteAudio(0, []byte{0xCC, 0xDD}); err == nil {
		t.Fatal("WriteAudio(0) relative to Cluster(32769) succeeded, want fail-closed error")
	}

	clusters := parseClusters(t, buf.Bytes())
	if len(clusters) != 5 {
		t.Fatalf("cluster count = %d, want 5", len(clusters))
	}
	wantTS := []int64{0, 2000, 32000, 32768, 32769}
	for i, want := range wantTS {
		if clusters[i].ts != want {
			t.Fatalf("cluster[%d].ts = %d, want %d", i, clusters[i].ts, want)
		}
		if i > 0 && clusters[i].ts < clusters[i-1].ts {
			t.Fatalf("non-monotonic cluster timestamps: %d < %d", clusters[i].ts, clusters[i-1].ts)
		}
	}

	// Verify Cluster(2000) blocks: video(0, key), audio(-20), video(-10, key), video(+29999, non-key).
	c1 := clusters[1].blocks
	if len(c1) != 4 {
		t.Fatalf("cluster[1] block count = %d, want 4", len(c1))
	}
	if c1[0].track != 1 || c1[0].relTS != 0 || c1[0].flags != 0x80 {
		t.Fatalf("c1[0] = %+v", c1[0])
	}
	if c1[1].track != 2 || c1[1].relTS != -20 {
		t.Fatalf("c1[1] = %+v, want track=2 rel=-20", c1[1])
	}
	if c1[2].track != 1 || c1[2].relTS != -10 || c1[2].flags != 0x80 {
		t.Fatalf("c1[2] = %+v, want track=1 rel=-10 keyframe", c1[2])
	}
	if c1[3].track != 1 || c1[3].relTS != 29999 || c1[3].flags != 0x00 {
		t.Fatalf("c1[3] = %+v, want track=1 rel=29999 non-keyframe", c1[3])
	}

	// Verify Cluster(32768) exact -32768 boundary block.
	if got := clusters[3].blocks[1].relTS; got != -32768 {
		t.Fatalf("cluster[3] audio relTS = %d, want -32768", got)
	}
}

func TestMKVWriterEBMLDataSizeBoundaries(t *testing.T) {
	t.Parallel()

	// SimpleBlock adds 4 header bytes to payload, so payload lengths 122, 123,
	// 16378, 16379 hit exact VINT boundaries 126 (1-byte max), 127 (must switch
	// to 2-byte so it is never confused with 0xFF unknown size), 16382, 16383.
	for _, payloadLen := range []int{122, 123, 16378, 16379} {
		var buf bytes.Buffer
		w := NewMKVWriter(&buf)
		if err := w.WriteHeader([]byte{0x01}, 320, 240, false); err != nil {
			t.Fatalf("WriteHeader: %v", err)
		}
		payload := bytes.Repeat([]byte{0x5A}, payloadLen)
		if err := w.WriteVideo(0, payload, true); err != nil {
			t.Fatalf("WriteVideo(len=%d): %v", payloadLen, err)
		}
		clusters := parseClusters(t, buf.Bytes())
		if len(clusters) != 1 || len(clusters[0].blocks) != 1 {
			t.Fatalf("len=%d: unexpected cluster structure", payloadLen)
		}
		if !bytes.Equal(clusters[0].blocks[0].payload, payload) {
			t.Fatalf("len=%d: payload round-trip mismatch", payloadLen)
		}
	}
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestMKVWriterErrors(t *testing.T) {
	t.Parallel()

	if err := NewMKVWriter(nil).WriteHeader([]byte{1}, 64, 64, false); err == nil {
		t.Fatal("nil writer succeeded")
	}

	var buf bytes.Buffer
	w := NewMKVWriter(&buf)
	if err := w.WriteVideo(0, []byte{1}, true); err == nil {
		t.Fatal("WriteVideo before header succeeded")
	}
	if err := w.WriteHeader(nil, 64, 64, false); err == nil {
		t.Fatal("empty hvcC succeeded")
	}
	if err := w.WriteHeader([]byte{1}, 0, 64, false); err == nil {
		t.Fatal("zero width succeeded")
	}
	if err := w.WriteHeader([]byte{1}, 64, -1, false); err == nil {
		t.Fatal("negative height succeeded")
	}
	if err := w.WriteHeader([]byte{1}, 64, 64, false); err != nil {
		t.Fatalf("valid WriteHeader failed: %v", err)
	}
	if err := w.WriteHeader([]byte{1}, 64, 64, false); err == nil {
		t.Fatal("duplicate WriteHeader succeeded")
	}
	if err := w.WriteAudio(0, []byte{0, 0}); err == nil {
		t.Fatal("WriteAudio when withAudio=false succeeded")
	}
	if err := w.WriteVideo(-1, []byte{1}, true); err == nil {
		t.Fatal("negative ptsMs succeeded")
	}
	if err := w.WriteVideo(0, nil, true); err == nil {
		t.Fatal("empty video sample succeeded")
	}

	var bufA bytes.Buffer
	wa := NewMKVWriter(&bufA)
	if err := wa.WriteHeader([]byte{1}, 64, 64, true); err != nil {
		t.Fatalf("WriteHeader(audio): %v", err)
	}
	if err := wa.WriteAudio(0, nil); err == nil {
		t.Fatal("empty audio sample succeeded")
	}
	if err := wa.WriteAudio(0, []byte{1, 2, 3}); err == nil {
		t.Fatal("odd PCM byte length succeeded")
	}

	wantErr := errors.New("broken pipe")
	wf := NewMKVWriter(failingWriter{err: wantErr})
	if err := wf.WriteHeader([]byte{1}, 64, 64, false); !errors.Is(err, wantErr) {
		t.Fatalf("WriteHeader error = %v, want %v", err, wantErr)
	}
}
