package h264enc

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264/h264test"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve/vetest"
)

// quiet() returns a logger that discards everything.
func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

type fakeSub struct {
	ch     chan *stream.Frame
	closed atomic.Bool
}

func (s *fakeSub) C() <-chan *stream.Frame { return s.ch }
func (s *fakeSub) Close()                  { s.closed.Store(true) }

type fakeSource struct {
	mu   sync.Mutex
	subs []*fakeSub
}

func (f *fakeSource) source() FrameSub {
	s := &fakeSub{ch: make(chan *stream.Frame)}
	f.mu.Lock()
	f.subs = append(f.subs, s)
	f.mu.Unlock()
	return s
}

func (f *fakeSource) current(t *testing.T) *fakeSub {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		if n := len(f.subs); n > 0 && !f.subs[n-1].closed.Load() {
			s := f.subs[n-1]
			f.mu.Unlock()
			return s
		}
		f.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no subscription")
	return nil
}

type softOpener struct {
	mu    sync.Mutex
	last  *ve.Soft
	fail  atomic.Bool
	opens atomic.Int32
}

func (o *softOpener) open() (ve.Engine, error) {
	o.opens.Add(1)
	if o.fail.Load() {
		return nil, ve.ErrNotSupported
	}
	s := ve.NewSoft()
	o.mu.Lock()
	o.last = s
	o.mu.Unlock()
	return s, nil
}

type rig struct {
	src  *fakeSource
	op   *softOpener
	hub  *Hub
	t0   time.Time
	n    int
	jpgs map[int64][]byte
}

func newRig(opt Options) *rig {
	r := &rig{src: &fakeSource{}, op: &softOpener{}, t0: time.Unix(1_700_000_000, 0), jpgs: map[int64][]byte{}}
	r.hub = NewHub(r.src.source, r.op.open, opt, quiet())
	return r
}

// send delivers one frame and waits until the hub took it.
func (r *rig) send(t *testing.T, img []byte, dup bool) {
	t.Helper()
	at := r.t0.Add(time.Duration(r.n) * time.Second / 30)
	r.n++
	r.jpgs[at.UnixNano()] = img
	select {
	case r.src.current(t).ch <- &stream.Frame{Data: img, Time: at, Dup: dup, Seq: uint64(r.n)}:
	case <-time.After(5 * time.Second):
		t.Fatal("hub does not take frames")
	}
}

func drain(v *Viewer, want int, timeout time.Duration) []*AccessUnit {
	var out []*AccessUnit
	deadline := time.After(timeout)
	for len(out) < want {
		select {
		case au := <-v.C():
			out = append(out, au)
		case <-deadline:
			return out
		}
	}
	return out
}

