package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/atx"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/msd"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/coder/websocket"
)

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

type rec struct {
	mu sync.Mutex
	r  [][]byte
}

func (w *rec) WriteReport(b []byte) error {
	w.mu.Lock()
	w.r = append(w.r, append([]byte(nil), b...))
	w.mu.Unlock()
	return nil
}

func (w *rec) all() [][]byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([][]byte(nil), w.r...)
}

type fakeOut struct {
	mu sync.Mutex
	ev []bool
}

func (f *fakeOut) Set(p bool) error { f.mu.Lock(); f.ev = append(f.ev, p); f.mu.Unlock(); return nil }
func (f *fakeOut) Close() error     { return nil }

type fakeLun struct{ file string }

func (f *fakeLun) Attach(p string, cdrom, ro bool) error { f.file = p; return nil }
func (f *fakeLun) Eject() error                          { f.file = ""; return nil }

type fakeCap struct{}

func (fakeCap) Read(dst []byte, _ int) ([]byte, time.Time, error) {
	time.Sleep(5 * time.Millisecond)
	return append(dst, 0xff, 0xd8, 1, 2, 3, 0xff, 0xd9), time.Now(), nil
}
func (fakeCap) Close() error { return nil }

type env struct {
	srv    *httptest.Server
	c      *http.Client
	kbd    *rec
	power  *fakeOut
	lun    *fakeLun
	h      *fakeHelper
	s      *Server
	setups chan struct{}
}

func newEnv(t *testing.T, withPassword bool) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{kbd: &rec{}, power: &fakeOut{}, lun: &fakeLun{}, h: newFakeHelper("")}
	if withPassword {
		e.h.pw = "hunter22"
	}
	store, err := msd.New(filepath.Join(dir, "msd"), e.lun)
	if err != nil {
		t.Fatal(err)
	}
	a := atx.New(atx.Lines{Power: e.power, Reset: &fakeOut{}}, atx.Timings{PowerShort: 10 * time.Millisecond, PowerLong: 10 * time.Millisecond, Reset: 10 * time.Millisecond}, "enabled", quiet())
	t.Cleanup(func() { a.Close() })
	e.setups = make(chan struct{}, 100)
	s := New(Deps{
		SetupChanged: func() { e.setups <- struct{}{} },
		Log:          quiet(), Helper: e.h, DataDir: dir, Sessions: auth.NewSessions(time.Hour, time.Hour),
		Limiter: auth.NewLimiter(3, time.Minute, time.Minute), SessionMax: time.Hour,
		Video:     stream.NewBroker(func() (stream.Capturer, error) { return fakeCap{}, nil }, 0, 50*time.Millisecond, quiet()),
		VideoInfo: func() VideoInfo { return VideoInfo{Enabled: true, Width: 1920, Height: 1080, FPS: 30} },
		HID:       hid.NewController(e.kbd, &rec{}, nil, 0), USBState: func() string { return "configured" },
		USBBus:      func() hid.BusStatus { return hid.BusStatus{State: "suspended", HostAsleep: true, RemoteWakeup: true} },
		PasteLayout: "de",
		MSD:         store, ATX: a, Version: "test",
	})
	t.Cleanup(s.Close)
	e.s = s
	e.srv = httptest.NewUnstartedServer(s)
	e.srv.Config.ConnContext = ConnContext
	e.srv.StartTLS()
	t.Cleanup(e.srv.Close)
	jar, _ := cookiejar.New(nil)
	e.c = e.srv.Client()
	e.c.Jar = jar
	return e
}

func (e *env) do(t *testing.T, method, path, csrf string, body any, hdr map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	var r io.Reader
	if b, ok := body.([]byte); ok {
		r = bytes.NewReader(b)
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, e.srv.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := e.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	data, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(data, &m)
	return resp, m
}

func (e *env) login(t *testing.T) string {
	t.Helper()
	resp, m := e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "hunter22"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d %v", resp.StatusCode, m)
	}
	csrf, ok := m["csrf"].(string)
	if !ok {
		t.Fatalf("login: no CSRF token in %v", m)
	}
	return csrf
}

