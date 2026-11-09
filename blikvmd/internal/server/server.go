// Package server runs the blikvmd daemon: it builds the video, H.264,
// WebRTC, audio, USB, ATX, front screen and web parts from the
// configuration and serves the web UI until the context ends.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/atx"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/auth"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/gadget"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/h264enc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/msd"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/rtc"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/screen"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/session"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysinfo"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/system"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/v4l2"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/web"
)

type v4l2Capturer struct{ d *v4l2.Device }

func (c v4l2Capturer) Read(dst []byte, ms int) ([]byte, time.Time, error) {
	b, at, err := c.d.Read(dst, ms)
	if errors.Is(err, v4l2.ErrTimeout) {
		return b, at, stream.ErrTimeout
	}
	return b, at, err
}

func (c v4l2Capturer) Close() error { return c.d.Close() }

func (c v4l2Capturer) Stale() uint64 { return c.d.Stale() }

// pickFPS returns want if the device offers it at the size, else the
// highest rate below it, else the lowest offered.
func pickFPS(info v4l2.Info, w, h, want int) (int, bool) {
	for _, m := range info.Modes {
		if m.Width != w || m.Height != h || len(m.FPS) == 0 {
			continue
		}
		for _, f := range m.FPS {
			if f <= want {
				return f, true
			}
		}
		return m.FPS[len(m.FPS)-1], true
	}
	return want, false
}

// daemon holds the parts of a running blikvmd. A nil part is disabled or
// unavailable.
type daemon struct {
	c       config.Config
	version string
	log     *slog.Logger
	sys     sysinfo.Reader

	broker  *stream.Broker
	vinfoMu sync.Mutex
	vinfo   web.VideoInfo
	enc     h264Setup
	gadget  *gadget.Gadget
	hid     *hid.Controller
	msd     *msd.Store
	atx     *atx.ATX

	screen atomic.Pointer[screen.Screen]
	web    atomic.Pointer[web.Server]
}

// Run serves the web UI with c until ctx ends or the HTTPS listener
// fails. version is shown in the UI and the log.
func Run(ctx context.Context, c config.Config, version string, logger *slog.Logger) error {
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	d := &daemon{c: c, version: version, log: logger, sys: sysinfo.Reader{Root: "/"}}

	certs, err := d.openCerts(ctx)
	if err != nil {
		return err
	}
	d.setupVideo()
	if d.enc, err = setupH264(c, d.broker, logger); err != nil {
		return err
	}
	if d.enc.rtc != nil {
		defer d.enc.rtc.Close()
	}
	d.setupHID()
	if d.gadget != nil {
		defer d.gadget.Close()
	}
	d.setupMSD()
	d.setupATX()
	if d.atx != nil {
		defer d.atx.Close()
	}

	screenDone := make(chan struct{})
	if c.Screen.Enabled {
		go func() {
			defer close(screenDone)
			d.runScreen(ctx)
		}()
	} else {
		close(screenDone)
	}

	sessions := d.openSessions(ctx)
	defer sessions.Flush()
	srv := web.New(d.webDeps(ctx, certs, sessions))
	defer srv.Close()
	d.web.Store(srv)
	srv.SetupCode(ctx)
	if scr := d.screen.Load(); scr != nil {
		scr.Poke()
	}

	err = d.serveHTTP(ctx, srv, certs)
	stop()
	<-screenDone
	return err
}

func (d *daemon) openCerts(ctx context.Context) (*tlscert.Store, error) {
	host, _ := os.Hostname()
	certs, created, err := tlscert.Open(d.c.TLS.Cert, d.c.TLS.Key, filepath.Join(d.c.DataDir, "tls"), host, func() []string {
		return waitIPv4s(ctx, certAddrWait, d.log)
	})
	if err != nil {
		return nil, fmt.Errorf("tls: %w", err)
	}
	if certs.CustomError != nil {
		d.log.Error("tls", "err", certs.CustomError)
	}
	d.log.Info("tls certificate", "source", certs.Info().Source, "self_signed_created", created, "sha256", tlscert.Fingerprint(certs.Current()))
	return certs, nil
}

