package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	execssh "github.com/yookoala/golemmus/pkg/executor/ssh"
	"github.com/yookoala/golemmus/pkg/hub/remote"
	"github.com/yookoala/golemmus/pkg/ui/tui/hubsetup"
)

// hubSetupIsTTY is overridden in tests to exercise TTY vs non-TTY handling.
var hubSetupIsTTY = stdinIsTerminal

// runHubSetupTUI is overridden in tests to avoid launching a real Bubble Tea TUI.
var runHubSetupTUI = hubsetup.Run

// newHubRemoteRunner is overridden in tests to inject a fake remote.SSHRunner.
var newHubRemoteRunner = func() remote.SSHRunner {
	return remote.ExecSSHRunner{}
}

// hubLocalSourceDir locates the local golemmus source tree when available;
// tests may override it.
var hubLocalSourceDir = func() string {
	return execssh.NewExecRunner().FindLocalSourceDir()
}

func newHubCommand() *cobra.Command {
	hubCmd := &cobra.Command{
		Use:   "hub",
		Short: "Manage remote golemmus-hub connections",
	}
	hubCmd.AddCommand(newHubSetupCommand())
	hubCmd.AddCommand(newHubListCommand())
	hubCmd.AddCommand(newHubUpdateCommand())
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
			localExec, _ := executorBinaryPath()
			localClient, _ := clientBinaryPath()
			localVer, localCommit := currentVersionParts()
			opts := hubsetup.Options{
				LocalHubPath:      localHub,
				LocalExecutorPath: localExec,
				LocalClientPath:   localClient,
				LocalSourceDir:    hubLocalSourceDir(),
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

func newHubUpdateCommand() *cobra.Command {
	var allFlag bool
	var forceFlag bool
	var checkFlag bool
	var onlyFlag []string
	var skipFlag []string
	cmd := &cobra.Command{
		Use:   "update [target]",
		Short: "Update remote golemmus, golemmus-hub, and golemmus-executor binaries over SSH",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if allFlag && len(args) > 0 {
				return errors.New("cannot specify both a target argument and --all")
			}
			if !allFlag && len(args) == 0 {
				return errors.New("specify a remote target (preset name or ssh:// URI) or pass --all")
			}
			excluded, err := parseHubUpdateBinaryFlags(
				cmd.Flags().Changed("only"), onlyFlag,
				cmd.Flags().Changed("skip"), skipFlag,
			)
			if err != nil {
				return err
			}

			cfgPath := filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml")
			cfg, err := config.Load(cfgPath)
			if err != nil && !os.IsNotExist(err) {
				return err
			}

			type updateEntry struct {
				label  string
				target remote.Target
			}
			var targets []updateEntry
			if allFlag {
				if cfg == nil || len(cfg.Hub.Remotes) == 0 {
					return errors.New("no remote hubs configured; run 'golemmus hub setup' to add one")
				}
				names := make([]string, 0, len(cfg.Hub.Remotes))
				for name := range cfg.Hub.Remotes {
					names = append(names, name)
				}
				sort.Strings(names)
				for _, name := range names {
					r := cfg.Hub.Remotes[name]
					t := remote.Target{
						Host:    strings.TrimSpace(r.Host),
						User:    strings.TrimSpace(r.User),
						Port:    r.Port,
						KeyFile: strings.TrimSpace(r.KeyFile),
					}
					if err := remote.ValidateTarget(t); err != nil {
						return fmt.Errorf("preset %q: %w", name, err)
					}
					targets = append(targets, updateEntry{label: name, target: t})
				}
			} else {
				rawTarget := strings.TrimSpace(args[0])
				sshTarget, _, _, resolveErr := resolveHubTarget(rawTarget, "", cfg)
				if resolveErr != nil {
					return resolveErr
				}
				if sshTarget == nil {
					return fmt.Errorf("%q is not a configured remote preset or ssh:// URI", rawTarget)
				}
				label := sshTarget.PresetName
				if label == "" {
					label = sshTarget.Host
				}
				targets = append(targets, updateEntry{
					label: label,
					target: remote.Target{
						Host:    sshTarget.Host,
						User:    sshTarget.User,
						Port:    sshTarget.Port,
						KeyFile: sshTarget.KeyFile,
					},
				})
			}

			runner := newHubRemoteRunner()
			out := cmd.OutOrStdout()
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			localHub, _ := hubBinaryPath()
			localExec, _ := executorBinaryPath()
			localClient, _ := clientBinaryPath()
			localVer, localCommit := currentVersionParts()
			localFullVer := currentVersion()
			sourceDir := hubLocalSourceDir()

			var firstErr error
			for i, entry := range targets {
				if i > 0 {
					fmt.Fprintln(out)
				}
				if err := updateOneRemoteTarget(ctx, runner, entry.label, entry.target, out, remoteUpdateConfig{
					localHubPath:      localHub,
					localExecutorPath: localExec,
					localClientPath:   localClient,
					localSourceDir:    sourceDir,
					localVersion:      localVer,
					localCommit:       localCommit,
					localFullVersion:  localFullVer,
					force:             forceFlag,
					checkOnly:         checkFlag,
					excluded:          excluded,
				}); err != nil {
					fmt.Fprintf(out, "  Error: %v\n", err)
					if firstErr == nil {
						firstErr = err
					}
				}
			}
			return firstErr
		},
	}
	cmd.Flags().BoolVar(&allFlag, "all", false, "Update all configured remote presets in hub.remotes")
	cmd.Flags().BoolVar(&forceFlag, "force", false, "Force reinstall even if up to date, and restart busy remote daemons")
	cmd.Flags().BoolVar(&checkFlag, "check", false, "Check remote versions without installing or restarting")
	cmd.Flags().StringSliceVar(&onlyFlag, "only", nil, "Only update specified binaries (hub, executor, client; comma-separated or repeatable)")
	cmd.Flags().StringSliceVar(&skipFlag, "skip", nil, "Skip specified binaries even if outdated or --force is set (hub, executor, client; comma-separated or repeatable)")
	return cmd
}

type binarySkipSet struct {
	hub      bool
	executor bool
	client   bool
}

func (s binarySkipSet) any() bool {
	return s.hub || s.executor || s.client
}

func normalizeRemoteBinaryName(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hub", "golemmus-hub":
		return "hub", nil
	case "executor", "golemmus-executor":
		return "executor", nil
	case "client", "golemmus":
		return "client", nil
	default:
		return "", fmt.Errorf("unknown binary %q (valid values: hub, executor, client, golemmus-hub, golemmus-executor, golemmus)", raw)
	}
}

