package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

const (
	systemdUnitName       = "golemmus-hub.service"
	defaultServiceEnvFile = "%h/.config/golemmus/hub.env"
)

// serviceRunner abstracts external systemd/journalctl/loginctl invocations so
// unit tests can exercise all service subcommands without a live systemd bus.
type serviceRunner interface {
	Run(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error
	Output(ctx context.Context, name string, args ...string) (string, error)
}

type execServiceRunner struct{}

func (execServiceRunner) Run(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func (execServiceRunner) Output(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	return out.String(), err
}

// Package-level seams overridden in unit tests.
var (
	newServiceRunner         = func() serviceRunner { return execServiceRunner{} }
	resolveServiceExecutable = defaultResolveServiceExecutable
	defaultServiceUnitPath   = computeDefaultServiceUnitPath
	resolveCurrentUsername   = defaultCurrentUsername
)

func defaultResolveServiceExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve golemmus-hub executable path: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil && resolved != "" {
		return resolved, nil
	}
	return exe, nil
}

func computeDefaultServiceUnitPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "systemd", "user", systemdUnitName)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		home = os.ExpandEnv("$HOME")
	}
	return filepath.Join(home, ".config", "systemd", "user", systemdUnitName)
}

func defaultCurrentUsername() string {
	if u := strings.TrimSpace(os.Getenv("USER")); u != "" {
		return u
	}
	if cur, err := user.Current(); err == nil && cur != nil && strings.TrimSpace(cur.Username) != "" {
		return cur.Username
	}
	return ""
}

type serviceUnitOptions struct {
	HTTPAddr     string
	WebRTC       bool
	SignalURL    string
	WebURL       string
	WorkDir      string
	SocketPath   string
	AllowOrigins []string
	NoQR         bool
	EnvFile      string
}

func addServiceUnitFlags(cmd *cobra.Command, opts *serviceUnitOptions) {
	cmd.Flags().StringVar(&opts.HTTPAddr, "http", "", "Optional HTTP listen address override baked into ExecStart (otherwise read from config.yaml)")
	cmd.Flags().BoolVar(&opts.WebRTC, "webrtc", false, "Bake --webrtc into ExecStart (otherwise read from config.yaml)")
	cmd.Flags().StringVar(&opts.SignalURL, "signal", "", "Optional signaling server URL override baked into ExecStart")
	cmd.Flags().StringVar(&opts.WebURL, "web-url", "", "Optional Web UI base URL override baked into ExecStart")
	cmd.Flags().StringVar(&opts.WorkDir, "work-dir", "", "Optional default session work directory baked into ExecStart")
	cmd.Flags().StringVar(&opts.SocketPath, "socket", "", "Optional Unix socket path override baked into ExecStart")
	cmd.Flags().StringSliceVar(&opts.AllowOrigins, "allow-origin", nil, "Optional allowed WebSocket Origin patterns baked into ExecStart (repeatable)")
	cmd.Flags().BoolVar(&opts.NoQR, "no-qr", true, "Pass --no-qr to golemmus-hub serve (default true since stdout goes to journald)")
	cmd.Flags().StringVar(&opts.EnvFile, "env-file", defaultServiceEnvFile, "Optional systemd EnvironmentFile path (prefixed with '-' so missing file is non-fatal; empty to omit)")
}

