package bwe

import (
	"math"
	"math/rand"
	"slices"
	"testing"
	"time"
)

// link is a bottleneck: a FIFO queue drained at capacity, then a fixed
// base delay. Time advances in 1 ms steps.
type link struct {
	capacity func(t time.Duration) float64
	base     time.Duration
	queue    float64
}

// send puts a frame of bits on the link at t and returns when its first
// and last bits arrive, relative to t.
func (l *link) send(t time.Duration, bits float64) (first, last time.Duration) {
	c := l.capacity(t)
	first = l.base + time.Duration(l.queue/c*float64(time.Second))
	l.queue += bits
	last = l.base + time.Duration(l.queue/c*float64(time.Second))
	return first, last
}

func (l *link) drain(t time.Duration, dt time.Duration) {
	l.queue = max(0, l.queue-l.capacity(t)*dt.Seconds())
}

type result struct {
	est   []float64
	queue []time.Duration
	// nearKey marks reports within 600 ms after a key frame.
	nearKey []bool
	sent    []float64
	cap_    []float64
	// read is the queue delay the sender measured from each report.
	read []time.Duration
}

type scenario struct {
	capacity func(time.Duration) float64
	moving   func(time.Duration) bool
	length   time.Duration
	loss     float64
	gcc      bool
	// recvNoise is the most time a busy receiver adds before it sees the
	// data message of a frame (uniform from 1 ms up to it). It makes the
	// header-to-data gap of a small frame mostly noise.
	recvNoise time.Duration
	// skew is how much faster the receiver's clock runs than the
	// sender's (3e-4 is 300 ppm).
	skew float64
}

// run simulates a viewer. With gcc false the receiver reports the header
// and data arrival of every frame each 100 ms through FrameLog, in a
// clock 7 s off the sender's (the WebSocket path); with gcc true the
// sender only learns whether the queue delay rises and the loss rate (the
// WebRTC path with GCC). Every 97th frame is a key frame of 3 frame
// budgets, followed by smaller frames as the rate control pays it back.
// queue is the largest true queue delay that a frame found ahead of it
// in each report interval.
func run(t *testing.T, sc scenario, start int) result {
	return runCfg(t, sc, Config{Start: start, Min: 500_000, Max: 50_000_000})
}

func runCfg(t *testing.T, sc scenario, cfg Config) result {
	c := New(cfg)
	l := &link{capacity: sc.capacity, base: 5 * time.Millisecond}
	var fl FrameLog
	r := rand.New(rand.NewSource(1))
	t0 := time.Unix(1000, 0)
	const offset = 7 * time.Second
	var res result
	var arrivals []Arrival
	var sentBits float64
	lost, packets := 0, 0
	prevQ := time.Duration(0)
	frame := 0
	debt := 0.0
	var worst time.Duration
	var lastKey time.Duration = -time.Hour
	recv := func(t time.Time) int64 {
		return t.Add(offset + time.Duration(sc.skew*float64(t.Sub(t0)))).UnixMicro()
	}
	for ms := time.Duration(0); ms < sc.length; ms += time.Millisecond {
		l.drain(ms, time.Millisecond)
		if ms%(time.Second/30) < time.Millisecond {
			bits := 400.0
			key := false
			if sc.moving(ms) {
				budget := c.est / 30
				bits = max(0.2*budget, budget-debt/3)
				debt = max(0, debt-(budget-bits))
				if frame%97 == 0 {
					bits = 3 * budget
					debt += 2 * budget
					key = true
					lastKey = ms
				}
			}
			frame++
			at := t0.Add(ms)
			seq := uint32(frame)
			fl.Sent(seq, at, int(bits/8), key)
			first, last := l.send(ms, bits)
			worst = max(worst, first-l.base)
			if sc.recvNoise > 0 {
				last += time.Millisecond + time.Duration(r.Int63n(int64(sc.recvNoise-time.Millisecond)+1))
			}
			arrivals = append(arrivals, Arrival{Seq: seq, Header: recv(at.Add(first)), Frame: recv(at.Add(last))})
			sentBits += bits
			for i := 0; i < int(bits/12000)+1; i++ {
				packets++
				if r.Float64() < sc.loss {
					lost++
				}
			}
		}
		if ms%(100*time.Millisecond) == 0 && ms > 0 {
			now := t0.Add(ms)
			qd := worst
			f := Feedback{Now: now, Sent: sentBits * 10, Detector: true}
			if sc.gcc {
				f.Overuse = qd > 8*time.Millisecond && qd > prevQ && ms-lastKey > 400*time.Millisecond
				f.Underuse = qd > 8*time.Millisecond && qd < prevQ
				if f.Overuse {
					f.Received = 0.85 * min(sentBits*10, sc.capacity(ms))
				}
				if packets > 0 {
					f.Loss = float64(lost) / float64(packets)
				}
			} else {
				var ready []Arrival
				var later []Arrival
				for _, a := range arrivals {
					if a.Frame <= recv(now) {
						ready = append(ready, a)
					} else {
						later = append(later, a)
					}
				}
				arrivals = later
				f.QueueDelay, f.HasDelay, f.Received, f.LinkRate = fl.Report(now, ready)
			}
			prevQ = qd
			c.Update(f)
			res.est = append(res.est, c.est)
			res.queue = append(res.queue, qd)
			res.nearKey = append(res.nearKey, ms-lastKey <= 600*time.Millisecond)
			res.sent = append(res.sent, sentBits*10)
			res.cap_ = append(res.cap_, sc.capacity(ms))
			res.read = append(res.read, f.QueueDelay)
			sentBits, lost, packets, worst = 0, 0, 0, 0
		}
	}
	return res
}