func picture(t *testing.T, img []byte, w, h int) h264test.Frame {
	m, err := jpeg.Decode(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	p := &h264.Params{Width: w, Height: h}
	pic := h264.NewPicture(p.CodedWidth(), p.CodedHeight())
	yc, ok := m.(*image.YCbCr)
	if !ok {
		t.Fatalf("decoded %T, want *image.YCbCr", m)
	}
	ve.ToPicture(yc, pic)
	var f h264test.Frame
	for y := 0; y < h; y++ {
		f.Y = append(f.Y, pic.Y[y*pic.Width:][:w]...)
	}
	for y := 0; y < h/2; y++ {
		f.Cb = append(f.Cb, pic.Cb[y*pic.Width/2:][:w/2]...)
		f.Cr = append(f.Cr, pic.Cr[y*pic.Width/2:][:w/2]...)
	}
	return f
}

// verify decodes the access units with ffmpeg and checks each picture
// against the JPEG it was coded from (skip frames repeat the last one).
func (r *rig) verify(t *testing.T, aus []*AccessUnit, w, h int) {
	t.Helper()
	var s []byte
	for _, au := range aus {
		s = append(s, au.Data...)
	}
	got := h264test.Decode(t, s, w, h)
	if len(got) != len(aus) {
		t.Fatalf("decoded %d pictures from %d access units", len(got), len(aus))
	}
	var want h264test.Frame
	for i, au := range aus {
		if !au.Skip {
			want = picture(t, r.jpgs[au.Capture.UnixNano()], w, h)
		}
		if !bytes.Equal(got[i].Y, want.Y) || !bytes.Equal(got[i].Cb, want.Cb) || !bytes.Equal(got[i].Cr, want.Cr) {
			t.Fatalf("picture %d (seq %d, skip %v) differs from its source", i, au.Seq, au.Skip)
		}
	}
}

func TestHubEndToEnd(t *testing.T) {
	for _, e := range []h264.Entropy{h264.CAVLC, h264.CABAC} {
		r := newRig(Options{Entropy: e, IdleStop: 50 * time.Millisecond, Queue: 64})
		v, err := r.hub.Join(0)
		if err != nil {
			t.Fatal(err)
		}
		w, h := 70, 50
		variants := []int{0, 0, 1, 1, 1, 2, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 4}
		for i, x := range variants {
			r.send(t, h264test.JPEG(t, w, h, x), i > 0 && variants[i-1] == x)
		}
		aus := drain(v, len(variants), 5*time.Second)
		if len(aus) != len(variants) {
			t.Fatalf("%d access units for %d frames", len(aus), len(variants))
		}
		if !aus[0].Key || aus[0].Config == nil || aus[0].Config.Width != w {
			t.Fatal("first access unit is not an IDR frame with the config")
		}
		skips := 0
		for _, au := range aus[1:] {
			if au.Key {
				t.Fatal("unexpected IDR frame")
			}
			if au.Skip {
				skips++
			}
		}
		if skips == 0 {
			t.Fatal("no skip frames on a still picture")
		}
		r.verify(t, aus, w, h)
		wantCodec := map[h264.Entropy]string{h264.CAVLC: "baseline", h264.CABAC: "main"}[e]
		if aus[0].Config.Profile != wantCodec {
			t.Fatalf("profile %s", aus[0].Config.Profile)
		}
		v.Close()
		sub := r.src.current(t)
		deadline := time.Now().Add(2 * time.Second)
		for !sub.closed.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !sub.closed.Load() || r.hub.Stats().Running {
			t.Fatal("encoder still running without viewers")
		}
	}
}

func TestStillPictureUsesNoEngine(t *testing.T) {
	r := newRig(Options{Entropy: h264.CABAC, QPMin: 20, Queue: 64})
	v, _ := r.hub.Join(0)
	defer v.Close()
	img := h264test.JPEG(t, 64, 48, 2)
	r.send(t, img, false)
	for i := 0; i < 40; i++ {
		r.send(t, img, true)
	}
	aus := drain(v, 41, 5*time.Second)
	if len(aus) != 41 {
		t.Fatalf("%d access units", len(aus))
	}
	r.op.mu.Lock()
	s := r.op.last
	r.op.mu.Unlock()
	if s.Decodes != 1 {
		t.Fatalf("%d decodes of one still picture", s.Decodes)
	}
	if s.Encodes > 12 {
		t.Fatalf("%d engine passes for a still picture", s.Encodes)
	}
	for _, au := range aus[len(aus)-10:] {
		if !au.Skip || len(au.Data) > 40 {
			t.Fatalf("converged frame: skip %v, %d bytes", au.Skip, len(au.Data))
		}
	}
}

func TestJoinGetsIDRAndSlowViewerDrops(t *testing.T) {
	r := newRig(Options{Queue: 4, MinIDRGap: time.Millisecond})
	a, _ := r.hub.Join(0)
	defer a.Close()
	slow, _ := r.hub.Join(0)
	defer slow.Close()
	var got []*AccessUnit
	for i := 0; i < 12; i++ {
		r.send(t, h264test.JPEG(t, 64, 48, i%6), false)
		got = append(got, drain(a, 1, 2*time.Second)...)
	}
	if slow.Drops() == 0 {
		t.Fatal("slow viewer did not overflow")
	}
	late, _ := r.hub.Join(0)
	defer late.Close()
	r.send(t, h264test.JPEG(t, 64, 48, 1), false)
	first := drain(late, 1, 2*time.Second)
	if len(first) != 1 || !first[0].Key {
		t.Fatal("late viewer did not start with an IDR frame")
	}
	got = append(got, drain(a, 1, 2*time.Second)...)
	if len(got) != 13 {
		t.Fatalf("fast viewer got %d of 13 access units", len(got))
	}
	r.verify(t, got, 64, 48)
	var fromSlow []*AccessUnit
	for len(slow.C()) > 0 {
		fromSlow = append(fromSlow, <-slow.C())
	}
	for i, au := range fromSlow {
		if (i == 0 || au.Seq != fromSlow[i-1].Seq+1) && !au.Key {
			t.Fatalf("slow viewer resumed at seq %d without an IDR frame", au.Seq)
		}
	}
	if len(fromSlow) == 0 || len(fromSlow) >= 13 {
		t.Fatalf("slow viewer got %d access units", len(fromSlow))
	}
}

func waitStats(t *testing.T, h *Hub, ok func(Stats) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		st := h.Stats()
		if ok(st) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats %+v", st)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestEngineOpenFailureRecovers(t *testing.T) {
	r := newRig(Options{OpenRetry: 20 * time.Millisecond})
	r.op.fail.Store(true)
	v, _ := r.hub.Join(0)
	defer v.Close()
	r.send(t, h264test.JPEG(t, 64, 48, 0), false)
	waitStats(t, r.hub, func(s Stats) bool { return s.Error != "" && s.Running })
	r.op.fail.Store(false)
	time.Sleep(30 * time.Millisecond)
	r.send(t, h264test.JPEG(t, 64, 48, 0), false)
	if aus := drain(v, 1, 2*time.Second); len(aus) != 1 || !aus[0].Key {
		t.Fatal("no IDR frame after the engine came back")
	}
	waitStats(t, r.hub, func(s Stats) bool { return s.Error == "" && s.Engine == "soft" })
}

func TestSizeChangeReconfigures(t *testing.T) {
	r := newRig(Options{})
	v, _ := r.hub.Join(0)
	defer v.Close()
	r.send(t, h264test.JPEG(t, 64, 48, 0), false)
	r.send(t, h264test.JPEG(t, 64, 48, 1), false)
	r.send(t, h264test.JPEG(t, 96, 64, 1), false)
	r.send(t, h264test.JPEG(t, 96, 64, 2), false)
	aus := drain(v, 4, 2*time.Second)
	if len(aus) != 4 || !aus[2].Key || aus[2].Config.ID == aus[0].Config.ID || aus[2].Config.Width != 96 {
		t.Fatalf("no new configuration at the size change")
	}
	r.verify(t, aus[:2], 64, 48)
	r.verify(t, aus[2:], 96, 64)
}

// faultEngine fails the encode calls named in fail (counted from 1).
type faultEngine struct {
	*ve.Soft
	calls int
	fail  map[int]ve.StatusError
}

func (f *faultEngine) Encode(r *ve.EncodeRequest) (ve.EncodeResult, error) {
	f.calls++
	if s, ok := f.fail[f.calls]; ok {
		return ve.EncodeResult{}, &ve.Error{Op: "encode", Status: s}
	}
	return f.Soft.Encode(r)
}

// TestEngineErrors: a lost pass gives an IDR frame, a full stream buffer
// a retry at a higher QP, and an engine error drops only that frame.
func TestEngineErrors(t *testing.T) {
	fe := &faultEngine{Soft: ve.NewSoft(), fail: map[int]ve.StatusError{3: ve.ErrNoPass, 5: ve.ErrStreamFull, 7: ve.ErrEngineError}}
	src := &fakeSource{}
	hub := NewHub(src.source, func() (ve.Engine, error) { return fe, nil }, Options{Queue: 64}, quiet())
	r := &rig{src: src, hub: hub, t0: time.Unix(1_700_000_000, 0), jpgs: map[int64][]byte{}}
	v, _ := hub.Join(0)
	defer v.Close()
	for i := 0; i < 7; i++ {
		r.send(t, h264test.JPEG(t, 64, 48, i), false)
	}
	aus := drain(v, 5, 2*time.Second)
	if len(aus) != 5 || !aus[0].Key || aus[1].Key || !aus[2].Key || aus[3].Key || aus[4].Key {
		t.Fatalf("got %d access units", len(aus))
	}
	if aus[3].QP <= aus[1].QP {
		t.Fatalf("QP %d after a full stream buffer", aus[3].QP)
	}
	r.verify(t, aus, 64, 48)
	waitStats(t, hub, func(s Stats) bool { return s.Errors == 1 && s.Retries == 1 })
}

func TestTargetBitrate(t *testing.T) {
	r := newRig(Options{DefaultBitrate: 8_000_000, MaxBitrate: 20_000_000, MinBitrate: 1_000_000})
	if got := r.hub.target(); got != 8_000_000 {
		t.Fatal(got)
	}
	a, _ := r.hub.Join(20_000_000)
	defer a.Close()
	if got := r.hub.target(); got != 20_000_000 {
		t.Fatal(got)
	}
	b, _ := r.hub.Join(0)
	if got := r.hub.target(); got != 8_000_000 {
		t.Fatal(got)
	}
	b.SetLimit(3_000_000)
	if got := r.hub.target(); got != 3_000_000 {
		t.Fatal(got)
	}
	b.SetLimit(100)
	if got := r.hub.target(); got != 1_000_000 {
		t.Fatal(got)
	}
	b.Close()
	a.SetBitrate(90_000_000)
	if got := r.hub.target(); got != 20_000_000 {
		t.Fatal(got)
	}
	r2 := newRig(Options{MaxViewers: 1})
	x, _ := r2.hub.Join(0)
	defer x.Close()
	if _, err := r2.hub.Join(0); !errors.Is(err, ErrTooManyViewers) {
		t.Fatal(err)
	}
}

func TestJPEGSize(t *testing.T) {
	w, h, ok := JPEGSize(h264test.JPEG(t, 70, 50, 0))
	if !ok || w != 70 || h != 50 {
		t.Fatalf("%d %d %v", w, h, ok)
	}
	for _, b := range [][]byte{nil, {0xff, 0xd8}, {0xff, 0xd8, 0xff, 0xda, 0, 2}, {1, 2, 3, 4}} {
		if _, _, ok := JPEGSize(b); ok {
			t.Errorf("% x accepted", b)
		}
	}
}

// TestChangeInSkippedFrameIsShown: at a low rate the bucket is full when
// a change arrives, so that frame is skipped; the change must still be
// coded once the capture repeats the same bytes.
func TestChangeInSkippedFrameIsShown(t *testing.T) {
	r := newRig(Options{DefaultBitrate: 10_000, MinBitrate: 10_000, Queue: 400})
	v, _ := r.hub.Join(0)
	defer v.Close()
	a, b := h264test.JPEG(t, 64, 48, 0), h264test.JPEG(t, 64, 48, 3)
	r.send(t, a, false)
	r.send(t, b, false)
	for i := 0; i < 300; i++ {
		r.send(t, b, true)
	}
	aus := drain(v, 302, 5*time.Second)
	if len(aus) != 302 {
		t.Fatalf("%d access units", len(aus))
	}
	if !aus[1].Skip {
		t.Fatal("test setup: the changed frame was not skipped")
	}
	r.verify(t, aus, 64, 48)
	last := aus[len(aus)-1]
	got := h264test.Decode(t, concat(aus), 64, 48)
	want := picture(t, b, 64, 48)
	if !bytes.Equal(got[len(got)-1].Y, want.Y) {
		t.Fatalf("final picture is not the changed frame (last seq %d)", last.Seq)
	}
}

func concat(aus []*AccessUnit) []byte {
	var s []byte
	for _, au := range aus {
		s = append(s, au.Data...)
	}
	return s
}

func TestOverflowKeepsIDR(t *testing.T) {
	h := NewHub(nil, nil, Options{Queue: 2}, quiet())
	v := &Viewer{h: h, ch: make(chan *AccessUnit, 2)}
	v.offer(&AccessUnit{Key: true, Seq: 1})
	v.offer(&AccessUnit{Seq: 2})
	v.offer(&AccessUnit{Key: true, Seq: 3})
	if au := <-v.ch; au.Seq != 3 || v.waitKey || h.wantIDR {
		t.Fatalf("got seq %d waitKey %v wantIDR %v", au.Seq, v.waitKey, h.wantIDR)
	}
	v.offer(&AccessUnit{Seq: 4})
	v.offer(&AccessUnit{Seq: 5})
	v.offer(&AccessUnit{Seq: 6})
	if !v.waitKey || !h.wantIDR || len(v.ch) != 0 {
		t.Fatal("overflow on a P frame did not wait for an IDR frame")
	}
}

// TestJoinWithoutNewFrames: a viewer that joins while the IDR frame
// requests are held back by MinIDRGap gets its IDR frame once the gap has
// passed, even when no new capture frame arrives; the hub encodes it from
// the picture it already has.
func TestJoinWithoutNewFrames(t *testing.T) {
	r := newRig(Options{MinIDRGap: 300 * time.Millisecond})
	a, _ := r.hub.Join(0)
	defer a.Close()
	r.send(t, h264test.JPEG(t, 64, 48, 0), false)
	if aus := drain(a, 1, 2*time.Second); len(aus) != 1 || !aus[0].Key {
		t.Fatal("no first IDR frame")
	}
	late, _ := r.hub.Join(0)
	defer late.Close()
	r.send(t, h264test.JPEG(t, 64, 48, 1), false)
	first := drain(late, 1, 2*time.Second)
	if len(first) != 1 || !first[0].Key {
		t.Fatal("late viewer got no IDR frame without a new capture frame")
	}
	aus := drain(a, 2, 2*time.Second)
	if len(aus) != 2 || aus[0].Key || !aus[1].Key || aus[1].Capture.Sub(aus[0].Capture) <= 0 {
		t.Fatalf("first viewer: %d access units", len(aus))
	}
	got := h264test.Decode(t, first[0].Data, 64, 48)
	want := picture(t, r.jpgs[aus[0].Capture.UnixNano()], 64, 48)
	if len(got) != 1 || !bytes.Equal(got[0].Y, want.Y) || !bytes.Equal(got[0].Cb, want.Cb) {
		t.Fatal("the IDR frame does not show the current picture")
	}
}

// pacedJPEG captures a changed picture every period.
type pacedJPEG struct {
	imgs   [][]byte
	period time.Duration
	next   time.Time
	i      int
}

func (p *pacedJPEG) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	if p.next.IsZero() {
		p.next = time.Now()
	}
	p.next = p.next.Add(p.period)
	time.Sleep(time.Until(p.next))
	p.i++
	return append(dst, p.imgs[p.i%len(p.imgs)]...), time.Now(), nil
}
func (p *pacedJPEG) Close() error { return nil }

