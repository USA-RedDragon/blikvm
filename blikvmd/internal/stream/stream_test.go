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

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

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
	b := NewBroker(open, 0, 50*time.Millisecond, quiet)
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
	b := NewBroker(open, 5, time.Second, quiet)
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
	b := NewBroker(open, 0, time.Second, quiet)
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
	b := NewBroker(open, 0, 50*time.Millisecond, quiet)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { Serve(r.Context(), w, b) }))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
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
	}, 0, time.Second, quiet)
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
	b := NewBroker(func() (Capturer, error) { return &fakeCap{frames: [][]byte{same}, closed: &closes}, nil }, 1000000, time.Second, quiet)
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