func (d *daemon) setupVideo() {
	c := d.c.Video
	d.vinfo = web.VideoInfo{Enabled: c.Enabled, Device: c.Device, Width: c.Width, Height: c.Height, FPS: c.FPS}
	if !c.Enabled {
		return
	}
	open := func() (stream.Capturer, error) {
		var info v4l2.Info
		var err error
		if c.Device == "" {
			info, err = v4l2.Find()
		} else {
			info, err = v4l2.Probe(c.Device)
		}
		if err != nil {
			return nil, err
		}
		want := c.CaptureFPS
		if want == 0 {
			want = 1000
		}
		fps, ok := pickFPS(info, c.Width, c.Height, want)
		if !ok {
			d.log.Warn("device does not list the configured size", "width", c.Width, "height", c.Height)
		}
		dev, err := v4l2.Open(info.Path, c.Width, c.Height, fps, c.Buffers)
		if err != nil {
			return nil, err
		}
		d.log.Info("video opened", "device", info.Path, "card", info.Card, "width", dev.Width, "height", dev.Height, "capture_fps", dev.FPS, "send_fps", c.FPS)
		d.vinfoMu.Lock()
		d.vinfo.CaptureFPS = dev.FPS
		d.vinfoMu.Unlock()
		return v4l2Capturer{dev}, nil
	}
	d.broker = stream.NewBroker(open, c.DropSameFrames, c.IdleStop, d.log.With("sub", "video"))
	d.broker.SetMaxFPS(c.FPS)
}

func (d *daemon) videoInfo() web.VideoInfo {
	d.vinfoMu.Lock()
	defer d.vinfoMu.Unlock()
	return d.vinfo
}

func (d *daemon) setupHID() {
	if !d.c.HID.Enabled {
		return
	}
	var g *gadget.Gadget
	var err error
	if os.Geteuid() == 0 {
		g, err = gadget.Setup(system.GadgetOptions(d.c), d.log.With("sub", "gadget"))
	} else {
		g, err = gadget.Attach(system.GadgetOptions(d.c), d.log.With("sub", "gadget"))
	}
	if err != nil {
		d.log.Error("usb gadget setup failed; HID and mass storage are disabled", "err", err)
		return
	}
	var rel hid.ReportWriter
	if g.RelMouse != nil {
		rel = g.RelMouse
	}
	ctrl := hid.NewController(g.Keyboard, g.AbsMouse, rel, d.c.HID.PasteDelay)
	g.Keyboard.OnOutput(func(b byte) { ctrl.SetLEDs(hid.ParseLEDs(b)) })
	ctrl.SetWaker(g.Bus)
	g.Bus.OnResume(func() { _ = ctrl.Resync() })
	g.Bus.OnWakeFailed(func() { _ = ctrl.ReleaseAll() })
	d.gadget, d.hid = g, ctrl
}

func (d *daemon) setupMSD() {
	if !d.c.MSD.Enabled {
		return
	}
	var lun msd.Lun
	if d.gadget != nil && d.gadget.Lun != nil {
		lun = d.gadget.Lun
	}
	store, err := msd.New(d.c.MSD.Dir, lun)
	if err != nil {
		d.log.Error("mass storage unavailable", "err", err)
		return
	}
	d.msd = store
}

func (d *daemon) setupATX() {
	a := d.c.ATX
	if a.Mode == config.ATXDisabled {
		return
	}
	lines := atx.OpenGPIO(atx.LineNames{Power: a.PowerLine, Reset: a.ResetLine, PowerLED: a.PowerLED, HDDLED: a.HDDLED},
		a.Mode == config.ATXDryRun, d.log.With("sub", "atx"))
	d.atx = atx.New(lines, atx.Timings{PowerShort: a.PowerShort, PowerLong: a.PowerLong, Reset: a.ResetPress}, a.Mode, d.log.With("sub", "atx"))
}

func (d *daemon) usbState() string {
	if d.gadget == nil {
		return "unavailable"
	}
	return d.gadget.State()
}

// address returns the first IPv4 address and the URL of the web UI on it.
func (d *daemon) address() (string, string) {
	ips := sysinfo.IPv4s()
	if len(ips) == 0 {
		return "", ""
	}
	host := ips[0]
	if _, port, _ := net.SplitHostPort(d.c.Server.Listen); port != "" && port != "443" {
		host = net.JoinHostPort(host, port)
	}
	return ips[0], "https://" + host + "/"
}