// TestTwoHubsShareTheEngine models a Main and a Constrained Baseline
// viewer at once on one video engine that runs one job at a time, with
// the board's per-frame costs (JPEG decode 11.2 ms, encode 7.7 ms) and a
// changed picture at 30 fps: 37.8 ms of engine work per 33.3 ms frame.
// Both hubs must fall to a lower frame rate by skipping frames, not by
// queueing them: latency stays bounded and does not grow, neither hub
// starves, and the stats show the reduced rate.
func TestTwoHubsShareTheEngine(t *testing.T) {
	if raceEnabled {
		t.Skip("real-time test; the race detector distorts the timing")
	}
	if testing.Short() {
		t.Skip("5 s real-time test")
	}
	var imgs [][]byte
	for i := 0; i < 6; i++ {
		imgs = append(imgs, h264test.JPEG(t, 64, 48, i))
	}
	broker := stream.NewBroker(func() (stream.Capturer, error) {
		return &pacedJPEG{imgs: imgs, period: time.Second / 30}, nil
	}, 0, time.Second, quiet())
	broker.SetMaxFPS(30)
	var engine sync.Mutex
	open := func() (ve.Engine, error) {
		return &vetest.Model{Complexity: 2e6, DecodeTime: 11200 * time.Microsecond, EncodeTime: 7700 * time.Microsecond, Engine: &engine}, nil
	}
	opt := Options{Entropy: h264.CABAC, Queue: 64, EngineLock: &sync.Mutex{}}
	mainHub := NewHub(BrokerSource(broker), open, opt, quiet())
	opt.Entropy = h264.CAVLC
	baseHub := NewHub(BrokerSource(broker), open, opt, quiet())
	type result struct {
		n        int
		lat      []time.Duration
		first    time.Duration
		last     time.Duration
		maxDelay time.Duration
	}
	watch := func(h *Hub, out *result, done *sync.WaitGroup) {
		defer done.Done()
		v, _ := h.Join(0)
		defer v.Close()
		start := time.Now()
		var early, late []time.Duration
		for time.Since(start) < 5*time.Second {
			select {
			case au := <-v.C():
				el := time.Since(start)
				if el < time.Second {
					continue
				}
				d := au.Encoded.Sub(au.Capture)
				out.n++
				out.lat = append(out.lat, d)
				out.maxDelay = max(out.maxDelay, d)
				if el < 2*time.Second {
					early = append(early, d)
				} else if el >= 4*time.Second {
					late = append(late, d)
				}
			case <-time.After(time.Second):
				return
			}
		}
		median := func(v []time.Duration) time.Duration {
			if len(v) == 0 {
				return 0
			}
			v = slices.Clone(v)
			slices.Sort(v)
			return v[len(v)/2]
		}
		out.first, out.last = median(early), median(late)
	}
	var mr, br result
	var wg sync.WaitGroup
	wg.Add(2)
	go watch(mainHub, &mr, &wg)
	go watch(baseHub, &br, &wg)
	time.Sleep(4500 * time.Millisecond)
	ms, bs := mainHub.Stats(), baseHub.Stats()
	wg.Wait()
	for _, x := range []struct {
		name string
		r    result
		st   Stats
	}{{"main", mr, ms}, {"baseline", br, bs}} {
		fps := float64(x.r.n) / 4
		t.Logf("%s: %.1f fps (stats %.1f), capture to encoded median %v in the 2nd second, %v in the 5th, max %v",
			x.name, fps, x.st.FPS, x.r.first.Round(time.Millisecond), x.r.last.Round(time.Millisecond), x.r.maxDelay.Round(time.Millisecond))
		if fps < 12 || fps > 29 {
			t.Errorf("%s: %.1f fps; want a reduced rate without starving", x.name, fps)
		}
		if x.st.FPS > 29 || x.st.FPS < 12 {
			t.Errorf("%s: stats show %.1f fps", x.name, x.st.FPS)
		}
		if x.r.maxDelay > 150*time.Millisecond {
			t.Errorf("%s: capture to encoded reached %v", x.name, x.r.maxDelay)
		}
		// Medians and a 25 ms margin: scheduler jitter moves single frames
		// by several milliseconds, a growing queue moves the median by a
		// frame period (33 ms) or more.
		if x.r.last > x.r.first+25*time.Millisecond {
			t.Errorf("%s: latency grows from %v to %v", x.name, x.r.first, x.r.last)
		}
	}
}

