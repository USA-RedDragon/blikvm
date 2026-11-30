package stream

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func jpeg(b byte, n int) []byte {
	d := make([]byte, n)
	d[0], d[1] = 0xff, 0xd8
	for i := 2; i < n-2; i++ {
		d[i] = b
	}
	d[n-2], d[n-1] = 0xff, 0xd9
	return d
}

type fakeCap struct {
	frames [][]byte
	i      int
	closed *atomic.Int32
}

func (f *fakeCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	time.Sleep(2 * time.Millisecond)
	if len(f.frames) == 0 {
		return dst, time.Time{}, ErrTimeout
	}
	fr := f.frames[f.i%len(f.frames)]
	f.i++
	return append(dst, fr...), time.Now().Add(-40 * time.Millisecond), nil
}
func (f *fakeCap) Close() error { f.closed.Add(1); return nil }

// quiet() returns a logger that discards everything.
func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestTrim(t *testing.T) {
	j := jpeg(1, 100)
	padded := append(append([]byte(nil), j...), 0, 0, 0)
	if got, ok := Trim(padded); !ok || !bytes.Equal(got, j) {
		t.Fatal("padding not trimmed")
	}
	if _, ok := Trim([]byte{0, 1, 2, 3, 4}); ok {
		t.Fatal("non-JPEG accepted")
	}
	if _, ok := Trim(nil); ok {
		t.Fatal("empty accepted")
	}
}

func TestMultipartFraming(t *testing.T) {
	var buf bytes.Buffer
	frames := [][]byte{jpeg(1, 50), jpeg(2, 70), {0xff, 0xd8, '-', '-', 'b', 0xff, 0xd9}}
	at := time.UnixMicro(1700000000123456)
	for i, f := range frames {
		if err := WritePart(&buf, &Frame{Data: f, Seq: uint64(i + 1), Time: at}); err != nil {
			t.Fatal(err)
		}
	}
	_, params, err := mime.ParseMediaType(ContentType)
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(&buf, params["boundary"])
	for i, want := range frames {
		p, err := mr.NextPart()
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		if p.Header.Get(HeaderSeq) != strconv.Itoa(i+1) || p.Header.Get(HeaderCaptureTime) != "1700000000123456" || p.Header.Get(HeaderSendTime) == "" {
			t.Fatalf("part %d headers %v", i, p.Header)
		}
		if p.Header.Get("Content-Type") != "image/jpeg" {
			t.Fatalf("part %d type %q", i, p.Header.Get("Content-Type"))
		}
		got, _ := io.ReadAll(p)
		if !bytes.Equal(got, want) {
			t.Fatalf("part %d body mismatch", i)
		}
	}
}

