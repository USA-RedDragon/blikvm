package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	cpflag "github.com/USA-RedDragon/configulator/v2/flags/pflag"
	"github.com/spf13/cobra"
)

// newRoot returns the root command with the configuration bound, as main
// builds it, and a buffer for its output.
func newRoot(t *testing.T, args ...string) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	root := NewCommand("1.2.3", "abc")
	c := config.New()
	cpflag.Bind(c, root.PersistentFlags(), config.ConfigPFlagHooks(), nil)
	root.SetContext(c.WithContext(context.Background()))
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	return root, &out
}

const sys = "system"

func TestCommands(t *testing.T) {
	root, _ := newRoot(t)
	for _, name := range []string{"serve", "probe", "atx-release", "gadget-up", "gadget-down", "helper", sys, "version"} {
		if c, _, err := root.Find([]string{name}); err != nil || c.Name() != name {
			t.Errorf("no %s command: %v", name, err)
		}
	}
	for _, args := range [][]string{{sys, "boot"}, {sys, "import-keys"}} {
		if c, _, err := root.Find(args); err != nil || c.Name() != args[1] {
			t.Errorf("no %v command: %v", args, err)
		}
	}
	if root.RunE == nil {
		t.Error("the root command does not serve")
	}
}

func TestVersion(t *testing.T) {
	root, out := newRoot(t, "version")
	if err := root.Execute(); err != nil || strings.TrimSpace(out.String()) != "1.2.3" {
		t.Fatalf("%q %v", out.String(), err)
	}
	root, out = newRoot(t, "--version")
	if err := root.Execute(); err != nil || !strings.Contains(out.String(), "1.2.3 - abc") {
		t.Fatalf("%q %v", out.String(), err)
	}
}

func TestArgs(t *testing.T) {
	for _, args := range [][]string{{"bogus"}, {sys, "import-keys"}, {"serve", "extra"}, {"--no-such-flag"}} {
		root, _ := newRoot(t, args...)
		if err := root.Execute(); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}

func TestLoadConfigLayers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "override.yaml")
	if err := os.WriteFile(p, []byte("video:\n  fps: 25\natx:\n  mode: dry-run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BLIKVMD_VIDEO_WIDTH", "1280")
	root, _ := newRoot(t)
	var got config.Config
	root.AddCommand(&cobra.Command{Use: "show", RunE: func(cmd *cobra.Command, _ []string) error {
		c, _, err := loadConfig(cmd)
		got = c
		return err
	}})
	root.SetArgs([]string{"--config", p, "show", "--video.fps", "40"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got.Video.FPS != 40 || got.Video.Width != 1280 || got.ATX.Mode != config.ATXDryRun || got.Video.Height != 1080 {
		t.Fatalf("%+v %+v", got.Video, got.ATX)
	}

	if err := os.WriteFile(p, []byte("video:\n  fsp: 25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, _ = newRoot(t, "--config", p, "atx-release")
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "fsp") {
		t.Fatalf("an unknown key in the override file: %v", err)
	}
}
