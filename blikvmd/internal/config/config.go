// Package config holds the blikvmd configuration: the built-in defaults,
// an optional override file for development and tests, environment
// variables and flags (through configulator), and the device settings
// from the web UI on top.
package config

//go:generate go tool configulator -type Config
//go:generate go tool configulator -type Config -sample -sample-file ../../override.example.yaml

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
	"github.com/USA-RedDragon/configulator/v2"
)

// SettingsFile is the system settings file that the web UI changes
// through the root helper. Its device and advanced settings override the
// rest of the configuration.
const SettingsFile = "/data/system/settings.yaml"

// OverrideFile is the optional override file, a tool for development and
// tests. Users change settings in the web UI.
const OverrideFile = "/data/system/blikvmd-override.yaml"

// EnvPrefix starts the names of the environment variables that set
// configuration keys, such as BLIKVMD_VIDEO_FPS.
const EnvPrefix = "BLIKVMD_"

// New returns the configuration loader: the defaults, then the override
// file (OverrideFile, or the --config flag once flags are bound), then
// environment variables.
func New() *configulator.Configulator[Config] {
	return configulator.New(ConfigSchema()).
		WithEnvironmentVariables(&configulator.EnvironmentVariableOptions{Prefix: EnvPrefix, Separator: "_"}).
		WithFile(&configulator.FileOptions{
			Search:   []string{OverrideFile},
			Decoders: configulator.Decoders{".yaml": sysconf.DecodeYAML, ".yml": sysconf.DecodeYAML},
		})
}

// Config is the full daemon configuration. The defaults are in the struct
// tags; ConfigSchema loads them, then the override file, environment
// variables and flags.
type Config struct {
	LogLevel LogLevel `name:"log-level" description:"Logging level: debug, info, warn or error" default:"info"`
	DataDir  string   `name:"data-dir" description:"State directory: passwd file, TLS certificate, sessions and disk images" default:"/var/lib/blikvmd"`
	Server   Server   `name:"server" description:"HTTPS listener"`
	TLS      TLS      `name:"tls" description:"Certificate given by the operator; both empty means self-signed"`
	Auth     Auth     `name:"auth" description:"Login and session settings"`
	Video    Video    `name:"video" description:"Video capture"`
	HID      HID      `name:"hid" description:"USB gadget"`
	MSD      MSD      `name:"msd" description:"Mass storage"`
	ATX      ATX      `name:"atx" description:"Power and reset buttons"`
	Screen   Screen   `name:"screen" description:"Front panel"`
	Audio    Audio    `name:"audio" description:"HDMI audio"`
}

// LogLevel is a value of log-level.
type LogLevel string

// Log levels.
const (
	LogLevelDebug LogLevel = "debug"
	LogLevelInfo  LogLevel = "info"
	LogLevelWarn  LogLevel = "warn"
	LogLevelError LogLevel = "error"
)

// Slog returns the slog level of l.
func (l LogLevel) Slog() slog.Level {
	switch l {
	case LogLevelDebug:
		return slog.LevelDebug
	case LogLevelWarn:
		return slog.LevelWarn
	case LogLevelError:
		return slog.LevelError
	case LogLevelInfo:
	}
	return slog.LevelInfo
}

// Audio holds the HDMI audio settings. Bit rates are in kbit/s.
type Audio struct {
	Enabled bool `name:"enabled" description:"Send HDMI audio from the capture chip to viewers that turn audio on" default:"true"`
	// Device is a PCM capture node such as /dev/snd/pcmC1D0c, or "auto"
	// for the sound card with USB ID USBID, preferably on the same USB
	// device as the video capture.
	Device     string        `name:"device" description:"PCM capture node such as /dev/snd/pcmC1D0c, or auto for the sound card with usb-id" default:"auto"`
	USBID      string        `name:"usb-id" description:"USB ID of the sound card that auto picks" default:"345f:2131"`
	Bitrate    int           `name:"bitrate" description:"Opus bit rate in kbit/s (stereo, 48 kHz)" default:"128"`
	LowBitrate int           `name:"low-bitrate" description:"Opus bit rate in kbit/s for viewers on the low preset" default:"48"`
	Frame      time.Duration `name:"frame" description:"Duration of one packet: 2.5ms, 5ms, 10ms or 20ms" default:"10ms"`
	Complexity int           `name:"complexity" description:"Opus encoder complexity, 0 to 10; lower uses less CPU" default:"10"`
	IdleStop   time.Duration `name:"idle-stop" description:"Stop the capture this long after the last listener leaves" default:"2s"`
}

