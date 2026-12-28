// Command golemmus-hub runs the golemmus conversation hub daemon: a
// token-authenticated newline-JSON-RPC server on a unix socket (or TCP
// listen address) that owns the conversation session persistence.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/wire"
)

var (
	versionTag string
	commitHash string
)

func main() {
	hub.SetBuildVersion(currentVersion())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newRootCommand().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	var opts hub.DaemonOptions
	var printToken bool
	command := &cobra.Command{
		Use:           "golemmus-hub",
		Short:         "Run the golemmus conversation hub daemon",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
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
	command.Flags().BoolVar(&opts.ExitWhenIdle, "exit-when-idle", false, "Exit shortly after all clients disconnect and all sessions are idle")
	command.Flags().DurationVar(&opts.DetachGrace, "detach-grace", hub.DefaultDetachGrace, "How long an idle, unattached session runtime stays warm in memory before eviction")
	command.Flags().StringVar(&opts.ProxyURL, "proxy-url", "", "Fetch the daemon's provider configuration from this proxy URL at startup")
	command.Flags().StringVar(&opts.ProxyAPIKey, "proxy-api-key", "", "Bearer key for the --proxy-url provider proxy")
	command.AddCommand(newServeCommand())
	command.AddCommand(newServiceCommand())
	command.AddCommand(newPairCommand())
	command.AddCommand(newApproveCommand())
	command.AddCommand(newDenyCommand())
	command.AddCommand(newDevicesCommand())
	command.AddCommand(newVersionCommand())
	command.AddCommand(newBridgeCommand())
	command.AddCommand(newShutdownCommand())
	command.AddCommand(newCheckConfigCommand())
	command.AddCommand(newTestProviderCommand())
	return command
}

// hubConfigSettings reads the hub section of the user config file; a missing
// or unreadable config simply means "no configured values".
func hubConfigSettings() (token, workDir string) {
	cfg, err := config.Load(remoteConfigPath())
	if err != nil || cfg == nil {
		return "", ""
	}
	return cfg.Hub.Token, cfg.Hub.WorkDir
}

func newVersionCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print the version tag or commit hash of golemmus-hub",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if asJSON {
				ver, commit := currentVersionParts()
				payload := struct {
					Version  string `json:"version"`
					Commit   string `json:"commit"`
					Protocol int    `json:"protocol"`
				}{
					Version:  ver,
					Commit:   commit,
					Protocol: wire.ProtocolVersion,
				}
				encoded, err := json.Marshal(payload)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), string(encoded))
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), currentVersion())
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output version and protocol information as JSON")
	return cmd
}

func currentVersionParts() (tag, commit string) {
	tag = strings.TrimSpace(versionTag)
	commit = strings.TrimSpace(commitHash)
	if tag == "" && commit == "" {
		if info, ok := debug.ReadBuildInfo(); ok && info != nil {
			for _, setting := range info.Settings {
				if setting.Key == "vcs.revision" {
					commit = strings.TrimSpace(setting.Value)
					if len(commit) > 7 {
						commit = commit[:7]
					}
					break
				}
			}
			buildVersion := strings.TrimSpace(info.Main.Version)
			if buildVersion != "" && buildVersion != "(devel)" && !strings.HasPrefix(buildVersion, "v0.0.0-") {
				tag = buildVersion
			}
		}
	}
	if tag == "" && commit == "" {
		tag = "dev"
	}
	return tag, commit
}

func currentVersion() string {
	tag, commit := currentVersionParts()
	switch {
	case tag != "" && commit != "":
		return fmt.Sprintf("%s (%s)", tag, commit)
	case tag != "":
		return tag
	case commit != "":
		return commit
	default:
		return "dev"
	}
}
