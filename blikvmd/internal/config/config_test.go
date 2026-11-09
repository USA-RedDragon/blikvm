package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
	"github.com/USA-RedDragon/configulator/v2"
)

// loader returns a loader that reads only the YAML text, with no
// environment variables.
func loader(t *testing.T, text string) *configulator.Configulator[Config] {
	t.Helper()
	p := filepath.Join(t.TempDir(), "override.yaml")
	write(t, p, text)
	return configulator.New(ConfigSchema()).WithFile(&configulator.FileOptions{Explicit: p, Decoders: decoders})
}

var decoders = configulator.Decoders{".yaml": sysconf.DecodeYAML} //nolint:gochecknoglobals // test fixture

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func parse(t *testing.T, text string) (Config, error) {
	t.Helper()
	return Load(loader(t, text), "", nil)
}

func TestDefaultsValid(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.MSD.Dir != "/var/lib/blikvmd/msd" || c.ATX.Mode != ATXEnabled || c.Screen.Rotation != 270 || c.HID.VendorID != 0x1d6b ||
		c.HID.ProductID != 0x0104 || c.Video.H264.FrameTransfer != 8*time.Millisecond || !reflect.DeepEqual(c.Screen.RebootCommand, []string{"/sbin/reboot"}) ||
		c.LogLevel != LogLevelInfo {
		t.Fatalf("%+v", c)
	}
	if got, err := parse(t, ""); err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("an empty override changed the defaults: %v\n%+v\n%+v", err, got, c)
	}
}

