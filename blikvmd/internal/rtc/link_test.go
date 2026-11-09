package rtc

import (
	"context"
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
	"github.com/pion/webrtc/v4"
)

type sample struct {
	at       time.Duration
	capacity int
	estimate int
	queue    time.Duration
	reason   string
	linkRate int
}

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[min(len(s)-1, int(p*float64(len(s))))]
}

func reachAt(ss []sample, from time.Duration, frac float64) time.Duration {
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

// minWindow holds the smallest frame delay since the last take.
type minWindow struct {
	mu sync.Mutex
	d  time.Duration
}

const noDelay = time.Duration(1 << 62)

func (w *minWindow) observe(d time.Duration) {
	w.mu.Lock()
	w.d = min(w.d, d)
	w.mu.Unlock()
}

func (w *minWindow) take() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	d := w.d
	w.d = noDelay
	return d
}

// readFrameDelays records the delay of the first packet of each frame
// against its RTP timestamp, relative to the first frame.
func readFrameDelays(tr *webrtc.TrackRemote, rcv *webrtc.RTPReceiver, w *minWindow) {
	go drainRTCP(rcv)
	var ts0 uint32
	var t0 time.Time
	var last uint32
	first := true
	for {
		p, _, err := tr.ReadRTP()
		if err != nil {
			return
		}
		now := time.Now()
		if first {
			ts0, t0, first, last = p.Timestamp, now, false, p.Timestamp-1
		}
		if p.Timestamp == last {
			continue
		}
		last = p.Timestamp
		media := time.Duration(int64(p.Timestamp-ts0)) * time.Second / 90000
		w.observe(now.Sub(t0) - media)
	}
}

// feedFrames sends one JPEG frame each 1/30 s until stop or the
// subscriber leaves.
func feedFrames(s *sub, stop <-chan struct{}) {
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
}

// sampleLink runs the 40 s capacity schedule and samples the estimate and
// the queue every 100 ms.
func sampleLink(hub *h264enc.Hub, w *minWindow, shape func(int, bool)) []sample {
	start := time.Now()
	capacity := 8_000_000
	base := noDelay
	var samples []sample
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for now := range tick.C {
		el := now.Sub(start)
		if el >= 40*time.Second {
			break
		}
		want := 8_000_000
		if el >= 15*time.Second && el < 25*time.Second {
			want = 4_000_000
		}
		if want != capacity {
			capacity = want
			shape(capacity, false)
		}
		wm := w.take()
		q := time.Duration(0)
		if wm < noDelay {
			base = min(base, wm)
			q = wm - base
		}
		st := hub.Stats()
		x := sample{at: el, capacity: capacity, queue: q}
		if len(st.Links) > 0 {
			x.estimate, x.reason, x.linkRate = st.Links[0].Estimate, st.Links[0].Reason, st.Links[0].LinkRate
		}
		samples = append(samples, x)
	}
	return samples
}

// checkLink logs the samples and checks the ramp-up, the step down and
// the standing queue.
func checkLink(t *testing.T, samples []sample) {
	t.Helper()
	var qs []time.Duration
	for _, x := range samples {
		if (x.at >= 3*time.Second && x.at < 15*time.Second) || (x.at >= 18*time.Second && x.at < 25*time.Second) || x.at >= 28*time.Second {
			qs = append(qs, x.queue)
		}
		if x.at%time.Second < 100*time.Millisecond || x.queue > 30*time.Millisecond {
			t.Logf("%5.1fs capacity %4.1f estimate %5.2f link rate %5.2f queue %3dms %s", x.at.Seconds(), float64(x.capacity)/1e6,
				float64(x.estimate)/1e6, float64(x.linkRate)/1e6, x.queue.Milliseconds(), x.reason)
		}
	}
	down := time.Duration(-1)
	for _, x := range samples {
		if x.at >= 15*time.Second && x.at < 25*time.Second && x.estimate <= x.capacity && x.queue < 10*time.Millisecond {
			down = x.at - 15*time.Second
			break
		}
	}
	t.Logf("webrtc over netem: 50/75/90%% of 8 Mbit/s after %v / %v / %v; after the step down, at or under capacity with queue < 10 ms after %v; after the step up 50/75/90%% after %v / %v / %v; standing queue in steady state p50 %v p95 %v p99 %v max %v",
		reachAt(samples, 0, 0.5), reachAt(samples, 0, 0.75), reachAt(samples, 0, 0.9), down,
		reachAt(samples, 25*time.Second, 0.5), reachAt(samples, 25*time.Second, 0.75), reachAt(samples, 25*time.Second, 0.9),
		pct(qs, 0.5), pct(qs, 0.95), pct(qs, 0.99), pct(qs, 1))
	if r := reachAt(samples, 0, 0.75); r < 0 || r > 12*time.Second {
		t.Errorf("75%% of capacity after %v", r)
	}
	if down < 0 || down > 4*time.Second {
		t.Errorf("step down handled after %v", down)
	}
	if p := pct(qs, 0.95); p > 30*time.Millisecond {
		t.Errorf("standing queue p95 %v in steady state", p)
	}
	if m := pct(qs, 1); m > 150*time.Millisecond {
		t.Errorf("standing queue max %v in steady state", m)
	}
}

// TestWebRTCLink streams over real UDP with pion's GCC through a loopback
// link shaped by netem: 8 Mbit/s with 5 ms one-way delay and a 300 packet
// queue, 4 Mbit/s from 15 s to 25 s, then 8 Mbit/s again. The client
// measures the queue ahead of each frame from the arrival of its first
// packet against its RTP timestamp, relative to the smallest such delay.
func TestWebRTCLink(t *testing.T) {
	if raceEnabled {
		t.Skip("real-time test; the race detector distorts the timing")
	}
	if testing.Short() {
		t.Skip("40 s real-time test")
	}
	if !netsim.Enter(t) {
		return
	}
	shape := func(rate int, first bool) {
		netsim.Shape(t, netsim.Link{RateBps: rate, DelayMs: 5, LimitPackets: 300}, first)
	}
	shape(8_000_000, true)
	src := &source{subs: make(chan *sub, 4)}
	model := &vetest.Model{Complexity: 4.8e6}
	hub := h264enc.NewHub(src.open, func() (ve.Engine, error) { return model, nil },
		h264enc.Options{Entropy: h264.CABAC, Queue: 16, MinBitrate: 500_000, MaxBitrate: 40_000_000}, quiet())
	srv, err := New(Config{Loopback: true, Log: quiet(), MinBitrate: 500_000, MaxBitrate: 40_000_000})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := newClient(t, "4d001f")
	w := &minWindow{d: noDelay}
	c.pc.OnTrack(func(tr *webrtc.TrackRemote, rcv *webrtc.RTPReceiver) { readFrameDelays(tr, rcv, w) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, answer, err := srv.Answer(ctx, c.offer(t), Hubs{Main: hub}, Rates{Ceiling: 40_000_000, Start: 3_000_000, Preset: "max"})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	var s *sub
	select {
	case s = <-src.subs:
	case <-time.After(10 * time.Second):
		t.Fatal("encoder did not start")
	}
	stop := make(chan struct{})
	defer close(stop)
	go feedFrames(s, stop)
	checkLink(t, sampleLink(hub, w, shape))
}