// reach returns the first report index from i on where the estimate is at
// least frac of the capacity for 2 s, or -1.
func reach(r result, from int, frac float64) int {
	for i := from; i+20 < len(r.est); i++ {
		ok := true
		for j := i; j < i+20; j++ {
			if r.est[j] < frac*r.cap_[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

func stepLink(t time.Duration) float64 {
	if t >= 30*time.Second && t < 60*time.Second {
		return 5_000_000
	}
	return 10_000_000
}

func always(time.Duration) bool { return true }

// TestSimulatedLink runs both transports over a 10 Mbit/s link with 5 ms
// base delay that drops to 5 Mbit/s at 30 s and comes back at 60 s.
func TestSimulatedLink(t *testing.T) {
	for _, gcc := range []bool{false, true} {
		name := map[bool]string{false: "measured feedback", true: "overuse detector only"}[gcc]
		cfg := MeasuredConfig(4_000_000, 500_000, 50_000_000, 0)
		if gcc {
			cfg = Config{Start: 4_000_000, Min: 500_000, Max: 50_000_000, StartGrowth: 0.3}
		}
		r := runCfg(t, scenario{capacity: stepLink, moving: always, length: 90 * time.Second, gcc: gcc}, cfg)
		up := reach(r, 0, 0.9)
		up75 := reach(r, 0, 0.75)
		back75 := reach(r, 600, 0.75)
		down := -1
		for i := 300; i < len(r.est); i++ {
			if r.est[i] <= r.cap_[i] && r.queue[i] < 10*time.Millisecond {
				down = i - 300
				break
			}
		}
		back := reach(r, 600, 0.9)
		var maxQ, keyQ time.Duration
		var sum, n float64
		for i := range r.queue {
			switch {
			case r.nearKey[i]:
				keyQ = max(keyQ, r.queue[i])
			case i < 300 || i >= 320:
				maxQ = max(maxQ, r.queue[i])
			}
			if (i >= 200 && i < 300) || (i >= 500 && i < 600) || i >= 800 {
				sum += r.sent[i] / r.cap_[i]
				n++
			}
		}
		var stepQ time.Duration
		for i := 300; i < 320; i++ {
			stepQ = max(stepQ, r.queue[i])
		}
		t.Logf("%s: 75%% of 10 Mbit/s after %.1f s and 90%% after %.1f s from 4 Mbit/s; 75%% again %.1f s after the step up;", name, float64(up75)/10, float64(up)/10, float64(back75-600)/10)
		t.Logf("%s: 90%% of 10 Mbit/s after %.1f s from 4 Mbit/s; after the step down, under capacity and queue < 10 ms in %.1f s (peak queue %v); 90%% again %.1f s after the step up; max queue outside the step and key frames %v; max queue in the 600 ms after a key frame %v; utilization in steady state %.0f%%",
			name, float64(up)/10, float64(down)/10, stepQ.Round(time.Millisecond), float64(back-600)/10, maxQ.Round(time.Millisecond), keyQ.Round(time.Millisecond), 100*sum/n)
		if limit := map[bool]int{false: 50, true: 120}[gcc]; up < 0 || up > limit {
			t.Errorf("%s: 90%% reached at %d", name, up)
		}
		if down < 0 || down > 15 {
			t.Errorf("%s: step down handled in %d reports", name, down)
		}
		if back < 0 || back-600 > 150 {
			t.Errorf("%s: recovery after step up %d", name, back-600)
		}
		if maxQ > 30*time.Millisecond {
			t.Errorf("%s: queue delay %v", name, maxQ)
		}
		if keyQ > 100*time.Millisecond {
			t.Errorf("%s: queue delay after a key frame %v", name, keyQ)
		}
		if sum/n < 0.8 {
			t.Errorf("%s: utilization %.2f", name, sum/n)
		}
	}
}

// TestStillPictureHolds: while the picture rests the estimate holds, and
// motion afterwards starts from it.
func TestStillPictureHolds(t *testing.T) {
	moving := func(t time.Duration) bool { return t < 20*time.Second || t >= 40*time.Second }
	r := run(t, scenario{capacity: func(time.Duration) float64 { return 10_000_000 }, moving: moving, length: 45 * time.Second}, 4_000_000)
	before := r.est[199]
	for i := 200; i < 400; i++ {
		if r.est[i] < 0.99*before || r.est[i] > 1.01*before {
			t.Fatalf("estimate moved from %.0f to %.0f while still", before, r.est[i])
		}
	}
	for i := 400; i < len(r.queue); i++ {
		if r.queue[i] > 30*time.Millisecond && !r.nearKey[i] {
			t.Fatalf("queue %v after motion resumed", r.queue[i])
		}
	}
}

func TestLoss(t *testing.T) {
	flat := func(time.Duration) float64 { return 10_000_000 }
	r := run(t, scenario{capacity: flat, moving: always, length: 30 * time.Second, gcc: true, loss: 0.02}, 4_000_000)
	if reach(r, 0, 0.8) < 0 {
		t.Fatal("2% random loss stopped the probe")
	}
	r = run(t, scenario{capacity: flat, moving: always, length: 10 * time.Second, gcc: true, loss: 0.3}, 8_000_000)
	if r.est[len(r.est)-1] > 1_000_000 {
		t.Fatalf("30%% loss: estimate %.0f", r.est[len(r.est)-1])
	}
}

func TestNoDetectorStaysAtStart(t *testing.T) {
	c := New(Config{Start: 8_000_000, Min: 500_000, Max: 50_000_000})
	t0 := time.Unix(0, 0)
	for i := 0; i < 100; i++ {
		c.Update(Feedback{Now: t0.Add(time.Duration(i) * 200 * time.Millisecond), Sent: 8_000_000})
	}
	if c.Estimate() != 8_000_000 || c.Reason() != ReasonNoDelay {
		t.Fatalf("%d %s", c.Estimate(), c.Reason())
	}
	c.Update(Feedback{Now: t0.Add(30 * time.Second), Sent: 8_000_000, Backlog: true})
	if c.Estimate() != 5_600_000 || c.Reason() != ReasonBacklog {
		t.Fatalf("backlog: %d %s", c.Estimate(), c.Reason())
	}
	c.SetMax(2_000_000)
	if c.Estimate() != 2_000_000 {
		t.Fatal(c.Estimate())
	}
}

func TestDelayTracker(t *testing.T) {
	var d DelayTracker
	t0 := time.Unix(0, 0)
	ms := time.Millisecond
	if q := d.Add(t0, 50*ms); q != 0 {
		t.Fatal(q)
	}
	if q := d.Add(t0.Add(time.Second), 70*ms); q != 20*ms {
		t.Fatal(q)
	}
	if q := d.Add(t0.Add(2*time.Second), 45*ms); q != 0 {
		t.Fatal(q)
	}
	if q := d.Add(t0.Add(40*time.Second), 60*ms); q != 0 {
		t.Fatalf("old base kept: %v", q)
	}
}

// TestDelayTrackerDrift: with reports every 100 ms whose smallest delay
// jitters by up to 4 ms and drifts by 300 ppm, the tracker learns the
// drift and reads no standing queue; a real 8 ms queue that then stands
// for 20 s, or a queue that builds by 2 ms a second, still reads in full.
func TestDelayTrackerDrift(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	t0 := time.Unix(0, 0)
	const drift = 3e-4
	delay := func(i int, queue time.Duration) (time.Time, time.Duration) {
		at := t0.Add(time.Duration(i) * 100 * time.Millisecond)
		return at, 20*time.Millisecond + time.Duration(drift*float64(at.Sub(t0))) +
			time.Duration(r.Int63n(int64(4*time.Millisecond))) + queue
	}
	run := func(name string, queue func(i int) time.Duration, check func(i int, q time.Duration)) {
		var d DelayTracker
		var worst time.Duration
		for i := 0; i < 3000; i++ {
			q := d.Add(delay(i, queue(i)))
			if i >= 1200 {
				check(i, q)
				if queue(i) == 0 {
					worst = max(worst, q)
				}
			}
		}
		t.Logf("%s: drift %.0f ppm, largest reading without a queue %v", name, d.Drift()*1e6, worst)
		if math.Abs(d.Drift()-drift) > 1e-4 {
			t.Errorf("%s: drift %.0f ppm, want 300", name, d.Drift()*1e6)
		}
		if worst > 5*time.Millisecond {
			t.Errorf("%s: reads %v with no queue, enough to hold the estimate", name, worst)
		}
	}
	run("standing", func(i int) time.Duration {
		if i >= 2000 && i < 2200 {
			return 8 * time.Millisecond
		}
		return 0
	}, func(i int, q time.Duration) {
		if i >= 2000 && i < 2200 && q < 4*time.Millisecond {
			t.Errorf("standing 8 ms queue read as %v %.1f s after it began", q, float64(i-2000)/10)
		}
	})
	run("building", func(i int) time.Duration {
		if i >= 2000 && i < 2050 {
			return time.Duration(i-2000) * 200 * time.Microsecond
		}
		return 0
	}, func(i int, q time.Duration) {
		if i == 2049 && q < 6*time.Millisecond {
			t.Errorf("a queue built to 9.8 ms read as %v", q)
		}
	})
}

// TestOneLateReport: a single report with a large queue (a busy receiver)
// does not cut; two in a row do.
func TestOneLateReport(t *testing.T) {
	c := New(MeasuredConfig(8_000_000, 500_000, 20_000_000, 0))
	t0 := time.Unix(0, 0)
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * 100 * time.Millisecond) }
	fb := func(i int, q time.Duration) int {
		return c.Update(Feedback{Now: at(i), Sent: 8_000_000, Detector: true, HasDelay: true, QueueDelay: q})
	}
	fb(1, 0)
	if e := fb(2, 400*time.Millisecond); e < 8_000_000 {
		t.Fatalf("one late report cut to %d", e)
	}
	fb(3, 0)
	fb(4, 50*time.Millisecond)
	if e := fb(5, 60*time.Millisecond); e >= 8_000_000 {
		t.Fatalf("a standing queue in two reports did not cut: %d", e)
	}
}

// TestLatencyGuard: with an 8 ms frame transfer guard at 30 fps the
// estimate stays at 24% of the measured link rate, also while it holds.
func TestLatencyGuard(t *testing.T) {
	c := New(MeasuredConfig(20_000_000, 500_000, 50_000_000, FrameShare(8*time.Millisecond, 30)))
	t0 := time.Unix(0, 0)
	for i := 1; i < 50; i++ {
		c.Update(Feedback{Now: t0.Add(time.Duration(i) * 100 * time.Millisecond), Sent: 100_000, Detector: true,
			HasDelay: true, Received: 80_000_000, LinkRate: 80_000_000})
	}
	if e := c.Estimate(); e != 19_200_000 || c.Reason() != ReasonGuard {
		t.Fatalf("estimate %d (%s), want 19.2 Mbit/s at the guard", e, c.Reason())
	}
}

// TestRecoversAfterDeepCongestion: the link falls to 0.3 Mbit/s for 4 s
// and comes back at 10 Mbit/s, the latency guard is on (8 ms at 30 fps),
// and the receiver adds 1 to 20 ms before it sees each data message (a
// browser busy decoding and drawing). At the low rate the frames are a
// few hundred bytes, so their header-to-data gap is mostly that delay and
// says nothing about the link. The estimate must not be trapped by such
// readings: before the dip it holds at least 30% of the guarded rate (24%
// of 10 Mbit/s), within 10 s after the link recovers it is back at 75% of
// that level, and the queue rule holds in steady state.
func TestRecoversAfterDeepCongestion(t *testing.T) {
	dip := func(t time.Duration) float64 {
		if t >= 10*time.Second && t < 14*time.Second {
			return 300_000
		}
		return 10_000_000
	}
	r := runCfg(t, scenario{capacity: dip, moving: always, length: 40 * time.Second, recvNoise: 20 * time.Millisecond},
		MeasuredConfig(2_000_000, 100_000, 50_000_000, FrameShare(8*time.Millisecond, 30)))
	before := 0.0
	for _, e := range r.est[50:100] {
		before += e / 50
	}
	back := -1
	for i := 140; i < len(r.est); i++ {
		if r.est[i] >= 0.75*before {
			back = i
			break
		}
	}
	var maxQ time.Duration
	for i := range r.queue {
		if !r.nearKey[i] && (i < 100 || i >= 160) {
			maxQ = max(maxQ, r.queue[i])
		}
	}
	t.Logf("estimate %.2f Mbit/s before the dip, %.2f at its end; 75%% of it again %.1f s after it; max queue %v",
		before/1e6, r.est[139]/1e6, float64(back-140)/10, maxQ.Round(time.Millisecond))
	if before < 0.3*0.24*10_000_000 {
		t.Errorf("estimate %.2f Mbit/s before the dip; a busy receiver holds it down", before/1e6)
	}
	if back < 0 || back-140 > 100 {
		t.Errorf("75%% of the level before the dip %d reports after the link recovered", back-140)
	}
	if maxQ > 30*time.Millisecond {
		t.Errorf("queue %v", maxQ)
	}
}

// TestClockSkew runs a link that steps from 4 to 10 Mbit/s at 90 s while
// the receiver's clock runs 300 ppm fast or slow, as it can while ntpd
// slews one of the two clocks. The one-way delay then grows or shrinks by
// 0.3 ms a second with no queue at all. The queue reading must stay near
// 0, and the estimate must follow the step up as fast as without skew.
func TestClockSkew(t *testing.T) {
	cfg := MeasuredConfig(2_000_000, 100_000, 50_000_000, 0)
	sc := scenario{capacity: func(t time.Duration) float64 {
		if t < 90*time.Second {
			return 4_000_000
		}
		return 10_000_000
	}, moving: always, length: 150 * time.Second}
	const step = 900
	base := runCfg(t, sc, cfg)
	want := reach(base, step, 0.75)
	for _, skew := range []float64{3e-4, -3e-4} {
		sc.skew = skew
		r := runCfg(t, sc, cfg)
		var reads []time.Duration
		for i := 400; i < len(r.read); i++ {
			if !r.nearKey[i] && (i < step || i > step+100) {
				reads = append(reads, r.read[i])
			}
		}
		slices.Sort(reads)
		p50, p90 := reads[len(reads)/2], reads[len(reads)*9/10]
		got := reach(r, step, 0.75)
		t.Logf("skew %+.0f ppm: queue reading p50 %v p90 %v; 75%% of 10 Mbit/s %.1f s after the step, %.1f s without skew",
			skew*1e6, p50, p90, float64(got-step)/10, float64(want-step)/10)
		if p90 > 3*time.Millisecond {
			t.Errorf("skew %+.0f ppm: queue reading p90 %v with no queue", skew*1e6, p90)
		}
		if got < 0 || got > want+10 {
			t.Errorf("skew %+.0f ppm: the estimate follows the step up %.1f s late", skew*1e6, float64(got-want)/10)
		}
	}
}