func parseHubUpdateBinaryFlags(onlyChanged bool, only []string, skipChanged bool, skip []string) (binarySkipSet, error) {
	hasOnly := onlyChanged || len(only) > 0
	hasSkip := skipChanged || len(skip) > 0
	if hasOnly && hasSkip {
		return binarySkipSet{}, errors.New("cannot specify both --only and --skip")
	}
	if hasOnly {
		if len(only) == 0 {
			return binarySkipSet{}, errors.New("--only requires at least one binary name (valid values: hub, executor, client, golemmus-hub, golemmus-executor, golemmus)")
		}
		excluded := binarySkipSet{hub: true, executor: true, client: true}
		for _, item := range only {
			canonical, err := normalizeRemoteBinaryName(item)
			if err != nil {
				return binarySkipSet{}, err
			}
			switch canonical {
			case "hub":
				excluded.hub = false
			case "executor":
				excluded.executor = false
			case "client":
				excluded.client = false
			}
		}
		return excluded, nil
	}
	if hasSkip {
		if len(skip) == 0 {
			return binarySkipSet{}, errors.New("--skip requires at least one binary name (valid values: hub, executor, client, golemmus-hub, golemmus-executor, golemmus)")
		}
		var excluded binarySkipSet
		for _, item := range skip {
			canonical, err := normalizeRemoteBinaryName(item)
			if err != nil {
				return binarySkipSet{}, err
			}
			switch canonical {
			case "hub":
				excluded.hub = true
			case "executor":
				excluded.executor = true
			case "client":
				excluded.client = true
			}
		}
		return excluded, nil
	}
	return binarySkipSet{}, nil
}

