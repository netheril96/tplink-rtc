package rtc

import (
	"io"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

// Limits for answering RFC 4585 generic NACK requests.
//
// Pion's default NACK responder resends every requested packet still in its
// buffer. Without a rate brake, a single peer can trigger massive amplification
// by repeatedly NACKing the entire 1024-packet history. This limiter bounds
// retransmissions per SSRC by both per-sequence retry count and a sliding-window
// byte budget matching the stream's recent send rate.
const (
	nackBufferSize              = 1024
	nackWindow                  = 500 * time.Millisecond
	nackMaxResendBytesPerSec    = 2 << 20  // 2 MiB/s (~16.8 Mbit/s)
	nackMinResendBytesPerWindow = 32 << 10 // 32 KiB per 500 ms window
	nackMaxResendsPerSeq        = 5
	nackBucketCount             = 10
)

type windowCounter struct {
	bytes [nackBucketCount]int64
	stamp [nackBucketCount]int64
}

// bucket computes a 1-based bucket index from non-negative monotonic elapsed
// duration so zero-initialized stamps never collide with bucket 1.
func (w *windowCounter) bucket(elapsed time.Duration) int64 {
	if elapsed < 0 {
		elapsed = 0
	}
	return 1 + int64(elapsed)/int64(nackWindow/nackBucketCount)
}

func (w *windowCounter) add(elapsed time.Duration, n int64) {
	idx := w.bucket(elapsed)
	slot := (idx - 1) % nackBucketCount
	if w.stamp[slot] != idx {
		w.stamp[slot] = idx
		w.bytes[slot] = 0
	}
	w.bytes[slot] += n
}

func (w *windowCounter) sum(elapsed time.Duration) int64 {
	idx := w.bucket(elapsed)
	var total int64
	for i := range w.bytes {
		if w.stamp[i] == 0 {
			continue
		}
		diff := idx - w.stamp[i]
		if diff >= 0 && diff < nackBucketCount {
			total += w.bytes[i]
		}
	}
	return total
}

type nackHistoryEntry struct {
	seq     uint16
	size    int64
	resends int
	valid   bool
}

type nackLimiterStream struct {
	history [nackBufferSize]nackHistoryEntry
	sent    windowCounter
	resent  windowCounter
}

type nackLimiterFactory struct {
	maxResendBytesPerSec int
	maxResendsPerSeq     int
	now                  func() time.Time
}

// newNackLimiter returns an interceptor factory that filters incoming NACK
// packets against per-SSRC resend budgets before Pion's NACK responder sees
// them. It must be registered before ConfigureNackWithOptions so it sits closer
// to the transport in interceptor.Chain.
func newNackLimiter(maxResendBytesPerSec, maxResendsPerSeq int, now func() time.Time) interceptor.Factory {
	if now == nil {
		now = time.Now
	}
	return &nackLimiterFactory{
		maxResendBytesPerSec: maxResendBytesPerSec,
		maxResendsPerSeq:     maxResendsPerSeq,
		now:                  now,
	}
}

func (f *nackLimiterFactory) NewInterceptor(string) (interceptor.Interceptor, error) {
	return &nackLimiter{
		maxWindowBytes:   int64(f.maxResendBytesPerSec) * int64(nackWindow) / int64(time.Second),
		maxResendsPerSeq: f.maxResendsPerSeq,
		now:              f.now,
		start:            f.now(),
		streams:          make(map[uint32]*nackLimiterStream),
	}, nil
}

type nackLimiter struct {
	interceptor.NoOp

	maxWindowBytes   int64
	maxResendsPerSeq int
	now              func() time.Time
	start            time.Time

	mu          sync.Mutex
	prevElapsed time.Duration
	streams     map[uint32]*nackLimiterStream
}

// elapsedLocked returns monotonic elapsed time since construction, clamped so
// backward clock jumps never reset sliding-window counters or budgets.
func (l *nackLimiter) elapsedLocked() time.Duration {
	elapsed := l.now().Sub(l.start)
	if elapsed < l.prevElapsed {
		elapsed = l.prevElapsed
	} else {
		l.prevElapsed = elapsed
	}
	return elapsed
}

func (l *nackLimiter) BindLocalStream(info *interceptor.StreamInfo, writer interceptor.RTPWriter) interceptor.RTPWriter {
	stream := &nackLimiterStream{}
	l.mu.Lock()
	l.streams[info.SSRC] = stream
	l.mu.Unlock()

	return interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, attr interceptor.Attributes) (int, error) {
		size := int64(header.MarshalSize() + len(payload))
		l.mu.Lock()
		entry := &stream.history[header.SequenceNumber%nackBufferSize]
		// Retransmissions reuse a sequence number already in the history and
		// must not inflate the sent-byte budget.
		if !entry.valid || entry.seq != header.SequenceNumber {
			*entry = nackHistoryEntry{seq: header.SequenceNumber, size: size, valid: true}
			stream.sent.add(l.elapsedLocked(), size)
		}
		l.mu.Unlock()
		return writer.Write(header, payload, attr)
	})
}