// Server holds the HTTPS listener settings.
type Server struct {
	Listen string `name:"listen" description:"HTTPS listen address" default:":443"`
	// HTTPRedirect is a plain HTTP address that only redirects to HTTPS.
	// Empty turns it off.
	HTTPRedirect string `name:"http-redirect" description:"Plain HTTP address that only redirects to HTTPS; empty turns it off" default:":80"`
}

// TLS names an operator-provided certificate. Empty means self-signed.
type TLS struct {
	Cert string `name:"cert" description:"PEM certificate file"`
	Key  string `name:"key" description:"PEM private key file"`
}

// Auth holds login and session settings.
type Auth struct {
	SessionIdle   time.Duration `name:"session-idle" description:"A session ends after this long without use" default:"12h"`
	SessionMax    time.Duration `name:"session-max" description:"A session ends this long after the login" default:"168h"`
	LoginAttempts int           `name:"login-attempts" description:"Login tries from one IP per login-window; they refill evenly over the window" default:"5"`
	LoginWindow   time.Duration `name:"login-window" description:"Window for login-attempts" default:"5m"`
}

// Video holds capture settings.
type Video struct {
	Enabled bool   `name:"enabled" description:"Capture video" default:"true"`
	Device  string `name:"device" description:"V4L2 device; empty means the first that can stream MJPEG"`
	Width   int    `name:"width" description:"Capture width" default:"1920"`
	Height  int    `name:"height" description:"Capture height" default:"1080"`
	// FPS is the most frames a second sent to viewers; 0 sends as many
	// as each viewer's connection carries.
	FPS int `name:"fps" description:"Most frames a second sent to each viewer; 0 sends as many as the connection carries" default:"30"`
	// CaptureFPS is the rate asked of the device; 0 means the highest it
	// offers at the size. A frame crosses USB in about one capture period,
	// so a faster capture means fresher frames even at a lower FPS.
	CaptureFPS     int           `name:"capture-fps" description:"Rate asked of the capture device; 0 means the highest it offers at the size"`
	Buffers        int           `name:"buffers" description:"V4L2 buffers, 2 to 32" default:"4"`
	DropSameFrames int           `name:"drop-same-frames" description:"Drop up to this many identical frames in a row; 0 sends every frame" default:"30"`
	IdleStop       time.Duration `name:"idle-stop" description:"Stop the capture this long after the last viewer leaves" default:"3s"`
	// JPEGQuality lets blikvmd raise and lower the capture chip's JPEG
	// quality to what the MJPEG viewers' links carry (MS2131 only).
	JPEGQuality bool   `name:"jpeg-quality" description:"Set the capture chip's JPEG quality from the MJPEG viewers' link rates" default:"true"`
	H264        H264   `name:"h264" description:"H.264 encoder"`
	WebRTC      WebRTC `name:"webrtc" description:"WebRTC transport"`
}

// H.264 engines.
const (
	EngineVE   = "ve"
	EngineSoft = "soft"
)

// H.264 profiles.
const (
	ProfileMain     = "main"
	ProfileBaseline = "baseline"
)

