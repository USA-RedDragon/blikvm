// Package web serves the HTTPS UI and API.
package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/atx"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/audio"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/jpegq"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/msd"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/rtc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/session"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysinfo"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
)

//go:embed ui
var uiFS embed.FS

// CookieName is the session cookie. The __Host- prefix makes browsers
// require Secure, Path=/ and no Domain.
const CookieName = "__Host-blikvmd"

// JSON keys, message types and values that several handlers share.
const (
	keyError           = "error"
	keyUser            = "user"
	keyAudio           = "audio"
	keyPreset          = "preset"
	keyStatus          = "status"
	msgPing            = "ping"
	msgPong            = "pong"
	formatOpus         = "opus"
	formatPCM          = "pcm"
	presetLow          = "low"
	transportWebCodecs = "webcodecs"
	keyServerUS        = "server_us"
)

const setupPath = "/api/setup"

// VideoInfo describes the configured capture.
type VideoInfo struct {
	Enabled    bool   `json:"enabled"`
	Device     string `json:"device"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	FPS        int    `json:"fps"`
	CaptureFPS int    `json:"capture_fps"`
}

// Deps are the subsystems the server exposes. Nil subsystems are reported
// as disabled.
type Deps struct {
	Log *slog.Logger
	// Helper is the root settings helper. It checks and sets the admin
	// password and applies system settings.
	Helper       helper.Caller
	TLS          *tlscert.Store
	DataDir      string
	SettingsFile string
	Sessions     *session.Store
	Limiter      *auth.Limiter
	SessionMax   time.Duration
	Video        *stream.Broker
	VideoInfo    func() VideoInfo
	// JPEG sets the capture chip's JPEG quality from the MJPEG viewers'
	// link rates; nil leaves the chip alone.
	JPEG         *jpegq.Controller
	HID          *hid.Controller
	USBState     func() string
	MSD          *msd.Store
	ATX          *atx.ATX
	Sys          sysinfo.Reader
	Version      string
	ScreenStatus func() string
	// SetupChanged is called when the setup code appears, changes or goes away.
	SetupChanged func()
	// SetupLimiter limits setup attempts per client IP. A default applies when nil.
	SetupLimiter *auth.Limiter
	// H264 is the H.264 encoder; nil disables /api/video/ws.
	H264 *h264enc.Hub
	// H264Baseline is a Constrained Baseline encoder for WebRTC browsers
	// that cannot decode H264's Main profile; nil when H264 is Baseline.
	H264Baseline *h264enc.Hub
	// H264Presets maps preset names to bit rates in bit/s; H264Preset is
	// the default preset and H264Profile "main" or "baseline".
	H264Presets map[string]int
	H264Preset  string
	H264Profile string
	// H264StartBitrate is where a new viewer's link estimate starts, in
	// bit/s, unless its preset is lower or its last estimate is known.
	H264StartBitrate int
	// H264FrameTransfer is the latency guard (config frame_transfer).
	H264FrameTransfer time.Duration
	// RTC is the WebRTC server; nil disables WebRTC.
	RTC *rtc.Server
	// USBBus reports host sleep and remote wakeup; nil leaves it out.
	USBBus func() hid.BusStatus
	// PasteLayout is the default target keyboard layout of a paste.
	PasteLayout string
	// Audio is the audio capture; nil disables /api/audio/ws.
	Audio *audio.Hub
	// Startup reports the parts that are still starting or failed to
	// start; nil reports none.
	Startup func() []Subsystem
}

// Hardware is the set of parts that blikvmd opens after it starts
// serving. It starts as the HID, USBBus, MSD and ATX of the Deps and
// changes with SetHardware. A nil part is disabled, unavailable or still
// starting.
type Hardware struct {
	HID    *hid.Controller
	USBBus func() hid.BusStatus
	MSD    *msd.Store
	ATX    *atx.ATX
}

// Subsystem is the startup state of one part of the daemon.
type Subsystem struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// The states of a Subsystem.
const (
	SubStarting    = "starting"
	SubReady       = "ready"
	SubUnavailable = "unavailable"
)

// The names of the parts that start after the listener.
const (
	PartUSB     = "usb"
	PartMSD     = "msd"
	PartATX     = "atx"
	PartScreen  = "screen"
	PartButtons = "buttons"
)

// Server is the HTTP handler.
type Server struct {
	d        Deps
	hw       atomic.Pointer[Hardware]
	mux      *http.ServeMux
	authMu   sync.Mutex
	authAt   time.Time
	authSt   helper.AuthState
	authErr  error
	ctx      context.Context //nolint:containedctx // the server's lifetime: a paste outlives its request and ends with Close
	cancel   context.CancelFunc
	pasteMu  sync.Mutex
	pasteEnd context.CancelFunc
	pasteErr string

	linkMu  sync.Mutex
	linkMem map[string]linkMemory

	setupMu        sync.Mutex
	setupCode      string
	setupIP        *auth.Limiter
	setupNext      time.Time
	setupFails     int
	setupCreated   time.Time
	setupPrev      string
	setupPrevUntil time.Time
	setupWait      time.Duration
	now            func() time.Time
	// confirmAddr checks the local address of a network confirm; tests
	// replace it.
	confirmAddr func(net.IP) bool
	// recheck is how often a long-lived MJPEG or status connection checks
	// that its login session is still valid.
	recheck time.Duration
	// uploadIdle is how long an upload may send nothing before it is cut.
	uploadIdle time.Duration
	// cop refuses cross-origin requests with unsafe methods.
	cop *http.CrossOriginProtection
}

type ctxKey struct{}

type connKey struct{}

type connInfo struct {
	c  net.Conn
	at time.Time
}

// ConnContext stores the client connection and the time it was accepted in
// the request context, so the stream handler can tune it and a network
// change can be confirmed only over a new connection. Use it as
// http.Server.ConnContext.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, connInfo{c, time.Now()})
}

func connFrom(r *http.Request) (connInfo, bool) {
	ci, ok := r.Context().Value(connKey{}).(connInfo)
	return ci, ok
}

// StreamSendBuffer is the socket send buffer for MJPEG streams. Linux
// autotunes send buffers to several MB, and on a link the stream fills,
// that much queued video adds seconds of delay. With a small buffer the
// broker drops frames for the slow client instead.
const StreamSendBuffer = 128 << 10

func setSendBuffer(c any, n int) bool {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	tcp, ok := c.(*net.TCPConn)
	return ok && tcp.SetWriteBuffer(n) == nil
}

// New builds the server.
func New(d Deps) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{d: d, mux: http.NewServeMux(), ctx: ctx, cancel: cancel, cop: http.NewCrossOriginProtection()}
	s.now = time.Now
	s.recheck = 5 * time.Second
	s.uploadIdle = time.Minute
	s.setupIP = d.SetupLimiter
	if s.setupIP == nil {
		s.setupIP = auth.NewLimiter(5, 5*time.Minute)
	}
	s.hw.Store(&Hardware{HID: d.HID, USBBus: d.USBBus, MSD: d.MSD, ATX: d.ATX})
	s.routes()
	return s
}

// SetHardware sets the parts that started after the listener. A part must
// not go back to nil once it is set: handlers check it and then use it.
func (s *Server) SetHardware(h Hardware) { s.hw.Store(&h) }

func (s *Server) parts() *Hardware { return s.hw.Load() }

// starting reports whether the named part is still starting.
func (s *Server) starting(name string) bool {
	if s.d.Startup == nil {
		return false
	}
	for _, p := range s.d.Startup() {
		if p.Name == name {
			return p.State == SubStarting
		}
	}
	return false
}

// missing answers a request for a part that is nil: 503 while the part is
// starting, else 404 with msg.
func (s *Server) missing(w http.ResponseWriter, name, msg string) {
	if s.starting(name) {
		writeErr(w, http.StatusServiceUnavailable, name+" is still starting")
		return
	}
	writeErr(w, http.StatusNotFound, msg)
}

// Close stops background work such as a running paste.
func (s *Server) Close() { s.cancel() }

func (s *Server) routes() {
	static, _ := fs.Sub(uiFS, "ui")
	files := http.FileServer(http.FS(static))
	s.mux.Handle("GET /", files)

	s.mux.HandleFunc("POST /api/login", s.handleLogin)
	s.mux.Handle("POST /api/logout", s.authed(http.HandlerFunc(s.handleLogout)))
	s.mux.Handle("GET /api/session", s.authed(http.HandlerFunc(s.handleSession)))
	s.mux.Handle("GET /api/status", s.authed(http.HandlerFunc(s.handleStatus)))
	s.mux.Handle("GET /api/stream.mjpeg", s.authed(http.HandlerFunc(s.handleStream)))
	s.mux.Handle("GET /api/snapshot.jpg", s.authed(http.HandlerFunc(s.handleSnapshot)))
	s.mux.Handle("GET /api/ws", s.authed(http.HandlerFunc(s.handleWS)))
	s.mux.Handle("GET /api/video/ws", s.authed(http.HandlerFunc(s.handleVideoWS)))
	s.mux.Handle("GET /api/audio/ws", s.authed(http.HandlerFunc(s.handleAudioWS)))
	s.mux.Handle("POST /api/atx/{action}", s.authed(http.HandlerFunc(s.handleATX)))
	s.mux.Handle("GET /api/msd", s.authed(http.HandlerFunc(s.handleMSDList)))
	s.mux.Handle("PUT /api/msd/images/{name}", s.authed(http.HandlerFunc(s.handleMSDUpload)))
	s.mux.Handle("DELETE /api/msd/images/{name}", s.authed(http.HandlerFunc(s.handleMSDDelete)))
	s.mux.Handle("POST /api/msd/attach", s.authed(http.HandlerFunc(s.handleMSDAttach)))
	s.mux.Handle("POST /api/msd/eject", s.authed(http.HandlerFunc(s.handleMSDEject)))
	s.mux.Handle("GET /api/hid/layouts", s.authed(http.HandlerFunc(s.handleLayouts)))
	s.mux.Handle("POST /api/hid/paste", s.authed(http.HandlerFunc(s.handlePaste)))
	s.mux.Handle("POST /api/hid/paste/cancel", s.authed(http.HandlerFunc(s.handlePasteCancel)))
	s.mux.Handle("POST /api/hid/release", s.authed(http.HandlerFunc(s.handleRelease)))
	s.settingsRoutes()
}

const csp = "default-src 'self'; img-src 'self' blob: data:; style-src 'self'; script-src 'self'; connect-src 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'"

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
	if strings.HasPrefix(r.URL.Path, "/api/") {
		h.Set("Cache-Control", "no-store")
	}
	if err := s.cop.Check(r); err != nil || !wsSameOrigin(r) {
		writeErr(w, http.StatusForbidden, "cross-origin request refused")
		return
	}
	st, err := s.authState(r.Context())
	if err != nil {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeErr(w, http.StatusServiceUnavailable, "the settings helper is not available: "+err.Error())
			return
		}
		s.mux.ServeHTTP(w, r)
		return
	}
	if !st.HasPassword {
		s.serveSetupMode(w, r)
		return
	}
	if r.URL.Path == setupPath {
		s.clearSetup()
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	s.mux.ServeHTTP(w, r)
}

// wsSameOrigin reports whether a WebSocket upgrade comes from this
// server's own HTTPS origin. CrossOriginProtection lets every GET through,
// and coder/websocket compares only the Origin host, so a page at
// http://<host> would pass both.
func wsSameOrigin(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return true
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return false
	}
	o := r.Header.Get("Origin")
	return o == "" || strings.EqualFold(o, "https://"+r.Host)
}

func (s *Server) passwordSet(ctx context.Context) bool {
	st, err := s.authState(ctx)
	return err == nil && st.HasPassword
}

// writeJSON writes v as the response. If v cannot be encoded, for example
// a NaN float, the response is a 500 error instead.
func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "cannot encode the response: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(b, '\n'))
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{keyError: msg})
}

func readJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func sessionFrom(r *http.Request) *session.Session {
	sess, _ := r.Context().Value(ctxKey{}).(*session.Session)
	return sess
}

func (s *Server) authed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(CookieName)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "login required")
			return
		}
		sess, ok := s.d.Sessions.Get(c.Value)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "login required")
			return
		}
		if !s.credValid(r.Context(), sess) {
			s.d.Sessions.Delete(c.Value)
			writeErr(w, http.StatusUnauthorized, "login required")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, sess)))
	})
}

// credValid reports whether the user still has the password the session
// logged in with, so a password change ends old sessions.
func (s *Server) credValid(ctx context.Context, sess *session.Session) bool {
	st, err := s.authState(ctx)
	return err == nil && st.HasPassword && sess.User == st.User && sess.CredMatches(st.Cred)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(10 * time.Second))
	var req struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil || len(req.Password) > 1024 || !auth.ValidUser(req.User) {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if ok, wait := s.d.Limiter.Attempt(ip); !ok {
		w.Header().Set("Retry-After", itoa(int(wait.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests, "too many failed logins; try again later")
		return
	}
	st, err := s.verify(r.Context(), req.User, req.Password)
	if err != nil {
		var he *helper.Error
		if errors.As(err, &he) && he.Code == helper.CodeDenied {
			s.d.Log.Warn("login failed", "ip", ip, "user", req.User)
			writeErr(w, http.StatusUnauthorized, "wrong user name or password")
			return
		}
		helperErr(w, err)
		return
	}
	s.d.Limiter.Success(ip)
	tok, sess := s.d.Sessions.Create(req.User, st.Cred)
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: tok, Path: "/", MaxAge: int(s.d.SessionMax.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	s.d.Log.Info("login", "ip", ip, "user", req.User)
	writeJSON(w, http.StatusOK, map[string]string{keyUser: sess.User})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(CookieName); err == nil {
		s.d.Sessions.Delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r)
	writeJSON(w, http.StatusOK, map[string]string{keyUser: sess.User, "version": s.d.Version})
}

// Status is the full device status.
type Status struct {
	Version string       `json:"version"`
	Sys     sysinfo.Info `json:"sys"`
	Uptime  string       `json:"uptime"`
	Video   videoStatus  `json:"video"`
	HID     hidStatus    `json:"hid"`
	MSD     *msdStatus   `json:"msd"`
	ATX     *atx.State   `json:"atx"`
	Screen  string       `json:"screen,omitempty"`
	Audio   *audio.Stats `json:"audio,omitempty"`
	// Startup lists the parts that start after the listener and their
	// state.
	Startup []Subsystem `json:"startup,omitempty"`
}

type videoStatus struct {
	VideoInfo
	Stats *stream.Stats  `json:"stats,omitempty"`
	H264  *h264enc.Stats `json:"h264,omitempty"`
	// H264Baseline is the Constrained Baseline encoder for WebRTC
	// browsers without Main; it runs only while such a viewer exists.
	H264Baseline *h264enc.Stats `json:"h264_baseline,omitempty"`
	// JPEG is the capture chip's JPEG quality control.
	JPEG *jpegq.Status `json:"jpeg,omitempty"`
}

type hidStatus struct {
	Enabled  bool           `json:"enabled"`
	USB      string         `json:"usb"`
	Bus      *hid.BusStatus `json:"bus,omitempty"`
	LEDs     hid.LEDs       `json:"leds"`
	Relative bool           `json:"relative"`
	Pasting  bool           `json:"pasting"`
	// PasteError says why the last paste failed.
	PasteError string `json:"paste_error,omitempty"`
}

type msdStatus struct {
	Available bool          `json:"available"`
	Attached  *msd.Attached `json:"attached"`
}

func (s *Server) status() Status {
	st := Status{Version: s.d.Version, Sys: s.d.Sys.Read()}
	st.Uptime = sysinfo.FormatUptime(st.Sys.Uptime)
	if s.d.VideoInfo != nil {
		st.Video.VideoInfo = s.d.VideoInfo()
	}
	if s.d.Video != nil {
		vs := s.d.Video.Stats()
		st.Video.Stats = &vs
	}
	if s.d.H264 != nil {
		hs := s.d.H264.Stats()
		st.Video.H264 = &hs
	}
	if s.d.H264Baseline != nil {
		bs := s.d.H264Baseline.Stats()
		st.Video.H264Baseline = &bs
	}
	if s.d.JPEG != nil {
		js := s.d.JPEG.Status()
		st.Video.JPEG = &js
	}
	if s.parts().HID != nil {
		st.HID = hidStatus{Enabled: true, LEDs: s.parts().HID.LEDs(), Relative: s.parts().HID.HasRelative()}
		if s.d.USBState != nil {
			st.HID.USB = s.d.USBState()
		}
		if s.parts().USBBus != nil {
			b := s.parts().USBBus()
			st.HID.Bus = &b
		}
		s.pasteMu.Lock()
		st.HID.Pasting = s.pasteEnd != nil
		st.HID.PasteError = s.pasteErr
		s.pasteMu.Unlock()
	}
	if s.parts().MSD != nil {
		m := s.parts().MSD.State()
		st.MSD = &msdStatus{Available: m.Available, Attached: m.Attached}
	}
	if s.parts().ATX != nil {
		a := s.parts().ATX.State()
		st.ATX = &a
	}
	if s.d.ScreenStatus != nil {
		st.Screen = s.d.ScreenStatus()
	}
	if s.d.Audio != nil {
		a := s.d.Audio.Stats()
		st.Audio = &a
	}
	if s.d.Startup != nil {
		st.Startup = s.d.Startup()
	}
	return st
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.status())
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if s.d.Video == nil {
		writeErr(w, http.StatusNotFound, "video is disabled")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var sent func()
	if ci, ok := connFrom(r); ok {
		setSendBuffer(ci.c, StreamSendBuffer)
		if ac := newAckClock(ci.c); ac != nil && s.d.JPEG != nil {
			link := s.d.JPEG.Join()
			defer link.Leave()
			go ac.run(ctx, link.Sample)
			sent = ac.sent
		}
	}
	go s.endWithSession(ctx, cancel, r, sessionFrom(r))
	stream.Serve(ctx, w, s.d.Video, sent)
}

// endWithSession calls end when the login session of r stops being valid,
// for example after a logout or a password change.
func (s *Server) endWithSession(ctx context.Context, end context.CancelFunc, r *http.Request, sess *session.Session) {
	tick := time.NewTicker(s.recheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !s.sessionStillValid(ctx, r, sess) {
				end()
				return
			}
		}
	}
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if s.d.Video == nil {
		writeErr(w, http.StatusNotFound, "video is disabled")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	jpg, err := s.d.Video.Snapshot(ctx)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "no frame: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	// ServeContent answers Range requests, which the browser uses for a
	// small link probe.
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(jpg))
}

func (s *Server) handleATX(w http.ResponseWriter, r *http.Request) {
	if s.parts().ATX == nil {
		s.missing(w, PartATX, "ATX is disabled")
		return
	}
	var req struct {
		Confirm bool `json:"confirm"`
	}
	if err := readJSON(r, &req); err != nil || !req.Confirm {
		writeErr(w, http.StatusBadRequest, "confirmation required")
		return
	}
	act := atx.Action(r.PathValue("action"))
	s.d.Log.Info("atx request", "action", act, "user", sessionFrom(r).User, "ip", clientIP(r))
	switch err := s.parts().ATX.Press(act); {
	case err == nil:
		writeJSON(w, http.StatusOK, s.parts().ATX.State())
	case errors.Is(err, atx.ErrBusy):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, atx.ErrUnknownAction):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, atx.ErrUnavailable):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func msdErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, msd.ErrBadName), errors.Is(err, msd.ErrBadMode):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, msd.ErrNoLength):
		writeErr(w, http.StatusLengthRequired, err.Error())
	case errors.Is(err, msd.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, msd.ErrExists), errors.Is(err, msd.ErrInUse), errors.Is(err, msd.ErrUploading):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, msd.ErrNoSpace):
		writeErr(w, http.StatusInsufficientStorage, err.Error())
	case errors.Is(err, msd.ErrNoLun):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) msdOr404(w http.ResponseWriter) bool {
	if s.parts().MSD == nil {
		s.missing(w, PartMSD, "mass storage is disabled")
		return false
	}
	return true
}

func (s *Server) handleMSDList(w http.ResponseWriter, r *http.Request) {
	if s.msdOr404(w) {
		writeJSON(w, http.StatusOK, s.parts().MSD.State())
	}
}

func (s *Server) handleMSDUpload(w http.ResponseWriter, r *http.Request) {
	if !s.msdOr404(w) {
		return
	}
	name := r.PathValue("name")
	n, err := s.parts().MSD.Upload(name, s.idleBody(w, r), r.ContentLength)
	if err != nil {
		s.d.Log.Warn("upload failed", "name", name, "bytes", n, "err", err)
		msdErr(w, err)
		return
	}
	s.d.Log.Info("image uploaded", "name", name, "bytes", n, "user", sessionFrom(r).User)
	writeJSON(w, http.StatusCreated, map[string]any{"name": name, "size": n})
}

// idleBody returns the request body with a read deadline that moves
// forward with every read, so a client that stops sending in the middle of
// an upload frees it after uploadIdle instead of holding it forever.
func (s *Server) idleBody(w http.ResponseWriter, r *http.Request) io.Reader {
	return &idleReader{r: r.Body, rc: http.NewResponseController(w), idle: s.uploadIdle}
}

type idleReader struct {
	r    io.Reader
	rc   *http.ResponseController
	idle time.Duration
}

func (i *idleReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(i.idle))
	return i.r.Read(p)
}

func (s *Server) handleMSDDelete(w http.ResponseWriter, r *http.Request) {
	if !s.msdOr404(w) {
		return
	}
	if err := s.parts().MSD.Delete(r.PathValue("name")); err != nil {
		msdErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.parts().MSD.State())
}

func (s *Server) handleMSDAttach(w http.ResponseWriter, r *http.Request) {
	if !s.msdOr404(w) {
		return
	}
	var req struct {
		Name     string   `json:"name"`
		Mode     msd.Mode `json:"mode"`
		ReadOnly bool     `json:"read_only"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := s.parts().MSD.Attach(req.Name, req.Mode, req.ReadOnly); err != nil {
		msdErr(w, err)
		return
	}
	s.d.Log.Info("image attached", "name", req.Name, "mode", req.Mode, "read_only", req.ReadOnly || req.Mode == msd.CDROM)
	writeJSON(w, http.StatusOK, s.parts().MSD.State())
}

