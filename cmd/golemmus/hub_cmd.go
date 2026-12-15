package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/ui/tui/hubsetup"
)

// hubSetupIsTTY is overridden in tests to exercise TTY vs non-TTY handling.
var hubSetupIsTTY = stdinIsTerminal

// runHubSetupTUI is overridden in tests to avoid launching a real Bubble Tea TUI.
var runHubSetupTUI = hubsetup.Run

func newHubCommand() *cobra.Command {
	hubCmd := &cobra.Command{
		Use:   "hub",
		Short: "Manage remote golemmus-hub connections",
	}
	hubCmd.AddCommand(newHubSetupCommand())
	hubCmd.AddCommand(newHubListCommand())
	return hubCmd
}

func newHubSetupCommand() *cobra.Command {
	var userFlag string
	var portFlag int
	var nameFlag string
	cmd := &cobra.Command{
		Use:   "setup [host]",
		Short: "Interactively set up a remote golemmus-hub over SSH",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !hubSetupIsTTY() {
				return errors.New("hub setup requires a terminal")
			}
			initialHost := ""
			if len(args) > 0 {
				initialHost = strings.TrimSpace(args[0])
			}
			localHub, _ := hubBinaryPath()
			localVer, localCommit := currentVersionParts()
			opts := hubsetup.Options{
				LocalHubPath:      localHub,
				LocalVersion:      localVer,
				LocalCommit:       localCommit,
				InitialHost:       initialHost,
				InitialUser:       strings.TrimSpace(userFlag),
				InitialPort:       portFlag,
				InitialPresetName: nameFlag,
			}
			return runHubSetupTUI(opts)
		},
	}
	cmd.Flags().StringVar(&userFlag, "user", "", "Pre-fill SSH username")
	cmd.Flags().IntVar(&portFlag, "port", 0, "Pre-fill SSH port")
	cmd.Flags().StringVar(&nameFlag, "name", "", "Pre-fill preset name in hub.remotes")
	return cmd
}

func newHubListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured remote hub presets (hub.remotes)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml")
			cfg, err := config.Load(cfgPath)
			if err != nil {
				if os.IsNotExist(err) {
					_, err = fmt.Fprintln(cmd.OutOrStdout(), "No remote hubs configured. Run 'golemmus hub setup' to add one.")
					return err
				}
				return err
			}
			if len(cfg.Hub.Remotes) == 0 {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "No remote hubs configured. Run 'golemmus hub setup' to add one.")
				return err
			}
			names := make([]string, 0, len(cfg.Hub.Remotes))
			for name := range cfg.Hub.Remotes {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				r := cfg.Hub.Remotes[name]
				target := r.Host
				if r.User != "" {
					target = r.User + "@" + target
				}
				if r.Port > 0 {
					target = fmt.Sprintf("%s:%d", target, r.Port)
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", name, target); err != nil {
					return err
				}
			}
			return nil
		},
	}
}
