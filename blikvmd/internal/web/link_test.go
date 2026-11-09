package web

import (
	"encoding/binary"
	"encoding/json"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264/h264test"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/netsim"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve/vetest"
	"github.com/coder/websocket"
)

// linkSample is one 100 ms window of the link test.
type linkSample struct {
	at       time.Duration
	capacity int
	estimate int
	linkRate int
	queue    time.Duration
	reason   string
}

func percentile(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[min(len(s)-1, int(p*float64(len(s))))]
}

// reachAt returns the first time from `from` on when the estimate stays at
// or above frac of the capacity for 2 s, or -1.
func reachAt(ss []linkSample, from time.Duration, frac float64) time.Duration {
	for i, s := range ss {
		if s.at < from {
			continue
		}
		ok := true
		for _, x := range ss[i:] {
			if x.at > s.at+2*time.Second {
				break
			}
			if float64(x.estimate) < frac*float64(x.capacity) {
				ok = false
				break
			}
		}
		if ok && i+20 < len(ss) {
			return s.at - from
		}
	}
	return -1
}

// TestWebSocketLink streams through real TLS and TCP over a loopback link
// shaped by netem: 8 Mbit/s with 5 ms one-way delay and a 300 packet
// queue, 4 Mbit/s from 15 s to 25 s, then 8 Mbit/s again. The client sends
// arrival feedback every 100 ms and measures the queue ahead of each frame
// itself (header delay above the smallest header delay seen).
func TestWebSocketLink(t *testing.T) {
	if raceEnabled {
		t.Skip("real-time test; the race detector distorts the timing")
	}
	if testing.Short() {
		t.Skip("40 s real-time test")
	}
	if !netsim.Enter(t) {
		return
	}
	netsim.Shape(t, netsim.Link{RateBps: 8_000_000, DelayMs: 5, LimitPackets: 300}, true)
	model := &vetest.Model{Complexity: 4.8e6}
	v := newVideoEnvWith(t, func() (ve.Engine, error) { return model, nil },
		h264enc.Options{Entropy: h264.CABAC, Queue: 16, MinBitrate: 500_000, MaxBitrate: 40_000_000, DefaultBitrate: 8_000_000})
	v.s.d.H264Presets = map[string]int{"max": 40_000_000}
	v.s.d.H264Preset = "max"
	v.s.d.H264StartBitrate = 3_000_000
	samples := runLinkClient(t, v, 40*time.Second, func(el time.Duration) int {
		switch {
		case el >= 25*time.Second:
			return 8_000_000
		case el >= 15*time.Second:
			return 4_000_000
		}
		return 8_000_000
	})
	var qs []time.Duration
	var maxQ time.Duration
	var rates8, rates4 []int
	for _, x := range samples {
		steady := (x.at >= 3*time.Second && x.at < 15*time.Second) || (x.at >= 18*time.Second && x.at < 25*time.Second) || x.at >= 28*time.Second
		if steady {
			qs = append(qs, x.queue)
			maxQ = max(maxQ, x.queue)
		}
		if x.linkRate > 0 && steady {
			if x.capacity == 8_000_000 {
				rates8 = append(rates8, x.linkRate)
			} else {
				rates4 = append(rates4, x.linkRate)
			}
		}
		if x.at%(time.Second) < 100*time.Millisecond {
			t.Logf("%5.1fs capacity %4.1f estimate %5.2f link rate %5.2f queue %3dms %s", x.at.Seconds(), float64(x.capacity)/1e6,
				float64(x.estimate)/1e6, float64(x.linkRate)/1e6, x.queue.Milliseconds(), x.reason)
		}
	}
	med := func(r []int) float64 {
		if len(r) == 0 {
			return 0
		}
		sort.Ints(r)
		return float64(r[len(r)/2]) / 1e6
	}
	var down time.Duration = -1
	for _, x := range samples {
		if x.at >= 15*time.Second && x.at < 25*time.Second && x.estimate <= x.capacity && x.queue < 10*time.Millisecond {
			down = x.at - 15*time.Second
			break
		}
	}
	t.Logf("websocket over netem: 50/75/90%% of 8 Mbit/s after %v / %v / %v; after the step down to 4 Mbit/s, at or under capacity with queue < 10 ms after %v; after the step up 50/75/90%% after %v / %v / %v; standing queue in steady state p50 %v p95 %v p99 %v max %v; measured link rate median %.2f Mbit/s at 8 and %.2f at 4",
		reachAt(samples, 0, 0.5), reachAt(samples, 0, 0.75), reachAt(samples, 0, 0.9), down,
		reachAt(samples, 25*time.Second, 0.5), reachAt(samples, 25*time.Second, 0.75), reachAt(samples, 25*time.Second, 0.9),
		percentile(qs, 0.5), percentile(qs, 0.95), percentile(qs, 0.99), maxQ, med(rates8), med(rates4))
	if r := reachAt(samples, 0, 0.75); r < 0 || r > 5*time.Second {
		t.Errorf("75%% of capacity after %v", r)
	}
	if down < 0 || down > 3*time.Second {
		t.Errorf("step down handled after %v", down)
	}
	if r := reachAt(samples, 25*time.Second, 0.75); r < 0 || r > 6*time.Second {
		t.Errorf("75%% after the step up after %v", r)
	}
	queueRule(t, qs)
}