func (s *Server) handleMSDEject(w http.ResponseWriter, r *http.Request) {
	if !s.msdOr404(w) {
		return
	}
	if err := s.parts().MSD.Eject(); err != nil {
		msdErr(w, err)
		return
	}
	s.d.Log.Info("image ejected")
	writeJSON(w, http.StatusOK, s.parts().MSD.State())
}

func (s *Server) hidOr404(w http.ResponseWriter) bool {
	if s.parts().HID == nil {
		s.missing(w, PartUSB, "HID is disabled")
		return false
	}
	return true
}

func (s *Server) pasteLayout(id string) (*hid.Layout, bool) {
	if id == "" {
		id = s.d.PasteLayout
	}
	if id == "" {
		id = hid.DefaultLayout
	}
	return hid.LayoutByID(id)
}

func (s *Server) handleLayouts(w http.ResponseWriter, r *http.Request) {
	def, ok := s.pasteLayout("")
	if !ok {
		def, _ = hid.LayoutByID(hid.DefaultLayout)
	}
	writeJSON(w, http.StatusOK, map[string]any{"default": def.ID(), "layouts": hid.Layouts()})
}

func (s *Server) handlePaste(w http.ResponseWriter, r *http.Request) { //nolint:contextcheck // the paste outlives the request and ends with the server
	if !s.hidOr404(w) {
		return
	}
	var req struct {
		Text   string `json:"text"`
		Layout string `json:"layout"`
		// Skip types the text without the characters that the layout
		// cannot type. Without it such text is refused.
		Skip bool `json:"skip_unsupported"`
	}
	if err := readJSON(r, &req); err != nil || len(req.Text) > hid.MaxPaste {
		writeErr(w, http.StatusBadRequest, "bad request or text too long")
		return
	}
	layout, ok := s.pasteLayout(req.Layout)
	if !ok {
		writeErr(w, http.StatusBadRequest, "unknown layout")
		return
	}
	bad := layout.Unsupported(req.Text)
	if len(bad) > 0 && !req.Skip {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			keyError:      "the " + layout.Name() + " layout cannot type some characters",
			"layout":      layout.ID(),
			"unsupported": bad,
		})
		return
	}
	s.pasteMu.Lock()
	if s.pasteEnd != nil {
		s.pasteMu.Unlock()
		writeErr(w, http.StatusConflict, hid.ErrPasteBusy.Error())
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.pasteEnd = cancel
	s.pasteErr = ""
	s.pasteMu.Unlock()
	go func() {
		skipped, err := s.parts().HID.Paste(ctx, req.Text, layout)
		failed := err != nil && !errors.Is(err, context.Canceled)
		if failed {
			s.d.Log.Warn("paste failed", "err", err)
		}
		s.pasteMu.Lock()
		if failed {
			s.pasteErr = "The last paste failed: " + err.Error()
		}
		s.pasteEnd = nil
		s.pasteMu.Unlock()
		cancel()
		s.d.Log.Info("paste finished", "chars", len(req.Text), "layout", layout.ID(), "skipped", skipped)
	}()
	if bad == nil {
		bad = []string{}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "chars": len([]rune(req.Text)), "layout": layout.ID(), "skipped": bad})
}

func (s *Server) handlePasteCancel(w http.ResponseWriter, r *http.Request) {
	s.pasteMu.Lock()
	if s.pasteEnd != nil {
		s.pasteEnd()
	}
	s.pasteMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	if !s.hidOr404(w) {
		return
	}
	_ = s.parts().HID.ReleaseAll()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func itoa(n int) string { return strconv.Itoa(n) }
