package jpegq

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"time"
)

// simCard is the chip: Write changes the tables its frames carry.
type simCard struct {
	mu     sync.Mutex
	q      int
	ignore bool
	err    error
	writes []int
}

func (s *simCard) Write(_ context.Context, q int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, q)
	if s.err != nil {
		return s.err
	}
	if !s.ignore {
		s.q = q
	}
	return nil
}

func (s *simCard) state() (int, []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.q, append([]int(nil), s.writes...)
}

// frameOf returns a JPEG-like frame of size bytes with the tables of q
// (other values of q give tables the controller does not know).
func frameOf(q, size int) []byte {
	t := TablesFor(q)
	h := make([]byte, 0, 140)
	h = append(h, 0xff, 0xd8, 0xff, 0xdb, 0, 132, 0)
	h = append(h, t[:64]...)
	h = append(h, 1)
	h = append(h, t[64:]...)
	h = append(h, 0xff, 0xda, 0, 2)
	b := make([]byte, max(size, len(h)))
	copy(b, h)
	return b
}

// sim drives a Controller with a fake clock: frames at the capture rate,
// link samples for each viewer at the send rate, a Step every 250 ms.
type sim struct {
	t       *testing.T
	now     time.Time
	start   time.Time
	c       *Controller
	card    *simCard
	content func(time.Duration) float64 // stock-equivalent frame size
	link    func(time.Duration) float64 // bit/s
	usb     float64                     // bytes/s the capture carries; 0 is unlimited
	viewers []*Link
	stopped bool // the capture is off
	cache   map[[2]int][]byte
	log     []int
}

func newSim(t *testing.T) *sim {
	var opt Options
	s := &sim{t: t, now: time.Unix(1e9, 0), card: &simCard{q: Stock}, cache: map[[2]int][]byte{}}
	s.start = s.now
	opt.Now = func() time.Time { return s.now }
	if opt.FPS == 0 {
		opt.FPS = 30
	}
	if opt.DeviceFPS == nil {
		opt.DeviceFPS = func() int { return 50 }
	}
	s.c = New(s.card, opt)
	s.content = func(time.Duration) float64 { return 140 << 10 }
	s.link = func(time.Duration) float64 { return 100e6 }
	return s
}

func (s *sim) join() { s.viewers = append(s.viewers, s.c.Join()) }

func (s *sim) leave() {
	for _, v := range s.viewers {
		v.Leave()
	}
	s.viewers = nil
}

func (s *sim) frame(q, size int) []byte {
	size = size / 1024 * 1024
	k := [2]int{q, size}
	if b, ok := s.cache[k]; ok {
		return b
	}
	b := frameOf(q, size)
	s.cache[k] = b
	return b
}

// run advances the simulation by d.
func (s *sim) run(d time.Duration) {
	end := s.now.Add(d)
	nextFrame, nextSend, nextStep := s.now, s.now, s.now
	for s.now.Before(end) {
		el := s.now.Sub(s.start)
		if s.stopped {
			nextFrame = s.now.Add(time.Second)
		}
		if !s.now.Before(nextFrame) {
			q, _ := s.card.state()
			size := int(s.content(el) * sizeFactor(q))
			s.c.Frame(s.frame(q, size))
			period := time.Second / 50
			if s.usb > 0 {
				period = max(period, time.Duration(float64(size)/s.usb*float64(time.Second)))
			}
			nextFrame = nextFrame.Add(period)
		}
		if !s.now.Before(nextSend) {
			for _, v := range s.viewers {
				v.Sample(s.link(el), false)
			}
			nextSend = nextSend.Add(time.Second / 30)
		}
		if !s.now.Before(nextStep) {
			s.c.Step(s.t.Context())
			q, _ := s.card.state()
			s.log = append(s.log, q)
			nextStep = nextStep.Add(tick)
		}
		s.now = s.now.Add(5 * time.Millisecond)
	}
}

