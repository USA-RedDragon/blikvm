package web

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/audio"
	"github.com/coder/websocket"
)

type pcmEnc struct{}

func (pcmEnc) Encode(pcm []int16, out []byte) (int, error) {
	binary.LittleEndian.PutUint16(out, uint16(pcm[0]))
	return 3, nil
}
func (pcmEnc) SetBitrate(int) error { return nil }

func newAudioEnv(t *testing.T) (*env, *audio.Hub) {
	e := newEnv(t, true)
	hub := audio.NewHub(func() (audio.Source, error) { return audio.NewFakeSource(), nil },
		func(audio.Options) (audio.Encoder, error) { return pcmEnc{}, nil },
		audio.Options{IdleStop: 50 * time.Millisecond}, quiet())
	d := e.s.d
	d.Audio = hub
	d.SetupChanged = nil
	s := New(d)
	t.Cleanup(s.Close)
	e.s = s
	e.srv.Close()
	e.srv = httptest.NewTLSServer(s)
	t.Cleanup(e.srv.Close)
	jar, _ := cookiejar.New(nil)
	e.c = e.srv.Client()
	e.c.Jar = jar
	return e, hub
}

func TestAudioWebSocket(t *testing.T) {
	e, hub := newAudioEnv(t)
	csrf := e.login(t)
	u, _ := url.Parse(e.srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := websocket.Dial(ctx, "wss://"+u.Host+"/api/audio/ws?csrf=wrong", &websocket.DialOptions{HTTPClient: e.c}); err == nil {
		t.Fatal("wrong CSRF token accepted")
	}
	c, _, err := websocket.Dial(ctx, "wss://"+u.Host+"/api/audio/ws?csrf="+url.QueryEscape(csrf), &websocket.DialOptions{HTTPClient: e.c})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	m, _ := next(t, ctx, c)
	if m["t"] != "hello" || m["rate"] != 48000.0 || m["header_len"] != float64(AudioHeaderLen) {
		t.Fatalf("hello %v", m)
	}
	if hub.Stats().Running {
		t.Fatal("capture runs before a listener starts")
	}
	sendJSON(t, ctx, c, map[string]any{"t": "start", "format": "opus", "preset": "low"})
	if m, _ := next(t, ctx, c); m["t"] != "started" || m["format"] != "opus" || m["frame_samples"] != 480.0 {
		t.Fatalf("started %v", m)
	}
	var lastSeq uint32
	for i := range 20 {
		_, b := next(t, ctx, c)
		if len(b) != AudioHeaderLen+3 || b[0] != AudioPacketVersion {
			t.Fatalf("packet %d: %d bytes", i, len(b))
		}
		seq := binary.BigEndian.Uint32(b[4:])
		if binary.BigEndian.Uint16(b[2:]) != 480 || (lastSeq != 0 && seq != lastSeq+1) {
			t.Fatalf("packet %d: samples %d seq %d after %d", i, binary.BigEndian.Uint16(b[2:]), seq, lastSeq)
		}
		lastSeq = seq
		capture := time.UnixMicro(int64(binary.BigEndian.Uint64(b[8:])))
		sent := time.UnixMicro(int64(binary.BigEndian.Uint64(b[16:])))
		if d := sent.Sub(capture); d < 0 || d > time.Second {
			t.Fatalf("packet %d sent %v after capture", i, d)
		}
	}
	if s := hub.Stats(); !s.Running || s.Bitrate != 48000 {
		t.Fatalf("stats %+v", s)
	}
	sendJSON(t, ctx, c, map[string]any{"t": "start", "format": "pcm"})
	for {
		m, b := next(t, ctx, c)
		if m != nil && m["t"] == "started" {
			if m["format"] != "pcm" {
				t.Fatalf("%v", m)
			}
			break
		}
		_ = b
	}
	_, b := next(t, ctx, c)
	if len(b) != AudioHeaderLen+480*4 {
		t.Fatalf("pcm packet %d bytes", len(b))
	}
	sendJSON(t, ctx, c, map[string]any{"t": "stop"})
	for {
		m, _ := next(t, ctx, c)
		if m != nil && m["t"] == "stopped" {
			break
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for hub.Stats().Running {
		if time.Now().After(deadline) {
			t.Fatal("capture still runs after the last listener stopped")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAudioDisabled(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	resp, _ := e.do(t, "GET", "/api/audio/ws?csrf="+url.QueryEscape(csrf), "", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestVideoSocketAudioNeedsWebRTC(t *testing.T) {
	v := newVideoEnv(t)
	v.s.d.Audio = audio.NewHub(func() (audio.Source, error) { return audio.NewFakeSource(), nil }, nil, audio.Options{}, quiet())
	csrf := v.login(t)
	c, ctx := v.dial(t, csrf)
	m, _ := next(t, ctx, c)
	if m["t"] != "hello" || m["audio"] != true {
		t.Fatalf("hello %v", m)
	}
	sendJSON(t, ctx, c, map[string]any{"t": "audio", "on": true})
	if m, _ := next(t, ctx, c); m["t"] != "error" {
		t.Fatalf("audio without a WebRTC session: %v", m)
	}
}