func (d *daemon) screenStatus() screen.Status {
	in := d.sys.Read()
	st := screen.Status{Title: d.c.Screen.Title, Hostname: in.Hostname, TempC: in.TempC, HasTemp: in.HasTemp,
		Uptime: sysinfo.FormatUptime(in.Uptime), Load1: in.Load1, USB: d.usbState()}
	if len(in.IPs) > 0 {
		st.IP = in.IPs[0]
	}
	if in.MemTotal > 0 {
		st.MemUsedPct = int(100 * (in.MemTotal - in.MemAvail) / in.MemTotal) //nolint:gosec // a percentage, at most 100
	}
	if d.broker != nil {
		st.Viewers = d.broker.Viewers()
	}
	if d.enc.hub != nil {
		st.Viewers += d.enc.hub.Viewers()
	}
	if d.enc.baseline != nil {
		st.Viewers += d.enc.baseline.Viewers()
	}
	if d.atx != nil {
		a := d.atx.State()
		st.ATX, st.PowerLED = a.HasLEDs, a.PowerLED
	}
	return st
}

func (d *daemon) setupView(ctx context.Context) (screen.SetupView, bool) {
	srv := d.web.Load()
	if srv == nil {
		return screen.SetupView{}, false
	}
	code, expires := srv.SetupState(ctx)
	if code == "" {
		return screen.SetupView{}, false
	}
	_, url := d.address()
	return screen.SetupView{URL: url, Code: code, Left: max(0, time.Until(expires)), Life: web.SetupRotate}, true
}

// reboot runs the reboot. The command does not end with ctx, because
// the reboot itself stops the daemon.
func (d *daemon) reboot(ctx context.Context) error {
	sc := d.c.Screen
	if sc.RebootRequest != "" {
		err := requestReboot(sc.RebootRequest)
		if !errors.Is(err, os.ErrNotExist) || len(sc.RebootCommand) == 0 {
			return err
		}
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), sc.RebootCommand[0], sc.RebootCommand[1:]...) //nolint:gosec // the command comes from the configuration
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %w: %s", sc.RebootCommand, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// runScreen runs the front screen until ctx ends. The panel powers up
// inside OpenFB (reset and sleep-out delays), so it runs in its own
// goroutine and does not hold up the listener.
func (d *daemon) runScreen(ctx context.Context) {
	sc := d.c.Screen
	fb, err := screen.OpenFB(sc.FB, sc.Backlight)
	if err != nil {
		d.log.Warn("front screen unavailable", "err", err)
		return
	}
	fb.SetBrightness(sc.Brightness)
	defer fb.Close()
	scr := screen.New(fb, screen.Source{Status: d.screenStatus, Setup: func() (screen.SetupView, bool) { return d.setupView(ctx) }, Address: d.address}, screen.Options{
		Rotation: sc.Rotation, Interval: sc.Interval, RebootMode: sc.Reboot, Reboot: func() error { return d.reboot(ctx) },
		Timeout: sc.Timeout, StartOff: !sc.StartOn,
	}, d.log.With("sub", "screen"))
	d.screen.Store(scr)
	btn := sc.Input
	if btn == "" {
		btn, err = screen.FindButton()
	}
	if err != nil {
		d.log.Warn("front buttons unavailable", "err", err)
	} else {
		go func() {
			if err := screen.WatchButtons(ctx, btn, scr.Key); err != nil {
				d.log.Warn("front buttons stopped", "err", err)
			}
		}()
	}
	scr.Run(ctx)
}

// openSessions loads the saved sessions and saves them every minute until
// ctx ends. A file that cannot be read is logged; blikvmd then starts with
// no sessions.
func (d *daemon) openSessions(ctx context.Context) *session.Store {
	sessions := session.New(d.c.Auth.SessionIdle, d.c.Auth.SessionMax)
	if err := sessions.Persist(filepath.Join(d.c.DataDir, "sessions.yaml"), filepath.Join(d.c.DataDir, "sessions.json")); err != nil {
		d.log.Warn("could not load saved sessions; starting without them", "err", err)
	}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				sessions.Sweep()
				if err := sessions.Flush(); err != nil {
					d.log.Warn("could not save sessions", "err", err)
				}
			}
		}
	}()
	return sessions
}