func (s *sim) q() int {
	q, _ := s.card.state()
	return q
}

func (s *sim) writes() int {
	_, w := s.card.state()
	return len(w)
}

func TestRaisesQualityOnAFastLink(t *testing.T) {
	s := newSim(t)
	s.join()
	s.run(10 * time.Second)
	// 100 Mbit/s at 30 fps is a 250 KB budget; 85 predicts 178 KB, 90
	// predicts 210 KB, above 80% of it.
	if s.q() != 85 {
		t.Fatalf("quality %d after 10 s, want 85 (steps %v, %+v)", s.q(), s.card.writes, s.c.Status())
	}
	n := s.writes()
	s.run(60 * time.Second)
	if s.writes() != n {
		t.Fatalf("%d more writes on a steady link", s.writes()-n)
	}
	st := s.c.Status()
	if st.Quality != 85 || st.Disabled != "" || st.Budget < 240<<10 || st.Budget > 260<<10 {
		t.Fatalf("status %+v", st)
	}
}

func TestLowersQualityOnASlowLink(t *testing.T) {
	s := newSim(t)
	s.link = func(time.Duration) float64 { return 20e6 }
	s.join()
	s.run(5 * time.Second)
	if s.q() != Qualities[0] {
		t.Fatalf("quality %d on a 20 Mbit/s link, want %d", s.q(), Qualities[0])
	}
}

func TestFollowsTheLink(t *testing.T) {
	s := newSim(t)
	s.content = func(time.Duration) float64 { return 80 << 10 }
	s.link = func(el time.Duration) float64 {
		if el >= 30*time.Second && el < 60*time.Second {
			return 40e6
		}
		return 100e6
	}
	s.join()
	s.run(30 * time.Second)
	if s.q() != 90 {
		t.Fatalf("quality %d at 100 Mbit/s, want 90", s.q())
	}
	s.run(2 * time.Second)
	// 40 Mbit/s is a 100 KB budget; 75 predicts 76 KB, 80 predicts 86 KB,
	// above 85% of it.
	if s.q() != 75 {
		t.Fatalf("quality %d 2 s after the drop to 40 Mbit/s, want 75", s.q())
	}
	s.run(28 * time.Second)
	if s.q() != 75 {
		t.Fatalf("quality %d on the steady slow link, want 75", s.q())
	}
	s.run(10 * time.Second)
	if s.q() != 90 {
		t.Fatalf("quality %d 10 s after the link recovered, want 90", s.q())
	}
}

func TestHysteresisOnANoisyPicture(t *testing.T) {
	s := newSim(t)
	r := rand.New(rand.NewPCG(1, 2))
	s.content = func(time.Duration) float64 { return float64(140<<10) * (0.8 + 0.4*r.Float64()) }
	s.join()
	s.run(15 * time.Second)
	n := s.writes()
	s.run(120 * time.Second)
	if s.writes()-n > 2 {
		t.Fatalf("%d writes in 2 minutes of the same busy picture", s.writes()-n)
	}
}

func TestStaysBelowTheChipLimit(t *testing.T) {
	s := newSim(t)
	big := float64(400 << 10)
	s.content = func(time.Duration) float64 { return big }
	s.link = func(time.Duration) float64 { return 1e9 }
	s.join()
	s.run(20 * time.Second)
	// 90 would predict 600 KB frames, over MaxFrame.
	if s.q() != 85 {
		t.Fatalf("quality %d, want 85", s.q())
	}
	big = 600 << 10
	s.run(300 * time.Millisecond)
	if rank(s.q()) > 75 {
		t.Fatalf("quality %d 300 ms after 760 KB frames", s.q())
	}
	s.run(30 * time.Second)
	for _, q := range s.log[len(s.log)-100:] {
		if q > 70 {
			t.Fatalf("quality %d with 600 KB stock-size frames", q)
		}
	}
}