// H264 holds the H.264 encoder settings. Bit rates are in kbit/s.
type H264 struct {
	Enabled bool   `name:"enabled" description:"Offer H.264 video (WebCodecs and WebRTC) next to MJPEG" default:"true"`
	Engine  string `name:"engine" description:"ve (the H616 video engine) or soft (a development stand-in)" default:"ve"`
	Device  string `name:"device" description:"Video engine node; empty means /dev/sun50i-ve"`
	Profile string `name:"profile" description:"main (CABAC) or baseline (Constrained Baseline, CAVLC)" default:"main"`
	Preset  string `name:"preset" description:"Preset of a viewer that does not ask for one" default:"default"`
	// Presets are added to the built-in presets (see DefaultPresets).
	Presets   map[string]int `name:"presets" description:"Bit rate presets in kbit/s, added to default (0, which means max-bitrate), low (8000) and high (20000)"`
	StartRate int            `name:"start-bitrate" description:"Start of the link estimate of a new viewer, in kbit/s" default:"20000"`
	// FrameTransfer is the latency guard: the bit rate stays low enough
	// that one frame takes at most this long on the measured link. 0
	// turns the guard off.
	FrameTransfer time.Duration `name:"frame-transfer" description:"Latency guard: most time one frame takes on the measured link; 0 turns it off" default:"8ms"`
	MinBitrate    int           `name:"min-bitrate" description:"Lowest bit rate in kbit/s" default:"500"`
	MaxBitrate    int           `name:"max-bitrate" description:"Highest bit rate in kbit/s" default:"50000"`
	Buffer        time.Duration `name:"buffer" description:"Burst allowance of a frame over its share of the bit rate" default:"500ms"`
	QPMin         int           `name:"qp-min" description:"Lowest QP"`
	QPMax         int           `name:"qp-max" description:"Highest QP" default:"51"`
	IDRInterval   time.Duration `name:"idr-interval" description:"Send an IDR frame at least this often; 0 only when a viewer joins or reports loss"`
	MaxViewers    int           `name:"max-viewers" description:"Most H.264 viewers at the same time; 0 means no limit" default:"4"`
}

// WebRTC holds the WebRTC transport settings.
type WebRTC struct {
	Enabled bool `name:"enabled" description:"Offer WebRTC" default:"true"`
	UDPPort int  `name:"udp-port" description:"UDP port for all WebRTC sessions; 0 uses a random port per session"`
}

// HID holds USB gadget settings.
type HID struct {
	Enabled       bool          `name:"enabled" description:"Create the USB gadget" default:"true"`
	UDC           string        `name:"udc" description:"USB device controller; empty means the first in /sys/class/udc"`
	Gadget        string        `name:"gadget" description:"configfs gadget name" default:"blikvmd"`
	VendorID      uint16        `name:"vendor-id" description:"USB vendor ID (7531 is 0x1d6b; YAML also takes 0x1d6b)" default:"7531"`
	ProductID     uint16        `name:"product-id" description:"USB product ID (260 is 0x0104)" default:"260"`
	Manufacturer  string        `name:"manufacturer" description:"USB manufacturer string" default:"blikvmd"`
	Product       string        `name:"product" description:"USB product string" default:"BliKVM Composite Device"`
	Serial        string        `name:"serial" description:"USB serial; empty means one derived from the SoC ID"`
	RelativeMouse bool          `name:"relative-mouse" description:"Add a relative mouse (uses the fourth IN endpoint)"`
	Takeover      bool          `name:"takeover" description:"Unbind another gadget that holds the UDC, and rebind it at exit" default:"true"`
	PasteDelay    time.Duration `name:"paste-delay" description:"Delay between pasted keystrokes" default:"20ms"`
	// PasteLayout is the keyboard layout set on the host, used to turn
	// pasted text into keystrokes. The paste dialog can override it.
	PasteLayout string `name:"paste-layout" description:"Keyboard layout set on the host, used to type pasted text" default:"us"`
	// RemoteWakeup declares remote wakeup and lets key presses, clicks
	// and pastes wake a host that suspended the USB bus.
	RemoteWakeup bool `name:"remote-wakeup" description:"Declare USB remote wakeup and wake a suspended host on input" default:"true"`
}