func (d *daemon) webDeps(ctx context.Context, certs *tlscert.Store, sessions *session.Store) web.Deps {
	c := d.c
	deps := web.Deps{
		SetupChanged: func() {
			if scr := d.screen.Load(); scr != nil {
				scr.Poke()
			}
		},
		Log: d.log.With("sub", "web"), Helper: system.SettingsHelper(ctx, d.log), TLS: certs, DataDir: c.DataDir,
		SettingsFile: config.SettingsFile, Sessions: sessions,
		Limiter:    auth.NewLimiter(c.Auth.LoginAttempts, c.Auth.LoginWindow, c.Auth.LoginLockout),
		SessionMax: c.Auth.SessionMax, Video: d.broker, VideoInfo: d.videoInfo,
		HID: d.hid, USBState: d.usbState, PasteLayout: c.HID.PasteLayout, MSD: d.msd, ATX: d.atx, Sys: d.sys, Version: d.version,
		H264: d.enc.hub, H264Baseline: d.enc.baseline, H264Presets: presetRates(c.Video.H264), H264Preset: c.Video.H264.Preset,
		H264Profile: c.Video.H264.Profile, H264StartBitrate: c.Video.H264.StartRate * 1000,
		H264FrameTransfer: c.Video.H264.FrameTransfer, RTC: d.enc.rtc,
		Audio: setupAudio(c, d.log),
	}
	if d.gadget != nil {
		deps.USBBus = d.gadget.Bus.Status
	}
	return deps
}

// serveHTTP serves srv on the HTTPS listener, and the redirect listener
// if it is set, until ctx ends or the HTTPS listener fails.
func (d *daemon) serveHTTP(ctx context.Context, srv *web.Server, certs *tlscert.Store) error {
	c := d.c.Server
	hs := newHTTPServer(c.Listen, srv, certs.GetCertificate, d.log)
	var rs *http.Server
	if c.HTTPRedirect != "" {
		rs = newRedirectServer(c.HTTPRedirect, c.Listen, d.log)
		go func() {
			d.log.Info("redirecting plain HTTP to HTTPS", "addr", c.HTTPRedirect)
			if err := rs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				d.log.Warn("HTTP redirect listener stopped", "err", err)
			}
		}()
	}
	errc := make(chan error, 1)
	go func() {
		d.log.Info("listening", "addr", c.Listen, "version", d.version)
		errc <- hs.ListenAndServeTLS("", "")
	}()
	var err error
	select {
	case <-ctx.Done():
		d.log.Info("shutting down")
	case err = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	_ = hs.Shutdown(sctx)
	if rs != nil {
		_ = rs.Shutdown(sctx)
	}
	cancel()
	_ = hs.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// presetRates returns each preset's ceiling in bit/s.
func presetRates(h config.H264) map[string]int {
	out := make(map[string]int, len(h.Presets))
	for k := range h.Presets {
		out[k] = h.PresetRate(k) * 1000
	}
	return out
}

// h264Setup is the H.264 side of the daemon.
type h264Setup struct {
	// hub is the configured profile's encoder; baseline is a second,
	// Constrained Baseline encoder for WebRTC browsers that cannot decode
	// Main (Firefox with OpenH264), set only when hub is Main.
	hub, baseline *h264enc.Hub
	rtc           *rtc.Server
}

// setupH264 builds the H.264 encoder hubs and the WebRTC server from the
// configuration. Both are nil when disabled.
func setupH264(c config.Config, broker *stream.Broker, logger *slog.Logger) (h264Setup, error) {
	hc := c.Video.H264
	if broker == nil || !hc.Enabled {
		return h264Setup{}, nil
	}
	entropy := h264.CABAC
	if hc.Profile == config.ProfileBaseline {
		entropy = h264.CAVLC
	}
	open := func() (ve.Engine, error) { return ve.OpenDevice(hc.Device) }
	if hc.Engine == config.EngineSoft {
		logger.Warn("h264 uses the software engine; it is for development only")
		open = func() (ve.Engine, error) { return ve.NewSoft(), nil }
	}
	opt := h264enc.Options{
		Entropy: entropy, FPS: c.Video.FPS, DefaultBitrate: hc.PresetRate(hc.Preset) * 1000,
		MinBitrate: hc.MinBitrate * 1000, MaxBitrate: hc.MaxBitrate * 1000, QPMin: hc.QPMin, QPMax: hc.QPMax,
		Buffer: hc.Buffer, IDRInterval: hc.IDRInterval, IdleStop: c.Video.IdleStop,
		MaxViewers: hc.MaxViewers,
	}
	baseline := c.Video.WebRTC.Enabled && entropy == h264.CABAC
	if baseline {
		// Both hubs use the one video engine; one frame at a time keeps
		// either from waiting for half of the other's frame.
		opt.EngineLock = &sync.Mutex{}
	}
	s := h264Setup{hub: h264enc.NewHub(h264enc.BrokerSource(broker), open, opt, logger.With("sub", "h264"))}
	if !c.Video.WebRTC.Enabled {
		return s, nil
	}
	if baseline {
		opt.Entropy = h264.CAVLC
		s.baseline = h264enc.NewHub(h264enc.BrokerSource(broker), open, opt, logger.With("sub", "h264-baseline"))
	}
	srv, err := rtc.New(rtc.Config{UDPPort: c.Video.WebRTC.UDPPort, FrameTransfer: hc.FrameTransfer,
		MinBitrate: hc.MinBitrate * 1000, MaxBitrate: hc.MaxBitrate * 1000, Audio: c.Audio.Enabled, Log: logger.With("sub", "webrtc")})
	if err != nil {
		return h264Setup{}, err
	}
	s.rtc = srv
	return s, nil
}

// certAddrWait is how long a new self-signed certificate waits for an IPv4
// address to name. The boot does not wait for DHCP, so on the first boot
// blikvmd can start before the lease arrives.
const certAddrWait = 10 * time.Second

// waitIPv4s returns the global IPv4 addresses, waiting up to d for one.
func waitIPv4s(ctx context.Context, d time.Duration, logger *slog.Logger) []string {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		ips := sysinfo.IPv4s()
		if len(ips) > 0 {
			return ips
		}
		select {
		case <-ctx.Done():
			logger.Warn("no IPv4 address yet; the new certificate names only the host name and 127.0.0.1")
			return nil
		case <-t.C:
		}
	}
}

