// Package system holds the root-side tasks of blikvmd: the USB gadget
// setup, the ATX line release, the root settings helper service and the
// boot-time steps of the settings.
package system

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strconv"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/atx"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/gadget"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/v4l2"
)

// DaemonUser is the user that runs "serve".
const DaemonUser = "blikvmd"

// GadgetOptions returns the USB gadget options for c.
func GadgetOptions(c config.Config) gadget.Options {
	return gadget.Options{
		Name: c.HID.Gadget, UDC: c.HID.UDC, VendorID: c.HID.VendorID, ProductID: c.HID.ProductID,
		Manufacturer: c.HID.Manufacturer, Product: c.HID.Product, Serial: c.HID.Serial,
		RelativeMouse: c.HID.RelativeMouse, MassStorage: c.MSD.Enabled, Takeover: c.HID.Takeover,
		RemoteWakeup: c.HID.RemoteWakeup,
	}
}

// GadgetUp creates and binds the USB gadget and gives its nodes to owner
// (a user name or uid; empty keeps root).
func GadgetUp(c config.Config, owner string, logger *slog.Logger) error {
	if !c.HID.Enabled {
		fmt.Fprintln(os.Stderr, "hid.enabled is false; no gadget to set up")
		return nil
	}
	uid, gid, err := LookupOwner(owner)
	if err != nil {
		return err
	}
	return gadget.Prepare(GadgetOptions(c), uid, gid, logger)
}

// GadgetDown unbinds and removes the USB gadget.
func GadgetDown(c config.Config, logger *slog.Logger) {
	gadget.Remove(GadgetOptions(c), logger)
}

// LookupOwner returns the uid and primary gid of a user name or uid. An
// empty name is root.
func LookupOwner(name string) (int, int, error) {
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

// ATXRelease drives the ATX button lines low, for a service stop hook.
func ATXRelease(c config.Config, logger *slog.Logger) error {
	if c.ATX.Mode != config.ATXEnabled {
		fmt.Fprintf(os.Stderr, "atx.mode is %q; the button lines are not touched\n", c.ATX.Mode)
		return nil
	}
	lines := atx.OpenGPIO(atx.LineNames{Power: c.ATX.PowerLine, Reset: c.ATX.ResetLine}, false, logger)
	if lines.Power == nil && lines.Reset == nil {
		return errors.New("no ATX button line could be requested")
	}
	return atx.New(lines, atx.Timings{}, c.ATX.Mode, logger).Close()
}

// Probe writes the video capture devices and their MJPEG modes to w.
func Probe(w io.Writer) {
	paths, _ := filepath.Glob("/dev/video*")
	for _, p := range paths {
		info, err := v4l2.Probe(p)
		if err != nil {
			fmt.Fprintf(w, "%s: %v\n", p, err)
			continue
		}
		fmt.Fprintf(w, "%s: %s (%s) %s %s\n", p, info.Card, info.Driver, info.Bus, v4l2.ByPath(p))
		for _, m := range info.Modes {
			fmt.Fprintf(w, "  %dx%d fps %v\n", m.Width, m.Height, m.FPS)
		}
	}
}

// NewRootHelper returns the root settings helper and the uid and gid of
// the daemon user. It must run as root.
func NewRootHelper(logger *slog.Logger) (*helper.Helper, int, int, error) {
	if os.Geteuid() != 0 {
		return nil, 0, 0, errors.New("must run as root")
	}
	uid, gid, err := LookupOwner(DaemonUser)
	if err != nil {
		return nil, 0, 0, err
	}
	h := helper.New(helper.Paths{}, helper.RealOS{}, logger)
	h.SettingsGID = gid
	return h, uid, gid, nil
}

// RunHelper serves the root settings helper on the Unix socket sock until
// ctx ends.
func RunHelper(ctx context.Context, sock string, logger *slog.Logger) error {
	h, uid, gid, err := NewRootHelper(logger)
	if err != nil {
		return err
	}
	ln, err := helper.Listen(sock, gid)
	if err != nil {
		return err
	}
	h.Start()
	logger.Info("settings helper listening", "socket", sock, "allowed_uid", uid)
	return (&helper.Server{H: h, AllowUID: []int{uid}}).Serve(ctx, ln)
}

// Boot applies the saved settings at boot.
func Boot(ctx context.Context, logger *slog.Logger) error {
	h, _, _, err := NewRootHelper(logger)
	if err != nil {
		return err
	}
	if err := h.Boot(ctx); err != nil {
		return fmt.Errorf("some settings were not applied: %w", err)
	}
	return nil
}

// ImportKeys adds the SSH keys in file to the admin user's keys.
func ImportKeys(file string, logger *slog.Logger) error {
	h, _, _, err := NewRootHelper(logger)
	if err != nil {
		return err
	}
	added, bad, err := h.ImportKeys(file)
	fmt.Fprintf(os.Stderr, "imported %d new SSH keys, refused %d lines\n", added, bad)
	return err
}

// SettingsHelper returns the caller for the root settings helper: the
// socket for a daemon without root, or an in-process helper for root.
func SettingsHelper(logger *slog.Logger) helper.Caller {
	if os.Geteuid() == 0 {
		if h, _, _, err := NewRootHelper(logger.With("sub", "helper")); err == nil {
			h.Start()
			return helper.Local{H: h}
		}
		h := helper.New(helper.Paths{}, helper.RealOS{}, logger.With("sub", "helper"))
		h.Start()
		return helper.Local{H: h}
	}
	return &helper.Client{Path: helper.SocketPath}
}

// LoadConfig loads the configuration file with the device settings from
// the web UI on top.
func LoadConfig(path string) (config.Config, error) {
	return config.LoadWithSettings(path, config.SettingsFile, func(err error) {
		fmt.Fprintln(os.Stderr, "blikvmd: ignoring the device settings:", err)
	})
}
