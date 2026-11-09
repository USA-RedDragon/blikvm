// Package cmd holds the blikvmd commands.
package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/helper"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/logging"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/server"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/system"
	"github.com/USA-RedDragon/configulator/v2"
	"github.com/spf13/cobra"
)

// NewCommand returns the root command. Without a subcommand it runs serve.
// The configuration flags are bound to its persistent flags by the caller.
func NewCommand(version, commit string) *cobra.Command {
	root := &cobra.Command{
		Use:     "blikvmd",
		Short:   "KVM-over-IP daemon for the BliKVM v4",
		Version: fmt.Sprintf("%s - %s", version, commit),
		Annotations: map[string]string{
			"version": version,
			"commit":  commit,
		},
		Args:              cobra.NoArgs,
		PersistentPreRun:  func(*cobra.Command, []string) { newLogger(slog.LevelInfo) },
		RunE:              runServe,
		SilenceErrors:     true,
		SilenceUsage:      true,
		DisableAutoGenTag: true,
	}
	root.AddCommand(
		&cobra.Command{Use: "serve", Short: "Run the daemon (the default)", Args: cobra.NoArgs, RunE: runServe},
		&cobra.Command{Use: "probe", Short: "List video capture devices and their MJPEG modes", Args: cobra.NoArgs, RunE: runProbe},
		&cobra.Command{Use: "atx-release", Short: "Drive the ATX button lines low and exit (for a service stop hook)", Args: cobra.NoArgs, RunE: runATXRelease},
		newGadgetUpCommand(),
		&cobra.Command{Use: "gadget-down", Short: "As root: unbind and remove the USB gadget", Args: cobra.NoArgs, RunE: runGadgetDown},
		newHelperCommand(),
		newSystemCommand(),
		&cobra.Command{Use: "version", Short: "Print the version", Args: cobra.NoArgs, Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintln(cmd.OutOrStdout(), cmd.Root().Annotations["version"])
		}},
	)
	return root
}

func newGadgetUpCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "gadget-up",
		Short: `As root: create and bind the USB gadget and hand it to --owner, so that "serve" can run without root`,
		Args:  cobra.NoArgs,
		RunE:  runGadgetUp,
	}
	c.Flags().String("owner", "", `user that runs "serve" (name or uid); its primary group gets the devices too`)
	return c
}

func newHelperCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "helper",
		Short: `As root: run the settings helper for "serve"`,
		Args:  cobra.NoArgs,
		RunE:  runHelper,
	}
	c.Flags().String("socket", helper.SocketPath, "socket path")
	return c
}

func newSystemCommand() *cobra.Command {
	c := &cobra.Command{Use: "system", Short: "As root: boot-time steps of the settings"}
	c.AddCommand(
		&cobra.Command{Use: "boot", Short: "Apply the saved settings at boot", Args: cobra.NoArgs, RunE: runSystemBoot},
		&cobra.Command{Use: "import-keys FILE", Short: "Import SSH keys for the admin user", Args: cobra.ExactArgs(1), RunE: runImportKeys},
	)
	return c
}

// loadConfig loads the configuration with the settings from the web UI on
// top, and returns a logger at its log level. A broken settings file is
// logged and ignored.
func loadConfig(cmd *cobra.Command) (config.Config, *slog.Logger, error) {
	l, err := configulator.FromContext[config.Config](cmd.Context())
	if err != nil {
		return config.Config{}, nil, err
	}
	var warn error
	c, err := config.Load(l, config.SettingsFile, func(err error) { warn = err })
	if err != nil {
		return config.Config{}, nil, fmt.Errorf("configuration: %w", err)
	}
	logger := newLogger(c.LogLevel.Slog())
	if warn != nil {
		logger.Error("ignoring the saved device and advanced settings; using the defaults for them", "file", config.SettingsFile, "err", warn)
	}
	return c, logger, nil
}

func newLogger(level slog.Level) *slog.Logger {
	logger := logging.New(os.Stderr, level)
	slog.SetDefault(logger)
	return logger
}

func runServe(cmd *cobra.Command, _ []string) error {
	c, logger, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	logger.Info("blikvmd starting", "version", cmd.Root().Annotations["version"], "commit", cmd.Root().Annotations["commit"])
	return server.Run(ctx, c, cmd.Root().Annotations["version"], logger)
}

func runProbe(cmd *cobra.Command, _ []string) error {
	system.Probe(cmd.OutOrStdout())
	return nil
}

func runATXRelease(cmd *cobra.Command, _ []string) error {
	c, logger, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	return system.ATXRelease(c, logger)
}

func runGadgetUp(cmd *cobra.Command, _ []string) error {
	c, logger, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	owner, _ := cmd.Flags().GetString("owner")
	return system.GadgetUp(c, owner, logger)
}

func runGadgetDown(cmd *cobra.Command, _ []string) error {
	c, logger, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	system.GadgetDown(c, logger)
	return nil
}

func runHelper(cmd *cobra.Command, _ []string) error {
	sock, _ := cmd.Flags().GetString("socket")
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return system.RunHelper(ctx, sock, newLogger(slog.LevelInfo))
}

func runSystemBoot(cmd *cobra.Command, _ []string) error {
	return system.Boot(cmd.Context(), newLogger(slog.LevelInfo))
}

func runImportKeys(cmd *cobra.Command, args []string) error {
	return system.ImportKeys(args[0], newLogger(slog.LevelInfo))
}
