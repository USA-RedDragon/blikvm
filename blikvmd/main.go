// Command blikvmd is a KVM-over-IP daemon for the BliKVM v4.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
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
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/stream"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysinfo"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/tlscert"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/v4l2"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/ve"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/web"
	"golang.org/x/term"
)

var version = "dev"

func usage() {
	fmt.Fprintf(os.Stderr, `usage: blikvmd [command] [flags]

commands:
  serve    run the daemon (default)
  passwd   set the password of a user
  probe    list video capture devices and their MJPEG modes
  atx-release
           drive the ATX button lines low and exit (for a service stop hook)
  gadget-up
           as root: create and bind the USB gadget and hand it to -owner,
           so that "serve" can run without root
  gadget-down
           as root: unbind and remove the USB gadget
  version  print the version

Run "blikvmd <command> -h" for the flags of a command.
`)
}

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "passwd":
		err = passwd(args)
	case "probe":
		err = probe(args)
	case "atx-release":
		err = atxRelease(args)
	case "gadget-up":
		err = gadgetUp(args)
	case "gadget-down":
		err = gadgetDown(args)
	case "version":
		fmt.Println(version)
	case "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "blikvmd:", err)
		os.Exit(1)
	}
}

func passwdPath(c config.Config) string { return filepath.Join(c.DataDir, "passwd") }

func passwd(args []string) error {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	user := fs.String("user", "admin", "user name")
	_ = fs.Parse(args)
	c, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if !auth.ValidUser(*user) {
		return errors.New("user names may contain only letters, digits, '.', '_' and '-'")
	}
	var pw string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprintf(os.Stderr, "New password for %s: ", *user)
		a, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		fmt.Fprint(os.Stderr, "Repeat password: ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		if string(a) != string(b) {
			return errors.New("passwords do not match")
		}
		pw = string(a)
	} else {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		pw = strings.TrimRight(line, "\r\n")
	}
	if len(pw) < web.MinPasswordLen {
		return fmt.Errorf("the password must have at least %d characters", web.MinPasswordLen)
	}
	if len(pw) > 1024 {
		return errors.New("the password is too long")
	}
	h, err := auth.Hash(pw, auth.DefaultParams)
	if err != nil {
		return err
	}
	if err := auth.SetPassword(passwdPath(c), *user, h); err != nil {
		return err
	}
	if err := matchDirOwner(passwdPath(c)); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "password for %s saved to %s\n", *user, passwdPath(c))
	return nil
}

// matchDirOwner gives path the owner of its directory when root writes it,
// so that "sudo blikvmd passwd" leaves a file the daemon user can read.
func matchDirOwner(path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Dir(path), &st); err != nil {
		return err
	}
	if st.Uid == 0 {
		return nil
	}
	return os.Chown(path, int(st.Uid), int(st.Gid))
}

func gadgetOptions(c config.Config) gadget.Options {
	return gadget.Options{
		Name: c.HID.Gadget, UDC: c.HID.UDC, VendorID: c.HID.VendorID, ProductID: c.HID.ProductID,
		Manufacturer: c.HID.Manufacturer, Product: c.HID.Product, Serial: c.HID.Serial,
		RelativeMouse: c.HID.RelativeMouse, MassStorage: c.MSD.Enabled, Takeover: c.HID.Takeover,
	}
}