type remoteUpdateConfig struct {
	localHubPath      string
	localExecutorPath string
	localClientPath   string
	localSourceDir    string
	localVersion      string
	localCommit       string
	localFullVersion  string
	force             bool
	checkOnly         bool
	excluded          binarySkipSet
}

func updateOneRemoteTarget(ctx context.Context, runner remote.SSHRunner, label string, target remote.Target, out io.Writer, cfg remoteUpdateConfig) error {
	fmt.Fprintf(out, "==> %s (%s)\n", label, target.Host)
	probeCtx, cancelProbe := context.WithTimeout(ctx, 30*time.Second)
	probe, err := remote.ProbeRemote(probeCtx, runner, target)
	cancelProbe()
	if err != nil {
		return err
	}

	prepCtx, cancelPrep := context.WithTimeout(ctx, 2*time.Minute)
	prepared, prepErr := remote.PrepareRemoteCheck(prepCtx, probe, remote.InstallOptions{
		LocalHubPath:      cfg.localHubPath,
		LocalExecutorPath: cfg.localExecutorPath,
		LocalClientPath:   cfg.localClientPath,
		LocalSourceDir:    cfg.localSourceDir,
		LocalVersion:      cfg.localVersion,
		LocalCommit:       cfg.localCommit,
		SkipHub:           cfg.excluded.hub,
		SkipExecutor:      cfg.excluded.executor,
		SkipClient:        cfg.excluded.client,
		Progress: func(stage string) {
			fmt.Fprintf(out, "  %s\n", stage)
		},
	})
	cancelPrep()
	if prepErr != nil {
		return prepErr
	}
	defer prepared.Close()

	hubStatus, hubReason := remote.CheckCompatibilityWithSHA256(probe, cfg.localVersion, cfg.localCommit, prepared.HubSHA256)
	execStatus, execReason := remote.CheckExecutorCompatibilityWithSHA256(probe, cfg.localFullVersion, prepared.ExecutorSHA256)
	clientStatus, clientReason := remote.CheckClientCompatibilityWithSHA256(probe, cfg.localFullVersion, prepared.ClientSHA256)

	flagNote := func(excluded bool) string {
		if excluded {
			return " (skipped by flag)"
		}
		return ""
	}
	fmt.Fprintf(out, "  Local version:      %s\n", cfg.localFullVersion)
	fmt.Fprintf(out, "  Remote platform:    %s/%s (%s)\n", probe.OS, probe.GoArch, probe.BinDir)
	fmt.Fprintf(out, "  golemmus:           %s — %s%s\n", clientStatus, clientReason, flagNote(cfg.excluded.client))
	fmt.Fprintf(out, "  golemmus-hub:       %s — %s%s\n", hubStatus, hubReason, flagNote(cfg.excluded.hub))
	fmt.Fprintf(out, "  golemmus-executor:  %s — %s%s\n", execStatus, execReason, flagNote(cfg.excluded.executor))
	if prepared.SHA256Notice != "" {
		fmt.Fprintf(out, "  Note: %s\n", prepared.SHA256Notice)
	}

	if cfg.checkOnly {
		return nil
	}

	skipHub := cfg.excluded.hub || (!cfg.force && hubStatus == remote.CompatUpToDate)
	skipExec := cfg.excluded.executor || (!cfg.force && execStatus == remote.CompatUpToDate)
	skipClient := cfg.excluded.client || (!cfg.force && clientStatus == remote.CompatUpToDate)

	uploadCount := 0
	if !skipHub {
		uploadCount++
	}
	if !skipExec {
		uploadCount++
	}
	if !skipClient {
		uploadCount++
	}
	if uploadCount == 0 {
		if cfg.excluded.any() {
			fmt.Fprintln(out, "  Nothing to update (all selected binaries are up to date or skipped).")
		} else {
			fmt.Fprintln(out, "  Already up to date.")
		}
		return nil
	}

	installCtx, cancelInstall := context.WithTimeout(ctx, time.Duration(uploadCount)*3*time.Minute)
	defer cancelInstall()
	progressRenderer := newCLIUploadProgressRenderer(out)
	defer progressRenderer.Finish()
	after, err := remote.InstallOrUpdateRemoteBinaries(installCtx, runner, target, probe, remote.InstallOptions{
		LocalHubPath:         cfg.localHubPath,
		LocalExecutorPath:    cfg.localExecutorPath,
		LocalClientPath:      cfg.localClientPath,
		PreparedHubPath:      prepared.HubPath,
		PreparedExecutorPath: prepared.ExecutorPath,
		PreparedClientPath:   prepared.ClientPath,
		LocalSourceDir:       cfg.localSourceDir,
		LocalVersion:         cfg.localVersion,
		LocalCommit:          cfg.localCommit,
		SkipHub:              skipHub,
		SkipExecutor:         skipExec,
		SkipClient:           skipClient,
		Progress: func(stage string) {
			progressRenderer.Finish()
			fmt.Fprintf(out, "  %s\n", stage)
		},
		UploadProgress: progressRenderer.Handle,
	})
	if err != nil {
		return err
	}

	newHubStatus, newHubReason := remote.CheckCompatibilityWithSHA256(after, cfg.localVersion, cfg.localCommit, prepared.HubSHA256)
	newExecStatus, newExecReason := remote.CheckExecutorCompatibilityWithSHA256(after, cfg.localFullVersion, prepared.ExecutorSHA256)
	newClientStatus, newClientReason := remote.CheckClientCompatibilityWithSHA256(after, cfg.localFullVersion, prepared.ClientSHA256)
	fmt.Fprintf(out, "  Updated golemmus:          %s — %s\n", newClientStatus, newClientReason)
	fmt.Fprintf(out, "  Updated golemmus-hub:      %s — %s\n", newHubStatus, newHubReason)
	fmt.Fprintf(out, "  Updated golemmus-executor: %s — %s\n", newExecStatus, newExecReason)

	if !skipHub {
		shutCtx, cancelShut := context.WithTimeout(ctx, 15*time.Second)
		defer cancelShut()
		rep, shutErr := remote.ShutdownRemoteDaemon(shutCtx, runner, target, after.BinaryPath, cfg.force)
		if shutErr != nil {
			fmt.Fprintf(out, "  Warning: could not shut down remote daemon automatically: %v\n", shutErr)
			return nil
		}
		switch {
		case rep.Shutdown:
			restartCtx, cancelRestart := context.WithTimeout(ctx, 20*time.Second)
			restarted, restartErr := remote.RestartRemoteSystemdServiceIfActive(restartCtx, runner, target)
			cancelRestart()
			if restartErr != nil {
				fmt.Fprintf(out, "  Warning: remote daemon shut down, but could not restart golemmus-hub.service: %v\n", restartErr)
			} else if restarted {
				fmt.Fprintln(out, "  Remote golemmus-hub.service restarted with the updated binary.")
			} else {
				fmt.Fprintln(out, "  Remote golemmus-hub daemon shut down (next connection will launch the updated binary).")
			}
		case rep.Busy:
			fmt.Fprintf(out, "  Warning: remote daemon has %d active session(s) and was not restarted. Re-run with --force or wait until sessions are idle.\n", rep.BusySessions)
		case !rep.Running:
			fmt.Fprintln(out, "  Remote golemmus-hub daemon is not currently running.")
		}
	}
	return nil
}
