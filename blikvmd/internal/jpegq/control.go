package jpegq

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Writer loads the tables of a quality (Stock or one of Qualities) into
// the chip.
type Writer interface {
	Write(ctx context.Context, q int) error
}

// Options tune the controller. The zero value of a field means its default.
type Options struct {
	// FPS is the most frames a second an MJPEG viewer gets (video.fps);
	// 0 means the captured rate.
	FPS int
	// DeviceFPS returns the rate the capture device was opened at, or 0.
	DeviceFPS func() int
	// Utilization is the share of the slowest viewer's link rate that
	// the frames may use at FPS. Default 0.6: a frame then takes 60% of a
	// frame interval to cross the link.
	Utilization float64
	// MaxFrame is the largest frame the controller lets a higher quality
	// predict, from the largest frame of the last 10 s. Default 512 KiB.
	MaxFrame int
	// HardFrame is a frame size that makes the controller step down at
	// once. Default 640 KiB. The chip hangs at about 1 MiB.
	HardFrame int
	// IdleStock is how long after the last MJPEG viewer leaves the chip
	// goes back to its stock tables. Default 10 s.
	IdleStock time.Duration
	Log       *slog.Logger
	Now       func() time.Time
}

func (o *Options) defaults() {
	if o.Utilization <= 0 {
		o.Utilization = 0.6
	}
	if o.MaxFrame <= 0 {
		o.MaxFrame = 512 << 10
	}
	if o.HardFrame <= 0 {
		o.HardFrame = 640 << 10
	}
	if o.IdleStock <= 0 {
		o.IdleStock = 10 * time.Second
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.DeviceFPS == nil {
		o.DeviceFPS = func() int { return 0 }
	}
}

// Timing of the controller.
const (
	tick = 250 * time.Millisecond
	// sizeWindow is the window of the typical frame size, maxWindow the
	// window of the largest frame, linkWindow the window of a link rate.
	sizeWindow = 3 * time.Second
	maxWindow  = 10 * time.Second
	linkWindow = 1500 * time.Millisecond
	// linkMinSamples is how many of the newest link samples count even if
	// they are older than linkWindow, up to linkKeep: a still picture
	// sends a frame or two a second.
	linkMinSamples = 5
	linkKeep       = 10 * time.Second
	// settle is the least time between two steps up, so the frames of the
	// last step are measured first.
	settle = 2 * time.Second
	// verifyFrames is how many frames after a write may still show other
	// tables before the write counts as failed.
	verifyFrames = 50
	// fpsCapFor is how long a step down for the frame rate keeps the
	// quality below the step.
	fpsCapFor = 60 * time.Second
	// minSamples is the least number of frames in sizeWindow a decision
	// needs.
	minSamples = 8
	// A step down within upRevert of a step up holds the next step up for
	// twice as long as the last hold (8 s first, upHoldMax at most); the
	// hold resets after upHoldMax without one.
	upRevert = 10 * time.Second
	// stockTries is how often the stock tables are written again after the
	// control turned off, while frames show other tables.
	stockTries = 3
	upHoldMax  = 60 * time.Second
)

// Hysteresis: a step up needs the predicted frame to fit upFit of the
// budget, a step down happens above the budget and goes to downFit of it.
const (
	upFit   = 0.8
	downFit = 0.85
)

// Unknown qualities of a frame: tables that are being written (a mix of
// two) or that the controller did not write.
const (
	tagMixed = -1
	tagOther = -2
)

// sizeFactor is the frame size at a quality relative to the stock tables,
// for the same picture. From a 1080p capture of a game, a desktop and
// noise, encoded with libjpeg at the card's 4:2:2 (tools in the README);
// the card measured 1.5 at 90 on the game.
func sizeFactor(q int) float64 {
	switch {
	case q == Stock:
		return 1
	case q <= 60:
		return 0.77
	case q <= 65:
		return 0.85
	case q <= 70:
		return 0.9
	case q <= 75:
		return 0.95
	case q <= 80:
		return 1.07
	case q <= 85:
		return 1.27
	default:
		return 1.5
	}
}

type frameSample struct {
	t    time.Time
	size int
	q    int
}

type linkSample struct {
	t          time.Time
	bps        float64
	appLimited bool
}

// Link is one MJPEG viewer's connection.
type Link struct {
	c       *Controller
	samples []linkSample
}

// Status is the controller's state for /api/status.
type Status struct {
	// Quality is the quality of the frames: 0 for the stock tables, -2
	// for tables the controller did not write.
	Quality  int     `json:"quality"`
	Target   int     `json:"target"`
	Reason   string  `json:"reason,omitempty"`
	LinkBps  float64 `json:"link_bps,omitempty"`
	Budget   int     `json:"budget,omitempty"`
	P90      int     `json:"frame_p90,omitempty"`
	Disabled string  `json:"disabled,omitempty"`
	Writes   int     `json:"writes"`
}

// Controller picks the chip's quality from the frames it sees and the
// link rates of the MJPEG viewers, and writes the tables.
type Controller struct {
	w   Writer
	opt Options
	tab []qTables

	mu         sync.Mutex
	links      map[*Link]struct{}
	frames     []frameSample
	cur        int
	seen       bool
	target     int
	writing    bool
	stockTries int
	pending    bool
	pendingAt  time.Time
	pendingN   int
	fails      int
	lastChange time.Time
	lastUp     time.Time
	upHold     time.Duration
	holdUntil  time.Time
	lastViewer time.Time
	fpsCap     int
	fpsCapEnd  time.Time
	disabled   string
	reason     string
	link       float64
	budget     int
	p90        int
	writes     int
}

type qTables struct {
	q int
	t Tables
}

// New returns a controller that writes with w.
func New(w Writer, opt Options) *Controller {
	opt.defaults()
	c := &Controller{w: w, opt: opt, links: map[*Link]struct{}{}, cur: tagOther, target: tagOther}
	c.tab = append(c.tab, qTables{Stock, StockTables()})
	for _, q := range Qualities {
		c.tab = append(c.tab, qTables{q, ForQuality(q)})
	}
	return c
}

// Join registers an MJPEG viewer.
func (c *Controller) Join() *Link {
	l := &Link{c: c}
	c.mu.Lock()
	c.links[l] = struct{}{}
	c.mu.Unlock()
	return l
}

// Leave unregisters the viewer.
func (l *Link) Leave() {
	c := l.c
	c.mu.Lock()
	delete(c.links, l)
	if len(c.links) == 0 {
		c.lastViewer = c.opt.Now()
	}
	c.mu.Unlock()
}

// Sample records a delivery rate of the viewer's connection in bit/s.
// appLimited marks a rate measured while the sender had nothing to send,
// which is only a lower bound of the link rate.
func (l *Link) Sample(bps float64, appLimited bool) {
	if bps <= 0 {
		return
	}
	c := l.c
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.opt.Now()
	l.samples = append(l.samples, linkSample{now, bps, appLimited})
	i := 0
	for i < len(l.samples) && now.Sub(l.samples[i].t) > linkKeep {
		i++
	}
	l.samples = l.samples[i:]
}

// rate is the link estimate: the median of the rates measured while the
// sender was busy in the last linkWindow (or of the last linkMinSamples),
// but at least the highest lower bound. lower reports
// that only lower bounds were measured.
func (l *Link) rate(now time.Time) (bps float64, lower, ok bool) {
	var busy []float64
	low := 0.0
	recent := 0
	for i := len(l.samples) - 1; i >= 0; i-- {
		age := now.Sub(l.samples[i].t)
		if age > linkKeep || age > linkWindow && recent >= linkMinSamples {
			break
		}
		recent++
	}
	for _, s := range l.samples[len(l.samples)-recent:] {
		if s.appLimited {
			low = max(low, s.bps)
		} else {
			busy = append(busy, s.bps)
		}
	}
	if len(busy) == 0 {
		return low, true, low > 0
	}
	slices.Sort(busy)
	return max(busy[len(busy)/2], low), false, true
}

// Frame records a captured frame. It is called for every frame the device
// delivers, before frames are dropped for viewers.
func (c *Controller) Frame(data []byte) {
	t, ok := DQT(data)
	q := tagMixed
	if ok {
		for _, e := range c.tab {
			if e.t == t {
				q = e.q
				break
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.opt.Now()
	c.frames = append(c.frames, frameSample{now, len(data), q})
	i := 0
	for i < len(c.frames) && now.Sub(c.frames[i].t) > maxWindow {
		i++
	}
	c.frames = c.frames[i:]
	if c.writing {
		c.frames[len(c.frames)-1].q = tagMixed
		return
	}
	if q == tagMixed {
		q = tagOther
		c.frames[len(c.frames)-1].q = tagMixed
	}
	c.cur = q
	c.seen = true
	if c.pending {
		if q == c.target {
			c.pending = false
			c.fails = 0
		} else {
			c.pendingN++
		}
	}
}

func (c *Controller) runningLocked(now time.Time) bool {
	return len(c.frames) > 0 && now.Sub(c.frames[len(c.frames)-1].t) < time.Second
}

// Status returns the state.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Status{Quality: c.cur, Target: c.target, Reason: c.reason, LinkBps: c.link, Budget: c.budget,
		P90: c.p90, Disabled: c.disabled, Writes: c.writes}
}

// Run controls the quality until ctx ends, then writes the stock tables
// if the frames showed others. The chip ignores writes while it does not
// capture, so all writes wait for frames; tables left behind by a stop
// stay until the next capture.
func (c *Controller) Run(ctx context.Context) {
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			c.restore(ctx)
			return
		case <-t.C:
			c.Step(ctx)
		}
	}
}

