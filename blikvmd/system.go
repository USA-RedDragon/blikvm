package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
)

const daemonUser = "blikvmd"

func newRootHelper(logger *slog.Logger) (*helper.Helper, int, int, error) {
	if os.Geteuid() != 0 {
		return nil, 0, 0, errors.New("must run as root")
	}
	uid, gid, err := lookupOwner(daemonUser)
	if err != nil {
		return nil, 0, 0, err
	}
	h := helper.New(helper.Paths{}, helper.RealOS{}, logger)
	h.SettingsGID = gid
	return h, uid, gid, nil
}

// rootHelper runs the root settings helper on its Unix socket.
func rootHelper(args []string) error {
	fs := flag.NewFlagSet("helper", flag.ExitOnError)
	sock := fs.String("socket", helper.SocketPath, "socket path")
	_ = fs.Parse(args)
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	h, uid, gid, err := newRootHelper(logger)
	if err != nil {
		return err
	}
	ln, err := helper.Listen(*sock, gid)
	if err != nil {
		return err
	}
	h.Start()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	logger.Info("settings helper listening", "socket", *sock, "allowed_uid", uid)
	return (&helper.Server{H: h, AllowUID: []int{uid}}).Serve(ctx, ln)
}

// system runs the boot-time steps of the settings.
func system(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: blikvmd system boot | import-keys FILE")
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	h, _, _, err := newRootHelper(logger)
	if err != nil {
		return err
	}
	switch args[0] {
	case "boot":
		if err := h.Boot(context.Background()); err != nil {
			return fmt.Errorf("some settings were not applied: %w", err)
		}
		return nil
	case "import-keys":
		if len(args) != 2 {
			return errors.New("usage: blikvmd system import-keys FILE")
		}
		added, bad, err := h.ImportKeys(args[1])
		fmt.Fprintf(os.Stderr, "imported %d new SSH keys, refused %d lines\n", added, bad)
		return err
	}
	return fmt.Errorf("unknown system command %q", args[0])
}

// loadConfig loads the configuration file with the device settings from
// the web UI on top.
func loadConfig(path string) (config.Config, error) {
	return config.LoadWithSettings(path, config.SettingsFile, func(err error) {
		fmt.Fprintln(os.Stderr, "blikvmd: ignoring the device settings:", err)
	})
}

// settingsHelper returns the caller for the root settings helper: the
// socket for a daemon without root, or an in-process helper for root.
func settingsHelper(logger *slog.Logger) helper.Caller {
	if os.Geteuid() == 0 {
		if h, _, _, err := newRootHelper(logger.With("sub", "helper")); err == nil {
			h.Start()
			return helper.Local{H: h}
		}
		h := helper.New(helper.Paths{}, helper.RealOS{}, logger.With("sub", "helper"))
		h.Start()
		return helper.Local{H: h}
	}
	return &helper.Client{Path: helper.SocketPath}
}
