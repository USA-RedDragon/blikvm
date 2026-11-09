// Package config loads the blikvmd configuration file.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/hid"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

// SettingsFile is the system settings file that the web UI changes
// through the root helper. Its device settings override this file.
const SettingsFile = "/data/system/settings.json"

// DefaultPath is the configuration file used when none is given.
const DefaultPath = "/etc/blikvmd/config.toml"

// Duration is a time.Duration that decodes from a TOML string such as "500ms".
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// Config is the full daemon configuration.
type Config struct {
	DataDir string `toml:"data_dir"`
	Server  Server `toml:"server"`
	TLS     TLS    `toml:"tls"`
	Auth    Auth   `toml:"auth"`
	Video   Video  `toml:"video"`
	HID     HID    `toml:"hid"`
	MSD     MSD    `toml:"msd"`
	ATX     ATX    `toml:"atx"`
	Screen  Screen `toml:"screen"`
	Audio   Audio  `toml:"audio"`
}

// Audio holds the HDMI audio settings. Bit rates are in kbit/s.
type Audio struct {
	Enabled bool `toml:"enabled"`
	// Device is a PCM capture node such as /dev/snd/pcmC1D0c, or "auto"
	// for the sound card with USB ID USBID, preferably on the same USB
	// device as the video capture.
	Device     string   `toml:"device"`
	USBID      string   `toml:"usb_id"`
	Bitrate    int      `toml:"bitrate"`
	LowBitrate int      `toml:"low_bitrate"`
	Frame      Duration `toml:"frame"`
	Complexity int      `toml:"complexity"`
	IdleStop   Duration `toml:"idle_stop"`
}

// Server holds the HTTPS listener settings.
type Server struct {
	Listen string `toml:"listen"`
	// HTTPRedirect is a plain HTTP address that only redirects to HTTPS.
	// Empty turns it off.
	HTTPRedirect string `toml:"http_redirect"`
}

// TLS names an operator-provided certificate. Empty means self-signed.
type TLS struct {
	Cert string `toml:"cert"`
	Key  string `toml:"key"`
}

// Auth holds login and session settings.
type Auth struct {
	SessionIdle   Duration `toml:"session_idle"`
	SessionMax    Duration `toml:"session_max"`
	LoginAttempts int      `toml:"login_attempts"`
	LoginWindow   Duration `toml:"login_window"`
	LoginLockout  Duration `toml:"login_lockout"`
}

// Video holds capture settings.
type Video struct {
	Enabled bool   `toml:"enabled"`
	Device  string `toml:"device"`
	Width   int    `toml:"width"`
	Height  int    `toml:"height"`
	// FPS is the most frames a second sent to viewers; 0 sends as many
	// as each viewer's connection carries.
	FPS int `toml:"fps"`
	// CaptureFPS is the rate asked of the device; 0 means the highest it
	// offers at the size. A frame crosses USB in about one capture period,
	// so a faster capture means fresher frames even at a lower FPS.
	CaptureFPS     int      `toml:"capture_fps"`
	Buffers        int      `toml:"buffers"`
	DropSameFrames int      `toml:"drop_same_frames"`
	IdleStop       Duration `toml:"idle_stop"`
	H264           H264     `toml:"h264"`
	WebRTC         WebRTC   `toml:"webrtc"`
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
	Enabled   bool           `toml:"enabled"`
	Engine    string         `toml:"engine"`
	Device    string         `toml:"device"`
	Profile   string         `toml:"profile"`
	Preset    string         `toml:"preset"`
	Presets   map[string]int `toml:"presets"`
	StartRate int            `toml:"start_bitrate"`
	// FrameTransfer is the latency guard: the bit rate stays low enough
	// that one frame takes at most this long on the measured link. 0
	// turns the guard off.
	FrameTransfer Duration `toml:"frame_transfer"`
	MinBitrate    int      `toml:"min_bitrate"`
	MaxBitrate    int      `toml:"max_bitrate"`
	Buffer        Duration `toml:"buffer"`
	QPMin         int      `toml:"qp_min"`
	QPMax         int      `toml:"qp_max"`
	IDRInterval   Duration `toml:"idr_interval"`
	MaxViewers    int      `toml:"max_viewers"`
}

// WebRTC holds the WebRTC transport settings.
type WebRTC struct {
	Enabled bool `toml:"enabled"`
	UDPPort int  `toml:"udp_port"`
}