// MSD holds mass storage settings.
type MSD struct {
	Enabled bool   `name:"enabled" description:"Offer virtual media" default:"true"`
	Dir     string `name:"dir" description:"Image directory; empty means <data-dir>/msd"`
}

// ATX modes.
const (
	ATXEnabled  = "enabled"
	ATXDryRun   = "dry-run"
	ATXDisabled = "disabled"
)

// Screen reboot modes.
const (
	RebootEnabled  = "enabled"
	RebootDryRun   = "dry-run"
	RebootDisabled = "disabled"
)

// ATX holds power and reset button settings.
type ATX struct {
	Mode       string        `name:"mode" description:"enabled, dry-run (read the LEDs, log button presses, never drive the lines) or disabled" default:"enabled"`
	PowerLine  string        `name:"power-line" description:"GPIO line of the power button" default:"atx-power-button"`
	ResetLine  string        `name:"reset-line" description:"GPIO line of the reset button" default:"atx-reset-button"`
	PowerLED   string        `name:"power-led-line" description:"GPIO line of the power LED" default:"atx-power-led"`
	HDDLED     string        `name:"hdd-led-line" description:"GPIO line of the disk LED" default:"atx-hdd-led"`
	PowerShort time.Duration `name:"power-short" description:"Short power press" default:"500ms"`
	PowerLong  time.Duration `name:"power-long" description:"Long power press" default:"5s"`
	ResetPress time.Duration `name:"reset" description:"Reset press" default:"500ms"`
}

// Screen holds front panel settings.
type Screen struct {
	Enabled   bool          `name:"enabled" description:"Use the front screen" default:"true"`
	FB        string        `name:"fb" description:"Framebuffer device" default:"/dev/fb0"`
	Backlight string        `name:"backlight" description:"Backlight sysfs directory" default:"/sys/class/backlight/backlight"`
	Input     string        `name:"input" description:"Button input device; empty means the one that sends KEY_DISPLAYTOGGLE"`
	Rotation  int           `name:"rotation" description:"Clockwise rotation of the image: 0, 90, 180 or 270" default:"270"`
	Interval  time.Duration `name:"interval" description:"Refresh interval" default:"3s"`
	Title     string        `name:"title" description:"Title line" default:"BliKVM v4"`
	// Timeout turns the screen off this long after the last button press;
	// 0 never does.
	Timeout time.Duration `name:"timeout" description:"Turn the screen off this long after the last button press; 0 never does"`
	// Brightness is the backlight level when on, in percent.
	Brightness int `name:"brightness" description:"Backlight level when on, 5 to 100 percent" default:"100"`
	// StartOn is whether the screen is on when blikvmd starts.
	StartOn bool `name:"start-on" description:"Whether the screen is on when blikvmd starts" default:"true"`
	// Reboot is "enabled", "dry-run" or "disabled" for the hold-to-reboot
	// gesture on the info button.
	Reboot        string   `name:"reboot" description:"Hold-to-reboot on the info button: enabled, dry-run or disabled" default:"enabled"`
	RebootCommand []string `name:"reboot-command" description:"Command that reboots the box" default:"/sbin/reboot"`
	// RebootRequest is the FIFO of a root reboot helper. When it exists,
	// blikvmd writes "reboot" to it instead of running RebootCommand.
	RebootRequest string `name:"reboot-request" description:"FIFO of the root reboot helper, used instead of reboot-command when it exists" default:"/run/blikvm/reboot"`
}

// DefaultPresets returns the built-in H.264 presets in kbit/s. 0 means
// max-bitrate.
func DefaultPresets() map[string]int {
	return map[string]int{"default": 0, "low": 8000, "high": 20000}
}

