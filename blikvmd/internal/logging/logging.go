// Package logging builds the blikvmd logger: tint text output, with color
// only on a terminal and never when NO_COLOR is set (https://no-color.org).
package logging

import (
	"io"
	"log/slog"
	"os"

	"github.com/lmittmann/tint"
	"golang.org/x/sys/unix"
)

// New returns a logger that writes to f at level.
func New(f *os.File, level slog.Leveler) *slog.Logger {
	return NewWriter(f, level, Color(f, os.Getenv))
}

// NewWriter returns a logger that writes to w at level, with or without
// color.
func NewWriter(w io.Writer, level slog.Leveler, color bool) *slog.Logger {
	return slog.New(tint.NewTextHandler(w, &tint.Options{Level: level, NoColor: !color}))
}

// Color reports whether output to f may use color: f is a terminal and
// NO_COLOR is unset or empty.
func Color(f *os.File, getenv func(string) string) bool {
	if getenv("NO_COLOR") != "" {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}
