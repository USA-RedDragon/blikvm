package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/sysconf"
)

func TestDefaultsValid(t *testing.T) {
	c := Default()
	if err := c.finish(); err != nil {
		t.Fatal(err)
	}
	if c.MSD.Dir != "/var/lib/blikvmd/msd" || c.ATX.Mode != ATXEnabled || c.Screen.Rotation != 270 {
		t.Fatalf("%+v", c)
	}
}

func TestParse(t *testing.T) {
	c := Default()
	err := Parse(&c, `
data_dir = "/data"
[server]
listen = "0.0.0.0:8443"
[video]
width = 1280
height = 720
fps = 60
drop_same_frames = 0
[hid]
relative_mouse = true
product_id = 0x0105
[atx]
mode = "dry-run"
power_long = "6s"
[screen]
rotation = 90
interval = "5s"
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
	if c.ATX.Mode != ATXDryRun || c.ATX.PowerLong.Duration != 6*time.Second || c.ATX.PowerShort.Duration != 500*time.Millisecond {
		t.Fatalf("%+v", c.ATX)
	}
	if c.Screen.Rotation != 90 || c.Screen.Interval.Duration != 5*time.Second {
		t.Fatalf("%+v", c.Screen)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"unknown key":    "[video]\nwidht = 1",
		"bad mode":       "[atx]\nmode = \"yes\"",
		"bad rotation":   "[screen]\nrotation = 45",
		"bad duration":   "[atx]\nreset = \"soon\"",
		"half tls":       "[tls]\ncert = \"/c.pem\"",
		"bad syntax":     "[video\n",
		"negative fps":   "[video]\nfps = -1",
		"few buffers":    "[video]\nbuffers = 1",
		"fast screen":    "[screen]\ninterval = \"10ms\"",
		"zero attempts":  "[auth]\nlogin_attempts = 0",
		"bad reboot":     "[screen]\nreboot = \"maybe\"",
		"no command":     "[screen]\nreboot_command = []\nreboot_request = \"\"",
		"zero press":     "[atx]\nreset = \"0s\"",
		"endless press":  "[atx]\npower_long = \"1m\"",
		"bad engine":     "[video.h264]\nengine = \"gpu\"",
		"bad profile":    "[video.h264]\nprofile = \"high\"",
		"no preset":      "[video.h264]\npreset = \"ultra\"",
		"preset range":   "[video.h264.presets]\nhuge = 900000",
		"preset name":    "[video.h264.presets]\n\"Bad Name\" = 1000",
		"qp range":       "[video.h264]\nqp_min = 40\nqp_max = 30",
		"short idr":      "[video.h264]\nidr_interval = \"100ms\"",
		"tiny buffer":    "[video.h264]\nbuffer = \"1ms\"",
		"zero qp_max":    "[video.h264]\nqp_max = 0",
		"start too high": "[video.h264]\nstart_bitrate = 90000",
		"long transfer":  "[video.h264]\nframe_transfer = \"5s\"",
		"bad udp port":   "[video.webrtc]\nudp_port = 70000",
		"bad layout":     "[hid]\npaste_layout = \"qwertz\"",
	}
	for name, text := range cases {
		c := Default()
		if err := Parse(&c, text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.toml")
	if _, err := Load(p); err == nil {
		t.Fatal("missing non-default file accepted")
	}
	os.WriteFile(p, []byte("[video]\nfps = 20\n"), 0o600)
	c, err := Load(p)
	if err != nil || c.Video.FPS != 20 {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte("[video]\nfps = -1\n"), 0o600)
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), p) {
		t.Fatal(err)
	}
}

func TestH264Presets(t *testing.T) {
	c := Default()
	if err := Parse(&c, "[video.h264]\npreset = \"low\"\n[video.h264.presets]\nlow = 2000\nhigh = 15000"); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"default": 0, "high": 15000, "low": 2000}
	if len(c.Video.H264.Presets) != 3 {
		t.Fatalf("presets %v", c.Video.H264.Presets)
	}
	for k, v := range want {
		if c.Video.H264.Presets[k] != v {
			t.Fatalf("presets %v", c.Video.H264.Presets)
		}
	}
	if d := Default(); d.Video.H264.Presets["high"] != 20000 {
		t.Fatal("defaults share the presets map")
	}
	if c.Video.H264.PresetRate("default") != 50000 || c.Video.H264.PresetRate("low") != 2000 {
		t.Fatal("PresetRate")
	}
}

func TestLoadWithSettings(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "settings.json")
	os.WriteFile(sp, []byte(`{"version":1,"network":{"mode":"dhcp"},"device":{"screen_timeout":90,"screen_brightness":40,"screen_on":false,"relative_mouse":true,"vendor_id":4660,"product_id":22136,"atx":"disabled"}}`), 0o644)
	c, err := LoadWithSettings(DefaultPath, sp, func(err error) { t.Fatal(err) })
	if err != nil {
		t.Fatal(err)
	}
	if c.Screen.Timeout.Duration != 90*time.Second || c.Screen.Brightness != 40 || c.Screen.StartOn || !c.HID.RelativeMouse ||
		c.HID.VendorID != 0x1234 || c.HID.ProductID != 0x5678 || c.ATX.Mode != ATXDisabled {
		t.Fatalf("%+v %+v %+v", c.Screen, c.HID, c.ATX)
	}
	os.WriteFile(sp, []byte(`{"version":1,"network":{"mode":"dhcp"},"device":{"screen_brightness":400}}`), 0o644)
	warned := false
	c, err = LoadWithSettings(DefaultPath, sp, func(error) { warned = true })
	if err != nil || !warned || c.Screen.Brightness != 100 {
		t.Fatal(err, warned, c.Screen.Brightness)
	}
	if c, err := LoadWithSettings(DefaultPath, filepath.Join(dir, "none"), nil); err != nil || !c.Screen.StartOn {
		t.Fatal(err)
	}
}

func TestApplyDeviceHID(t *testing.T) {
	c := Default()
	if err := Parse(&c, ""); err != nil {
		t.Fatal(err)
	}
	l, w := "fr", false
	if err := c.ApplyDevice(sysconf.Device{PasteLayout: &l, RemoteWakeup: &w}); err != nil {
		t.Fatal(err)
	}
	if c.HID.PasteLayout != "fr" || c.HID.RemoteWakeup {
		t.Fatalf("got layout %q wakeup %v", c.HID.PasteLayout, c.HID.RemoteWakeup)
	}
}