func TestSetupModeServesOnlySetup(t *testing.T) {
	e := newEnv(t, false)
	for _, p := range []string{"/", "/app.js"} {
		if resp, _ := e.do(t, "GET", p, "", nil, nil); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	for _, p := range []string{"/api/status", "/api/session", "/api/stream.mjpeg", "/api/msd"} {
		resp, m := e.do(t, "GET", p, "", nil, nil)
		if resp.StatusCode != http.StatusServiceUnavailable || m["setup"] != true {
			t.Errorf("%s: %d %v", p, resp.StatusCode, m)
		}
	}
	if resp, _ := e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "x"}, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("login in setup mode: %d", resp.StatusCode)
	}
	resp, m := e.do(t, "GET", "/api/setup", "", nil, nil)
	code := e.s.SetupCode(t.Context())
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || m["required"] != true || code == "" || strings.Contains(string(raw), code) {
		t.Fatalf("setup info %d %s (code %q)", resp.StatusCode, raw, code)
	}
}

func setupReq(code, pw string) map[string]string {
	return map[string]string{"code": code, "user": "admin", "password": pw, "confirm": pw}
}

func (e *env) setup(t *testing.T, body any, hdr map[string]string) (int, map[string]any) {
	t.Helper()
	h := map[string]string{"Content-Type": "application/json"}
	for k, v := range hdr {
		h[k] = v
	}
	resp, m := e.do(t, "POST", "/api/setup", "", body, h)
	return resp.StatusCode, m
}

func TestSetupSuccess(t *testing.T) {
	e := newEnv(t, false)
	code := e.s.SetupCode(t.Context())
	if len(code) != auth.SetupCodeLen {
		t.Fatalf("code %q", code)
	}
	select {
	case <-e.setups:
	case <-time.After(time.Second):
		t.Fatal("no setup change notification")
	}
	cases := []struct {
		name string
		body map[string]string
		hdr  map[string]string
		want int
	}{
		{"short password", setupReq(code, "short"), nil, 400},
		{"mismatch", map[string]string{"code": code, "user": "admin", "password": "longenough1", "confirm": "longenough2"}, nil, 400},
		{"bad user", map[string]string{"code": code, "user": "a b", "password": "longenough1", "confirm": "longenough1"}, nil, 400},
		{"cross origin", setupReq(code, "longenough1"), map[string]string{"Origin": "https://evil.example"}, 403},
		{"cross site", setupReq(code, "longenough1"), map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"form post", setupReq(code, "longenough1"), map[string]string{"Content-Type": "text/plain"}, 415},
	}
	for _, c := range cases {
		if got, m := e.setup(t, c.body, c.hdr); got != c.want {
			t.Errorf("%s: %d %v, want %d", c.name, got, m, c.want)
		}
	}
	if e.s.passwordSet(t.Context()) {
		t.Fatal("password set by a rejected request")
	}
	typed := strings.ToLower(code[:2]) + "-" + code[2:]
	if got, m := e.setup(t, setupReq(typed, "longenough1"), nil); got != 201 {
		t.Fatalf("setup: %d %v", got, m)
	}
	if e.h.pw != "longenough1" || !e.h.called(helper.OpSetInitial) {
		t.Fatalf("password not set through the helper: %q", e.h.pw)
	}
	if e.s.SetupCode(t.Context()) != "" {
		t.Fatal("code still valid after setup")
	}
	for _, m := range []string{"GET", "POST"} {
		resp, _ := e.do(t, m, "/api/setup", "", setupReq(code, "otherpass1"), map[string]string{"Content-Type": "application/json"})
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s /api/setup after setup: %d", m, resp.StatusCode)
		}
	}
	resp, _ := e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "longenough1"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login after setup: %d", resp.StatusCode)
	}
}

func TestSetupWrongCodeAndLockout(t *testing.T) {
	e := newEnv(t, false)
	now := time.Unix(1000, 0)
	e.s.now = func() time.Time { return now }
	e.s.setupIP = auth.NewLimiter(100, time.Hour, time.Minute)
	code := e.s.SetupCode(t.Context())
	wrong := func() string {
		for _, r := range auth.SetupAlphabet {
			c := strings.Repeat(string(r), auth.SetupCodeLen)
			if c != code {
				return c
			}
		}
		return ""
	}
	if got, _ := e.setup(t, setupReq(wrong(), "longenough1"), nil); got != 401 {
		t.Fatalf("wrong code: %d", got)
	}
	if got, _ := e.setup(t, setupReq(code, "longenough1"), nil); got != 429 {
		t.Fatalf("second attempt within the interval: %d", got)
	}
	for i := 1; i < setupMaxFails; i++ {
		now = now.Add(setupInterval)
		if got, _ := e.setup(t, setupReq(wrong(), "longenough1"), nil); got != 401 {
			t.Fatalf("wrong code %d: %d", i, got)
		}
	}
	newCode := e.s.SetupCode(t.Context())
	if newCode == code {
		t.Fatal("code not replaced after the fifth wrong guess")
	}
	now = now.Add(setupInterval)
	if got, _ := e.setup(t, setupReq(newCode, "longenough1"), nil); got != 429 {
		t.Fatalf("attempt during cooldown: %d", got)
	}
	now = now.Add(setupCooldown)
	if got, _ := e.setup(t, setupReq(code, "longenough1"), nil); got != 401 {
		t.Fatalf("old code after replacement: %d", got)
	}
	now = now.Add(setupInterval)
	if got, m := e.setup(t, setupReq(newCode, "longenough1"), nil); got != 201 {
		t.Fatalf("new code: %d %v", got, m)
	}
}

