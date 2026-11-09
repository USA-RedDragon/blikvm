// Package bwe estimates how much bit rate a viewer's link carries without
// queuing, in the style of real-time video calls: it raises the rate while
// the delay stays flat and the encoder has content to fill the rate, cuts
// it quickly when a standing queue, loss or a sender backlog appears, and
// raises it slowly near the rate where congestion was last seen. While the
// encoder sends less than the estimate (a still picture), the estimate is
// held, because a quiet link says nothing about its capacity.
package bwe

import (
	"sort"
	"time"
)

// Config sets up a controller. Rates are in bit/s.
type Config struct {
	// Start is the first estimate. Without a delay detector the estimate
	// never rises above it.
	Start int
	// Min and Max bound the estimate. Max is the user's ceiling.
	Min, Max int
	// QueueTarget is the standing queue delay that counts as congestion.
	// 0 means 10 ms.
	QueueTarget time.Duration
	// DecreaseGap is the shortest time between two decreases. 0 means
	// 500 ms.
	DecreaseGap time.Duration
	// Hold is how long the estimate stays after a decrease. 0 means 1 s.
	Hold time.Duration
	// FastGrowth and SlowGrowth are the growth per second far from and
	// near the rate of the last congestion. 0 means 0.15 and 0.05.
	FastGrowth, SlowGrowth float64
	// StartGrowth is the growth per second until the first congestion,
	// and again once the estimate is well above the rate of the last
	// congestion. 0 means FastGrowth.
	StartGrowth float64
	// UseLinkRate lets the estimate jump to LinkShare of the measured link
	// rate (Feedback.LinkRate) while there is no congestion, at most
	// doubling at once, and keeps it below LinkCap of that rate: the rate of the
	// bottleneck is known, so probing above it would only fill its queue.
	UseLinkRate bool
	LinkShare   float64
	LinkCap     float64
	// FrameShare, if not 0, also keeps the estimate below this share of
	// the measured link rate: a frame of rate/fps bits takes
	// FrameShare/fps seconds on the link, so FrameShare = transfer time
	// times fps bounds the time one frame adds to the latency.
	FrameShare float64
}

// Feedback is what the transport saw since the last update.
type Feedback struct {
	Now time.Time
	// Sent is the rate the sender put out since the last update.
	Sent float64
	// Received is the rate the receiver got or the link rate of the
	// newest report, or 0 if unknown. Decreases start from it.
	Received float64
	// LinkRate is a conservative link rate over the last seconds (see
	// RateWindow), or 0. Jumps and the cap use it.
	LinkRate float64
	// QueueDelay is the standing queue delay: the smallest one-way delay
	// in the interval minus the smallest one-way delay seen recently.
	// HasDelay says it is valid.
	QueueDelay time.Duration
	HasDelay   bool
	// Overuse is an external delay detector (GCC) seeing a rising delay;
	// Underuse is the same detector seeing the queue drain.
	Overuse, Underuse bool
	// Detector says some delay detector reports (HasDelay or a GCC
	// estimator); without one the estimate only recovers up to Start.
	Detector bool
	// Loss is the fraction of lost packets.
	Loss float64
	// Backlog means data is piling up at the sender.
	Backlog bool
}

// Reasons for the last change.
const (
	ReasonStart    = "start"
	ReasonDelay    = "queue delay"
	ReasonOveruse  = "delay rising"
	ReasonLoss     = "loss"
	ReasonBacklog  = "sender backlog"
	ReasonIdle     = "holding: sending less than the estimate"
	ReasonSettle   = "holding after a decrease"
	ReasonDrain    = "holding while the queue drains"
	ReasonProbe    = "probing"
	ReasonLinkRate = "measured link rate"
	ReasonRecover  = "recovering toward the rate carried before"
	ReasonApproach = "probing near the last congestion"
	ReasonCeiling  = "at the ceiling"
	ReasonLinkCap  = "at 95% of the measured link rate"
	ReasonGuard    = "at the latency guard (frame transfer time)"
	ReasonNoDelay  = "no delay feedback: at most the start rate"
)

// Controller is the estimator. It is not safe for concurrent use.
type Controller struct {
	cfg      Config
	est      float64
	last     time.Time
	lastDown time.Time
	mark     float64
	reason   string
	link     float64
	linkAt   time.Time
	// carried holds the rates sent in reports without a queue since the
	// last cut: the link carried them, so a link rate reading below them
	// is wrong. good holds them for recoverWindow across cuts.
	carried, good []rateSample
	// lastQueue is the queue delay of the previous report with delay, so
	// a cut needs a queue in two reports in a row; one late report (the
	// receiver was busy) looks like a large queue that is not there.
	lastQueue time.Duration
}

