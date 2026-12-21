package rtc

import (
	"encoding/binary"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/bwe"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
)

// twccObserver records when each RTP packet with a transport-wide sequence
// number was sent, and reads the receiver's transport-wide congestion
// control feedback, which says when each packet arrived. From that it
// reports, per feedback, the smallest one-way delay (in the sender's clock
// plus an unknown offset), the loss, and the link rate measured inside
// frames, the same signals the WebSocket path gets from the browser.
type twccObserver struct {
	interceptor.NoOp
	mu sync.Mutex
	// Stream binding can happen during signaling. Allocate sent only when
	// writing the first video packet carrying a TWCC sequence number.
	sent   *[1 << 16]twccSent
	report func(twccReport)
	rates  bwe.RateWindow
}

// twccSent is one sent packet; at is on the clock package time base, in
// microseconds, and 0 for an unused entry. It holds no pointers, so the
// table costs the garbage collector nothing.
type twccSent struct {
	at   int64
	size int32
	ts   uint32
}

type twccReport struct {
	now      time.Time
	minDelay time.Duration
	received int
	lost     int
	// linkRate is the median link rate of this feedback, robust the
	// conservative rate of the last 2 s.
	linkRate float64
	robust   float64
}

type twccFactory struct{ obs *twccObserver }

func (f twccFactory) NewInterceptor(string) (interceptor.Interceptor, error) { return f.obs, nil }

// BindLocalStream implements interceptor.Interceptor. It must run after
// the interceptor that adds the sequence number (registered after it).
func (o *twccObserver) BindLocalStream(info *interceptor.StreamInfo, writer interceptor.RTPWriter) interceptor.RTPWriter {
	if !strings.HasPrefix(strings.ToLower(info.MimeType), "video/") {
		return writer
	}
	var id uint8
	for _, e := range info.RTPHeaderExtensions {
		if e.URI == sdp.TransportCCURI && e.ID > 0 && e.ID <= math.MaxUint8 {
			id = uint8(e.ID)
		}
	}
	if id == 0 {
		return writer
	}
	return interceptor.RTPWriterFunc(func(h *rtp.Header, payload []byte, a interceptor.Attributes) (int, error) {
		if ext := h.GetExtension(id); len(ext) >= 2 {
			seq := binary.BigEndian.Uint16(ext)
			o.mu.Lock()
			if o.sent == nil {
				o.sent = new([1 << 16]twccSent)
			}
			o.sent[seq] = twccSent{at: clock.NowMicros(), size: int32(h.MarshalSize() + len(payload)), ts: h.Timestamp} //nolint:gosec // an RTP packet is far below 2 GiB
			o.mu.Unlock()
		}
		return writer.Write(h, payload, a)
	})
}

// BindRTCPReader implements interceptor.Interceptor.
func (o *twccObserver) BindRTCPReader(reader interceptor.RTCPReader) interceptor.RTCPReader {
	return interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		n, a, err := reader.Read(b, a)
		if err != nil {
			return n, a, err
		}
		pkts, perr := rtcp.Unmarshal(b[:n])
		if perr == nil {
			for _, p := range pkts {
				if fb, ok := p.(*rtcp.TransportLayerCC); ok {
					o.feedback(fb)
				}
			}
		}
		return n, a, err
	})
}

// statuses expands the packet status chunks of fb.
func statuses(fb *rtcp.TransportLayerCC) []uint16 {
	out := make([]uint16, 0, fb.PacketStatusCount)
	for _, c := range fb.PacketChunks {
		switch c := c.(type) {
		case *rtcp.RunLengthChunk:
			for i := uint16(0); i < c.RunLength; i++ {
				out = append(out, c.PacketStatusSymbol)
			}
		case *rtcp.StatusVectorChunk:
			out = append(out, c.SymbolList...)
		}
	}
	if len(out) > int(fb.PacketStatusCount) {
		out = out[:fb.PacketStatusCount]
	}
	return out
}

func (o *twccObserver) feedback(fb *rtcp.TransportLayerCC) {
	now := time.Now()
	arrival := int64(fb.ReferenceTime) * 64000
	deltas := fb.RecvDeltas
	type pkt struct {
		arr  int64
		sent twccSent
	}
	var got []pkt
	r := twccReport{now: now, minDelay: 1 << 62}
	o.mu.Lock()
	if o.sent == nil {
		o.mu.Unlock()
		return
	}
	for i, st := range statuses(fb) {
		seq := fb.BaseSequenceNumber + uint16(i)
		s := o.sent[seq]
		if st == rtcp.TypeTCCPacketNotReceived {
			if s.at != 0 {
				r.lost++
			}
			continue
		}
		if len(deltas) == 0 {
			break
		}
		arrival += deltas[0].Delta
		deltas = deltas[1:]
		if s.at == 0 {
			continue
		}
		o.sent[seq] = twccSent{}
		r.received++
		got = append(got, pkt{arrival, s})
		r.minDelay = min(r.minDelay, time.Duration(arrival-s.at)*time.Microsecond)
	}
	report := o.report
	o.mu.Unlock()
	if r.received == 0 || report == nil {
		return
	}
	frames := map[uint32][]pkt{}
	for _, p := range got {
		frames[p.sent.ts] = append(frames[p.sent.ts], p)
	}
	var rates []float64
	for _, ps := range frames {
		if len(ps) < 3 {
			continue
		}
		first, last, bytes, total := ps[0].arr, ps[0].arr, 0, int(ps[0].sent.size)
		for _, p := range ps[1:] {
			first, last = min(first, p.arr), max(last, p.arr)
			bytes += int(p.sent.size)
		}
		total += bytes
		if gap := last - first; gap >= 1000 && total >= bwe.MinSampleBytes {
			rates = append(rates, float64(bytes*8)/(float64(gap)/1e6))
		}
	}
	if len(rates) > 0 {
		sort.Float64s(rates)
		r.linkRate = rates[len(rates)/2]
	}
	o.mu.Lock()
	r.robust = o.rates.Add(now, rates...)
	o.mu.Unlock()
	report(r)
}