func renderSystemdUnit(exePath string, opts serviceUnitOptions) string {
	execArgs := []string{exePath, "serve"}
	if opts.NoQR {
		execArgs = append(execArgs, "--no-qr")
	}
	if v := strings.TrimSpace(opts.HTTPAddr); v != "" {
		execArgs = append(execArgs, "--http", v)
	}
	if opts.WebRTC {
		execArgs = append(execArgs, "--webrtc")
	}
	if v := strings.TrimSpace(opts.SignalURL); v != "" {
		execArgs = append(execArgs, "--signal", v)
	}
	if v := strings.TrimSpace(opts.WebURL); v != "" {
		execArgs = append(execArgs, "--web-url", v)
	}
	if v := strings.TrimSpace(opts.WorkDir); v != "" {
		execArgs = append(execArgs, "--work-dir", v)
	}
	if v := strings.TrimSpace(opts.SocketPath); v != "" {
		execArgs = append(execArgs, "--socket", v)
	}
	for _, origin := range opts.AllowOrigins {
		if v := strings.TrimSpace(origin); v != "" {
			execArgs = append(execArgs, "--allow-origin", v)
		}
	}

	quoted := make([]string, 0, len(execArgs))
	for _, arg := range execArgs {
		quoted = append(quoted, quoteSystemdArg(arg))
	}

	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=Golemmus Hub Daemon\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n")
	b.WriteString("\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=notify\n")
	b.WriteString("ExecStart=")
	b.WriteString(strings.Join(quoted, " "))
	b.WriteString("\n")
	if envFile := strings.TrimSpace(opts.EnvFile); envFile != "" {
		optional := true
		if strings.HasPrefix(envFile, "-") {
			envFile = strings.TrimPrefix(envFile, "-")
		}
		if envFile != "" {
			b.WriteString("EnvironmentFile=")
			if optional {
				b.WriteString("-")
			}
			b.WriteString(quoteSystemdEnvFile(envFile))
			b.WriteString("\n")
		}
	}
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=3\n")
	b.WriteString("TimeoutStopSec=15\n")
	b.WriteString("KillSignal=SIGTERM\n")
	b.WriteString("\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String()
}

// quoteSystemdArg escapes an ExecStart argument according to systemd's
// command-line quoting rules (doubling '%' to prevent specifier expansion, and
// double-quoting any argument containing whitespace or special characters).
func quoteSystemdArg(arg string) string {
	escaped := strings.ReplaceAll(arg, "%", "%%")
	needsQuote := escaped == ""
	if !needsQuote {
		for _, r := range escaped {
			if r <= ' ' || r == '"' || r == '\'' || r == '\\' || r == ';' || r == '$' {
				needsQuote = true
				break
			}
		}
	}
	if !needsQuote {
		return escaped
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range escaped {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// quoteSystemdEnvFile quotes an EnvironmentFile path only when it contains
// whitespace or quotes, preserving systemd specifiers like %h.
func quoteSystemdEnvFile(path string) string {
	needsQuote := false
	for _, r := range path {
		if r <= ' ' || r == '"' || r == '\'' || r == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return path
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range path {
		if r == '\\' || r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp unit file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp unit file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp unit file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp unit file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("install unit file %s: %w", path, err)
	}
	cleanup = false
	return nil
}

func newServiceCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "service",
		Short:         "Install and manage the golemmus-hub systemd --user service",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newServicePrintCommand())
	cmd.AddCommand(newServiceInstallCommand())
	cmd.AddCommand(newServiceUninstallCommand())
	cmd.AddCommand(newServiceActionCommand("status", "Show systemd --user status for golemmus-hub.service"))
	cmd.AddCommand(newServiceActionCommand("start", "Start golemmus-hub.service via systemd --user"))
	cmd.AddCommand(newServiceActionCommand("stop", "Stop golemmus-hub.service via systemd --user"))
	cmd.AddCommand(newServiceActionCommand("restart", "Restart golemmus-hub.service via systemd --user"))
	cmd.AddCommand(newServiceLogsCommand())
	return cmd
}

func newServicePrintCommand() *cobra.Command {
	var opts serviceUnitOptions
	cmd := &cobra.Command{
		Use:           "print",
		Short:         "Render the systemd --user unit file to stdout without writing to disk",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, err := resolveServiceExecutable()
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), renderSystemdUnit(exe, opts))
			return err
		},
	}
	addServiceUnitFlags(cmd, &opts)
	return cmd
}