// New returns a controller.
func New(cfg Config) *Controller {
	if cfg.Min <= 0 {
		cfg.Min = 300_000
	}
	if cfg.Max < cfg.Min {
		cfg.Max = cfg.Min
	}
	if cfg.Start <= 0 {
		cfg.Start = cfg.Max
	}
	cfg.Start = max(cfg.Min, min(cfg.Max, cfg.Start))
	if cfg.QueueTarget <= 0 {
		cfg.QueueTarget = 10 * time.Millisecond
	}
	if cfg.DecreaseGap <= 0 {
		cfg.DecreaseGap = 500 * time.Millisecond
	}
	if cfg.Hold <= 0 {
		cfg.Hold = time.Second
	}
	if cfg.FastGrowth <= 0 {
		cfg.FastGrowth = 0.15
	}
	if cfg.SlowGrowth <= 0 {
		cfg.SlowGrowth = 0.05
	}
	if cfg.StartGrowth <= 0 {
		cfg.StartGrowth = cfg.FastGrowth
	}
	if cfg.LinkShare <= 0 {
		cfg.LinkShare = 0.85
	}
	if cfg.LinkCap <= 0 {
		cfg.LinkCap = 0.95
	}
	return &Controller{cfg: cfg, est: float64(cfg.Start), reason: ReasonStart}
}

// Estimate returns the current estimate in bit/s.
func (c *Controller) Estimate() int { return int(c.est) }

// Reason returns why the estimate last changed or holds.
func (c *Controller) Reason() string { return c.reason }

// SetMax changes the ceiling. A lower ceiling lowers the estimate at
// once; a higher one lets it grow.
func (c *Controller) SetMax(bps int) {
	c.cfg.Max = max(c.cfg.Min, bps)
	if c.est > float64(c.cfg.Max) {
		c.est = float64(c.cfg.Max)
		c.reason = ReasonCeiling
	}
}

// A link rate reading is dropped after linkExpiry without a new one, and
// readings below distrust times a rate carried without a queue in the
// last carriedWindow are not used: a reading made from small or late frames must not hold
// the estimate down, and without a reading the estimate probes.
const (
	linkExpiry    = 2 * time.Second
	carriedWindow = 5 * time.Second
	distrust      = 0.5
	// recoverWindow is how long the highest rate carried without a queue
	// is remembered; below half of it, past the rate of the last cut, the
	// estimate grows by recoverGrowth per second to get back to it.
	recoverWindow = 60 * time.Second
	recoverGrowth = 0.5
	// markStale is how long after a cut its rate stops counting as the
	// link's limit for the recovery growth.
	markStale = 3 * time.Second
)

// Update applies one feedback report and returns the estimate. A cut with
// a measured queue lowers the rate enough to drain that queue in about a
// second, but not below half the measured link rate, so one bad report
// does not make the picture collapse.
func (c *Controller) Update(f Feedback) int {
	dt := 0.0
	if !c.last.IsZero() {
		dt = max(0, min(1, f.Now.Sub(c.last).Seconds()))
	}
	c.last = f.Now
	if c.cfg.UseLinkRate && f.LinkRate > 0 {
		c.link, c.linkAt = f.LinkRate, f.Now
	}
	if c.link > 0 && f.Now.Sub(c.linkAt) > linkExpiry {
		c.link = 0
	}
	target := c.cfg.QueueTarget
	queue := time.Duration(0)
	if f.HasDelay {
		queue = min(f.QueueDelay, c.lastQueue)
		c.lastQueue = f.QueueDelay
	}
	if reason := congestion(f, queue, target); reason != "" {
		c.decrease(f, queue, reason)
		return int(c.est)
	}
	limit, guarded := c.limit(f, queue, target)
	if c.est >= limit {
		c.atLimit(f, limit, guarded)
		return int(c.est)
	}
	if c.holds(f, queue, target) {
		return int(c.est)
	}
	if c.cfg.UseLinkRate && f.LinkRate > 0 && c.est < c.cfg.LinkShare*f.LinkRate {
		c.est = min(limit, c.cfg.LinkShare*f.LinkRate, 2*c.est)
		c.reason = ReasonLinkRate
		return int(c.est)
	}
	c.grow(f, limit, dt)
	return int(c.est)
}

// congestion returns the reason to cut the estimate, or "".
func congestion(f Feedback, queue, target time.Duration) string {
	switch {
	case f.Backlog:
		return ReasonBacklog
	case f.HasDelay && queue >= target:
		return ReasonDelay
	case f.Loss > 0.1:
		return ReasonLoss
	case f.Overuse:
		return ReasonOveruse
	}
	return ""
}

