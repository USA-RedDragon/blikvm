package ratectl

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

// scene is a synthetic encoder. An IDR frame of the content costs
// intra * 2^(-qp/6) bits. A P frame of moving content costs
// motion * 2^(-qp/6). On still content a P frame refines the reference:
// it costs intra * (2^(-qp/6) - 2^(-ref/6)) bits when qp is below the
// QP the reference was coded at, and a few bits otherwise.
type scene struct {
	intra, motion float64
	ref           int
	r             *rand.Rand
}

func (s *scene) code(d Decision, moving bool) int {
	q := math.Exp2(-float64(d.QP) / 6)
	noise := 0.8 + 0.4*s.r.Float64()
	var bits float64
	switch {
	case d.Type == Skip:
		return 120
	case d.Type == IDR:
		bits = s.intra * q * noise
		s.ref = d.QP
	case moving:
		bits = s.motion * q * noise
		s.ref = d.QP
	case d.QP < s.ref:
		bits = s.intra*(q-math.Exp2(-float64(s.ref)/6))*noise + 2000
		s.ref = d.QP
	default:
		bits = 2000
	}
	return int(bits)
}

// commit runs one frame through the controller as the encoder pipeline
// does, and returns the sent decision and size.
func (s *scene) frame(c *Controller, now time.Time, moving bool) (Decision, int, int) {
	d := c.Plan(now, moving)
	ref := s.ref
	bits := s.code(d, moving)
	tries := 0
	for {
		n, again := c.Check(d, bits)
		if !again {
			break
		}
		tries++
		s.ref = ref
		d = n
		bits = s.code(d, moving)
	}
	c.Commit(d, bits)
	return d, bits, tries
}

const pixels = 1920 * 1080

func newScene(seed int64) *scene {
	return &scene{intra: 12e6, motion: 8e6, r: rand.New(rand.NewSource(seed))}
}

func cfg(rate int) Config {
	return Config{Bitrate: rate, FPS: 30, Pixels: pixels, QPMin: 0, QPMax: 51}
}

// TestStillPictureConverges checks that the QP of a still picture falls by
// at most 3 per frame and that skip frames follow. A light picture (a
// typical desktop) reaches QP 0 well within a second. On a heavy picture
// the last steps cost more than Burst, so it stops at a low QP instead of
// sending a frame that would delay the next change.
func TestStillPictureConverges(t *testing.T) {
	for _, tc := range []struct {
		intra  float64
		within int
		floor  int
	}{{12e6, 45, 6}, {3e6, 20, 0}} {
		c := New(cfg(8_000_000))
		s := newScene(1)
		s.intra = tc.intra
		t0 := time.Unix(1000, 0)
		step := time.Second / 30
		d, _, _ := s.frame(c, t0, true)
		if d.Type != IDR {
			t.Fatalf("first frame %v", d.Type)
		}
		prev := d.QP
		reached := -1
		skips := 0
		var stillBits, total int
		for i := 1; i < 120; i++ {
			d, bits, _ := s.frame(c, t0.Add(time.Duration(i)*step), false)
			total += bits
			if i >= 60 {
				stillBits += bits
			}
			if d.Type == Skip {
				if reached > 0 {
					skips++
				}
				continue
			}
			if d.Type != P {
				t.Fatalf("frame %d: %v", i, d.Type)
			}
			if d.QP > prev || d.QP < prev-3 {
				t.Fatalf("frame %d: QP %d after %d", i, d.QP, prev)
			}
			prev = d.QP
			if d.QP <= tc.floor && reached < 0 {
				reached = i
			}
			if float64(bits) > 1.5*8e6*0.1 {
				t.Fatalf("frame %d: %d bits, above 1.5 x Burst", i, bits)
			}
		}
		if reached < 0 || reached > tc.within {
			t.Fatalf("intra %g: QP %d reached at frame %d, want within %d", tc.intra, tc.floor, reached, tc.within)
		}
		if skips < 119-reached-1 {
			t.Fatalf("%d skip frames after convergence at %d", skips, reached)
		}
		if rate := float64(stillBits) / 2; rate > 10_000 {
			t.Fatalf("converged still picture costs %.0f bit/s", rate)
		}
		if rate := float64(total) / 4; rate > 8_000_000 {
			t.Fatalf("refinement spent %.0f bit/s", rate)
		}
	}
}

func TestMotionHoldsBitrate(t *testing.T) {
	for _, rate := range []int{2_000_000, 8_000_000, 20_000_000} {
		c := New(cfg(rate))
		s := newScene(2)
		t0 := time.Unix(1000, 0)
		total := 0
		bucket := float64(rate) / 2
		for i := 0; i < 600; i++ {
			_, bits, _ := s.frame(c, t0.Add(time.Duration(i)*time.Second/30), true)
			if i >= 60 {
				total += bits
			}
			if f := c.Stats().BufferFill; f > 1.0+float64(bits)/bucket {
				t.Fatalf("rate %d frame %d: buffer %.2f", rate, i, f)
			}
		}
		got := float64(total) / 18
		if math.Abs(got-float64(rate))/float64(rate) > 0.1 {
			t.Errorf("rate %d: got %.0f bit/s", rate, got)
		}
	}
}

