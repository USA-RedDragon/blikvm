// Package ratectl chooses the frame type and QP of each H.264 frame for a
// target bit rate.
//
// The model: a frame coded at QP q takes about c * 2^(-q/6) bits, where c
// is the complexity of the frame type, learned from the frames already
// coded. A leaky bucket at the target rate tracks how far the sent bits
// run ahead of the rate: it fills with each frame and drains at the target
// rate. The budget of a P frame falls below the rate as soon as the bucket
// holds more than a few milliseconds, so a large frame is paid back by the
// next frames and does not leave a queue on a link that runs near the
// target rate. No single frame (IDR frames and refinement steps included)
// is planned larger than Burst at the target rate. QP rises at once when a
// frame comes out larger than planned, and falls by at most MaxFall per
// frame. On a still picture every P frame refines the previous one, so
// the QP walks down to QPMin, spending the target rate, and then the
// controller sends frames in which every macroblock is skipped. A
// refinement step from QP r to q costs about c * 2^(-q/6) * (1 - 2^((q-r)/6))
// bits, where c is the intra complexity of the picture.
package ratectl

import (
	"math"
	"time"
)

// FrameType is the kind of frame to send.
type FrameType int

// Frame types.
const (
	P FrameType = iota
	IDR
	// Skip is a P frame in which every macroblock is skipped. It repeats
	// the reference and costs a few bytes.
	Skip
)

func (t FrameType) String() string {
	switch t {
	case IDR:
		return "idr"
	case Skip:
		return "skip"
	}
	return "p"
}

// Config holds the controller settings.
type Config struct {
	// Bitrate is the target rate in bits per second.
	Bitrate int
	// FPS is the nominal frame rate.
	FPS float64
	// Pixels is the picture size in pixels, for the first estimates.
	Pixels int
	// Buffer is the bucket size at the target rate; frames are skipped
	// while it is full. 0 means 500 ms.
	Buffer time.Duration
	// Burst is the largest planned frame, as time at the target rate.
	// It bounds the delay one frame adds on a link that runs at the
	// target rate. 0 means 100 ms.
	Burst time.Duration
	// QPMin and QPMax bound the QP.
	QPMin, QPMax int
	// MaxFall is how far the QP may fall from one frame to the next. 0
	// means 3.
	MaxFall int
	// IDRInterval forces an IDR frame this often. 0 sends IDR frames only
	// at the start and on request.
	IDRInterval time.Duration
	// Retries is how often a frame that came out too large is coded again
	// at a higher QP. Negative means none; 0 means 1.
	Retries int
}

// Decision says how to code one frame.
type Decision struct {
	Type FrameType
	QP   int
	// Wide asks for the wider motion search; set after a frame with much
	// change, where motion is likely large.
	Wide bool
	// Attempt counts retries of the same frame, from 0.
	Attempt int
	// Budget is the planned size in bits.
	Budget int
	// Refine marks a P frame that only refines a still picture, from the
	// QP of the previous frame by Step.
	Refine bool
	Step   int
}

// Stats describes the controller state.
type Stats struct {
	Bitrate    int     `json:"bitrate"`
	QP         int     `json:"qp"`
	BufferFill float64 `json:"buffer_fill"`
	Frames     uint64  `json:"frames"`
	IDRs       uint64  `json:"idrs"`
	Skips      uint64  `json:"skips"`
	Retries    uint64  `json:"retries"`
}

// Controller is the rate controller. It is not safe for concurrent use.
type Controller struct {
	cfg      Config
	rate     float64
	full     float64
	last     time.Time
	now      time.Time
	interval float64
	qp       int
	haveRef  bool
	cI, cP   float64
	cR       float64
	wantIDR  bool
	lastIDR  time.Time
	coded    bool
	changed  bool
	lastBig  bool
	stats    Stats
}