func (c *Controller) restore(ctx context.Context) {
	c.mu.Lock()
	need := c.disabled == "" && c.seen && c.cur != Stock && c.runningLocked(c.opt.Now())
	c.mu.Unlock()
	if !need {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := c.w.Write(wctx, Stock); err != nil {
		c.opt.Log.Warn("could not restore the capture chip's stock JPEG tables", "err", err)
		return
	}
	c.opt.Log.Info("capture chip back to its stock JPEG tables")
}

// Step makes one decision and runs the write it asks for. Run calls it
// every 250 ms.
func (c *Controller) Step(ctx context.Context) {
	q, why, ok := c.next(ctx)
	if !ok {
		return
	}
	c.write(ctx, q, why)
}

func (c *Controller) write(ctx context.Context, q int, why string) {
	c.opt.Log.Info("capture JPEG quality", "quality", qName(q), "reason", why)
	c.mu.Lock()
	c.writing = true
	c.mu.Unlock()
	err := c.w.Write(ctx, q)
	c.mu.Lock()
	c.writing = false
	c.writes++
	if err != nil {
		off := c.disabled != ""
		c.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		if off {
			c.opt.Log.Warn("could not restore the capture chip's stock JPEG tables", "err", err)
			return
		}
		c.fail(ctx, "writing the tables failed: "+err.Error())
		return
	}
	c.pending, c.pendingAt, c.pendingN = true, c.opt.Now(), 0
	c.mu.Unlock()
}

// fail writes the stock tables and stops the controller. The write runs
// even if ctx has ended. If the frames still show other tables, next
// writes the stock tables again while the chip captures.
func (c *Controller) fail(ctx context.Context, why string) {
	c.mu.Lock()
	c.disabled = why
	c.pending = false
	c.target = Stock
	c.writing = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.writing = false
		c.mu.Unlock()
	}()
	c.opt.Log.Warn("capture JPEG quality control off; back to the stock tables", "reason", why)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.w.Write(wctx, Stock); err != nil {
		c.opt.Log.Warn("could not restore the capture chip's stock JPEG tables", "err", err)
	}
}

