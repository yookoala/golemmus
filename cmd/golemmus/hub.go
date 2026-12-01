package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
)

// newHubCommand exposes the hub daemon inside the main binary: `golemmus hub`
// builds exactly the daemon golemmus-hub runs, through the same
// hub.ServeDaemon entry point.
func newHubCommand() *cobra.Command {
	var opts hub.DaemonOptions
	var printToken bool
	command := &cobra.Command{
		Use:   "hub",
		Short: "Run the golemmus conversation hub daemon",
		Long: `Run the conversation hub daemon: a token-authenticated JSON-RPC
server on a unix socket (or TCP address) that owns conversation session
persistence for TUI and other clients.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			configToken, configWorkDir := hubConfigSettings()
			if printToken {
				token, err := hub.ResolveToken(opts.Token, configToken)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), token)
				return err
			}
			opts.ConfigToken = configToken
			if opts.WorkDir == "" {
				opts.WorkDir = configWorkDir
			}
			return hub.ServeDaemon(cmd.Context(), opts)
		},
	}
	command.Flags().StringVar(&opts.SocketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	command.Flags().StringVar(&opts.ListenAddr, "listen", "", "TCP listen address instead of a unix socket")
	command.Flags().StringVar(&opts.Token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	command.Flags().BoolVar(&printToken, "print-token", false, "Print the resolved hub token and exit")
	command.Flags().StringVar(&opts.WorkDir, "work-dir", "", "Hub default session directory")
	command.Flags().DurationVar(&opts.IdleTimeout, "idle-timeout", hub.DefaultIdleTimeout, "Exit after this long with no connections (0 disables)")
	command.Flags().DurationVar(&opts.DetachGrace, "detach-grace", hub.DefaultDetachGrace, "How long an unattached session runtime stays live holding its lease")
	command.Flags().StringVar(&opts.ProxyURL, "proxy-url", "", "Fetch the daemon's provider configuration from this proxy URL at startup")
	command.Flags().StringVar(&opts.ProxyAPIKey, "proxy-api-key", "", "Bearer key for the --proxy-url provider proxy")
	return command
}

// hubConfigSettings reads the hub section of the user config file; a missing
// or unreadable config simply means "no configured values".
func hubConfigSettings() (token, workDir string) {
	cfg, err := config.Load(filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml"))
	if err != nil || cfg == nil {
		return "", ""
	}
	return cfg.Hub.Token, cfg.Hub.WorkDir
}