// decrease cuts the estimate for reason unless the last cut is too recent.
func (c *Controller) decrease(f Feedback, queue time.Duration, reason string) {
	severe := f.Backlog || (f.HasDelay && queue >= 4*c.cfg.QueueTarget)
	gap := c.cfg.DecreaseGap
	if severe {
		gap /= 2
	}
	if !c.lastDown.IsZero() && f.Now.Sub(c.lastDown) < gap {
		return
	}
	base := c.est
	if f.Received > 0 {
		base = min(base, f.Received)
	} else if f.Sent > 0.5*c.est {
		base = min(base, f.Sent)
	}
	factor := 0.85
	switch {
	case f.HasDelay:
		factor = max(0.5, 0.9-queue.Seconds())
	case severe:
		factor = 0.7
	}
	floor := float64(c.cfg.Min)
	if f.Received > 0 && f.HasDelay {
		floor = max(floor, 0.5*f.Received)
	}
	c.mark = base
	c.carried = c.carried[:0]
	c.est = max(floor, base*factor)
	c.lastDown = f.Now
	c.reason = reason
}

// limit records the rates carried without a queue and returns the
// highest estimate allowed now, and whether the latency guard sets it.
func (c *Controller) limit(f Feedback, queue, target time.Duration) (float64, bool) {
	limit := float64(c.cfg.Max)
	if !f.Detector {
		limit = min(limit, float64(c.cfg.Start))
	}
	if f.HasDelay && queue < target/2 && f.Sent > 0 {
		c.carried = append(c.carried, rateSample{f.Now, f.Sent})
		c.good = append(c.good, rateSample{f.Now, f.Sent})
	}
	carried := 0.0
	c.carried = dropOlder(c.carried, f.Now, carriedWindow)
	c.good = dropOlder(c.good, f.Now, recoverWindow)
	for _, x := range c.carried {
		carried = max(carried, x.r)
	}
	guarded := false
	if c.link > 0 && c.link >= distrust*carried {
		limit = max(min(limit, c.cfg.LinkCap*c.link), float64(c.cfg.Min))
		if g := c.cfg.FrameShare * c.link; c.cfg.FrameShare > 0 && g < limit {
			limit, guarded = max(g, float64(c.cfg.Min)), true
		}
	}
	return limit, guarded
}

// atLimit sets the estimate to limit and says which bound set it.
func (c *Controller) atLimit(f Feedback, limit float64, guarded bool) {
	c.est = limit
	c.reason = ReasonCeiling
	if c.link > 0 && limit < float64(c.cfg.Max) {
		c.reason = ReasonLinkCap
	}
	if guarded {
		c.reason = ReasonGuard
	}
	if !f.Detector && limit < float64(c.cfg.Max) {
		c.reason = ReasonNoDelay
	}
}

// holds reports whether the estimate must hold: the queue drains, the
// sender sends less than the estimate, or a cut is recent.
func (c *Controller) holds(f Feedback, queue, target time.Duration) bool {
	switch {
	case f.Underuse || (f.HasDelay && queue > target/2):
		c.reason = ReasonDrain
	case f.Sent < 0.6*c.est:
		c.reason = ReasonIdle
	case !c.lastDown.IsZero() && f.Now.Sub(c.lastDown) < c.cfg.Hold:
		c.reason = ReasonSettle
	default:
		return false
	}
	return true
}

// grow raises the estimate toward limit for dt seconds.
func (c *Controller) grow(f Feedback, limit, dt float64) {
	recent := 0.0
	for _, x := range c.good {
		recent = max(recent, x.r)
	}
	growth := c.cfg.FastGrowth
	c.reason = ReasonProbe
	stale := !c.lastDown.IsZero() && f.Now.Sub(c.lastDown) >= markStale
	switch {
	case c.est < 0.5*recent && stale:
		growth = max(c.cfg.StartGrowth, recoverGrowth)
		c.reason = ReasonRecover
	case c.mark > 0 && c.est > 0.8*c.mark && c.est < 1.15*c.mark:
		growth = c.cfg.SlowGrowth
		c.reason = ReasonApproach
	case c.mark == 0 || c.est >= 1.15*c.mark:
		growth = c.cfg.StartGrowth
	}
	c.est = min(limit, c.est*(1+growth*dt))
}