// HID holds USB gadget settings.
type HID struct {
	Enabled       bool     `toml:"enabled"`
	UDC           string   `toml:"udc"`
	Gadget        string   `toml:"gadget"`
	VendorID      uint16   `toml:"vendor_id"`
	ProductID     uint16   `toml:"product_id"`
	Manufacturer  string   `toml:"manufacturer"`
	Product       string   `toml:"product"`
	Serial        string   `toml:"serial"`
	RelativeMouse bool     `toml:"relative_mouse"`
	Takeover      bool     `toml:"takeover"`
	PasteDelay    Duration `toml:"paste_delay"`
	// PasteLayout is the keyboard layout set on the host, used to turn
	// pasted text into keystrokes. The paste dialog can override it.
	PasteLayout string `toml:"paste_layout"`
	// RemoteWakeup declares remote wakeup and lets key presses, clicks
	// and pastes wake a host that suspended the USB bus.
	RemoteWakeup bool `toml:"remote_wakeup"`
}

// MSD holds mass storage settings.
type MSD struct {
	Enabled bool   `toml:"enabled"`
	Dir     string `toml:"dir"`
}

// ATX modes.
const (
	ATXEnabled  = "enabled"
	ATXDryRun   = "dry-run"
	ATXDisabled = "disabled"
)

// ATX holds power and reset button settings.
type ATX struct {
	Mode       string   `toml:"mode"`
	PowerLine  string   `toml:"power_line"`
	ResetLine  string   `toml:"reset_line"`
	PowerLED   string   `toml:"power_led_line"`
	HDDLED     string   `toml:"hdd_led_line"`
	PowerShort Duration `toml:"power_short"`
	PowerLong  Duration `toml:"power_long"`
	ResetPress Duration `toml:"reset"`
}

// Screen holds front panel settings.
type Screen struct {
	Enabled   bool     `toml:"enabled"`
	FB        string   `toml:"fb"`
	Backlight string   `toml:"backlight"`
	Input     string   `toml:"input"`
	Rotation  int      `toml:"rotation"`
	Interval  Duration `toml:"interval"`
	Title     string   `toml:"title"`
	// Timeout turns the screen off this long after the last button press;
	// 0 never does.
	Timeout Duration `toml:"timeout"`
	// Brightness is the backlight level when on, in percent.
	Brightness int `toml:"brightness"`
	// StartOn is whether the screen is on when blikvmd starts.
	StartOn bool `toml:"start_on"`
	// Reboot is "enabled", "dry-run" or "disabled" for the hold-to-reboot
	// gesture on the info button.
	Reboot        string   `toml:"reboot"`
	RebootCommand []string `toml:"reboot_command"`
	// RebootRequest is the FIFO of a root reboot helper. When it exists,
	// blikvmd writes "reboot" to it instead of running RebootCommand.
	RebootRequest string `toml:"reboot_request"`
}

// Default returns the built-in defaults.
func Default() Config {
	return Config{
		DataDir: "/var/lib/blikvmd",
		Server:  Server{Listen: ":443", HTTPRedirect: ":80"},
		Auth: Auth{
			SessionIdle:   Duration{12 * time.Hour},
			SessionMax:    Duration{7 * 24 * time.Hour},
			LoginAttempts: 5,
			LoginWindow:   Duration{5 * time.Minute},
			LoginLockout:  Duration{time.Minute},
		},
		Video: Video{
			Enabled:        true,
			Width:          1920,
			Height:         1080,
			FPS:            30,
			Buffers:        4,
			DropSameFrames: 30,
			IdleStop:       Duration{3 * time.Second},
			H264: H264{
				Enabled:       true,
				Engine:        EngineVE,
				Profile:       ProfileMain,
				Preset:        "default",
				Presets:       map[string]int{"default": 0, "low": 8000, "high": 20000},
				FrameTransfer: Duration{8 * time.Millisecond},
				StartRate:     20000,
				MinBitrate:    500,
				MaxBitrate:    50000,
				Buffer:        Duration{500 * time.Millisecond},
				QPMin:         0,
				QPMax:         51,
				MaxViewers:    4,
			},
			WebRTC: WebRTC{Enabled: true},
		},
		HID: HID{
			Enabled:      true,
			Gadget:       "blikvmd",
			VendorID:     0x1d6b,
			ProductID:    0x0104,
			Manufacturer: "blikvmd",
			Product:      "BliKVM Composite Device",
			Takeover:     true,
			PasteDelay:   Duration{20 * time.Millisecond},
			PasteLayout:  hid.DefaultLayout,
			RemoteWakeup: true,
		},
		MSD: MSD{Enabled: true},
		Audio: Audio{
			Enabled:    true,
			Device:     "auto",
			USBID:      "345f:2131",
			Bitrate:    128,
			LowBitrate: 48,
			Frame:      Duration{10 * time.Millisecond},
			Complexity: 10,
			IdleStop:   Duration{2 * time.Second},
		},
		ATX: ATX{
			Mode:       ATXEnabled,
			PowerLine:  "atx-power-button",
			ResetLine:  "atx-reset-button",
			PowerLED:   "atx-power-led",
			HDDLED:     "atx-hdd-led",
			PowerShort: Duration{500 * time.Millisecond},
			PowerLong:  Duration{5 * time.Second},
			ResetPress: Duration{500 * time.Millisecond},
		},
		Screen: Screen{
			Enabled:       true,
			FB:            "/dev/fb0",
			Backlight:     "/sys/class/backlight/backlight",
			Rotation:      270,
			Interval:      Duration{3 * time.Second},
			Title:         "BliKVM v4",
			Brightness:    100,
			StartOn:       true,
			Reboot:        "enabled",
			RebootCommand: []string{"/sbin/reboot"},
			RebootRequest: "/run/blikvm/reboot",
		},
	}
}

