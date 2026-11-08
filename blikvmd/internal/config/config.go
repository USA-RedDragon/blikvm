// Package config loads the blikvmd configuration file.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/BurntSushi/toml"
)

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
		},
		MSD: MSD{Enabled: true},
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
	if c.Screen.Interval.Duration < 500*time.Millisecond {
		return errors.New("screen.interval must be at least 500ms")
	}
	if c.DataDir == "" {
		return errors.New("data_dir must be set")
	}
	return nil
}