func TestSceneChangeAfterRest(t *testing.T) {
	c := New(cfg(8_000_000))
	s := newScene(3)
	t0 := time.Unix(1000, 0)
	step := time.Second / 30
	i := 0
	for ; i < 60; i++ {
		s.frame(c, t0.Add(time.Duration(i)*step), i == 0)
	}
	if c.Stats().QP > 6 {
		t.Fatalf("QP %d after rest", c.Stats().QP)
	}
	bucket := 8e6 / 2
	before := c.Stats().BufferFill
	d, bits, tries := s.frame(c, t0.Add(time.Duration(i)*step), true)
	if tries != 1 || d.QP < 20 {
		t.Fatalf("scene change: %d retries, QP %d", tries, d.QP)
	}
	if float64(bits) > (1-before)*bucket {
		t.Fatalf("scene change frame %d bits overflows the buffer", bits)
	}
	i++
	d, _, tries = s.frame(c, t0.Add(time.Duration(i)*step), true)
	if tries != 0 || d.QP < 20 {
		t.Fatalf("next frame: %d retries, QP %d", tries, d.QP)
	}
}

func TestIDRPolicy(t *testing.T) {
	c := New(cfg(8_000_000))
	s := newScene(4)
	t0 := time.Unix(1000, 0)
	idrs := 0
	for i := 0; i < 1000; i++ {
		if i == 500 {
			c.RequestIDR()
		}
		d, _, _ := s.frame(c, t0.Add(time.Duration(i)*time.Second/30), i%3 == 0)
		if d.Type == IDR {
			idrs++
			if i != 0 && i != 500 {
				t.Fatalf("unrequested IDR at frame %d", i)
			}
		}
	}
	if idrs != 2 {
		t.Fatalf("%d IDR frames", idrs)
	}
	cf := cfg(8_000_000)
	cf.IDRInterval = time.Second
	c = New(cf)
	idrs = 0
	for i := 0; i < 300; i++ {
		if d, _, _ := s.frame(c, t0.Add(time.Duration(i)*time.Second/30), true); d.Type == IDR {
			idrs++
		}
	}
	if idrs != 10 {
		t.Fatalf("%d IDR frames in 10 s with a 1 s interval", idrs)
	}
	c = New(cfg(8_000_000))
	s.frame(c, t0, true)
	c.Reset()
	if d := c.Plan(t0.Add(time.Second), false); d.Type != IDR {
		t.Fatalf("after Reset: %v", d.Type)
	}
}

func TestBitrateChange(t *testing.T) {
	c := New(cfg(20_000_000))
	s := newScene(5)
	t0 := time.Unix(1000, 0)
	var last []int
	for i := 0; i < 300; i++ {
		if i == 150 {
			c.SetBitrate(4_000_000)
		}
		_, bits, _ := s.frame(c, t0.Add(time.Duration(i)*time.Second/30), true)
		if i >= 210 {
			last = append(last, bits)
		}
	}
	total := 0
	for _, b := range last {
		total += b
	}
	got := float64(total) / 3
	if got > 4_600_000 || got < 3_400_000 {
		t.Fatalf("after the change: %.0f bit/s", got)
	}
}

func TestQPBounds(t *testing.T) {
	cf := cfg(8_000_000)
	cf.QPMin, cf.QPMax = 18, 40
	c := New(cf)
	s := newScene(6)
	t0 := time.Unix(1000, 0)
	for i := 0; i < 200; i++ {
		s.motion = 8e6
		if i > 100 {
			s.motion = 8e9
		}
		d, _, _ := s.frame(c, t0.Add(time.Duration(i)*time.Second/30), i < 50 || i > 100)
		if d.QP < 18 || d.QP > 40 {
			t.Fatalf("frame %d: QP %d", i, d.QP)
		}
	}
}

func TestOverfullBufferSkips(t *testing.T) {
	cf := cfg(1_000_000)
	cf.Retries = -1
	c := New(cf)
	t0 := time.Unix(1000, 0)
	d := c.Plan(t0, true)
	c.Commit(d, 100_000)
	d = c.Plan(t0.Add(time.Second/30), true)
	c.Commit(d, 2_000_000)
	skipped := 0
	for i := 2; i < 60; i++ {
		d = c.Plan(t0.Add(time.Duration(i)*time.Second/30), true)
		if d.Type == Skip {
			skipped++
			c.Commit(d, 100)
			continue
		}
		if c.Stats().BufferFill > 1 {
			t.Fatalf("frame %d coded with the buffer at %.2f", i, c.Stats().BufferFill)
		}
		c.Commit(d, 1000)
	}
	if skipped < 40 || skipped > 50 {
		t.Fatalf("%d frames skipped while 2 Mbit drain at 1 Mbit/s", skipped)
	}
}

func TestOverflowRetries(t *testing.T) {
	c := New(cfg(8_000_000))
	d := c.Plan(time.Unix(1000, 0), true)
	n, ok := c.Overflow(d)
	if !ok || n.QP < d.QP+6 || n.Attempt != 1 || n.Type != IDR {
		t.Fatalf("%+v %v", n, ok)
	}
	if _, ok := c.Overflow(n); ok {
		t.Fatal("second retry allowed")
	}
}

func TestRetryEndsRefinement(t *testing.T) {
	c := New(cfg(8_000_000))
	n, ok := c.Check(Decision{Type: P, QP: 10, Budget: 1000, Refine: true, Step: 2}, 10_000_000)
	if !ok || n.Refine || n.Step != 0 {
		t.Fatalf("%+v %v", n, ok)
	}
}

// TestNoBurstAboveLimit runs motion, rest and IDR requests and checks that
// no sent frame exceeds 1.5 x Burst at the target rate.
func TestNoBurstAboveLimit(t *testing.T) {
	c := New(cfg(8_000_000))
	s := newScene(9)
	t0 := time.Unix(1000, 0)
	limit := 1.5 * 8e6 * 0.1
	for i := 0; i < 900; i++ {
		if i%97 == 0 {
			c.RequestIDR()
		}
		moving := (i/60)%2 == 0
		_, bits, _ := s.frame(c, t0.Add(time.Duration(i)*time.Second/30), moving)
		if float64(bits) > limit {
			t.Fatalf("frame %d: %d bits", i, bits)
		}
	}
}