func qName(q int) any {
	if q == Stock {
		return "stock"
	}
	return q
}

// next returns the quality to write, if any.
func (c *Controller) next(ctx context.Context) (int, string, bool) {
	c.mu.Lock()
	now := c.opt.Now()
	if c.disabled != "" {
		if c.pending && c.pendingN >= verifyFrames {
			c.pending = false
		}
		retry := c.seen && !c.pending && c.cur != Stock && c.stockTries < stockTries && c.runningLocked(now)
		if retry {
			c.stockTries++
			c.target = Stock
		}
		c.mu.Unlock()
		return Stock, "quality control is off", retry
	}
	if !c.seen {
		c.mu.Unlock()
		return 0, "", false
	}
	if c.pending {
		if c.pendingN < verifyFrames {
			c.mu.Unlock()
			return 0, "", false
		}
		c.fails++
		c.pending = false
		if c.fails >= 2 {
			c.mu.Unlock()
			c.fail(ctx, "the frames do not show the tables written to the chip")
			return 0, "", false
		}
		q := c.target
		c.mu.Unlock()
		return q, "the frames do not show the new tables yet; writing again", true
	}
	in := c.inputs(now)
	q, why := decide(in)
	c.reason = why
	if q == in.q {
		c.mu.Unlock()
		return 0, "", false
	}
	if in.fpsLow && q < in.q {
		c.fpsCap, c.fpsCapEnd = q, now.Add(fpsCapFor)
	}
	if rank(q) > rank(in.q) {
		c.lastUp = now
	} else if now.Sub(c.lastUp) < upRevert {
		c.upHold = min(max(2*c.upHold, settle*4), upHoldMax)
		c.holdUntil = now.Add(c.upHold)
	}
	c.target = q
	c.lastChange = now
	c.mu.Unlock()
	return q, why, true
}