// DelayTracker turns one-way delay samples, whose clock offset is
// unknown, into a standing queue delay: the smallest delay of each report
// minus the smallest delay of the last Window. A queue that empties
// within a report interval, such as one large frame on a link with spare
// capacity, does not count.
//
// The two clocks also run at slightly different rates (ntpd slews a
// clock by up to 500 ppm), so with no queue the delay drifts by up to a
// millisecond a second; the smallest delay of 30 s ago would then make a
// steady queue of drift times 30 s appear. The tracker takes the smallest
// delay of every 5 s over the last 2 minutes, estimates the drift as the
// median slope between them (Theil-Sen, so a queue that stands for less
// than about a third of that time does not move it), and moves the old
// samples by the drift before it takes the base. Jitter and real queues
// change the delay within seconds and are not taken for drift.
type DelayTracker struct {
	// Window is how long the base delay is remembered. 0 means 30 s.
	Window time.Duration
	s      []delaySample
	// buckets holds the smallest sample of each driftBucket, the last one
	// still open; drift is their median slope, updated when one closes.
	buckets []delaySample
	epoch   time.Time
	drift   float64
}

type delaySample struct {
	t time.Time
	d time.Duration
}

const (
	driftBucket  = 5 * time.Second
	driftHistory = 2 * time.Minute
	// driftPairGap is the shortest time between two buckets whose slope
	// counts; shorter pairs mostly measure jitter.
	driftPairGap = 10 * time.Second
	// driftMin is how many closed buckets the estimate needs.
	driftMin = 6
	// maxDrift bounds the estimate: two clocks that ntpd slews in opposite
	// directions at its 500 ppm limit.
	maxDrift = 1e-3
)

// Add records the smallest one-way delay of a report received at now and
// returns the standing queue delay.
func (d *DelayTracker) Add(now time.Time, minDelay time.Duration) time.Duration {
	w := d.Window
	if w <= 0 {
		w = 30 * time.Second
	}
	cut := 0
	for cut < len(d.s) && now.Sub(d.s[cut].t) > w {
		cut++
	}
	d.s = append(d.s[cut:], delaySample{now, minDelay})
	d.addBucket(now, minDelay)
	base := minDelay
	for _, x := range d.s {
		base = min(base, x.d+time.Duration(d.drift*float64(now.Sub(x.t))))
	}
	return minDelay - base
}

// Drift returns the estimated rate at which the delay drifts with no
// queue, in seconds per second (3e-4 is 300 ppm).
func (d *DelayTracker) Drift() float64 { return d.drift }

func (d *DelayTracker) addBucket(now time.Time, delay time.Duration) {
	if d.epoch.IsZero() {
		d.epoch = now
	}
	open := d.epoch.Add(now.Sub(d.epoch).Truncate(driftBucket))
	if n := len(d.buckets); n > 0 && !d.buckets[n-1].t.Before(open) {
		if delay < d.buckets[n-1].d {
			d.buckets[n-1] = delaySample{now, delay}
		}
		return
	}
	cut := 0
	for cut < len(d.buckets) && now.Sub(d.buckets[cut].t) > driftHistory {
		cut++
	}
	d.buckets = d.buckets[cut:]
	d.drift = medianSlope(d.buckets)
	d.buckets = append(d.buckets, delaySample{now, delay})
}

func medianSlope(b []delaySample) float64 {
	if len(b) < driftMin {
		return 0
	}
	var slopes []float64
	for i := range b {
		for j := i + 1; j < len(b); j++ {
			if dt := b[j].t.Sub(b[i].t); dt >= driftPairGap {
				slopes = append(slopes, float64(b[j].d-b[i].d)/float64(dt))
			}
		}
	}
	if len(slopes) == 0 {
		return 0
	}
	sort.Float64s(slopes)
	m := slopes[len(slopes)/2]
	if len(slopes)%2 == 0 {
		m = (m + slopes[len(slopes)/2-1]) / 2
	}
	return max(-maxDrift, min(maxDrift, m))
}

// MeasuredConfig returns the settings for a transport that measures the
// queue and the link rate from receiver feedback (both blikvmd
// transports): the estimate jumps to 90% of the measured link rate, then
// probes slowly.
//
// frameShare is the latency guard (see Config.FrameShare); 0 turns it off.
func MeasuredConfig(start, minRate, maxRate int, frameShare float64) Config {
	return Config{Start: start, Min: minRate, Max: maxRate, UseLinkRate: true, LinkShare: 0.9, FrameShare: frameShare}
}

// FrameShare returns Config.FrameShare for a frame transfer time limit at
// fps frames a second.
func FrameShare(transfer time.Duration, fps int) float64 {
	if transfer <= 0 || fps <= 0 {
		return 0
	}
	return transfer.Seconds() * float64(fps)
}

func dropOlder(v []rateSample, now time.Time, window time.Duration) []rateSample {
	cut := 0
	for cut < len(v) && now.Sub(v[cut].t) > window {
		cut++
	}
	return v[cut:]
}