func TestBrokerLifecycle(t *testing.T) {
	var opens, closes atomic.Int32
	open := func() (Capturer, error) {
		opens.Add(1)
		return &fakeCap{frames: [][]byte{jpeg(1, 64), jpeg(2, 64)}, closed: &closes}, nil
	}
	b := NewBroker(open, 0, 50*time.Millisecond, quiet())
	time.Sleep(20 * time.Millisecond)
	if opens.Load() != 0 {
		t.Fatal("capture started without viewers")
	}
	s1 := b.Subscribe()
	s2 := b.Subscribe()
	f1 := <-s1.C()
	f2 := <-s2.C()
	if f1 == nil || f2 == nil || b.Viewers() != 2 {
		t.Fatal("no frames")
	}
	s1.Close()
	s2.Close()
	deadline := time.Now().Add(2 * time.Second)
	for closes.Load() == 0 || b.Stats().Running {
		if time.Now().After(deadline) {
			t.Fatal("capture not stopped after last viewer left")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if opens.Load() != 1 {
		t.Fatalf("opened %d times", opens.Load())
	}
	st := b.Stats()
	if st.Running || st.Viewers != 0 || st.AvgFrameSize != 64 {
		t.Fatalf("stats %+v", st)
	}
	snap, err := b.Snapshot(context.Background())
	if err != nil || len(snap) != 64 {
		t.Fatal("snapshot", err)
	}
}

func TestDropSame(t *testing.T) {
	var closes atomic.Int32
	same := jpeg(7, 64)
	open := func() (Capturer, error) {
		return &fakeCap{frames: [][]byte{same}, closed: &closes}, nil
	}
	b := NewBroker(open, 5, time.Second, quiet())
	s := b.Subscribe()
	defer s.Close()
	var seqs []uint64
	timeout := time.After(3 * time.Second)
	for len(seqs) < 3 {
		select {
		case f := <-s.C():
			seqs = append(seqs, f.Seq)
		case <-timeout:
			t.Fatal("no keepalive frames")
		}
	}
	st := b.Stats()
	if st.Dropped < 5 {
		t.Fatalf("dropped %d, want at least 5", st.Dropped)
	}
	if st.SentFPS >= st.CapturedFPS {
		t.Fatalf("sent %v >= captured %v", st.SentFPS, st.CapturedFPS)
	}
}

func TestOpenErrorRetries(t *testing.T) {
	var n atomic.Int32
	var closes atomic.Int32
	open := func() (Capturer, error) {
		if n.Add(1) < 3 {
			return nil, errors.New("busy")
		}
		return &fakeCap{frames: [][]byte{jpeg(1, 64)}, closed: &closes}, nil
	}
	b := NewBroker(open, 0, time.Second, quiet())
	s := b.Subscribe()
	defer s.Close()
	select {
	case <-s.C():
	case <-time.After(5 * time.Second):
		t.Fatal("did not recover from open errors")
	}
}

func TestServeHTTP(t *testing.T) {
	var closes atomic.Int32
	open := func() (Capturer, error) {
		return &fakeCap{frames: [][]byte{jpeg(1, 64), jpeg(2, 80)}, closed: &closes}, nil
	}
	b := NewBroker(open, 0, 50*time.Millisecond, quiet())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { Serve(r.Context(), w, b, nil) }))
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Get("Content-Type") != ContentType {
		t.Fatal(resp.Header.Get("Content-Type"))
	}
	mr := multipart.NewReader(bufio.NewReader(resp.Body), Boundary)
	for i := 0; i < 5; i++ {
		p, err := mr.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		d, _ := io.ReadAll(p)
		if _, ok := Trim(d); !ok {
			t.Fatal("bad frame")
		}
	}
	resp.Body.Close()
	var wg sync.WaitGroup
	wg.Wait()
	deadline := time.Now().Add(2 * time.Second)
	for b.Viewers() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("viewer not removed after disconnect")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFrameTimeIsCaptureTime(t *testing.T) {
	var closes atomic.Int32
	b := NewBroker(func() (Capturer, error) {
		return &fakeCap{frames: [][]byte{jpeg(1, 64), jpeg(2, 64)}, closed: &closes}, nil
	}, 0, time.Second, quiet())
	s := b.Subscribe()
	defer s.Close()
	f := <-s.C()
	age := time.Since(f.Time)
	if age < 40*time.Millisecond || age > time.Second {
		t.Fatalf("frame age %v, want the capture time from the device", age)
	}
	if d := f.Dequeued.Sub(f.Time); d < 39*time.Millisecond || d > 200*time.Millisecond {
		t.Fatalf("dequeue minus capture %v", d)
	}
	if ms := b.Stats().DeviceMs; ms < 39 || ms > 200 {
		t.Fatalf("device_ms %v", ms)
	}
}

func TestKeepAliveWithIdenticalFrames(t *testing.T) {
	var closes atomic.Int32
	same := jpeg(7, 64)
	b := NewBroker(func() (Capturer, error) { return &fakeCap{frames: [][]byte{same}, closed: &closes}, nil }, 1000000, time.Second, quiet())
	s := b.Subscribe()
	defer s.Close()
	<-s.C()
	start := time.Now()
	select {
	case <-s.C():
		if d := time.Since(start); d < 800*time.Millisecond || d > 1500*time.Millisecond {
			t.Fatalf("keepalive after %v, want about %v", d, KeepAlive)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no keepalive frame")
	}
}

type pacedCap struct {
	period time.Duration
	next   time.Time
	i      byte
}

func (p *pacedCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	if p.next.IsZero() {
		p.next = time.Now()
	}
	p.next = p.next.Add(p.period)
	time.Sleep(time.Until(p.next))
	p.i++
	return append(dst, jpeg(p.i, 64)...), time.Now(), nil
}
func (p *pacedCap) Close() error { return nil }

func TestMaxFPS(t *testing.T) {
	for _, c := range []struct{ fps, want int }{{25, 25}, {30, 30}, {0, 50}} {
		b := NewBroker(func() (Capturer, error) { return &pacedCap{period: 20 * time.Millisecond}, nil }, 0, time.Second, quiet())
		b.SetMaxFPS(c.fps)
		s := b.Subscribe()
		<-s.C()
		n := 0
		var gaps []time.Duration
		last := time.Now()
		deadline := time.After(2 * time.Second)
	loop:
		for {
			select {
			case <-s.C():
				n++
				gaps = append(gaps, time.Since(last))
				last = time.Now()
			case <-deadline:
				break loop
			}
		}
		s.Close()
		got := n / 2
		if got < c.want*85/100 || got > c.want*110/100 {
			t.Errorf("max fps %d with 50 fps capture: got %d fps, want about %d", c.fps, got, c.want)
		}
		for _, g := range gaps {
			if c.fps > 0 && g > 2*time.Second/time.Duration(c.fps)+10*time.Millisecond {
				t.Errorf("max fps %d: gap %v", c.fps, g)
			}
		}
	}
}

func TestPacedChangeNotLostToDedupe(t *testing.T) {
	var closes atomic.Int32
	a, b2 := jpeg(1, 64), jpeg(2, 64)
	frames := [][]byte{a, b2, b2, b2, b2, b2, b2, b2}
	br := NewBroker(func() (Capturer, error) { return &fakeCap{frames: frames, closed: &closes}, nil }, 1000, time.Second, quiet())
	br.SetMaxFPS(100)
	s := br.Subscribe()
	defer s.Close()
	seenB := false
	timeout := time.After(2 * time.Second)
	for !seenB {
		select {
		case f := <-s.C():
			seenB = f.Data[2] == 2
		case <-timeout:
			t.Fatal("changed frame never published")
		}
	}
}

func TestSubscribeAllGetsDuplicates(t *testing.T) {
	var closed atomic.Int32
	a, b := jpeg(1, 50), jpeg(2, 50)
	frames := [][]byte{a, a, a, a, b, b, b, b}
	fc := &fakeCap{frames: frames, closed: &closed}
	br := NewBroker(func() (Capturer, error) { return fc, nil }, 100, time.Second, quiet())
	all := br.SubscribeAll()
	defer all.Close()
	if br.Viewers() != 0 {
		t.Fatal("SubscribeAll counted as a viewer")
	}
	dups, fresh := 0, 0
	for i := 0; i < 16; i++ {
		f := <-all.C()
		if f.Dup {
			dups++
		} else {
			fresh++
		}
	}
	if dups == 0 || fresh == 0 {
		t.Fatalf("dups %d fresh %d", dups, fresh)
	}
	if st := br.Stats(); st.Dropped == 0 {
		t.Fatal("viewers were sent duplicates")
	}
}

func TestOfferKeepsChange(t *testing.T) {
	s := &Sub{ch: make(chan *Frame, 1), all: true}
	s.offer(&Frame{Seq: 1})
	s.offer(&Frame{Seq: 1, Dup: true})
	if f := <-s.C(); f.Dup {
		t.Fatal("a duplicate hid a pending change")
	}
	s.offer(&Frame{Seq: 2, Dup: true})
	s.offer(&Frame{Seq: 2, Dup: true})
	if f := <-s.C(); !f.Dup {
		t.Fatal("duplicate lost its mark")
	}
}

func TestSubscribeAllIsPaced(t *testing.T) {
	b := NewBroker(func() (Capturer, error) { return &pacedCap{period: 20 * time.Millisecond}, nil }, 30, time.Second, quiet())
	b.SetMaxFPS(25)
	s := b.SubscribeAll()
	defer s.Close()
	<-s.C()
	n := 0
	deadline := time.After(2 * time.Second)
	for {
		select {
		case <-s.C():
			n++
			continue
		case <-deadline:
		}
		break
	}
	if n < 40 || n > 55 {
		t.Fatalf("%d frames in 2 s at 25 fps pacing", n)
	}
}

// sameCap delivers the same JPEG at a fixed period.
type sameCap struct{ pacedCap }

func (p *sameCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	if p.next.IsZero() {
		p.next = time.Now()
	}
	p.next = p.next.Add(p.period)
	time.Sleep(time.Until(p.next))
	return append(dst, jpeg(7, 64)...), time.Now(), nil
}

// TestSubscribeAllDuplicatesArePaced: on a still picture captured at 50
// fps with 25 fps pacing, SubscribeAll gets about 25 frames a second, not
// every captured duplicate.
func TestSubscribeAllDuplicatesArePaced(t *testing.T) {
	b := NewBroker(func() (Capturer, error) { return &sameCap{pacedCap{period: 20 * time.Millisecond}}, nil }, 1000, time.Second, quiet())
	b.SetMaxFPS(25)
	s := b.SubscribeAll()
	defer s.Close()
	<-s.C()
	n := 0
	deadline := time.After(2 * time.Second)
	for {
		select {
		case <-s.C():
			n++
			continue
		case <-deadline:
		}
		break
	}
	if n < 25 || n > 55 {
		t.Fatalf("%d frames in 2 s at 25 fps pacing", n)
	}
}

// scriptCap returns the scripted frames every period, then times out.
type scriptCap struct {
	frames [][]byte
	period time.Duration
	next   time.Time
	i      int
}

func (s *scriptCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	if s.i >= len(s.frames) {
		time.Sleep(50 * time.Millisecond)
		return dst, time.Time{}, ErrTimeout
	}
	if s.next.IsZero() {
		s.next = time.Now()
	}
	s.next = s.next.Add(s.period)
	time.Sleep(time.Until(s.next))
	f := s.frames[s.i]
	s.i++
	return append(dst, f...), time.Now(), nil
}
func (s *scriptCap) Close() error { return nil }

// TestSubscribeAllGetsLastChange: a change that comes right after a
// duplicate took the encoder's slot, as the last frame before the capture
// goes quiet(), still reaches SubscribeAll at once and marked as changed.
func TestSubscribeAllGetsLastChange(t *testing.T) {
	a, b := jpeg(1, 64), jpeg(2, 64)
	frames := [][]byte{a, a, a, a, a, b}
	br := NewBroker(func() (Capturer, error) { return &scriptCap{frames: frames, period: 10 * time.Millisecond}, nil }, 1000, time.Second, quiet())
	br.SetMaxFPS(25)
	s := br.SubscribeAll()
	defer s.Close()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case f := <-s.C():
			if f.Data[2] == 2 {
				if f.Dup {
					t.Fatal("the change was marked as a duplicate")
				}
				return
			}
		case <-timeout:
			t.Fatal("the last change never reached SubscribeAll")
		}
	}
}

// TestSentBitrateWithoutViewers: with only the encoder reading a 50 fps
// capture paced to 25 fps, the stats report the rate MJPEG viewers would
// get, 25 frames of 64 bytes a second.
func TestSentBitrateWithoutViewers(t *testing.T) {
	b := NewBroker(func() (Capturer, error) { return &pacedCap{period: 20 * time.Millisecond}, nil }, 30, time.Second, quiet())
	b.SetMaxFPS(25)
	s := b.SubscribeAll()
	defer s.Close()
	deadline := time.After(1500 * time.Millisecond)
	for {
		select {
		case <-s.C():
			continue
		case <-deadline:
		}
		break
	}
	st := b.Stats()
	if want := 25 * 64 * 8; st.Viewers != 0 || st.SentBitrate < want*85/100 || st.SentBitrate > want*115/100 {
		t.Fatalf("sent bitrate %d with %d viewers, want about %d", st.SentBitrate, st.Viewers, want)
	}
}