// inputs is what decide uses.
type inputs struct {
	q       int // quality of the frames (Stock, a quality, or tagMixed)
	viewers int
	idle    time.Duration // since the last viewer left
	running bool          // frames arrive
	link    float64       // slowest viewer's link rate in bit/s, 0 unknown
	// linkLower marks a link rate that is only a lower bound.
	linkLower bool
	fps       float64 // frames a second sent to a viewer
	p90       float64 // 90th percentile frame size in sizeWindow, in stock-equivalent bytes
	maxSize   float64 // largest frame in maxWindow, in stock-equivalent bytes
	last      int     // size of the newest frame in bytes
	samples   int
	settled   bool // the last change is settle old and no hold is on
	fpsLow    bool // the capture runs below the rate the viewers need
	fpsCap    int  // highest quality allowed, or 0
	opt       *Options
}

func (c *Controller) inputs(now time.Time) inputs {
	if c.upHold > 0 && now.Sub(c.holdUntil) > upHoldMax {
		c.upHold = 0
	}
	in := inputs{q: c.cur, viewers: len(c.links), opt: &c.opt,
		settled: now.Sub(c.lastChange) >= settle && !now.Before(c.holdUntil)}
	if in.viewers == 0 {
		in.idle = now.Sub(c.lastViewer)
	}
	link := 0.0
	known := true
	for l := range c.links {
		r, lower, ok := l.rate(now)
		if !ok {
			known = false
			continue
		}
		if link == 0 || r < link {
			link, in.linkLower = r, lower
		}
	}
	if known {
		in.link = link
	}
	c.link = in.link
	n2s := 0
	var span time.Duration
	for i := len(c.frames) - 1; i >= 0; i-- {
		f := c.frames[i]
		age := now.Sub(f.t)
		if age > 2*time.Second || f.q != c.cur {
			break
		}
		span = age
		n2s++
	}
	var norm []float64
	for _, f := range c.frames {
		age := now.Sub(f.t)
		if f.q == tagMixed {
			continue
		}
		s := float64(f.size) / sizeFactor(f.q)
		in.maxSize = max(in.maxSize, s)
		if age <= sizeWindow {
			norm = append(norm, s)
		}
	}
	if len(c.frames) > 0 {
		f := c.frames[len(c.frames)-1]
		in.last = f.size
		in.running = now.Sub(f.t) < time.Second
	}
	in.samples = len(norm)
	if len(norm) > 0 {
		slices.Sort(norm)
		in.p90 = norm[len(norm)*9/10]
	}
	captured := 0.0
	if span > 0 {
		captured = float64(n2s) / span.Seconds()
	}
	in.fps = float64(c.opt.FPS)
	if in.fps <= 0 {
		in.fps = max(captured, 1)
	}
	if dev := float64(c.opt.DeviceFPS()); dev > 0 && span >= time.Second {
		need := min(dev, in.fps*1.1)
		in.fpsLow = captured < 0.9*need
	}
	if now.Before(c.fpsCapEnd) {
		in.fpsCap = c.fpsCap
	}
	c.p90 = int(in.p90 * sizeFactor(max(in.q, Stock)))
	c.budget = 0
	if in.link > 0 {
		c.budget = int(c.opt.Utilization * in.link / 8 / in.fps)
	}
	return in
}