// Default returns the built-in defaults.
func Default() Config {
	c, err := configulator.New(ConfigSchema()).Default()
	if err != nil {
		panic(fmt.Sprintf("config: the default tags do not load: %v", err))
	}
	c.derive()
	return c
}

// derive fills the values that follow from others: the image directory
// and the presets added to the built-in ones.
func (c *Config) derive() {
	if c.MSD.Dir == "" {
		c.MSD.Dir = filepath.Join(c.DataDir, "msd")
	}
	p := DefaultPresets()
	maps.Copy(p, c.Video.H264.Presets)
	c.Video.H264.Presets = p
}

// Validate checks c as it is after derive.
func (c Config) Validate() error {
	c.derive()
	return c.check()
}

func (c *Config) check() error {
	switch c.LogLevel {
	case LogLevelDebug, LogLevelInfo, LogLevelWarn, LogLevelError:
	default:
		return fmt.Errorf("log-level must be %q, %q, %q or %q", LogLevelDebug, LogLevelInfo, LogLevelWarn, LogLevelError)
	}
	if _, ok := hid.LayoutByID(c.HID.PasteLayout); !ok {
		return fmt.Errorf("hid.paste-layout %q is not a known layout", c.HID.PasteLayout)
	}
	switch c.ATX.Mode {
	case ATXEnabled, ATXDryRun, ATXDisabled:
	default:
		return fmt.Errorf("atx.mode must be %q, %q or %q", ATXEnabled, ATXDryRun, ATXDisabled)
	}
	if err := c.Screen.check(); err != nil {
		return err
	}
	if c.Video.Width <= 0 || c.Video.Height <= 0 {
		return errors.New("video width and height must be positive")
	}
	if c.Video.FPS < 0 || c.Video.CaptureFPS < 0 {
		return errors.New("video.fps and video.capture-fps must not be negative")
	}
	if c.Video.Buffers < 2 || c.Video.Buffers > 32 {
		return errors.New("video.buffers must be between 2 and 32")
	}
	if c.Video.DropSameFrames < 0 {
		return errors.New("video.drop-same-frames must not be negative")
	}
	if err := c.Video.H264.check(); err != nil {
		return err
	}
	if c.Video.WebRTC.UDPPort < 0 || c.Video.WebRTC.UDPPort > 65535 {
		return errors.New("video.webrtc.udp-port must be 0 to 65535")
	}
	if err := c.Audio.check(); err != nil {
		return err
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		return errors.New("tls.cert and tls.key must be set together")
	}
	if c.Auth.LoginAttempts < 1 {
		return errors.New("auth.login-attempts must be at least 1")
	}
	if c.Auth.LoginWindow <= 0 {
		return errors.New("auth.login-window must be positive")
	}
	for _, d := range []time.Duration{c.ATX.PowerShort, c.ATX.PowerLong, c.ATX.ResetPress} {
		if d < 50*time.Millisecond || d > 15*time.Second {
			return errors.New("atx press durations must be between 50ms and 15s")
		}
	}
	if c.DataDir == "" {
		return errors.New("data-dir must be set")
	}
	if c.Server.HTTPRedirect != "" && port(c.Server.HTTPRedirect) == port(c.Server.Listen) {
		return errors.New("server.listen and server.http-redirect must use different ports")
	}
	return nil
}

func (sc *Screen) check() error {
	switch sc.Rotation {
	case 0, 90, 180, 270:
	default:
		return errors.New("screen.rotation must be 0, 90, 180 or 270")
	}
	switch sc.Reboot {
	case RebootEnabled, RebootDryRun, RebootDisabled:
	default:
		return fmt.Errorf("screen.reboot must be %q, %q or %q", RebootEnabled, RebootDryRun, RebootDisabled)
	}
	if sc.Reboot == RebootEnabled && len(sc.RebootCommand) == 0 && sc.RebootRequest == "" {
		return errors.New("screen.reboot-command or screen.reboot-request must be set when screen.reboot is enabled")
	}
	if sc.Brightness < 5 || sc.Brightness > 100 {
		return errors.New("screen.brightness must be between 5 and 100")
	}
	if sc.Timeout < 0 {
		return errors.New("screen.timeout must not be negative")
	}
	if sc.Interval < 500*time.Millisecond {
		return errors.New("screen.interval must be at least 500ms")
	}
	return nil
}

