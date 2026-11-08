package main

import (
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/v4l2"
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
		io.WriteString(w, r.Proto)
	}), certs.GetCertificate, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go hs.ServeTLS(ln, "", "")
	defer hs.Close()
	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := conn.ConnectionState().NegotiatedProtocol; p == "h2" {
		t.Fatalf("server negotiated %q", p)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: true}}
	resp, err := c.Get("https://" + ln.Addr().String() + "/")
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
	if h, r, err := setupH264(c, broker, log); h != nil || r != nil || err != nil {
		t.Fatal("disabled H.264 set up")
	}
	c = config.Default()
	c.Video.H264.Engine = config.EngineSoft
	c.Video.H264.Profile = config.ProfileBaseline
	h, r, err := setupH264(c, broker, log)
	if err != nil || h == nil || r == nil {
		t.Fatal(err)
	}
	defer r.Close()
	o := h.Options()
	if o.DefaultBitrate != 50_000_000 || o.MaxBitrate != 50_000_000 || o.Entropy != h264.CAVLC {
		t.Fatalf("options %+v", o)
	}
	if got := presetRates(c.Video.H264); got["high"] != 20_000_000 || got["default"] != 50_000_000 || got["low"] != 8_000_000 {
		t.Fatal(got)
	}
	c.Video.WebRTC.Enabled = false
	if _, r, _ := setupH264(c, broker, log); r != nil {
		t.Fatal("WebRTC set up while disabled")
	}
}