func TestOddSizeDoesNotOpenTheEngine(t *testing.T) {
	r := newRig(Options{OpenRetry: 10 * time.Millisecond})
	v, _ := r.hub.Join(0)
	defer v.Close()
	for i := 0; i < 5; i++ {
		r.send(t, h264test.JPEG(t, 63, 48, i), false)
		time.Sleep(15 * time.Millisecond)
	}
	waitStats(t, r.hub, func(s Stats) bool { return s.Error != "" })
	if n := r.op.opens.Load(); n != 0 {
		t.Fatalf("the engine was opened %d times for a size it cannot code", n)
	}
}

func TestRefreshHoldsTheEngineLock(t *testing.T) {
	var engine sync.Mutex
	r := newRig(Options{MinIDRGap: 300 * time.Millisecond, EngineLock: &engine})
	a, _ := r.hub.Join(0)
	defer a.Close()
	r.send(t, h264test.JPEG(t, 64, 48, 0), false)
	if aus := drain(a, 1, 2*time.Second); len(aus) != 1 {
		t.Fatal("no first frame")
	}
	engine.Lock()
	late, _ := r.hub.Join(0)
	defer late.Close()
	if aus := drain(late, 1, time.Second); len(aus) != 0 {
		engine.Unlock()
		t.Fatal("an IDR refresh used the engine while another hub held it")
	}
	engine.Unlock()
	if aus := drain(late, 1, 2*time.Second); len(aus) != 1 || !aus[0].Key {
		t.Fatal("no IDR frame after the engine was free")
	}
}
