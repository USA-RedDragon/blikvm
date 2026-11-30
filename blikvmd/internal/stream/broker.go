// Package stream shares one MJPEG capture among many HTTP viewers.
package stream

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Capturer is an open capture device.
type Capturer interface {
	Read(dst []byte, timeoutMs int) ([]byte, time.Time, error)
	Close() error
}

// Opener opens the capture device on demand.
type Opener func() (Capturer, error)

// Frame is one JPEG image. Data must not be modified. Time is when the
// device captured it. Dup marks a frame equal to the previous one; only
// subscribers from SubscribeAll get the ones that viewers skip.
type Frame struct {
	Data []byte
	Seq  uint64
	Time time.Time
	Dup  bool
	// Dequeued is when the broker got the frame from the device.
	Dequeued time.Time
}

// Stats describes the capture as seen by the broker.
type Stats struct {
	Running      bool    `json:"running"`
	Viewers      int     `json:"viewers"`
	CapturedFPS  float64 `json:"captured_fps"`
	SentFPS      float64 `json:"sent_fps"`
	AvgFrameSize int     `json:"avg_frame_size"`
	// SentBitrate is the rate in bit/s of the frames sent to MJPEG
	// viewers over the last frames. It is kept while only the H.264
	// encoder reads the capture, so it tells what MJPEG would need.
	SentBitrate  int    `json:"sent_bitrate"`
	MaxFrameSize int    `json:"max_frame_size"`
	Dropped      uint64 `json:"dropped_same"`
	Broken       uint64 `json:"broken"`
	// StaleSkipped counts frames the device had already replaced by a
	// newer one when they were read.
	StaleSkipped uint64 `json:"stale_skipped"`
	// DeviceMs is the median time from capture to the broker reading the
	// frame, over the last frames.
	DeviceMs float64 `json:"device_ms"`
	Error    string  `json:"error,omitempty"`
}

// Broker runs the capture while at least one subscriber exists.
type Broker struct {
	open     Opener
	dropSame int
	idleStop time.Duration
	log      *slog.Logger

	interval time.Duration
	onFrame  func([]byte)

	mu      sync.Mutex
	subs    map[*Sub]struct{}
	running bool
	latest  *Frame
	stats   Stats
	window  []sample
}

type sample struct {
	t    time.Time
	size int
	sent bool
	age  time.Duration
}

// Sub receives the most recent frames. Slow readers skip frames.
type Sub struct {
	b   *Broker
	ch  chan *Frame
	all bool
}

// C returns the frame channel.
func (s *Sub) C() <-chan *Frame { return s.ch }

// Close unsubscribes.
func (s *Sub) Close() {
	s.b.mu.Lock()
	delete(s.b.subs, s)
	s.b.mu.Unlock()
}

// NewBroker returns a broker. dropSame is the number of identical
// consecutive frames to drop before sending one anyway (0 disables).
func NewBroker(open Opener, dropSame int, idleStop time.Duration, log *slog.Logger) *Broker {
	return &Broker{open: open, dropSame: dropSame, idleStop: idleStop, log: log, subs: map[*Sub]struct{}{}}
}

// SetMaxFPS limits the rate at which frames are published. The device may
// capture faster; the broker then publishes the newest frame at each slot
// and skips the others. 0 publishes every captured frame, and each viewer
// then gets as many as its connection carries. Call it before Subscribe.
func (b *Broker) SetMaxFPS(fps int) {
	if fps <= 0 {
		b.interval = 0
		return
	}
	b.interval = time.Second / time.Duration(fps)
}

// OnFrame sets a function that gets every frame the device delivers,
// including the ones that are not sent. It runs on the capture loop and
// must be quick. Call it before Subscribe.
func (b *Broker) OnFrame(f func([]byte)) { b.onFrame = f }

// Subscribe registers a viewer and starts the capture if needed.
func (b *Broker) Subscribe() *Sub { return b.subscribe(false) }

// SubscribeAll is Subscribe for a consumer that also needs the identical
// frames that are dropped for viewers, such as an encoder that refines a
// still picture. It gets frames at the same pace as viewers and does not
// count as a viewer.
func (b *Broker) SubscribeAll() *Sub { return b.subscribe(true) }

func (b *Broker) subscribe(all bool) *Sub {
	s := &Sub{b: b, ch: make(chan *Frame, 1), all: all}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	if !b.running {
		b.running = true
		b.stats = Stats{Running: true}
		b.window = nil
		go b.run()
	}
	b.mu.Unlock()
	return s
}

// Viewers returns the number of subscribers, not counting SubscribeAll.
func (b *Broker) Viewers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.viewers()
}

