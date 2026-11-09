// Command blikvmd is a KVM-over-IP daemon for the BliKVM v4.
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/USA-RedDragon/blikvm/blikvmd/cmd"
	"github.com/USA-RedDragon/blikvm/blikvmd/internal/config"
	cpflag "github.com/USA-RedDragon/configulator/v2/flags/pflag"
)

// https://goreleaser.com/cookbooks/using-main.version/
//
//nolint:gochecknoglobals
var (
	version = "dev"
	commit  = "none"
)

func main() {
	rootCmd := cmd.NewCommand(version, commit)

	c := config.New()
	cpflag.Bind(c, rootCmd.PersistentFlags(), config.ConfigPFlagHooks(), nil)

	rootCmd.SetContext(c.WithContext(context.Background()))

	if err := rootCmd.Execute(); err != nil {
		slog.Error("Encountered an error.", "error", err.Error())
		os.Exit(1)
	}
}