// TestWebSocketLinkLongRTT measures the link rate over real TCP on a long
// path (40 ms one-way, 80 ms round trip) at 8 Mbit/s. A frame of about
// 35 KB is near the bandwidth-delay product, so the TCP congestion window,
// not the link, may set how fast a frame arrives; this shows how low the
// measured link rate comes out and where the estimate settles.
func TestWebSocketLinkLongRTT(t *testing.T) {
	if raceEnabled {
		t.Skip("real-time test; the race detector distorts the timing")
	}
	if testing.Short() {
		t.Skip("20 s real-time test")
	}
	if !netsim.Enter(t) {
		return
	}
	netsim.Shape(t, netsim.Link{RateBps: 8_000_000, DelayMs: 40, LimitPackets: 300}, true)
	model := &vetest.Model{Complexity: 4.8e6}
	v := newVideoEnvWith(t, func() (ve.Engine, error) { return model, nil },
		h264enc.Options{Entropy: h264.CABAC, Queue: 16, MinBitrate: 500_000, MaxBitrate: 40_000_000, DefaultBitrate: 8_000_000})
	v.s.d.H264Presets = map[string]int{"max": 40_000_000}
	v.s.d.H264Preset = "max"
	v.s.d.H264StartBitrate = 3_000_000
	samples := runLinkClient(t, v, 20*time.Second, nil)
	var rates []int
	var qs []time.Duration
	var est []int
	for _, x := range samples {
		if x.at >= 5*time.Second {
			qs = append(qs, x.queue)
			est = append(est, x.estimate)
			if x.linkRate > 0 {
				rates = append(rates, x.linkRate)
			}
		}
	}
	sort.Ints(rates)
	sort.Ints(est)
	if len(rates) == 0 || len(est) == 0 {
		t.Fatal("no samples")
	}
	t.Logf("websocket, 80 ms RTT at 8 Mbit/s: measured link rate median %.2f Mbit/s (min %.2f, max %.2f); estimate median %.2f Mbit/s; standing queue p95 %v p99 %v max %v",
		float64(rates[len(rates)/2])/1e6, float64(rates[0])/1e6, float64(rates[len(rates)-1])/1e6,
		float64(est[len(est)/2])/1e6, percentile(qs, 0.95), percentile(qs, 0.99), percentile(qs, 1))
	queueRule(t, qs)
}

// runLinkClient plays a WebCodecs client for length: it feeds 30 fps of
// motion to the encoder, reads frames, sends arrival feedback every
// 100 ms, and samples the encoder's link stats. schedule, if not nil,
// gives the link rate at each time (5 ms delay); the first value must
// match the shape already applied.
func runLinkClient(t *testing.T, v *videoEnv, length time.Duration, schedule func(time.Duration) int) []linkSample {
	v.login(t)
	c, ctx := v.dial(t)
	next(t, ctx, c)
	sendJSON(t, ctx, c, map[string]any{"t": "webcodecs"})
	s := v.sub(t)
	start := time.Now()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		img := h264test.JPEG(nil, 64, 48, 1)
		tick := time.NewTicker(time.Second / 30)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-tick.C:
				select {
				case s.ch <- &stream.Frame{Data: img, Time: now}:
				case <-s.gone:
					return
				}
			}
		}
	}()
	var mu sync.Mutex
	var pending [][3]int64
	windowMin := time.Hour
	base := time.Hour
	go func() {
		var hdrAt time.Time
		var seq uint32
		var sent int64
		for {
			typ, data, err := c.Read(ctx)
			now := time.Now()
			if err != nil {
				return
			}
			if typ != websocket.MessageBinary {
				continue
			}
			if len(data) == VideoHeaderLen && data[0] == VideoFrameVersion && hdrAt.IsZero() {
				hdrAt, seq, sent = now, binary.BigEndian.Uint32(data[4:]), int64(binary.BigEndian.Uint64(data[16:]))
				continue
			}
			d := time.Duration(hdrAt.UnixMicro()-sent) * time.Microsecond
			mu.Lock()
			pending = append(pending, [3]int64{int64(seq), hdrAt.UnixMicro(), now.UnixMicro()})
			windowMin = min(windowMin, d)
			mu.Unlock()
			hdrAt = time.Time{}
		}
	}()
	var samples []linkSample
	capacity := 0
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for now := range tick.C {
		el := now.Sub(start)
		if el >= length {
			break
		}
		if schedule != nil {
			if c := schedule(el); c != capacity {
				if capacity != 0 {
					netsim.Shape(t, netsim.Link{RateBps: c, DelayMs: 5, LimitPackets: 300}, false)
				}
				capacity = c
			}
		}
		mu.Lock()
		fb := pending
		pending = nil
		wm := windowMin
		windowMin = time.Hour
		mu.Unlock()
		if len(fb) > 0 {
			b, err := json.Marshal(map[string]any{"t": "fb", "f": fb})
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Write(ctx, websocket.MessageText, b); err != nil {
				t.Fatal(err)
			}
		}
		q := time.Duration(0)
		if wm < time.Hour {
			base = min(base, wm)
			q = wm - base
		}
		st := v.hub.Stats()
		ls := linkSample{at: el, capacity: capacity, queue: q}
		if len(st.Links) > 0 {
			ls.estimate, ls.linkRate, ls.reason = st.Links[0].Estimate, st.Links[0].LinkRate, st.Links[0].Reason
		}
		samples = append(samples, ls)
	}
	return samples
}

// queueRule checks the latency rule: the standing queue, sampled every
// 100 ms in steady state, stays below 30 ms in 95% of the samples, and no
// sample exceeds 150 ms. A few samples can exceed 30 ms when the test
// client itself stalls (the test runs among others under the race
// detector), which looks the same as a queue to its measurement; alone,
// the tests stay below about 20 ms.
func queueRule(t *testing.T, qs []time.Duration) {
	t.Helper()
	if p := percentile(qs, 0.95); p > 30*time.Millisecond {
		t.Errorf("standing queue p95 %v in steady state", p)
	}
	if m := percentile(qs, 1); m > 150*time.Millisecond {
		t.Errorf("standing queue max %v in steady state", m)
	}
}
