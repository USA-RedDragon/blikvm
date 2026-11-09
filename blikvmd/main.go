// Command blikvmd is a KVM-over-IP daemon for the BliKVM v4.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/server"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/system"
)

var version = "dev"

func usage() {
	fmt.Fprintf(os.Stderr, `usage: blikvmd [command] [flags]

commands:
  serve    run the daemon (default)
  probe    list video capture devices and their MJPEG modes
  atx-release
           drive the ATX button lines low and exit (for a service stop hook)
  gadget-up
           as root: create and bind the USB gadget and hand it to -owner,
           so that "serve" can run without root
  gadget-down
           as root: unbind and remove the USB gadget
  helper   as root: run the settings helper for "serve"
  system boot | import-keys FILE
           as root: apply the saved settings at boot, or import SSH keys
  version  print the version

Run "blikvmd <command> -h" for the flags of a command.
`)
}

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "probe":
		err = probe(args)
	case "atx-release":
		err = atxRelease(args)
	case "gadget-up":
		err = gadgetUp(args)
	case "gadget-down":
		err = gadgetDown(args)
	case "helper":
		err = rootHelper(args)
	case "system":
		err = systemCmd(args)
	case "version":
		fmt.Println(version)
	case "help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "blikvmd:", err)
		os.Exit(1)
	}
}

func stderrLogger() *slog.Logger { return slog.New(slog.NewTextHandler(os.Stderr, nil)) }

func gadgetUp(args []string) error {
	fs := flag.NewFlagSet("gadget-up", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	owner := fs.String("owner", "", "user that runs \"serve\" (name or uid); its primary group gets the devices too")
	_ = fs.Parse(args)
	c, err := system.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	return system.GadgetUp(c, *owner, stderrLogger())
}

func gadgetDown(args []string) error {
	fs := flag.NewFlagSet("gadget-down", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	_ = fs.Parse(args)
	c, err := system.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	system.GadgetDown(c, stderrLogger())
	return nil
}

func atxRelease(args []string) error {
	fs := flag.NewFlagSet("atx-release", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	_ = fs.Parse(args)
	c, err := system.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	return system.ATXRelease(c, stderrLogger())
}

func probe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ExitOnError)
	_ = fs.Parse(args)
	system.Probe(os.Stdout)
	return nil
}

func rootHelper(args []string) error {
	fs := flag.NewFlagSet("helper", flag.ExitOnError)
	sock := fs.String("socket", helper.SocketPath, "socket path")
	_ = fs.Parse(args)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return system.RunHelper(ctx, *sock, stderrLogger())
}

func systemCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: blikvmd system boot | import-keys FILE")
	}
	switch args[0] {
	case "boot":
		return system.Boot(context.Background(), stderrLogger())
	case "import-keys":
		if len(args) != 2 {
			return errors.New("usage: blikvmd system import-keys FILE")
		}
		return system.ImportKeys(args[1], stderrLogger())
	}
	return fmt.Errorf("unknown system command %q", args[0])
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file")
	debug := fs.Bool("debug", false, "debug logging")
	_ = fs.Parse(args)
	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	c, err := system.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return server.Run(ctx, c, version, logger)
}