func TestSetupRotation(t *testing.T) {
	e := newEnv(t, false)
	now := time.Unix(1000, 0)
	e.s.now = func() time.Time { return now }
	first, exp := e.s.SetupState(t.Context())
	if !exp.Equal(now.Add(SetupRotate)) {
		t.Fatalf("expiry %v", exp)
	}
	now = now.Add(SetupRotate - time.Second)
	if e.s.SetupCode(t.Context()) != first {
		t.Fatal("rotated early")
	}
	now = now.Add(time.Second)
	second := e.s.SetupCode(t.Context())
	if second == first {
		t.Fatal("not rotated after 3 minutes")
	}
	now = now.Add(setupGrace + time.Second)
	if got, _ := e.setup(t, setupReq(first, "longenough1"), nil); got != 401 {
		t.Fatalf("old code after the grace period: %d", got)
	}
	now = now.Add(SetupRotate)
	e.s.SetupCode(t.Context())
	now = now.Add(setupGrace - time.Second)
	e.s.setupNext = time.Time{}
	if got, m := e.setup(t, setupReq(second, "longenough1"), nil); got != 201 {
		t.Fatalf("previous code within the grace period: %d %v", got, m)
	}
}

func TestSetupPerIPLimit(t *testing.T) {
	e := newEnv(t, false)
	now := time.Unix(1000, 0)
	e.s.now = func() time.Time { return now }
	e.s.setupIP = auth.NewLimiter(2, time.Hour, time.Hour)
	for i := 0; i < 2; i++ {
		now = now.Add(setupInterval)
		e.setup(t, setupReq("AAAAA", "longenough1"), nil)
	}
	now = now.Add(setupInterval)
	if got, _ := e.setup(t, setupReq(e.s.SetupCode(t.Context()), "longenough1"), nil); got != 429 {
		t.Fatalf("locked IP got %d", got)
	}
}

func TestStaticAndHeaders(t *testing.T) {
	e := newEnv(t, true)
	resp, _ := e.do(t, "GET", "/", "", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("index: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for _, h := range []string{"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy"} {
		if resp.Header.Get(h) == "" {
			t.Errorf("missing %s", h)
		}
	}
	for _, p := range []string{"/app.js", "/app.css"} {
		if resp, _ := e.do(t, "GET", p, "", nil, nil); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
}

func TestLoginAndCookie(t *testing.T) {
	e := newEnv(t, true)
	for _, p := range []string{"/api/status", "/api/session", "/api/snapshot.jpg", "/api/stream.mjpeg", "/api/msd"} {
		if resp, _ := e.do(t, "GET", p, "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without login: %d", p, resp.StatusCode)
		}
	}
	resp, _ := e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "wrong"}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", resp.StatusCode)
	}
	resp, _ = e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "hunter22"}, map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin login: %d", resp.StatusCode)
	}
	resp, m := e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "hunter22"}, nil)
	if resp.StatusCode != http.StatusOK || m["csrf"] == "" {
		t.Fatalf("login: %d %v", resp.StatusCode, m)
	}
	var ck *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == CookieName {
			ck = c
		}
	}
	if ck == nil || !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/" {
		t.Fatalf("cookie %+v", ck)
	}
	resp, s := e.do(t, "GET", "/api/session", "", nil, nil)
	if resp.StatusCode != http.StatusOK || s["csrf"] != m["csrf"] || s["user"] != "admin" {
		t.Fatalf("session %d %v", resp.StatusCode, s)
	}
	if resp, _ := e.do(t, "GET", "/api/status", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	csrf, ok := m["csrf"].(string)
	if !ok {
		t.Fatalf("login: no CSRF token in %v", m)
	}
	if resp, _ := e.do(t, "POST", "/api/logout", csrf, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatal("logout")
	}
	if resp, _ := e.do(t, "GET", "/api/status", "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatal("session alive after logout")
	}
}