func port(addr string) string {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return p
}

func validPreset(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

func (h *H264) check() error {
	switch h.Engine {
	case EngineVE, EngineSoft:
	default:
		return fmt.Errorf("video.h264.engine must be %q or %q", EngineVE, EngineSoft)
	}
	switch h.Profile {
	case ProfileMain, ProfileBaseline:
	default:
		return fmt.Errorf("video.h264.profile must be %q or %q", ProfileMain, ProfileBaseline)
	}
	if h.MinBitrate < 100 || h.MaxBitrate > 100000 || h.MinBitrate > h.MaxBitrate {
		return errors.New("video.h264 needs 100 <= min-bitrate <= max-bitrate <= 100000 (kbit/s)")
	}
	if len(h.Presets) == 0 {
		return errors.New("video.h264.presets must not be empty")
	}
	for name, kbps := range h.Presets {
		if !validPreset(name) {
			return fmt.Errorf("video.h264.presets: bad name %q (use a-z, 0-9, - and _)", name)
		}
		if kbps != 0 && (kbps < h.MinBitrate || kbps > h.MaxBitrate) {
			return fmt.Errorf("video.h264.presets.%s must be 0 or between min-bitrate and max-bitrate", name)
		}
	}
	if _, ok := h.Presets[h.Preset]; !ok {
		return fmt.Errorf("video.h264.preset %q is not in video.h264.presets", h.Preset)
	}
	if h.StartRate < h.MinBitrate || h.StartRate > h.MaxBitrate {
		return errors.New("video.h264.start-bitrate must be between min-bitrate and max-bitrate")
	}
	if h.FrameTransfer < 0 || h.FrameTransfer > time.Second {
		return errors.New("video.h264.frame-transfer must be between 0 and 1s")
	}
	if h.QPMin < 0 || h.QPMax < 1 || h.QPMax > 51 || h.QPMin > h.QPMax {
		return errors.New("video.h264 needs 0 <= qp-min <= qp-max <= 51 and qp-max >= 1")
	}
	if h.Buffer < 100*time.Millisecond || h.Buffer > 5*time.Second {
		return errors.New("video.h264.buffer must be between 100ms and 5s")
	}
	if h.IDRInterval != 0 && h.IDRInterval < time.Second {
		return errors.New("video.h264.idr-interval must be 0 or at least 1s")
	}
	if h.MaxViewers < 0 {
		return errors.New("video.h264.max-viewers must not be negative")
	}
	return nil
}

// PresetRate returns a preset's ceiling in kbit/s: its value, or
// max-bitrate for 0.
func (h *H264) PresetRate(name string) int {
	if v := h.Presets[name]; v > 0 {
		return v
	}
	return h.MaxBitrate
}

// ApplyDevice puts the device settings from the web UI over c. Unset
// fields keep their values.
func (c *Config) ApplyDevice(d sysconf.Device) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if d.ScreenTimeout != nil {
		c.Screen.Timeout = time.Duration(*d.ScreenTimeout) * time.Second
	}
	if d.ScreenBrightness != nil {
		c.Screen.Brightness = *d.ScreenBrightness
	}
	if d.ScreenOn != nil {
		c.Screen.StartOn = *d.ScreenOn
	}
	if d.RelativeMouse != nil {
		c.HID.RelativeMouse = *d.RelativeMouse
	}
	if d.VendorID != nil {
		c.HID.VendorID = *d.VendorID
	}
	if d.ProductID != nil {
		c.HID.ProductID = *d.ProductID
	}
	if d.ATX != nil {
		c.ATX.Mode = *d.ATX
	}
	if d.PasteLayout != nil {
		c.HID.PasteLayout = *d.PasteLayout
	}
	if d.RemoteWakeup != nil {
		c.HID.RemoteWakeup = *d.RemoteWakeup
	}
	if d.AudioEnabled != nil {
		c.Audio.Enabled = *d.AudioEnabled
	}
	if d.AudioBitrate != nil {
		c.Audio.Bitrate = *d.AudioBitrate
		c.Audio.LowBitrate = min(c.Audio.LowBitrate, c.Audio.Bitrate)
	}
	return c.check()
}