func (b *Broker) viewers() int {
	n := 0
	for s := range b.subs {
		if !s.all {
			n++
		}
	}
	return n
}

// Stats returns a copy of the current statistics.
func (b *Broker) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.stats
	s.Viewers = b.viewers()
	s.Running = b.running
	var n, sent, total, sentBytes int
	var first time.Time
	for _, w := range b.window {
		if first.IsZero() {
			first = w.t
		}
		n++
		total += w.size
		if w.sent {
			sent++
			sentBytes += w.size
		}
	}
	if n > 1 && s.Running {
		span := b.window[n-1].t.Sub(first).Seconds()
		if span > 0 {
			s.CapturedFPS = float64(n-1) / span
			s.SentFPS = s.CapturedFPS * float64(sent) / float64(n)
			s.SentBitrate = int(float64(sentBytes*8) * s.CapturedFPS / float64(n))
		}
	}
	if n > 0 {
		s.AvgFrameSize = total / n
		ages := make([]time.Duration, 0, n)
		for _, w := range b.window {
			ages = append(ages, w.age)
		}
		slices.Sort(ages)
		s.DeviceMs = float64(ages[n/2].Microseconds()) / 1000
	}
	return s
}

// Snapshot returns a recent frame, starting the capture if needed.
func (b *Broker) Snapshot(ctx context.Context) ([]byte, error) {
	b.mu.Lock()
	if b.running && b.latest != nil && time.Since(b.latest.Time) < 2*time.Second {
		f := b.latest
		b.mu.Unlock()
		return f.Data, nil
	}
	b.mu.Unlock()
	s := b.Subscribe()
	defer s.Close()
	select {
	case f := <-s.C():
		return f.Data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *Broker) setErr(err error) {
	b.mu.Lock()
	if err == nil {
		b.stats.Error = ""
	} else {
		b.stats.Error = err.Error()
	}
	b.mu.Unlock()
}

// stopIfIdle marks the broker stopped if nobody has subscribed for at
// least d since *since. The check and the state change happen under one
// lock so a concurrent Subscribe either sees running == false and starts a
// new capture, or is seen here and keeps this one alive. Call it only
// while no device is open: a new capture would find the device busy.
func (b *Broker) stopIfIdle(since *time.Time, d time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.idleLocked(since, d) {
		return false
	}
	b.running = false
	b.latest = nil
	return true
}

// idleFor reports whether nobody has subscribed for at least d since
// *since, without changing the state.
func (b *Broker) idleFor(since *time.Time, d time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.idleLocked(since, d)
}

func (b *Broker) idleLocked(since *time.Time, d time.Duration) bool {
	if len(b.subs) > 0 {
		*since = time.Time{}
		return false
	}
	if since.IsZero() {
		*since = time.Now()
	}
	return time.Since(*since) >= d
}

func (b *Broker) run() {
	var idleSince time.Time
	for {
		dev, err := b.open()
		if err != nil {
			b.log.Warn("video open failed", "err", err)
			b.setErr(err)
			for i := 0; i < 10; i++ {
				if b.stopIfIdle(&idleSince, 0) {
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			continue
		}
		b.log.Info("video capture started")
		b.setErr(nil)
		idle := b.loop(dev, &idleSince)
		dev.Close()
		b.log.Info("video capture stopped")
		if idle {
			if b.stopIfIdle(&idleSince, 0) {
				return
			}
			continue
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// pacer is the per-capture state of loop: the last sent frame and the
// publish slots of the viewers and of SubscribeAll subscribers.
type pacer struct {
	prev                                []byte
	same                                int
	lastSent, lastCap, nextPub, nextAll time.Time
	capPeriod                           time.Duration
	seq                                 uint64
}

func (b *Broker) loop(dev Capturer, idleSince *time.Time) bool {
	var p pacer
	timeouts := 0
	for {
		if b.idleFor(idleSince, b.idleStop) {
			return true
		}
		data, at, err := dev.Read(nil, 500)
		if errors.Is(err, ErrTimeout) {
			timeouts++
			if timeouts >= 4 {
				b.setErr(errors.New("no signal: capture timed out"))
			}
			continue
		}
		if err != nil {
			b.log.Warn("video read failed", "err", err)
			b.setErr(err)
			return false
		}
		if timeouts > 0 {
			timeouts = 0
			b.setErr(nil)
		}
		data, ok := Trim(data)
		if !ok {
			b.mu.Lock()
			b.stats.Broken++
			b.mu.Unlock()
			continue
		}
		if b.onFrame != nil {
			b.onFrame(data)
		}
		now := time.Now()
		send, paced, equal := b.decide(&p, data, now)
		b.publish(dev, &p, data, at, now, send, paced, equal)
	}
}

// decide reports whether the frame captured at now goes to the viewers,
// whether it waits for the next publish slot (paced), and whether it
// equals the last sent frame.
func (b *Broker) decide(p *pacer, data []byte, now time.Time) (send, paced, equal bool) {
	if !p.lastCap.IsZero() {
		p.capPeriod = (3*p.capPeriod + now.Sub(p.lastCap)) / 4
	}
	p.lastCap = now
	send = b.interval == 0 || p.nextPub.IsZero() || !now.Before(p.nextPub.Add(-p.capPeriod/2))
	paced = !send
	equal = send && p.prev != nil && bytes.Equal(p.prev, data)
	if equal && b.dropSame > 0 {
		if p.same < b.dropSame && now.Sub(p.lastSent) < KeepAlive {
			p.same++
			send = false
		} else {
			p.same = 0
		}
	} else if send {
		p.same = 0
	}
	if send {
		p.prev = data
		p.lastSent = now
		if b.interval > 0 {
			if p.nextPub.IsZero() || now.Sub(p.nextPub) > b.interval {
				p.nextPub = now.Add(b.interval)
			} else {
				p.nextPub = p.nextPub.Add(b.interval)
			}
		}
	}
	return send, paced, equal
}

// advanceAll moves the SubscribeAll publish slot past now.
func (p *pacer) advanceAll(now time.Time, interval time.Duration) {
	if interval > 0 {
		if p.nextAll.IsZero() || now.Sub(p.nextAll) > interval {
			p.nextAll = now.Add(interval)
		} else {
			p.nextAll = p.nextAll.Add(interval)
		}
	}
}

// publish records the frame in the stats and hands it to the subscribers
// that take it.
func (b *Broker) publish(dev Capturer, p *pacer, data []byte, at, now time.Time, send, paced, equal bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	age := time.Duration(0)
	if !at.IsZero() && !at.After(now) {
		age = now.Sub(at)
	}
	if sc, ok := dev.(interface{ Stale() uint64 }); ok {
		b.stats.StaleSkipped = sc.Stale()
	}
	b.window = append(b.window, sample{t: now, size: len(data), sent: send, age: age})
	if len(b.window) > 60 {
		b.window = b.window[len(b.window)-60:]
	}
	if len(data) > b.stats.MaxFrameSize {
		b.stats.MaxFrameSize = len(data)
	}
	if at.IsZero() || at.After(now) {
		at = now
	}
	// A dropped identical frame does not use up the viewers' slot, so
	// that a change right after it is sent at once. SubscribeAll
	// subscribers get those frames on their own slots, at most at the
	// configured rate.
	allSlot := b.interval == 0 || p.nextAll.IsZero() || !now.Before(p.nextAll.Add(-p.capPeriod/2))
	if !send {
		if !paced {
			b.stats.Dropped++
			if allSlot {
				p.advanceAll(now, b.interval)
				f := &Frame{Data: data, Seq: p.seq, Time: at, Dequeued: now, Dup: true}
				for s := range b.subs {
					if s.all {
						s.offer(f)
					}
				}
			}
		}
		return
	}
	p.advanceAll(now, b.interval)
	p.seq++
	f := &Frame{Data: data, Seq: p.seq, Time: at, Dequeued: now, Dup: equal}
	b.latest = f
	for s := range b.subs {
		s.offer(f)
	}
}

// offer hands f to the subscriber, replacing a frame it has not taken yet.
// A duplicate that replaces a changed frame is passed on as changed, since
// it differs from the last frame the subscriber took.
func (s *Sub) offer(f *Frame) {
	select {
	case s.ch <- f:
	default:
		select {
		case old := <-s.ch:
			if f.Dup && !old.Dup {
				c := *f
				c.Dup = false
				f = &c
			}
		default:
		}
		select {
		case s.ch <- f:
		default:
		}
	}
}

// KeepAlive is the longest time the broker goes without sending a frame
// while the device delivers frames, even if they are all identical, so
// clients can tell a still picture from a dead stream.
const KeepAlive = time.Second

// ErrTimeout may be returned by a Capturer when no frame arrived in time.
var ErrTimeout = errors.New("capture timeout")

// Trim checks that data looks like a JPEG and cuts trailing padding after
// the last end-of-image marker. It reports false for frames to discard.
func Trim(data []byte) ([]byte, bool) {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return data, false
	}
	tail := len(data) - 4096
	if tail < 2 {
		tail = 2
	}
	if i := bytes.LastIndex(data[tail:], []byte{0xff, 0xd9}); i >= 0 {
		return data[:tail+i+2], true
	}
	return data, true
}