// rank orders qualities; the stock tables rank as 75.
func rank(q int) int {
	if q == Stock {
		return 75
	}
	return q
}

// decide returns the quality the chip should have and why. It returns
// in.q to keep the current one.
func decide(in inputs) (int, string) {
	if !in.running {
		return in.q, "no frames"
	}
	if in.viewers == 0 {
		if in.q != Stock && (in.idle >= in.opt.IdleStock || in.q == tagOther) {
			return Stock, "no MJPEG viewer"
		}
		return in.q, "no MJPEG viewer"
	}
	if in.q == tagOther {
		return 75, "the chip has tables of unknown quality"
	}
	pred := func(q int) float64 { return in.p90 * sizeFactor(q) }
	predMax := func(q int) float64 { return in.maxSize * sizeFactor(q) }
	highestUnder := func(budget float64) int {
		best := Qualities[0]
		for _, q := range Qualities {
			if pred(q) <= budget && predMax(q) <= float64(in.opt.MaxFrame) {
				best = q
			}
		}
		return best
	}
	if in.last > in.opt.HardFrame && rank(in.q) > 75 {
		return min(highestUnder(1e18), 75), "a frame is near the chip's frame buffer limit"
	}
	if in.samples < minSamples {
		return in.q, "measuring the frames"
	}
	if in.fpsLow && rank(in.q) > 75 {
		return stepDown(in.q), "the capture runs below the frame rate"
	}
	if in.link <= 0 {
		return in.q, "measuring the link"
	}
	budget := in.opt.Utilization * in.link / 8 / in.fps
	if !in.linkLower && pred(in.q) > budget || predMax(in.q) > float64(in.opt.MaxFrame) && rank(in.q) > 75 {
		q := highestUnder(downFit * budget)
		if in.linkLower {
			q = highestUnder(1e18)
		}
		if rank(q) < rank(in.q) {
			return q, "frames are too large for the link"
		}
		return in.q, "lowest quality"
	}
	up := stepUp(in.q)
	if up == in.q {
		return in.q, "highest quality"
	}
	if in.fpsCap > 0 && rank(up) > in.fpsCap {
		return in.q, "held below the quality that slowed the capture"
	}
	if !in.settled {
		return in.q, "measuring the last step"
	}
	if pred(up) > upFit*budget {
		return in.q, "the link has no room for more"
	}
	if predMax(up) > float64(in.opt.MaxFrame) {
		return in.q, "larger frames would near the chip's limit"
	}
	return up, "the link has room"
}

func stepUp(q int) int {
	r := rank(q)
	for _, x := range Qualities {
		if x > r {
			return x
		}
	}
	return q
}

func stepDown(q int) int {
	r := rank(q)
	for i := len(Qualities) - 1; i >= 0; i-- {
		if Qualities[i] < r {
			return Qualities[i]
		}
	}
	return q
}