// ApplyAdvanced puts the advanced settings from the web UI over c. Unset
// fields keep their values. A port replaces the port of a listen address
// and keeps its host.
func (c *Config) ApplyAdvanced(a sysconf.Advanced) error {
	if err := a.Validate(); err != nil {
		return err
	}
	if a.AudioComplexity != nil {
		c.Audio.Complexity = *a.AudioComplexity
	}
	if a.FrameTransfer != nil {
		c.Video.H264.FrameTransfer = time.Duration(*a.FrameTransfer) * time.Millisecond
	}
	if a.CaptureFPS != nil {
		c.Video.CaptureFPS = *a.CaptureFPS
	}
	if a.HTTPSPort != nil {
		c.Server.Listen = withPort(c.Server.Listen, *a.HTTPSPort)
	}
	if a.HTTPPort != nil {
		if *a.HTTPPort == 0 {
			c.Server.HTTPRedirect = ""
		} else {
			c.Server.HTTPRedirect = withPort(c.Server.HTTPRedirect, *a.HTTPPort)
		}
	}
	if a.WebRTCPort != nil {
		c.Video.WebRTC.UDPPort = *a.WebRTCPort
	}
	return c.check()
}

func withPort(addr string, port int) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = ""
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// ApplySettings puts the device and advanced settings over c. On an error
// c is unchanged.
func (c *Config) ApplySettings(s sysconf.Settings) error {
	n := *c
	n.Video.H264.Presets = maps.Clone(c.Video.H264.Presets)
	if err := n.ApplyDevice(s.Device); err != nil {
		return fmt.Errorf("device settings: %w", err)
	}
	if err := n.ApplyAdvanced(s.Advanced); err != nil {
		return fmt.Errorf("advanced settings: %w", err)
	}
	*c = n
	return nil
}

// Load loads the configuration with l, then applies the settings from
// settingsPath if that file exists. Broken settings are passed to warn
// and ignored, so the daemon still starts.
func Load(l *configulator.Configulator[Config], settingsPath string, warn func(error)) (Config, error) {
	p, err := l.LoadWithoutValidation()
	if err != nil {
		return Config{}, err
	}
	c := *p
	c.derive()
	if err := c.check(); err != nil {
		return Config{}, err
	}
	if settingsPath == "" {
		return c, nil
	}
	s, err := sysconf.Load(settingsPath)
	if err == nil {
		err = c.ApplySettings(s)
	}
	if err != nil && warn != nil {
		warn(err)
	}
	return c, nil
}

func (a *Audio) check() error {
	if !slices.Contains([]time.Duration{2500 * time.Microsecond, 5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond}, a.Frame) {
		return errors.New("audio.frame must be 2.5ms, 5ms, 10ms or 20ms")
	}
	if a.Bitrate < 6 || a.Bitrate > 510 || a.LowBitrate < 6 || a.LowBitrate > a.Bitrate {
		return errors.New("audio.bitrate and audio.low-bitrate must be 6 to 510 kbit/s, low-bitrate not above bitrate")
	}
	if a.Complexity < 0 || a.Complexity > 10 {
		return errors.New("audio.complexity must be 0 to 10")
	}
	if a.Device == "" {
		return errors.New("audio.device must be \"auto\" or a PCM capture node")
	}
	return nil
}