func newServiceInstallCommand() *cobra.Command {
	var (
		opts     serviceUnitOptions
		unitPath string
		noStart  bool
	)
	cmd := &cobra.Command{
		Use:           "install",
		Short:         "Install, enable, and start the golemmus-hub systemd --user service",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			exe, err := resolveServiceExecutable()
			if err != nil {
				return err
			}
			destPath := strings.TrimSpace(unitPath)
			if destPath == "" {
				destPath = defaultServiceUnitPath()
			}
			unitContent := renderSystemdUnit(exe, opts)
			if err := writeFileAtomic(destPath, []byte(unitContent), 0o644); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			runner := newServiceRunner()

			_, _ = fmt.Fprintf(out, "Installed systemd user unit: %s\n", destPath)

			if err := runner.Run(ctx, out, errOut, "systemctl", "--user", "daemon-reload"); err != nil {
				return fmt.Errorf("systemctl --user daemon-reload failed: %w", err)
			}
			if err := runner.Run(ctx, out, errOut, "systemctl", "--user", "enable", systemdUnitName); err != nil {
				return fmt.Errorf("systemctl --user enable %s failed: %w", systemdUnitName, err)
			}
			if !noStart {
				if err := runner.Run(ctx, out, errOut, "systemctl", "--user", "restart", systemdUnitName); err != nil {
					return fmt.Errorf("systemctl --user restart %s failed: %w", systemdUnitName, err)
				}
				_, _ = fmt.Fprintf(out, "Enabled and started %s.\n", systemdUnitName)
			} else {
				_, _ = fmt.Fprintf(out, "Enabled %s (skipped starting due to --no-start).\n", systemdUnitName)
			}

			if username := resolveCurrentUsername(); username != "" {
				if lingerOut, lingerErr := runner.Output(ctx, "loginctl", "show-user", username, "-p", "Linger", "--value"); lingerErr == nil {
					if strings.EqualFold(strings.TrimSpace(lingerOut), "no") {
						_, _ = fmt.Fprintf(out, "Note: user lingering is disabled. Run \"sudo loginctl enable-linger %s\" so golemmus-hub stays running after logout and starts on boot.\n", username)
					}
				}
			}
			return nil
		},
	}
	addServiceUnitFlags(cmd, &opts)
	cmd.Flags().StringVar(&unitPath, "unit-path", "", "Path to write the systemd unit file (default ~/.config/systemd/user/golemmus-hub.service)")
	cmd.Flags().BoolVar(&noStart, "no-start", false, "Install and enable the unit without starting or restarting it immediately")
	return cmd
}

func newServiceUninstallCommand() *cobra.Command {
	var unitPath string
	cmd := &cobra.Command{
		Use:           "uninstall",
		Short:         "Disable, stop, and remove the golemmus-hub systemd --user service",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			destPath := strings.TrimSpace(unitPath)
			if destPath == "" {
				destPath = defaultServiceUnitPath()
			}
			out := cmd.OutOrStdout()
			errOut := cmd.ErrOrStderr()
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			runner := newServiceRunner()

			// Best-effort disable --now; ignore error if service is already stopped or not loaded.
			_ = runner.Run(ctx, out, errOut, "systemctl", "--user", "disable", "--now", systemdUnitName)

			if err := os.Remove(destPath); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove unit file %s: %w", destPath, err)
			}
			if err := runner.Run(ctx, out, errOut, "systemctl", "--user", "daemon-reload"); err != nil {
				return fmt.Errorf("systemctl --user daemon-reload failed: %w", err)
			}
			_, _ = fmt.Fprintf(out, "Uninstalled %s (%s).\n", systemdUnitName, destPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&unitPath, "unit-path", "", "Path of the systemd unit file to remove (default ~/.config/systemd/user/golemmus-hub.service)")
	return cmd
}

func newServiceActionCommand(action, short string) *cobra.Command {
	return &cobra.Command{
		Use:           action,
		Short:         short,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			return newServiceRunner().Run(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), "systemctl", "--user", action, systemdUnitName)
		},
	}
}

func newServiceLogsCommand() *cobra.Command {
	var (
		lines  int
		follow bool
	)
	cmd := &cobra.Command{
		Use:           "logs",
		Short:         "View journalctl logs for golemmus-hub.service",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			jArgs := []string{"--user", "-u", systemdUnitName}
			if lines > 0 {
				jArgs = append(jArgs, "-n", strconv.Itoa(lines))
			}
			if follow {
				jArgs = append(jArgs, "-f")
			}
			return newServiceRunner().Run(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), "journalctl", jArgs...)
		},
	}
	cmd.Flags().IntVarP(&lines, "lines", "n", 50, "Number of recent log lines to show")
	cmd.Flags().BoolVarP(&follow, "follow", "f", true, "Follow new log output")
	return cmd
}