func TestPasswordChangeEndsSessions(t *testing.T) {
	e := newEnv(t, true)
	e.login(t)
	if resp, _ := e.do(t, "GET", "/api/status", "", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatal("no session")
	}
	e.h.setPassword("changed elsewhere")
	e.s.forgetAuth()
	if resp, _ := e.do(t, "GET", "/api/status", "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatal("session still valid after the password changed")
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t, true)
	for i := 0; i < 3; i++ {
		e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "nope"}, nil)
	}
	resp, _ := e.do(t, "POST", "/api/login", "", map[string]string{"user": "admin", "password": "hunter22"}, nil)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("after failures: %d", resp.StatusCode)
	}
}

func TestCSRF(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	body := map[string]bool{"confirm": true}
	if resp, _ := e.do(t, "POST", "/api/atx/power", "", body, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/atx/power", "wrong", body, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/atx/power", csrf, body, map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/atx/power", csrf, body, map[string]string{"Sec-Fetch-Site": "cross-site"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site fetch: %d", resp.StatusCode)
	}
	e.power.mu.Lock()
	n := len(e.power.ev)
	e.power.mu.Unlock()
	if n != 1 {
		t.Fatalf("power line touched by rejected requests: %v", e.power.ev)
	}
}

func TestATX(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	if resp, _ := e.do(t, "POST", "/api/atx/power", csrf, map[string]bool{"confirm": false}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/atx/explode", csrf, map[string]bool{"confirm": true}, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown: %d", resp.StatusCode)
	}
	host := strings.TrimPrefix(e.srv.URL, "https://")
	if resp, m := e.do(t, "POST", "/api/atx/power", csrf, map[string]bool{"confirm": true}, map[string]string{"Origin": "https://" + host}); resp.StatusCode != http.StatusOK {
		t.Fatalf("press: %d %v", resp.StatusCode, m)
	}
	time.Sleep(50 * time.Millisecond)
	e.power.mu.Lock()
	ev := append([]bool(nil), e.power.ev...)
	e.power.mu.Unlock()
	if len(ev) != 3 || ev[0] || !ev[1] || ev[2] {
		t.Fatalf("power events %v", ev)
	}
}

func TestMSDFlow(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	if resp, m := e.do(t, "PUT", "/api/msd/images/test.iso", csrf, []byte("imagedata"), nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload %d %v", resp.StatusCode, m)
	}
	if resp, _ := e.do(t, "PUT", "/api/msd/images/test.iso", csrf, []byte("x"), nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate upload %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "PUT", "/api/msd/images/..%2Fescape", csrf, []byte("x"), nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal upload %d", resp.StatusCode)
	}
	resp, m := e.do(t, "POST", "/api/msd/attach", csrf, map[string]any{"name": "test.iso", "mode": "cdrom"}, nil)
	if resp.StatusCode != http.StatusOK || !strings.HasSuffix(e.lun.file, "test.iso") {
		t.Fatalf("attach %d %v", resp.StatusCode, m)
	}
	if resp, _ := e.do(t, "DELETE", "/api/msd/images/test.iso", csrf, nil, nil); resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete attached %d", resp.StatusCode)
	}
	resp, m = e.do(t, "GET", "/api/msd", "", nil, nil)
	images, ok := m["images"].([]any)
	if resp.StatusCode != http.StatusOK || !ok || len(images) != 1 || m["attached"] == nil {
		t.Fatalf("list %v", m)
	}
	if resp, _ := e.do(t, "POST", "/api/msd/eject", csrf, nil, nil); resp.StatusCode != http.StatusOK || e.lun.file != "" {
		t.Fatal("eject")
	}
	if resp, _ := e.do(t, "DELETE", "/api/msd/images/test.iso", csrf, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatal("delete")
	}
}

func TestVideoEndpoints(t *testing.T) {
	e := newEnv(t, true)
	e.login(t)
	sq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+"/api/snapshot.jpg", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := e.c.Do(sq)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" || len(b) != 7 {
		t.Fatalf("snapshot %d %d", resp.StatusCode, len(b))
	}
	rq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+"/api/snapshot.jpg", nil)
	if err != nil {
		t.Fatal(err)
	}
	rq.Header.Set("Range", "bytes=0-3")
	resp, err = e.c.Do(rq)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(part, b[:4]) {
		t.Fatalf("snapshot range %d % x", resp.StatusCode, part)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.srv.URL+"/api/stream.mjpeg", nil)
	resp, err = e.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != stream.ContentType {
		t.Fatal(resp.Header.Get("Content-Type"))
	}
	buf := make([]byte, 64)
	if _, err := io.ReadAtLeast(resp.Body, buf, 40); err != nil || !bytes.HasPrefix(buf, []byte("--"+stream.Boundary)) {
		t.Fatalf("stream start %q %v", buf, err)
	}
}

