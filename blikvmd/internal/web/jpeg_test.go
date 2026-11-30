package web

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/jpegq"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/netsim"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
)

// chipCap is a capture chip: 50 frames a second whose DQT tables and size
// follow the quality last written to it.
type chipCap struct {
	mu     sync.Mutex
	q      int
	base   int
	writes []int
}

func (c *chipCap) Write(_ context.Context, q int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.q = q
	c.writes = append(c.writes, q)
	return nil
}

func (c *chipCap) quality() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.q
}

var sizeAt = map[int]float64{jpegq.Stock: 1, 60: 0.77, 65: 0.85, 70: 0.9, 75: 0.95, 80: 1.07, 85: 1.27, 90: 1.5} //nolint:gochecknoglobals // test table

func (c *chipCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	time.Sleep(20 * time.Millisecond)
	c.mu.Lock()
	q, base := c.q, c.base
	c.mu.Unlock()
	t := jpegq.TablesFor(q)
	b := dst[:0]
	b = append(b, 0xff, 0xd8, 0xff, 0xdb, 0, 132, 0)
	b = append(b, t[:64]...)
	b = append(b, 1)
	b = append(b, t[64:]...)
	b = append(b, 0xff, 0xda, 0, 2)
	n := int(float64(base) * sizeAt[q])
	b = append(b, make([]byte, max(0, n-len(b)-2))...)
	return append(b, 0xff, 0xd9), time.Now(), nil
}

func (c *chipCap) Close() error { return nil }

// newJPEGEnv is newEnv with a capture chip and the JPEG quality control.
func newJPEGEnv(t *testing.T, chip *chipCap) (*env, *jpegq.Controller) {
	t.Helper()
	e := newEnv(t, true)
	d := e.s.d
	d.Video = stream.NewBroker(func() (stream.Capturer, error) { return chip, nil }, 0, time.Second, quiet())
	d.Video.SetMaxFPS(30)
	d.JPEG = jpegq.New(chip, jpegq.Options{FPS: 30, DeviceFPS: func() int { return 50 }})
	d.Video.OnFrame(d.JPEG.Frame)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.JPEG.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	s := New(d)
	t.Cleanup(s.Close)
	e.s = s
	e.srv.Close()
	e.srv = httptest.NewUnstartedServer(s)
	e.srv.Config.ConnContext = ConnContext
	e.srv.StartTLS()
	t.Cleanup(e.srv.Close)
	jar, _ := cookiejar.New(nil)
	e.c = e.srv.Client()
	e.c.Jar = jar
	e.login(t)
	return e, d.JPEG
}

// watch reads the MJPEG stream for d and returns the bytes read.
func watch(t *testing.T, e *env, d time.Duration) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+"/api/stream.mjpeg", nil)
	resp, err := e.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, _ := io.Copy(io.Discard, resp.Body)
	return int(n)
}

func TestMJPEGViewerSetsTheJPEGQuality(t *testing.T) {
	chip := &chipCap{base: 60 << 10}
	e, c := newJPEGEnv(t, chip)
	watch(t, e, 12*time.Second)
	st := c.Status()
	t.Logf("status %+v, writes %v", st, chip.writes)
	if st.LinkBps <= 0 {
		t.Fatal("no link rate from the MJPEG connection")
	}
	if chip.quality() != 90 {
		t.Fatalf("quality %d on loopback with 60 KB frames, want 90", chip.quality())
	}
	_, m := e.do(t, "GET", "/api/status", nil, nil)
	video, _ := m["video"].(map[string]any)
	if j, ok := video["jpeg"].(map[string]any); !ok || j["quality"] != float64(90) {
		t.Fatalf("status video.jpeg = %v", video["jpeg"])
	}
}

// TestMJPEGLinkOverNetem streams MJPEG through real TLS and TCP over a
// loopback link shaped by netem (40 Mbit/s, 5 ms one-way delay, MTU
// 1500) with frames too large for it, so the link is full: the link rate
// measured from the ACKs must match the rate the client receives, and the
// quality must go to the lowest step.
func TestMJPEGLinkOverNetem(t *testing.T) {
	if raceEnabled {
		t.Skip("real-time test; the race detector distorts the timing")
	}
	if testing.Short() {
		t.Skip("15 s real-time test")
	}
	if !netsim.Enter(t) {
		return
	}
	if out, err := exec.CommandContext(t.Context(), "ip", "link", "set", "lo", "mtu", "1500").CombinedOutput(); err != nil {
		t.Fatalf("ip link: %v %s", err, out)
	}
	netsim.Shape(t, netsim.Link{RateBps: 40_000_000, DelayMs: 5, LimitPackets: 1000}, true)
	chip := &chipCap{base: 250 << 10}
	e, c := newJPEGEnv(t, chip)
	var rates []float64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(500 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tk.C:
				st := c.Status()
				rates = append(rates, st.LinkBps)
				t.Logf("quality %d link %.1f Mbit/s budget %d KB p90 %d KB %s", st.Quality, st.LinkBps/1e6, st.Budget>>10, st.P90>>10, st.Reason)
			}
		}
	}()
	const d = 15 * time.Second
	n := watch(t, e, d)
	close(stop)
	<-done
	got := float64(n) * 8 / d.Seconds()
	steady := append([]float64(nil), rates[len(rates)/3:]...)
	slices.Sort(steady)
	med := steady[len(steady)/2]
	t.Logf("received %.1f Mbit/s, measured link median %.1f Mbit/s, writes %v", got/1e6, med/1e6, chip.writes)
	if med < 0.75*got || med > 1.4*got {
		t.Errorf("measured link %.1f Mbit/s, received %.1f Mbit/s", med/1e6, got/1e6)
	}
	if q := chip.quality(); q != jpegq.Qualities[0] {
		t.Errorf("quality %d on a full link, want %d", q, jpegq.Qualities[0])
	}
}