// New returns a controller. The first frame is an IDR frame.
func New(cfg Config) *Controller {
	if cfg.FPS <= 0 {
		cfg.FPS = 30
	}
	if cfg.Buffer <= 0 {
		cfg.Buffer = 500 * time.Millisecond
	}
	if cfg.Burst <= 0 {
		cfg.Burst = 100 * time.Millisecond
	}
	if cfg.MaxFall <= 0 {
		cfg.MaxFall = 3
	}
	if cfg.Retries == 0 {
		cfg.Retries = 1
	}
	if cfg.Retries < 0 {
		cfg.Retries = 0
	}
	if cfg.QPMax <= 0 || cfg.QPMax > 51 {
		cfg.QPMax = 51
	}
	if cfg.QPMin < 0 {
		cfg.QPMin = 0
	}
	if cfg.QPMin > cfg.QPMax {
		cfg.QPMin = cfg.QPMax
	}
	if cfg.Pixels <= 0 {
		cfg.Pixels = 1920 * 1080
	}
	c := &Controller{cfg: cfg, rate: float64(cfg.Bitrate), interval: 1 / cfg.FPS}
	c.cI = 6 * float64(cfg.Pixels)
	c.cP = c.cI / 8
	c.cR = c.cI
	c.qp = (cfg.QPMin + cfg.QPMax) / 2
	return c
}

// SetBitrate changes the target rate.
func (c *Controller) SetBitrate(bps int) {
	if bps > 0 {
		c.rate = float64(bps)
	}
}

// Bitrate returns the target rate.
func (c *Controller) Bitrate() int { return int(c.rate) }

// RequestIDR makes the next coded frame an IDR frame.
func (c *Controller) RequestIDR() { c.wantIDR = true }

// Reset forgets the reference, so the next frame is an IDR frame, and
// keeps the learned complexities.
func (c *Controller) Reset() { c.haveRef = false }

func (c *Controller) bucket() float64 { return c.rate * c.cfg.Buffer.Seconds() }

func (c *Controller) burst() float64 { return c.rate * c.cfg.Burst.Seconds() }

// pMultiplier scales the P frame budget by the bucket fill in seconds of
// the target rate: 1.2 when empty, 1 at 25 ms, and 0.2 at 125 ms.
func (c *Controller) pMultiplier() float64 {
	ahead := c.full / max(1, c.rate)
	return max(0.1, min(1.2, 1.2-8*ahead))
}

func (c *Controller) qpFor(cx, budget float64) int {
	if budget < 1 {
		budget = 1
	}
	return int(math.Ceil(6 * math.Log2(cx/budget)))
}

func (c *Controller) clamp(q int) int {
	return max(c.cfg.QPMin, min(c.cfg.QPMax, q))
}

// Plan decides how to code the frame captured at now. changed is false
// when the input is known to equal the previous frame's input.
func (c *Controller) Plan(now time.Time, changed bool) Decision {
	if !c.last.IsZero() {
		dt := now.Sub(c.last).Seconds()
		dt = max(0, min(1, dt))
		c.full = max(0, c.full-c.rate*dt)
		nominal := 1 / c.cfg.FPS
		c.interval += 0.1 * (max(nominal/4, min(4*nominal, dt)) - c.interval)
	}
	c.last = now
	c.now = now
	c.changed = changed
	frame := c.rate * c.interval
	bucket := c.bucket()
	idr := !c.haveRef || c.wantIDR ||
		(c.cfg.IDRInterval > 0 && now.Sub(c.lastIDR) >= c.cfg.IDRInterval)
	if idr {
		budget := max(2*frame, min(c.burst(), bucket-c.full))
		return Decision{Type: IDR, QP: c.clamp(c.qpFor(c.cI, budget)), Budget: int(budget)}
	}
	if c.full > bucket {
		return Decision{Type: Skip, QP: c.qp}
	}
	budget := frame * c.pMultiplier()
	if !changed && c.coded {
		return c.refine(budget)
	}
	q := c.qpFor(c.cP, budget)
	q = c.clamp(max(q, c.qp-c.cfg.MaxFall))
	return Decision{Type: P, QP: q, Wide: c.lastBig, Budget: int(budget)}
}

func refineFactor(q, step int) float64 {
	return math.Exp2(-float64(q)/6) * (1 - math.Exp2(-float64(step)/6))
}

