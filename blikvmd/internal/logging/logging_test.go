package logging

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoColor(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if Color(f, func(string) string { return "" }) {
		t.Error("color for a file")
	}
	if tty, err := os.Open("/dev/tty"); err == nil {
		defer tty.Close()
		if Color(tty, func(string) string { return "1" }) {
			t.Error("color with NO_COLOR set")
		}
	}
	var b bytes.Buffer
	NewWriter(&b, slog.LevelInfo, false).Info("setup required", "code", "1234")
	if strings.Contains(b.String(), "\x1b") || !strings.Contains(b.String(), "INF setup required code=1234") {
		t.Fatalf("%q", b.String())
	}
	b.Reset()
	NewWriter(&b, slog.LevelInfo, true).Info("x")
	if !strings.Contains(b.String(), "\x1b[") {
		t.Fatalf("no color: %q", b.String())
	}
	b.Reset()
	NewWriter(&b, slog.LevelWarn, false).Info("hidden")
	if b.Len() != 0 {
		t.Fatalf("level not applied: %q", b.String())
	}
}