func gadgetUp(args []string) error {
	fs := flag.NewFlagSet("gadget-up", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	owner := fs.String("owner", "", "user that runs \"serve\" (name or uid); its primary group gets the devices too")
	_ = fs.Parse(args)
	c, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if !c.HID.Enabled {
		fmt.Fprintln(os.Stderr, "hid.enabled is false; no gadget to set up")
		return nil
	}
	uid, gid, err := lookupOwner(*owner)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	return gadget.Prepare(gadgetOptions(c), uid, gid, logger)
}

func gadgetDown(args []string) error {
	fs := flag.NewFlagSet("gadget-down", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	_ = fs.Parse(args)
	c, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	gadget.Remove(gadgetOptions(c), slog.New(slog.NewTextHandler(os.Stderr, nil)))
	return nil
}

func lookupOwner(name string) (int, int, error) {
	if name == "" {
		return 0, 0, nil
	}
	u, err := user.Lookup(name)
	if err != nil {
		if u, err = user.LookupId(name); err != nil {
			return 0, 0, fmt.Errorf("unknown user %q", name)
		}
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("user %q has a non-numeric id", name)
	}
	return uid, gid, nil
}

func atxRelease(args []string) error {
	fs := flag.NewFlagSet("atx-release", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	_ = fs.Parse(args)
	c, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if c.ATX.Mode != config.ATXEnabled {
		fmt.Fprintf(os.Stderr, "atx.mode is %q; the button lines are not touched\n", c.ATX.Mode)
		return nil
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	lines := atx.OpenGPIO(atx.LineNames{Power: c.ATX.PowerLine, Reset: c.ATX.ResetLine}, false, logger)
	if lines.Power == nil && lines.Reset == nil {
		return errors.New("no ATX button line could be requested")
	}
	return atx.New(lines, atx.Timings{}, c.ATX.Mode, logger).Close()
}

func probe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	_ = fs.Parse(args)
	paths, _ := filepath.Glob("/dev/video*")
	for _, p := range paths {
		info, err := v4l2.Probe(p)
		if err != nil {
			fmt.Printf("%s: %v\n", p, err)
			continue
		}
		fmt.Printf("%s: %s (%s) %s %s\n", p, info.Card, info.Driver, info.Bus, v4l2.ByPath(p))
		for _, m := range info.Modes {
			fmt.Printf("  %dx%d fps %v\n", m.Width, m.Height, m.FPS)
		}
	}
	return nil
}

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

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	debug := fs.Bool("debug", false, "debug logging")
	_ = fs.Parse(args)

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	c, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sys := sysinfo.Reader{Root: "/"}
	host, _ := os.Hostname()
	cert, created, err := tlscert.Load(c.TLS.Cert, c.TLS.Key, filepath.Join(c.DataDir, "tls"), host, func() []string {
		return waitIPv4s(ctx, certAddrWait, logger)
	})
	if err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	logger.Info("tls certificate", "self_signed_created", created, "sha256", tlscert.Fingerprint(cert))

	var broker *stream.Broker
	var vinfoMu sync.Mutex
	vinfo := web.VideoInfo{Enabled: c.Video.Enabled, Device: c.Video.Device, Width: c.Video.Width, Height: c.Video.Height, FPS: c.Video.FPS}
	if c.Video.Enabled {
		open := func() (stream.Capturer, error) {
			path := c.Video.Device
			var info v4l2.Info
			var err error
			if path == "" {
				info, err = v4l2.Find()
			} else {
				info, err = v4l2.Probe(path)
			}
			if err != nil {
				return nil, err
			}
			want := c.Video.CaptureFPS
			if want == 0 {
				want = 1000
			}
			fps, ok := pickFPS(info, c.Video.Width, c.Video.Height, want)
			if !ok {
				logger.Warn("device does not list the configured size", "width", c.Video.Width, "height", c.Video.Height)
			}
			d, err := v4l2.Open(info.Path, c.Video.Width, c.Video.Height, fps, c.Video.Buffers)
			if err != nil {
				return nil, err
			}
			logger.Info("video opened", "device", info.Path, "card", info.Card, "width", d.Width, "height", d.Height, "capture_fps", d.FPS, "send_fps", c.Video.FPS)
			vinfoMu.Lock()
			vinfo.CaptureFPS = d.FPS
			vinfoMu.Unlock()
			return v4l2Capturer{d}, nil
		}
		broker = stream.NewBroker(open, c.Video.DropSameFrames, c.Video.IdleStop.Duration, logger.With("sub", "video"))
		broker.SetMaxFPS(c.Video.FPS)
	}

	hub, rtcSrv, err := setupH264(c, broker, logger)
	if err != nil {
		return err
	}
	if rtcSrv != nil {
		defer rtcSrv.Close()
	}

	var g *gadget.Gadget
	var ctrl *hid.Controller
	if c.HID.Enabled {
		if os.Geteuid() == 0 {
			g, err = gadget.Setup(gadgetOptions(c), logger.With("sub", "gadget"))
		} else {
			g, err = gadget.Attach(gadgetOptions(c), logger.With("sub", "gadget"))
		}
		if err != nil {
			logger.Error("usb gadget setup failed; HID and mass storage are disabled", "err", err)
			g = nil
		} else {
			defer g.Close()
			var rel hid.ReportWriter
			if g.RelMouse != nil {
				rel = g.RelMouse
			}
			ctrl = hid.NewController(g.Keyboard, g.AbsMouse, rel, c.HID.PasteDelay.Duration)
			g.Keyboard.OnOutput(func(b byte) { ctrl.SetLEDs(hid.ParseLEDs(b)) })
		}
	}

	var store *msd.Store
	if c.MSD.Enabled {
		var lun msd.Lun
		if g != nil && g.Lun != nil {
			lun = g.Lun
		}
		store, err = msd.New(c.MSD.Dir, lun)
		if err != nil {
			logger.Error("mass storage unavailable", "err", err)
			store = nil
		}
	}

	var atxCtl *atx.ATX
	if c.ATX.Mode != config.ATXDisabled {
		lines := atx.OpenGPIO(atx.LineNames{Power: c.ATX.PowerLine, Reset: c.ATX.ResetLine, PowerLED: c.ATX.PowerLED, HDDLED: c.ATX.HDDLED},
			c.ATX.Mode == config.ATXDryRun, logger.With("sub", "atx"))
		atxCtl = atx.New(lines, atx.Timings{PowerShort: c.ATX.PowerShort.Duration, PowerLong: c.ATX.PowerLong.Duration, Reset: c.ATX.ResetPress.Duration},
			c.ATX.Mode, logger.With("sub", "atx"))
		defer atxCtl.Close()
	}

	usbState := func() string {
		if g == nil {
			return "unavailable"
		}
		return g.State()
	}

	var scrRef atomic.Pointer[screen.Screen]
	var srvRef atomic.Pointer[web.Server]
	screenDone := make(chan struct{})
	_, httpsPort, _ := net.SplitHostPort(c.Server.Listen)
	address := func() (string, string) {
		ips := sysinfo.IPv4s()
		if len(ips) == 0 {
			return "", ""
		}
		host := ips[0]
		if httpsPort != "" && httpsPort != "443" {
			host = net.JoinHostPort(host, httpsPort)
		}
		return ips[0], "https://" + host + "/"
	}
	// The panel powers up inside OpenFB (reset and sleep-out delays), so
	// the screen starts in its own goroutine and does not hold up the
	// listener.
	startScreen := func() {
		defer close(screenDone)
		fb, err := screen.OpenFB(c.Screen.FB, c.Screen.Backlight)
		if err != nil {
			logger.Warn("front screen unavailable", "err", err)
			return
		}
		defer fb.Close()
		status := func() screen.Status {
			in := sys.Read()
			st := screen.Status{Title: c.Screen.Title, Hostname: in.Hostname, TempC: in.TempC, HasTemp: in.HasTemp,
				Uptime: sysinfo.FormatUptime(in.Uptime), Load1: in.Load1, USB: usbState()}
			if len(in.IPs) > 0 {
				st.IP = in.IPs[0]
			}
			if in.MemTotal > 0 {
				st.MemUsedPct = int(100 * (in.MemTotal - in.MemAvail) / in.MemTotal)
			}
			if broker != nil {
				st.Viewers = broker.Viewers()
			}
			if hub != nil {
				st.Viewers += hub.Viewers()
			}
			if atxCtl != nil {
				a := atxCtl.State()
				st.ATX, st.PowerLED = a.HasLEDs, a.PowerLED
			}
			return st
		}
		setup := func() (screen.SetupView, bool) {
			srv := srvRef.Load()
			if srv == nil {
				return screen.SetupView{}, false
			}
			code, expires := srv.SetupState()
			if code == "" {
				return screen.SetupView{}, false
			}
			_, url := address()
			return screen.SetupView{URL: url, Code: code, Left: max(0, time.Until(expires)), Life: web.SetupRotate}, true
		}
		reboot := func() error {
			if c.Screen.RebootRequest != "" {
				err := requestReboot(c.Screen.RebootRequest)
				if !errors.Is(err, os.ErrNotExist) || len(c.Screen.RebootCommand) == 0 {
					return err
				}
			}
			cmd := exec.Command(c.Screen.RebootCommand[0], c.Screen.RebootCommand[1:]...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("%v: %w: %s", c.Screen.RebootCommand, err, strings.TrimSpace(string(out)))
			}
			return nil
		}
		scr := screen.New(fb, screen.Source{Status: status, Setup: setup, Address: address}, screen.Options{
			Rotation: c.Screen.Rotation, Interval: c.Screen.Interval.Duration, RebootMode: c.Screen.Reboot, Reboot: reboot,
		}, logger.With("sub", "screen"))
		scrRef.Store(scr)
		btn := c.Screen.Input
		if btn == "" {
			btn, err = screen.FindButton()
		}
		if err != nil {
			logger.Warn("front buttons unavailable", "err", err)
		} else {
			go func() {
				if err := screen.WatchButtons(ctx, btn, scr.Key); err != nil {
					logger.Warn("front buttons stopped", "err", err)
				}
			}()
		}
		scr.Run(ctx)
	}
	if c.Screen.Enabled {
		go startScreen()
	} else {
		close(screenDone)
	}

	sessions := auth.NewSessions(c.Auth.SessionIdle.Duration, c.Auth.SessionMax.Duration)
	if err := sessions.Persist(filepath.Join(c.DataDir, "sessions.json")); err != nil {
		logger.Warn("could not load saved sessions; starting without them", "err", err)
	}
	defer sessions.Flush()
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
					logger.Warn("could not save sessions", "err", err)
				}
			}
		}
	}()
	srv := web.New(web.Deps{
		SetupChanged: func() {
			if scr := scrRef.Load(); scr != nil {
				scr.Poke()
			}
		},
		Log: logger.With("sub", "web"), PasswdFile: passwdPath(c), Sessions: sessions,
		Limiter:    auth.NewLimiter(c.Auth.LoginAttempts, c.Auth.LoginWindow.Duration, c.Auth.LoginLockout.Duration),
		SessionMax: c.Auth.SessionMax.Duration, Video: broker, VideoInfo: func() web.VideoInfo { vinfoMu.Lock(); defer vinfoMu.Unlock(); return vinfo },
		HID: ctrl, USBState: usbState, MSD: store, ATX: atxCtl, Sys: sys, Version: version,
		H264: hub, H264Presets: presetRates(c.Video.H264), H264Preset: c.Video.H264.Preset,
		H264Profile: c.Video.H264.Profile, H264StartBitrate: c.Video.H264.StartRate * 1000,
		H264FrameTransfer: c.Video.H264.FrameTransfer.Duration, RTC: rtcSrv,
	})
	defer srv.Close()
	srvRef.Store(srv)
	srv.SetupCode()
	if scr := scrRef.Load(); scr != nil {
		scr.Poke()
	}

	hs := newHTTPServer(c.Server.Listen, srv, cert, logger)
	var rs *http.Server
	if c.Server.HTTPRedirect != "" {
		rs = newRedirectServer(c.Server.HTTPRedirect, c.Server.Listen, logger)
		go func() {
			logger.Info("redirecting plain HTTP to HTTPS", "addr", c.Server.HTTPRedirect)
			if err := rs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Warn("HTTP redirect listener stopped", "err", err)
			}
		}()
	}
	errc := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", c.Server.Listen, "version", version)
		errc <- hs.ListenAndServeTLS("", "")
	}()
	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = hs.Shutdown(sctx)
	if rs != nil {
		_ = rs.Shutdown(sctx)
	}
	cancel()
	_ = hs.Close()
	stop()
	<-screenDone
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