// refine plans a frame for a still picture whose reference was coded at
// c.qp: the largest step down that fits the budget. If even one step does
// not fit, one step is still taken once the bucket is nearly empty, but
// never planned above Burst, so a still picture refines at about the
// target rate without a burst that would delay the next change.
func (c *Controller) refine(budget float64) Decision {
	if c.qp <= c.cfg.QPMin {
		return Decision{Type: Skip, QP: c.qp}
	}
	for s := min(c.cfg.MaxFall, c.qp-c.cfg.QPMin); s >= 1; s-- {
		if cost := c.cR * refineFactor(c.qp-s, s); cost <= budget {
			return Decision{Type: P, QP: c.qp - s, Budget: int(max(cost, budget/4)), Refine: true, Step: s}
		}
	}
	if cost := c.cR * refineFactor(c.qp-1, 1); c.full < c.burst()/4 && cost <= c.burst() {
		return Decision{Type: P, QP: c.qp - 1, Budget: int(cost), Refine: true, Step: 1}
	}
	return Decision{Type: Skip, QP: c.qp}
}

func (c *Controller) learn(d Decision, bits int) {
	cx := math.Max(1, float64(bits)) * math.Exp2(float64(d.QP)/6)
	switch d.Type {
	case IDR:
		c.cI = cx
		c.cR = cx
		c.cP = math.Max(c.cP, cx/64)
	case P:
		if d.Refine {
			r := math.Max(1, float64(bits)) / refineFactor(d.QP, d.Step)
			if r > c.cR {
				c.cR = r
			} else {
				c.cR = 0.5*c.cR + 0.5*r
			}
			return
		}
		if cx > c.cP {
			c.cP = cx
		} else {
			c.cP = 0.5*c.cP + 0.5*cx
		}
	}
}

// Check looks at a coded frame of bits bits. If it is too large and a
// retry is left, Check returns the decision to code it again and true.
func (c *Controller) Check(d Decision, bits int) (Decision, bool) {
	if d.Type == Skip || d.Attempt >= c.cfg.Retries || d.QP >= c.cfg.QPMax {
		return d, false
	}
	room := c.bucket() - c.full
	limit := math.Min(room, 1.5*c.burst())
	if d.Type == P {
		limit = math.Min(limit, math.Max(2*float64(d.Budget), c.rate*c.interval))
	}
	limit = math.Max(limit, float64(d.Budget))
	if float64(bits) <= limit {
		return d, false
	}
	c.learn(d, bits)
	return c.retry(d, int(math.Ceil(6*math.Log2(float64(bits)/math.Max(1, float64(d.Budget)))))), true
}

// Overflow handles a frame that did not fit the engine's stream buffer.
// It returns the decision to code it again at least 6 QP higher, or false
// if no retry is left.
func (c *Controller) Overflow(d Decision) (Decision, bool) {
	if d.Type == Skip || d.Attempt >= c.cfg.Retries || d.QP >= c.cfg.QPMax {
		return d, false
	}
	if d.Type == IDR {
		c.cI *= 4
	} else {
		c.cP *= 4
	}
	return c.retry(d, 6), true
}

func (c *Controller) retry(d Decision, step int) Decision {
	n := d
	n.Refine, n.Step = false, 0
	n.QP = c.clamp(d.QP + max(1, step))
	n.Attempt++
	c.stats.Retries++
	return n
}

// Commit records the frame that was sent.
func (c *Controller) Commit(d Decision, bits int) {
	c.full += float64(bits)
	c.stats.Frames++
	switch d.Type {
	case Skip:
		c.stats.Skips++
		if c.changed {
			c.coded = false
		}
		return
	case IDR:
		c.stats.IDRs++
		c.haveRef = true
		c.wantIDR = false
		c.lastIDR = c.now
	}
	c.learn(d, bits)
	c.qp = d.QP
	c.coded = true
	c.lastBig = d.Budget > 0 && bits > 2*d.Budget
}

// Stats returns the current state.
func (c *Controller) Stats() Stats {
	s := c.stats
	s.Bitrate = int(c.rate)
	s.QP = c.qp
	if b := c.bucket(); b > 0 {
		s.BufferFill = c.full / b
	}
	return s
}
