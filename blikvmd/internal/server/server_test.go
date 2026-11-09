package server

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/gadget"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/v4l2"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/web"
)

func TestPickFPS(t *testing.T) {
	info := v4l2.Info{Modes: []v4l2.Mode{{Width: 1920, Height: 1080, FPS: []int{50, 30, 25, 20, 10}}, {Width: 1280, Height: 720, FPS: []int{60}}}}
	cases := []struct {
		w, h, want, got int
		ok              bool
	}{
		{1920, 1080, 30, 30, true},
		{1920, 1080, 40, 30, true},
		{1920, 1080, 60, 50, true},
		{1920, 1080, 5, 10, true},
		{1280, 720, 30, 60, true},
		{800, 600, 30, 30, false},
	}
	for _, c := range cases {
		got, ok := pickFPS(info, c.w, c.h, c.want)
		if got != c.got || ok != c.ok {
			t.Errorf("pickFPS(%dx%d@%d) = %d %v, want %d %v", c.w, c.h, c.want, got, ok, c.got, c.ok)
		}
	}
}

func TestServerSpeaksOnlyHTTP1(t *testing.T) {
	dir := t.TempDir()
	certs, _, err := tlscert.Open("", "", dir, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	hs := newHTTPServer("127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Proto)
	}), certs.GetCertificate, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = hs.ServeTLS(ln, "", "") }()
	defer hs.Close()
	d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}}} //nolint:gosec // the test certificate is self-signed
	nc, err := d.DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	conn, ok := nc.(*tls.Conn)
	if !ok {
		t.Fatalf("dial returned %T", nc)
	}
	if p := conn.ConnectionState().NegotiatedProtocol; p == "h2" {
		t.Fatalf("server negotiated %q", p)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: true}} //nolint:gosec // the test certificate is self-signed
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "HTTP/1.1" {
		t.Fatalf("request used %s", b)
	}
}

func TestSetupH264(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := config.Default()
	broker := stream.NewBroker(nil, 0, time.Second, log)
	c.Video.H264.Enabled = false
	if s, err := setupH264(c, broker, log); s.hub != nil || s.rtc != nil || err != nil {
		t.Fatal("disabled H.264 set up")
	}
	c = config.Default()
	c.Video.H264.Engine = config.EngineSoft
	c.Video.H264.Profile = config.ProfileBaseline
	s, err := setupH264(c, broker, log)
	if err != nil || s.hub == nil || s.rtc == nil || s.baseline != nil {
		t.Fatal("baseline setup", err)
	}
	defer s.rtc.Close()
	o := s.hub.Options()
	if o.DefaultBitrate != 50_000_000 || o.MaxBitrate != 50_000_000 || o.Entropy != h264.CAVLC {
		t.Fatalf("options %+v", o)
	}
	if got := presetRates(c.Video.H264); got["high"] != 20_000_000 || got["default"] != 50_000_000 || got["low"] != 8_000_000 {
		t.Fatal(got)
	}
	c.Video.H264.Profile = config.ProfileMain
	m, err := setupH264(c, broker, log)
	if err != nil || m.baseline == nil || m.hub.Options().Entropy != h264.CABAC || m.baseline.Options().Entropy != h264.CAVLC {
		t.Fatal("main setup has no Constrained Baseline hub for WebRTC", err)
	}
	m.rtc.Close()
	c.Video.WebRTC.Enabled = false
	if s, _ := setupH264(c, broker, log); s.rtc != nil || s.baseline != nil {
		t.Fatal("WebRTC set up while disabled")
	}
}

func TestStartup(t *testing.T) {
	d := &daemon{c: config.Config{HID: config.HID{Enabled: true}, ATX: config.ATX{Mode: config.ATXEnabled}}}
	d.markStarting()
	d.startup.set(web.PartATX, web.SubUnavailable, errors.New("no gpiochip"))
	got := d.startup.list()
	want := []web.Subsystem{{Name: web.PartUSB, State: web.SubStarting}, {Name: web.PartATX, State: web.SubUnavailable, Error: "no gpiochip"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("startup %+v, want %+v", got, want)
	}
	got[0].State = "changed"
	if d.startup.list()[0].State != web.SubStarting {
		t.Fatal("list returned the tracker's own slice")
	}
}

func TestAttachGadgetEndsWithContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	g, err := attachGadget(ctx, gadget.Options{Root: t.TempDir(), Name: "g1"}, slog.New(slog.DiscardHandler))
	if g != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v %v", g, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
}