func TestParse(t *testing.T) {
	c, err := parse(t, `
data-dir: /data
server:
  listen: 0.0.0.0:8443
video:
  width: 1280
  height: 720
  fps: 60
  drop-same-frames: 0
hid:
  relative-mouse: true
  product-id: 0x0105
atx:
  mode: dry-run
  power-long: 6s
screen:
  rotation: 90
  interval: 5s
`)
	if err != nil {
		t.Fatal(err)
	}
	if c.DataDir != "/data" || c.MSD.Dir != "/data/msd" || c.Server.Listen != "0.0.0.0:8443" {
		t.Fatalf("%+v", c)
	}
	if c.Video.Width != 1280 || c.Video.FPS != 60 || c.Video.DropSameFrames != 0 || c.Video.Buffers != 4 {
		t.Fatalf("%+v", c.Video)
	}
	if !c.HID.RelativeMouse || c.HID.ProductID != 0x0105 || c.HID.VendorID != 0x1d6b {
		t.Fatalf("%+v", c.HID)
	}
	if c.ATX.Mode != ATXDryRun || c.ATX.PowerLong != 6*time.Second || c.ATX.PowerShort != 500*time.Millisecond {
		t.Fatalf("%+v", c.ATX)
	}
	if c.Screen.Rotation != 90 || c.Screen.Interval != 5*time.Second {
		t.Fatalf("%+v", c.Screen)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"unknown key":    "video:\n  widht: 1",
		"unknown top":    "vidoe:\n  width: 1",
		"bad mode":       "atx:\n  mode: \"yes\"",
		"bad rotation":   "screen:\n  rotation: 45",
		"bad duration":   "atx:\n  reset: soon",
		"half tls":       "tls:\n  cert: /c.pem",
		"bad syntax":     "video: [\n",
		"negative fps":   "video:\n  fps: -1",
		"few buffers":    "video:\n  buffers: 1",
		"fast screen":    "screen:\n  interval: 10ms",
		"zero attempts":  "auth:\n  login-attempts: 0",
		"bad reboot":     "screen:\n  reboot: maybe",
		"no command":     "screen:\n  reboot-command: []\n  reboot-request: \"\"",
		"zero press":     "atx:\n  reset: 0s",
		"endless press":  "atx:\n  power-long: 1m",
		"bad engine":     "video:\n  h264:\n    engine: gpu",
		"bad profile":    "video:\n  h264:\n    profile: high",
		"no preset":      "video:\n  h264:\n    preset: ultra",
		"preset range":   "video:\n  h264:\n    presets:\n      huge: 900000",
		"preset name":    "video:\n  h264:\n    presets:\n      Bad Name: 1000",
		"qp range":       "video:\n  h264:\n    qp-min: 40\n    qp-max: 30",
		"short idr":      "video:\n  h264:\n    idr-interval: 100ms",
		"tiny buffer":    "video:\n  h264:\n    buffer: 1ms",
		"zero qp-max":    "video:\n  h264:\n    qp-max: 0",
		"start too high": "video:\n  h264:\n    start-bitrate: 90000",
		"long transfer":  "video:\n  h264:\n    frame-transfer: 5s",
		"bad udp port":   "video:\n  webrtc:\n    udp-port: 70000",
		"bad layout":     "hid:\n  paste-layout: qwertz",
		"bad log level":  "log-level: loud",
		"same ports":     "server:\n  listen: :8080\n  http-redirect: :8080",
		"old toml key":   "data_dir: /data",
	}
	for name, text := range cases {
		if _, err := parse(t, text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestUnknownKeyNamed(t *testing.T) {
	_, err := parse(t, "video:\n  h264:\n    frame-transfr: 9ms\n")
	if err == nil || !strings.Contains(err.Error(), "frame-transfr") {
		t.Fatalf("error does not name the key: %v", err)
	}
}

func TestOverrideFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "o.yaml")
	l := configulator.New(ConfigSchema()).WithFile(&configulator.FileOptions{Explicit: p, Decoders: decoders})
	if _, err := Load(l, "", nil); err == nil {
		t.Fatal("a missing explicit file was accepted")
	}
	l = configulator.New(ConfigSchema()).WithFile(&configulator.FileOptions{Search: []string{p}, Decoders: decoders})
	if c, err := Load(l, "", nil); err != nil || c.Video.FPS != 30 {
		t.Fatal("a missing search file did not give the defaults", err)
	}
}

func TestEnvironment(t *testing.T) {
	env := map[string]string{"BLIKVMD_VIDEO_FPS": "20", "BLIKVMD_VIDEO_H264_FRAME_TRANSFER": "12ms"}
	l := loader(t, "video:\n  fps: 25\n").WithEnvironmentVariables(&configulator.EnvironmentVariableOptions{Prefix: EnvPrefix, Separator: "_"}).
		WithEnviron(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	c, err := Load(l, "", nil)
	if err != nil || c.Video.FPS != 20 || c.Video.H264.FrameTransfer != 12*time.Millisecond {
		t.Fatal(c.Video, err)
	}
}

func TestH264Presets(t *testing.T) {
	c, err := parse(t, "video:\n  h264:\n    preset: low\n    presets:\n      low: 2000\n      high: 15000\n")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"default": 0, "high": 15000, "low": 2000}
	if !reflect.DeepEqual(c.Video.H264.Presets, want) {
		t.Fatalf("presets %v", c.Video.H264.Presets)
	}
	if d := Default(); d.Video.H264.Presets["high"] != 20000 {
		t.Fatal("defaults share the presets map")
	}
	if c.Video.H264.PresetRate("default") != 50000 || c.Video.H264.PresetRate("low") != 2000 {
		t.Fatal("PresetRate")
	}
}

func TestLoadSettings(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "settings.yaml")
	write(t, sp, `version: 1
network: {mode: dhcp}
device:
  screen_timeout: 90
  screen_brightness: 40
  screen_on: false
  relative_mouse: true
  vendor_id: 4660
  product_id: 22136
  atx: disabled
  audio_enabled: false
  audio_bitrate: 32
advanced:
  audio_complexity: 3
  frame_transfer_ms: 20
  capture_fps: 30
  https_port: 8443
  http_port: 0
  webrtc_udp_port: 40000
`)
	c, err := Load(loader(t, "server:\n  listen: 10.0.0.1:443\n"), sp, func(err error) { t.Fatal(err) })
	if err != nil {
		t.Fatal(err)
	}
	if c.Screen.Timeout != 90*time.Second || c.Screen.Brightness != 40 || c.Screen.StartOn || !c.HID.RelativeMouse ||
		c.HID.VendorID != 0x1234 || c.HID.ProductID != 0x5678 || c.ATX.Mode != ATXDisabled {
		t.Fatalf("%+v %+v %+v", c.Screen, c.HID, c.ATX)
	}
	if c.Audio.Enabled || c.Audio.Bitrate != 32 || c.Audio.LowBitrate != 32 || c.Audio.Complexity != 3 {
		t.Fatalf("%+v", c.Audio)
	}
	if c.Video.H264.FrameTransfer != 20*time.Millisecond || c.Video.CaptureFPS != 30 || c.Video.WebRTC.UDPPort != 40000 {
		t.Fatalf("%+v", c.Video)
	}
	if c.Server.Listen != "10.0.0.1:8443" || c.Server.HTTPRedirect != "" {
		t.Fatalf("%+v", c.Server)
	}

	for _, bad := range []string{
		"version: 1\nnetwork: {mode: dhcp}\ndevice: {screen_brightness: 400}\n",
		"version: 1\nnetwork: {mode: dhcp}\ndevice: {screen_brightnes: 40}\n",
		"version: 1\nnetwork: {mode: dhcp}\ndevice: {screen_brightness: 40}\nadvanced: {https_port: 80}\n",
	} {
		write(t, sp, bad)
		var warned error
		c, err = Load(loader(t, ""), sp, func(err error) { warned = err })
		if err != nil || warned == nil || c.Screen.Brightness != 100 || c.Server.Listen != ":443" {
			t.Fatal(bad, err, warned, c.Screen.Brightness, c.Server)
		}
	}
	if c, err := Load(loader(t, ""), filepath.Join(dir, "none"), func(err error) { t.Fatal(err) }); err != nil || !c.Screen.StartOn {
		t.Fatal(err)
	}
}

func TestApplyDeviceHID(t *testing.T) {
	c := Default()
	l, w := "fr", false
	if err := c.ApplyDevice(sysconf.Device{PasteLayout: &l, RemoteWakeup: &w}); err != nil {
		t.Fatal(err)
	}
	if c.HID.PasteLayout != "fr" || c.HID.RemoteWakeup {
		t.Fatalf("got layout %q wakeup %v", c.HID.PasteLayout, c.HID.RemoteWakeup)
	}
}

func TestApplyAdvancedPorts(t *testing.T) {
	c := Default()
	https, http := 8443, 8080
	if err := c.ApplyAdvanced(sysconf.Advanced{HTTPSPort: &https, HTTPPort: &http}); err != nil {
		t.Fatal(err)
	}
	if c.Server.Listen != ":8443" || c.Server.HTTPRedirect != ":8080" {
		t.Fatalf("%+v", c.Server)
	}
	c = Default()
	if err := c.ApplySettings(sysconf.Settings{Advanced: sysconf.Advanced{HTTPSPort: ptr(80)}}); err == nil {
		t.Fatal("HTTPS on the redirect port accepted")
	}
	if c.Server.Listen != ":443" {
		t.Fatal("a failed ApplySettings changed the config")
	}
}

func ptr[T any](v T) *T { return &v }