// newHTTPServer returns the HTTPS server. HTTP/2 is turned off: with it the
// browser sends API requests over the same TCP connection as the MJPEG
// stream, so on a link that the stream fills every API response waits
// behind the queued video data. With HTTP/1.1 the stream has its own
// connection.
func newHTTPServer(addr string, h http.Handler, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error), logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          log.New(slogWriter{logger}, "", 0),
		TLSNextProto:      map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ConnContext:       web.ConnContext,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: getCert,
			NextProtos:     []string{"http/1.1"},
		},
	}
}

// newRedirectServer returns the plain HTTP server that only redirects to
// the HTTPS listener at httpsAddr.
func newRedirectServer(addr, httpsAddr string, logger *slog.Logger) *http.Server {
	_, port, err := net.SplitHostPort(httpsAddr)
	if err != nil {
		port = "443"
	}
	fallback := func() string {
		if ips := sysinfo.IPv4s(); len(ips) > 0 {
			return ips[0]
		}
		return ""
	}
	return &http.Server{
		Addr:              addr,
		Handler:           web.Redirect(port, fallback),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          log.New(slogWriter{logger}, "", 0),
	}
}

type slogWriter struct{ l *slog.Logger }

func (w slogWriter) Write(p []byte) (int, error) {
	w.l.Debug("http", "msg", strings.TrimSpace(string(p)))
	return len(p), nil
}

// requestReboot asks the root reboot helper to reboot by writing one line
// to its FIFO. It fails at once if the helper is not reading.
func requestReboot(path string) error {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENXIO) {
			return fmt.Errorf("reboot helper is not running (nobody reads %s)", path)
		}
		return fmt.Errorf("reboot request %s: %w", path, err)
	}
	defer syscall.Close(fd)
	if _, err := syscall.Write(fd, []byte("reboot\n")); err != nil {
		return fmt.Errorf("reboot request %s: %w", path, err)
	}
	return nil
}
