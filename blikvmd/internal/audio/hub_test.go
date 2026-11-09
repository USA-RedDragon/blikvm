package audio

import (
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testSource produces numbered frames without waiting, with a gap after
// frame gapAt.
type testSource struct {
	mu     sync.Mutex
	n      int
	gapAt  int
	gapped bool
	t0     time.Time
	closed atomic.Bool
	pace   time.Duration
}

func (s *testSource) Read(buf []int16) (int, time.Time, error) {
	if s.closed.Load() {
		return 0, time.Time{}, errors.New("closed")
	}
	if s.pace > 0 {
		time.Sleep(s.pace)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gapAt > 0 && s.n >= s.gapAt && !s.gapped {
		s.gapped = true
		s.n += 1000
		return 0, time.Time{}, ErrGap
	}
	k := min(len(buf)/2, 240)
	at := s.t0.Add(time.Duration(s.n) * time.Second / 48000)
	for i := range k {
		buf[2*i], buf[2*i+1] = int16(s.n+i), int16(-(s.n + i))
	}
	s.n += k
	return k, at, nil
}

func (s *testSource) Stop()        { s.closed.Store(true) }
func (s *testSource) Close() error { s.closed.Store(true); return nil }

type countEnc struct{ rates []int }

func (e *countEnc) Encode(pcm []int16, out []byte) (int, error) {
	binary.LittleEndian.PutUint16(out, uint16(pcm[0]))
	return 2, nil
}

func (e *countEnc) SetBitrate(b int) error { e.rates = append(e.rates, b); return nil }

func newTestHub(src *testSource, enc *countEnc) *Hub {
	return NewHub(func() (Source, error) { return src, nil },
		func(Options) (Encoder, error) { return enc, nil },
		Options{IdleStop: 50 * time.Millisecond, Queue: 1000}, nil)
}

func TestFramesAndTimes(t *testing.T) {
	src := &testSource{t0: time.Unix(1_800_000_000, 0), pace: 100 * time.Microsecond}
	enc := &countEnc{}
	h := newTestHub(src, enc)
	op, err := h.Join(Opus, 0)
	if err != nil {
		t.Fatal(err)
	}
	pc, _ := h.Join(PCM, 0)
	for i := range 20 {
		p := <-op.C()
		q := <-pc.C()
		if p.Seq != uint64(i+1) || p.Samples != 480 || q.Seq != p.Seq {
			t.Fatalf("packet %d: seq %d/%d samples %d", i, p.Seq, q.Seq, p.Samples)
		}
		if first := int16(binary.LittleEndian.Uint16(p.Data)); int(first) != i*480 {
			t.Fatalf("packet %d starts at frame %d", i, first)
		}
		if len(q.Data) != 480*4 || int16(binary.LittleEndian.Uint16(q.Data)) != int16(i*480) || int16(binary.LittleEndian.Uint16(q.Data[2:])) != -int16(i*480) {
			t.Fatalf("pcm packet %d wrong", i)
		}
		want := src.t0.Add(time.Duration(i*480) * time.Second / 48000)
		if d := p.Capture.Sub(want); d < -time.Microsecond || d > time.Microsecond {
			t.Fatalf("packet %d capture off by %v", i, d)
		}
	}
	op.Close()
	pc.Close()
	deadline := time.Now().Add(2 * time.Second)
	for h.Stats().Running {
		if time.Now().After(deadline) {
			t.Fatal("capture did not stop")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if enc.rates[0] != 128000 {
		t.Fatalf("bit rate %v", enc.rates)
	}
}

func TestGapAndBitrate(t *testing.T) {
	src := &testSource{t0: time.Unix(1_800_000_000, 0), gapAt: 4800, pace: 100 * time.Microsecond}
	enc := &countEnc{}
	h := newTestHub(src, enc)
	a, _ := h.Join(Opus, 0)
	b, _ := h.Join(Opus, 48000)
	defer a.Close()
	defer b.Close()
	sawGap := false
	for range 30 {
		p := <-a.C()
		<-b.C()
		if p.Gap {
			sawGap = true
			if first := int(binary.LittleEndian.Uint16(p.Data)); first != 4800+1000 {
				t.Fatalf("after the gap the packet starts at %d", first)
			}
		}
	}
	if !sawGap || h.Stats().Gaps != 1 {
		t.Fatalf("gap not reported: %+v", h.Stats())
	}
	if enc.rates[0] != 48000 {
		t.Fatalf("bit rate %v, want the lowest request", enc.rates)
	}
}

func TestSlowListenerDrops(t *testing.T) {
	src := &testSource{t0: time.Unix(1_800_000_000, 0)}
	h := NewHub(func() (Source, error) { return src, nil }, func(Options) (Encoder, error) { return &countEnc{}, nil },
		Options{Queue: 4, IdleStop: 50 * time.Millisecond}, nil)
	l, _ := h.Join(Opus, 0)
	defer l.Close()
	time.Sleep(50 * time.Millisecond)
	if l.Drops() == 0 {
		t.Fatal("no drops for a listener that does not read")
	}
	prev := uint64(0)
	for range 20 {
		p := <-l.C()
		if prev != 0 && p.Seq != prev+1 {
			if !p.Gap {
				t.Fatalf("packet %d after %d has no gap mark", p.Seq, prev)
			}
			return
		}
		prev = p.Seq
	}
	t.Fatal("no sequence jump seen")
}

func TestOpenRetry(t *testing.T) {
	var opens atomic.Int32
	src := &testSource{t0: time.Unix(1_800_000_000, 0), pace: 100 * time.Microsecond}
	h := NewHub(func() (Source, error) {
		if opens.Add(1) == 1 {
			return nil, errors.New("no device")
		}
		return src, nil
	}, nil, Options{OpenRetry: 10 * time.Millisecond, IdleStop: 50 * time.Millisecond}, nil)
	if _, err := h.Join(Opus, 0); !errors.Is(err, ErrNoOpus) {
		t.Fatalf("opus without encoder: %v", err)
	}
	l, _ := h.Join(PCM, 0)
	defer l.Close()
	select {
	case <-l.C():
	case <-time.After(2 * time.Second):
		t.Fatal("no packet after a failed open")
	}
	if h.Stats().Errors != 1 {
		t.Fatalf("errors %d", h.Stats().Errors)
	}
}

func TestSampleClock(t *testing.T) {
	var c sampleClock
	t0 := time.Unix(1_800_000_000, 0)
	for i := range 1000 {
		jitter := time.Duration((i%7)-3) * 300 * time.Microsecond
		got := c.update(t0.Add(time.Duration(i*240)*time.Second/48000+jitter), 240, 48000)
		want := t0.Add(time.Duration(i*240) * time.Second / 48000)
		if d := got.Sub(want); i > 100 && (d > 200*time.Microsecond || d < -200*time.Microsecond) {
			t.Fatalf("chunk %d off by %v", i, d)
		}
	}
	got := c.update(t0.Add(time.Hour), 240, 48000)
	if !got.Equal(t0.Add(time.Hour)) {
		t.Fatal("no restart after a jump")
	}
}

func TestFakeSource(t *testing.T) {
	f := NewFakeSource()
	clock := time.Unix(1_800_000_000, 999_000_000)
	f.now = func() time.Time { return clock }
	f.sleep = func(d time.Duration) { clock = clock.Add(d) }
	buf := make([]int16, 480)
	var clicks, loud int
	for range 400 {
		n, at, err := f.Read(buf)
		if err != nil || n != 240 {
			t.Fatal(n, err)
		}
		for i := range n {
			ts := at.Add(time.Duration(i) * time.Second / 48000)
			if ClickAt(ts) {
				clicks++
				if buf[2*i] > 16000 || buf[2*i] < -16000 {
					loud++
				}
			} else if buf[2*i] > 2000 || buf[2*i] < -2000 {
				t.Fatalf("loud sample outside a click at %v", ts)
			}
		}
	}
	if clicks < 479 || clicks > 481 || loud < 100 {
		t.Fatalf("click frames %d, loud %d", clicks, loud)
	}
}