// setupH264 builds the H.264 encoder hub and the WebRTC server from the
// configuration. Both are nil when disabled.
func setupH264(c config.Config, broker *stream.Broker, logger *slog.Logger) (*h264enc.Hub, *rtc.Server, error) {
	hc := c.Video.H264
	if broker == nil || !hc.Enabled {
		return nil, nil, nil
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
	hub := h264enc.NewHub(h264enc.BrokerSource(broker), open, h264enc.Options{
		Entropy: entropy, FPS: c.Video.FPS, DefaultBitrate: hc.PresetRate(hc.Preset) * 1000,
		MinBitrate: hc.MinBitrate * 1000, MaxBitrate: hc.MaxBitrate * 1000, QPMin: hc.QPMin, QPMax: hc.QPMax,
		Buffer: hc.Buffer.Duration, IDRInterval: hc.IDRInterval.Duration, IdleStop: c.Video.IdleStop.Duration,
		MaxViewers: hc.MaxViewers,
	}, logger.With("sub", "h264"))
	if !c.Video.WebRTC.Enabled {
		return hub, nil, nil
	}
	p := h264.Params{Entropy: entropy}
	srv, err := rtc.New(rtc.Config{UDPPort: c.Video.WebRTC.UDPPort, ProfileLevelID: p.ProfileLevelID(), FrameTransfer: hc.FrameTransfer.Duration,
		MinBitrate: hc.MinBitrate * 1000, MaxBitrate: hc.MaxBitrate * 1000, Log: logger.With("sub", "webrtc")})
	if err != nil {
		return nil, nil, err
	}
	return hub, srv, nil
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
func newHTTPServer(addr string, h http.Handler, cert tls.Certificate, logger *slog.Logger) *http.Server {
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
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{"http/1.1"},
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