func TestWebSocket(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	u, _ := url.Parse(e.srv.URL)
	wsURL := "wss://" + u.Host + "/api/ws?csrf="
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := &websocket.DialOptions{HTTPClient: e.c}
	if _, resp, err := websocket.Dial(ctx, wsURL+"bad", opts); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad csrf accepted: %v", err)
	}
	opts.HTTPHeader = http.Header{"Origin": {"https://evil.example"}}
	if _, _, err := websocket.Dial(ctx, wsURL+url.QueryEscape(csrf), opts); err == nil {
		t.Fatal("foreign origin accepted")
	}
	opts.HTTPHeader = nil
	c, _, err := websocket.Dial(ctx, wsURL+url.QueryEscape(csrf), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	_, data, err := c.Read(ctx)
	if err != nil || !strings.Contains(string(data), `"t":"status"`) {
		t.Fatalf("first message %s %v", data, err)
	}
	for _, m := range []string{`{"t":"k","c":"KeyA","d":true}`, `{"t":"k","c":"KeyA","d":false}`, `garbage`, `{"t":"m","x":100,"y":100}`} {
		if err := c.Write(ctx, websocket.MessageText, []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	before := clock.NowMicros()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"t":"ping","id":7}`)); err != nil {
		t.Fatal(err)
	}
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			T        string `json:"t"`
			ID       uint32 `json:"id"`
			ServerUS int64  `json:"server_us"`
		}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		if m.T != "pong" {
			continue
		}
		if m.ID != 7 || m.ServerUS < before || m.ServerUS > clock.NowMicros() {
			t.Fatalf("pong %s", data)
		}
		break
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(e.kbd.all()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("reports %x", e.kbd.all())
		}
		time.Sleep(10 * time.Millisecond)
	}
	r := e.kbd.all()
	if r[0][2] != 0x04 || r[1][2] != 0 {
		t.Fatalf("reports %x", r)
	}
}

func TestPasteLayouts(t *testing.T) {
	e := newEnv(t, true)
	csrf := e.login(t)
	resp, m := e.do(t, "GET", "/api/hid/layouts", "", nil, nil)
	if resp.StatusCode != http.StatusOK || m["default"] != "de" {
		t.Fatalf("layouts %d %v", resp.StatusCode, m)
	}
	if ls, _ := m["layouts"].([]any); len(ls) < 20 {
		t.Fatalf("layouts %v", m["layouts"])
	}
	resp, m = e.do(t, "POST", "/api/hid/paste", csrf, map[string]any{"text": "a€b", "layout": "us"}, nil)
	if resp.StatusCode != http.StatusUnprocessableEntity || fmt.Sprint(m["unsupported"]) != "[€]" || m["layout"] != "us" {
		t.Fatalf("unsupported %d %v", resp.StatusCode, m)
	}
	if len(e.kbd.all()) != 0 {
		t.Fatalf("refused paste typed %x", e.kbd.all())
	}
	resp, m = e.do(t, "POST", "/api/hid/paste", csrf, map[string]any{"text": "x", "layout": "xx"}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown layout %d %v", resp.StatusCode, m)
	}
	resp, m = e.do(t, "POST", "/api/hid/paste", csrf, map[string]any{"text": "@", "layout": ""}, nil)
	if resp.StatusCode != http.StatusAccepted || m["layout"] != "de" {
		t.Fatalf("default layout %d %v", resp.StatusCode, m)
	}
	waitReports(t, e, 3)
	if r := e.kbd.all(); r[0][0] != 0x40 || r[1][0] != 0x40 || r[1][2] != 0x14 {
		t.Fatalf("de @ reports %x", r)
	}
	for e.s.status().HID.Pasting {
		time.Sleep(5 * time.Millisecond)
	}
	resp, m = e.do(t, "POST", "/api/hid/paste", csrf, map[string]any{"text": "a€", "layout": "us", "skip_unsupported": true}, nil)
	if resp.StatusCode != http.StatusAccepted || fmt.Sprint(m["skipped"]) != "[€]" {
		t.Fatalf("skip %d %v", resp.StatusCode, m)
	}
	st := e.s.status()
	if st.HID.Bus == nil || !st.HID.Bus.HostAsleep {
		t.Fatalf("status bus %+v", st.HID.Bus)
	}
}

func waitReports(t *testing.T, e *env, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(e.kbd.all()) < n {
		if time.Now().After(deadline) {
			t.Fatalf("reports %x", e.kbd.all())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