func (l *nackLimiter) UnbindLocalStream(info *interceptor.StreamInfo) {
	l.mu.Lock()
	delete(l.streams, info.SSRC)
	l.mu.Unlock()
}

func (l *nackLimiter) BindRTCPReader(reader interceptor.RTCPReader) interceptor.RTCPReader {
	return interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		readAttr := a
		for {
			n, attr, err := reader.Read(b, readAttr)
			if err != nil {
				return n, attr, err
			}
			if attr == nil {
				attr = make(interceptor.Attributes)
			}
			pkts, err := attr.GetRTCPPackets(b[:n])
			if err != nil {
				return 0, nil, err
			}

			changed := false
			for _, pkt := range pkts {
				if nack, ok := pkt.(*rtcp.TransportLayerNack); ok {
					if l.filter(nack) {
						changed = true
					}
				}
			}
			if !changed {
				return n, attr, nil
			}

			raw, err := marshalWithoutEmptyNacks(pkts)
			if err != nil {
				return 0, nil, err
			}
			if len(raw) == 0 {
				// All packets in this datagram were dropped NACKs; suppress
				// completely and wait for the next incoming RTCP datagram with
				// fresh attributes so no stale cached RTCP packets carry over.
				readAttr = nil
				continue
			}
			if len(raw) > len(b) {
				return 0, nil, io.ErrShortBuffer
			}
			n = copy(b, raw)
			// Return fresh Attributes (clearing stale cached rtcpPacketsKey) so
			// downstream interceptors parse the filtered bytes in b[:n].
			return n, make(interceptor.Attributes), nil
		}
	})
}

// marshalWithoutEmptyNacks omits NACK packets emptied by the limiter so
// remaining packets in a compound RTCP datagram (such as PLI) stay valid.
func marshalWithoutEmptyNacks(pkts []rtcp.Packet) ([]byte, error) {
	var keep []rtcp.Packet
	for _, pkt := range pkts {
		if nack, ok := pkt.(*rtcp.TransportLayerNack); !ok || len(nack.Nacks) > 0 {
			keep = append(keep, pkt)
		}
	}
	if len(keep) == 0 {
		return nil, nil
	}
	return rtcp.Marshal(keep)
}

func (l *nackLimiter) filter(nack *rtcp.TransportLayerNack) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	elapsed := l.elapsedLocked()
	stream := l.streams[nack.MediaSSRC]
	if stream == nil {
		if len(nack.Nacks) == 0 {
			return false
		}
		nack.Nacks = nil
		return true
	}

	budget := stream.sent.sum(elapsed)
	if budget < nackMinResendBytesPerWindow {
		budget = nackMinResendBytesPerWindow
	}
	if budget > l.maxWindowBytes {
		budget = l.maxWindowBytes
	}
	used := stream.resent.sum(elapsed)

	var allowed []uint16
	requested := 0
	for i := range nack.Nacks {
		nack.Nacks[i].Range(func(seq uint16) bool {
			requested++
			entry := &stream.history[seq%nackBufferSize]
			if !entry.valid || entry.seq != seq || entry.resends >= l.maxResendsPerSeq {
				return true
			}
			if used+entry.size > budget {
				return true
			}
			used += entry.size
			entry.resends++
			stream.resent.add(elapsed, entry.size)
			allowed = append(allowed, seq)
			return true
		})
	}

	if len(allowed) == requested {
		return false
	}
	nack.Nacks = rtcp.NackPairsFromSequenceNumbers(allowed)
	return true
}
