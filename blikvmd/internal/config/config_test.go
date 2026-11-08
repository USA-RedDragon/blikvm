package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		"unknown key":   "[video]\nwidht = 1",
		"bad mode":      "[atx]\nmode = \"yes\"",
		"bad rotation":  "[screen]\nrotation = 45",
		"bad duration":  "[atx]\nreset = \"soon\"",
		"half tls":      "[tls]\ncert = \"/c.pem\"",
		"bad syntax":    "[video\n",
		"negative fps":  "[video]\nfps = -1",
		"few buffers":   "[video]\nbuffers = 1",
		"fast screen":   "[screen]\ninterval = \"10ms\"",
		"zero attempts": "[auth]\nlogin_attempts = 0",
		"bad reboot":    "[screen]\nreboot = \"maybe\"",
		"no command":    "[screen]\nreboot_command = []\nreboot_request = \"\"",
		"zero press":    "[atx]\nreset = \"0s\"",
		"endless press": "[atx]\npower_long = \"1m\"",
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