func TestKeepsTheCaptureRate(t *testing.T) {
	s := newSim(t)
	s.usb = 5e6
	s.link = func(time.Duration) float64 { return 1e9 }
	s.join()
	s.run(60 * time.Second)
	// At 85 a 178 KB frame takes 36 ms on a 5 MB/s capture: 28 fps, below
	// the 30 a viewer gets.
	if s.q() != 80 {
		t.Fatalf("quality %d, want 80 (%v %+v)", s.q(), s.card.writes, s.c.Status())
	}
	n := s.writes()
	s.run(120 * time.Second)
	if s.writes()-n > 4 {
		t.Fatalf("%d writes in 2 minutes; 85 may be tried again once a minute", s.writes()-n)
	}
	if rank(s.q()) > 80 {
		t.Fatalf("quality %d", s.q())
	}
}

func TestStockWithoutViewers(t *testing.T) {
	s := newSim(t)
	s.join()
	s.run(10 * time.Second)
	q := s.q()
	s.leave()
	s.run(3 * time.Second)
	s.stopped = true
	n := s.writes()
	s.run(60 * time.Second)
	if s.writes() != n {
		t.Fatal("wrote with the capture off; the chip ignores that")
	}
	// An H.264 viewer starts the capture: no MJPEG viewer, so stock.
	s.stopped = false
	s.run(500 * time.Millisecond)
	if s.q() != Stock {
		t.Fatalf("quality %d with the capture on and no MJPEG viewer, was %d", s.q(), q)
	}
	s.card.q = 33
	s.run(time.Second)
	if s.q() != Stock {
		t.Fatalf("unknown tables left at %d without viewers: %+v", s.q(), s.c.Status())
	}
}

func TestStockAfterIdleWithTheCaptureOn(t *testing.T) {
	s := newSim(t)
	s.join()
	s.run(10 * time.Second)
	s.leave()
	s.run(9 * time.Second)
	if s.q() == Stock {
		t.Fatal("stock before IdleStock")
	}
	s.run(2 * time.Second)
	if s.q() != Stock {
		t.Fatalf("quality %d 11 s after the last viewer left", s.q())
	}
}

// After the control turns off with the capture stopped, the stock tables
// are written again once the chip captures.
func TestStockAfterFailureOnceTheCaptureRuns(t *testing.T) {
	s := newSim(t)
	s.join()
	s.run(10 * time.Second)
	s.stopped = true
	s.run(2 * time.Second)
	s.c.fail(t.Context(), "test")
	if s.q() != Stock {
		t.Fatal("fail did not write the stock tables")
	}
	s.card.q = 85
	s.run(10 * time.Second)
	if s.q() != 85 {
		t.Fatal("wrote with the capture off")
	}
	s.stopped = false
	s.run(2 * time.Second)
	if s.q() != Stock {
		t.Fatalf("quality %d once the capture ran again", s.q())
	}
	s.card.ignore = true
	s.card.q = 85
	s.run(30 * time.Second)
	if _, w := s.card.state(); len(w) > 12 {
		t.Fatalf("%d writes; the stock tables are tried %d times", len(w), stockTries)
	}
}

func TestFallsBackWhenTablesDoNotTakeEffect(t *testing.T) {
	s := newSim(t)
	s.card.ignore = true
	s.join()
	s.run(10 * time.Second)
	_, w := s.card.state()
	if len(w) != 3 || w[0] != 80 || w[1] != 80 || w[2] != Stock {
		t.Fatalf("writes %v, want 80, 80 again, then stock", w)
	}
	if st := s.c.Status(); st.Disabled == "" {
		t.Fatal("not disabled")
	}
	s.run(30 * time.Second)
	if s.writes() != 3 {
		t.Fatal("wrote again after it gave up")
	}
}

func TestFallsBackOnWriteErrors(t *testing.T) {
	s := newSim(t)
	s.card.err = errors.New("helper: no hidraw node")
	s.join()
	s.run(5 * time.Second)
	_, w := s.card.state()
	if len(w) != 2 || w[1] != Stock {
		t.Fatalf("writes %v, want one try then stock", w)
	}
	if st := s.c.Status(); st.Disabled == "" {
		t.Fatal("not disabled")
	}
}

