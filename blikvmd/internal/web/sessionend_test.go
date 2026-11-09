package web

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestStreamEndsAfterLogout(t *testing.T) {
	e := newEnv(t, true)
	e.s.recheck = 50 * time.Millisecond
	csrf := e.login(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+"/api/stream.mjpeg", nil)
	resp, err := e.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 64)
	if _, err := io.ReadAtLeast(resp.Body, buf, 40); err != nil {
		t.Fatal(err)
	}
	e.do(t, "POST", "/api/logout", csrf, nil, nil)
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, resp.Body)
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("MJPEG stream still open after logout")
	}
	if ctx.Err() != nil {
		t.Fatal("stream ended only by the client timeout")
	}
}

func TestStatusSocketEndsAfterLogout(t *testing.T) {
	e := newEnv(t, true)
	e.s.recheck = 50 * time.Millisecond
	csrf := e.login(t)
	u, _ := url.Parse(e.srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "wss://"+u.Host+"/api/ws?csrf="+url.QueryEscape(csrf), &websocket.DialOptions{HTTPClient: e.c})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	if _, _, err := c.Read(ctx); err != nil {
		t.Fatal(err)
	}
	e.do(t, "POST", "/api/logout", csrf, nil, nil)
	rctx, rcancel := context.WithTimeout(ctx, 3*time.Second)
	defer rcancel()
	for {
		_, _, err := c.Read(rctx)
		if err == nil {
			continue
		}
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("status socket not closed after logout: %v", err)
		}
		return
	}
}