// Load reads path on top of the defaults. A missing file at the default
// path yields the defaults; a missing file elsewhere is an error.
func Load(path string) (Config, error) {
	c := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && path == DefaultPath {
			return c, c.finish()
		}
		return c, err
	}
	if err := Parse(&c, string(b)); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse decodes TOML text into c, which should hold defaults, and validates it.
func Parse(c *Config, text string) error {
	md, err := toml.Decode(text, c)
	if err != nil {
		return err
	}
	if und := md.Undecoded(); len(und) > 0 {
		return fmt.Errorf("unknown key %q", und[0].String())
	}
	return c.finish()
}

func (c *Config) finish() error {
	if c.MSD.Dir == "" {
		c.MSD.Dir = filepath.Join(c.DataDir, "msd")
	}
	if _, ok := hid.LayoutByID(c.HID.PasteLayout); !ok {
		return fmt.Errorf("hid.paste_layout %q is not a known layout", c.HID.PasteLayout)
	}
	switch c.ATX.Mode {
	case ATXEnabled, ATXDryRun, ATXDisabled:
	default:
		return fmt.Errorf("atx.mode must be %q, %q or %q", ATXEnabled, ATXDryRun, ATXDisabled)
	}
	switch c.Screen.Rotation {
	case 0, 90, 180, 270:
	default:
		return errors.New("screen.rotation must be 0, 90, 180 or 270")
	}
	switch c.Screen.Reboot {
	case "enabled", "dry-run", "disabled":
	default:
		return errors.New("screen.reboot must be \"enabled\", \"dry-run\" or \"disabled\"")
	}
	if c.Screen.Reboot == "enabled" && len(c.Screen.RebootCommand) == 0 && c.Screen.RebootRequest == "" {
		return errors.New("screen.reboot_command or screen.reboot_request must be set when screen.reboot is enabled")
	}
	if c.Video.Width <= 0 || c.Video.Height <= 0 {
		return errors.New("video width and height must be positive")
	}
	if c.Video.FPS < 0 || c.Video.CaptureFPS < 0 {
		return errors.New("video.fps and video.capture_fps must not be negative")
	}
	if c.Video.Buffers < 2 || c.Video.Buffers > 32 {
		return errors.New("video.buffers must be between 2 and 32")
	}
	if c.Video.DropSameFrames < 0 {
		return errors.New("video.drop_same_frames must not be negative")
	}
	if err := c.Video.H264.check(); err != nil {
		return err
	}
	if c.Video.WebRTC.UDPPort < 0 || c.Video.WebRTC.UDPPort > 65535 {
		return errors.New("video.webrtc.udp_port must be 0 to 65535")
	}
	if err := c.Audio.check(); err != nil {
		return err
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		return errors.New("tls.cert and tls.key must be set together")
	}
	if c.Auth.LoginAttempts < 1 {
		return errors.New("auth.login_attempts must be at least 1")
	}
	for _, d := range []Duration{c.ATX.PowerShort, c.ATX.PowerLong, c.ATX.ResetPress} {
		if d.Duration < 50*time.Millisecond || d.Duration > 15*time.Second {
			return errors.New("atx press durations must be between 50ms and 15s")
		}
	}
	if c.Screen.Brightness < 5 || c.Screen.Brightness > 100 {
		return errors.New("screen.brightness must be between 5 and 100")
	}
	if c.Screen.Timeout.Duration < 0 {
		return errors.New("screen.timeout must not be negative")
	}
	if c.Screen.Interval.Duration < 500*time.Millisecond {
		return errors.New("screen.interval must be at least 500ms")
	}
	if c.DataDir == "" {
		return errors.New("data_dir must be set")
	}
	return nil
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
		return errors.New("video.h264 needs 100 <= min_bitrate <= max_bitrate <= 100000 (kbit/s)")
	}
	if len(h.Presets) == 0 {
		return errors.New("video.h264.presets must not be empty")
	}
	for name, kbps := range h.Presets {
		if !validPreset(name) {
			return fmt.Errorf("video.h264.presets: bad name %q (use a-z, 0-9, - and _)", name)
		}
		if kbps != 0 && (kbps < h.MinBitrate || kbps > h.MaxBitrate) {
			return fmt.Errorf("video.h264.presets.%s must be 0 or between min_bitrate and max_bitrate", name)
		}
	}
	if _, ok := h.Presets[h.Preset]; !ok {
		return fmt.Errorf("video.h264.preset %q is not in video.h264.presets", h.Preset)
	}
	if h.StartRate < h.MinBitrate || h.StartRate > h.MaxBitrate {
		return errors.New("video.h264.start_bitrate must be between min_bitrate and max_bitrate")
	}
	if h.FrameTransfer.Duration < 0 || h.FrameTransfer.Duration > time.Second {
		return errors.New("video.h264.frame_transfer must be between 0 and 1s")
	}
	if h.QPMin < 0 || h.QPMax < 1 || h.QPMax > 51 || h.QPMin > h.QPMax {
		return errors.New("video.h264 needs 0 <= qp_min <= qp_max <= 51 and qp_max >= 1")
	}
	if h.Buffer.Duration < 100*time.Millisecond || h.Buffer.Duration > 5*time.Second {
		return errors.New("video.h264.buffer must be between 100ms and 5s")
	}
	if h.IDRInterval.Duration != 0 && h.IDRInterval.Duration < time.Second {
		return errors.New("video.h264.idr_interval must be 0 or at least 1s")
	}
	if h.MaxViewers < 0 {
		return errors.New("video.h264.max_viewers must not be negative")
	}
	return nil
}