func TestHoldsWithoutFramesOrLink(t *testing.T) {
	s := newSim(t)
	s.c.Step(t.Context())
	if s.writes() != 0 {
		t.Fatal("wrote before the first frame")
	}
	l := s.c.Join()
	s.run(5 * time.Second)
	if s.writes() != 0 {
		t.Fatal("wrote with no link measurement")
	}
	l.Leave()
}

func TestAppLimitedRatesAreLowerBounds(t *testing.T) {
	s := newSim(t)
	l := s.c.Join()
	l.Sample(30e6, true)
	l.Sample(80e6, false)
	l.Sample(90e6, false)
	l.Sample(100e6, false)
	if r, lower, ok := l.rate(s.now); !ok || lower || r != 90e6 {
		t.Fatalf("rate %v %v, want the median busy sample", r, ok)
	}
	l.Sample(200e6, true)
	if r, _, _ := l.rate(s.now); r != 200e6 {
		t.Fatalf("rate %v, want the app-limited 200 Mbit/s as a floor", r)
	}
	s.now = s.now.Add(linkWindow + time.Second)
	if r, _, ok := l.rate(s.now); !ok || r != 200e6 {
		t.Fatalf("rate %v %v; the last %d samples count for %v", r, ok, linkMinSamples, linkKeep)
	}
	for range 10 {
		l.Sample(50e6, false)
	}
	if r, _, _ := l.rate(s.now); r != 50e6 {
		t.Fatalf("rate %v; samples older than %v count among %d newer ones", r, linkWindow, 10)
	}
	s.now = s.now.Add(linkKeep + time.Second)
	if _, _, ok := l.rate(s.now); ok {
		t.Fatal("old samples still count")
	}
}

func TestRestoresStockOnExit(t *testing.T) {
	card := &simCard{q: 80}
	c := New(card, Options{FPS: 30})
	c.Frame(frameOf(80, 100<<10))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.Run(ctx)
	if q, w := card.state(); q != Stock || len(w) != 1 {
		t.Fatalf("quality %d, writes %v", q, w)
	}
	c2 := New(card, Options{FPS: 30})
	c2.Frame(frameOf(Stock, 100<<10))
	c2.Run(ctx)
	if _, w := card.state(); len(w) != 1 {
		t.Fatal("wrote stock tables over stock tables")
	}
}

func TestLowerBoundsDoNotLowerTheQuality(t *testing.T) {
	s := newSim(t)
	s.join()
	s.run(10 * time.Second)
	q := s.q()
	l := s.c.Join()
	for range 40 {
		l.Sample(5e6, true)
		s.run(100 * time.Millisecond)
	}
	if s.q() != q {
		t.Fatalf("quality %d after a viewer with only a 5 Mbit/s lower bound, was %d", s.q(), q)
	}
	for range 40 {
		l.Sample(5e6, false)
		s.run(100 * time.Millisecond)
	}
	if s.q() != Qualities[0] {
		t.Fatalf("quality %d with a measured 5 Mbit/s viewer", s.q())
	}
}

// A link whose rate flips between two values on a slow period: each step
// up is reverted, and the holds after a revert must space the steps out.
func TestBacksOffFromRevertedSteps(t *testing.T) {
	s := newSim(t)
	s.content = func(time.Duration) float64 { return 80 << 10 }
	s.link = func(el time.Duration) float64 {
		if el%(6*time.Second) < 3*time.Second {
			return 40e6
		}
		return 30e6
	}
	s.join()
	s.run(20 * time.Second)
	n := s.writes()
	s.run(120 * time.Second)
	if w := s.writes() - n; w > 15 {
		t.Fatalf("%d writes in 2 minutes on a flapping link", w)
	}
}