// PresetRate returns a preset's ceiling in kbit/s: its value, or
// max_bitrate for 0.
func (h *H264) PresetRate(name string) int {
	if v := h.Presets[name]; v > 0 {
		return v
	}
	return h.MaxBitrate
}

// ApplyDevice puts the device settings from the web UI over c. Unset
// fields keep the configuration file's values.
func (c *Config) ApplyDevice(d sysconf.Device) error {
	if err := d.Validate(); err != nil {
		return err
	}
	if d.ScreenTimeout != nil {
		c.Screen.Timeout = Duration{time.Duration(*d.ScreenTimeout) * time.Second}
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
	return c.finish()
}

// LoadWithSettings loads the configuration file, then applies the device
// settings from settingsPath if that file exists. A broken settings file
// is passed to warn and ignored, so the daemon still starts.
func LoadWithSettings(path, settingsPath string, warn func(error)) (Config, error) {
	c, err := Load(path)
	if err != nil || settingsPath == "" {
		return c, err
	}
	if _, err := os.Stat(settingsPath); err != nil {
		return c, nil
	}
	s, err := sysconf.Load(settingsPath)
	if err == nil {
		saved := c
		if err = c.ApplyDevice(s.Device); err != nil {
			c = saved
		}
	}
	if err != nil && warn != nil {
		warn(err)
	}
	return c, nil
}

func (a *Audio) check() error {
	switch a.Frame.Duration {
	case 2500 * time.Microsecond, 5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond:
	default:
		return errors.New("audio.frame must be 2.5ms, 5ms, 10ms or 20ms")
	}
	if a.Bitrate < 6 || a.Bitrate > 510 || a.LowBitrate < 6 || a.LowBitrate > a.Bitrate {
		return errors.New("audio.bitrate and audio.low_bitrate must be 6 to 510 kbit/s, low_bitrate not above bitrate")
	}
	if a.Complexity < 0 || a.Complexity > 10 {
		return errors.New("audio.complexity must be 0 to 10")
	}
	if a.Device == "" {
		return errors.New("audio.device must be \"auto\" or a PCM capture node")
	}
	return nil
}
