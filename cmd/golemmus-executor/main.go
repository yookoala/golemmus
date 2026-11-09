package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/executor"
)

var (
	versionTag string
	commitHash string

	executorExecutable = os.Executable
)

const defaultIdleTimeout = 30 * time.Minute

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newRootCommand().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           "golemmus-executor",
		Short:         "Golemmus remote workspace executor",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newVersionCommand(), newDaemonCommand(), newBridgeCommand())
	return root
}

func currentVersion() string {
	return resolveVersion(versionTag, commitHash, debug.ReadBuildInfo)
}

func resolveVersion(tag, commit string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	tag = strings.TrimSpace(tag)
	commit = strings.TrimSpace(commit)
	if (tag == "" || commit == "") && readBuildInfo != nil {
		if info, ok := readBuildInfo(); ok && info != nil {
			if commit == "" {
				for _, setting := range info.Settings {
					if setting.Key == "vcs.revision" {
						commit = strings.TrimSpace(setting.Value)
						if len(commit) > 7 {
							commit = commit[:7]
						}
						break
					}
				}
			}
			if tag == "" {
				buildVersion := strings.TrimSpace(info.Main.Version)
				if buildVersion != "" && buildVersion != "(devel)" && !strings.HasPrefix(buildVersion, "v0.0.0-") && !isGoPseudoVersion(buildVersion) {
					tag = buildVersion
				}
			}
		}
	}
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

func isGoPseudoVersion(version string) bool {
	for _, marker := range []string{"-0.", ".0."} {
		index := strings.LastIndex(version, marker)
		if index < 0 {
			continue
		}
		suffix := version[index+len(marker):]
		if metadata := strings.IndexByte(suffix, '+'); metadata >= 0 {
			suffix = suffix[:metadata]
		}
		parts := strings.SplitN(suffix, "-", 2)
		if len(parts) != 2 || len(parts[0]) != 14 || len(parts[1]) < 7 {
			continue
		}
		valid := true
		for _, digit := range parts[0] {
			if digit < '0' || digit > '9' {
				valid = false
				break
			}
		}
		for _, character := range parts[1] {
			if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
				valid = false
				break
			}
		}
		if valid {
			return true
		}
	}
	return false
}

func newVersionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the executor version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), currentVersion())
			return err
		},
	}
}

func newDaemonCommand() *cobra.Command {
	var socket string
	var idleTimeout time.Duration
	command := &cobra.Command{
		Use:   "daemon",
		Short: "Run the remote executor daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDaemon(cmd.Context(), socket, idleTimeout)
		},
	}
	command.Flags().StringVar(&socket, "socket", defaultSocketPath(), "Unix domain socket path")
	command.Flags().DurationVar(&idleTimeout, "idle-timeout", defaultIdleTimeout, "Exit after this long with no clients or active commands (0 disables)")
	return command
}

func newBridgeCommand() *cobra.Command {
	var socket string
	var idleTimeout time.Duration
	command := &cobra.Command{
		Use:   "bridge",
		Short: "Proxy stdin/stdout to the executor daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			conn, err := ensureDaemon(cmd.Context(), socket, idleTimeout)
			if err != nil {
				return err
			}
			defer conn.Close()
			return proxyStdio(conn, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	command.Flags().StringVar(&socket, "socket", defaultSocketPath(), "Unix domain socket path")
	command.Flags().DurationVar(&idleTimeout, "idle-timeout", defaultIdleTimeout, "Daemon idle timeout when bridge starts it")
	return command
}

func defaultSocketPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".local", "share", "golemmus", "executor", "executor.sock")
	}
	return filepath.Join(home, ".local", "share", "golemmus", "executor", "executor.sock")
}

func runDaemon(ctx context.Context, socket string, idleTimeout time.Duration) error {
	path, err := expandSocketPath(socket)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("create executor socket directory: %w", err)
	}
	if isDefaultSocketPath(path) {
		if err := os.Chmod(filepath.Dir(path), 0700); err != nil {
			return fmt.Errorf("secure executor socket directory: %w", err)
		}
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to replace non-socket path %s", path)
		}
		if _, pingErr := pingSocket(ctx, path); pingErr == nil {
			return fmt.Errorf("executor daemon is already listening at %s", path)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale executor socket: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect executor socket path: %w", err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("listen on executor socket: %w", err)
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(path)
	}()
	if err := os.Chmod(path, 0600); err != nil {
		return fmt.Errorf("secure executor socket: %w", err)
	}
	daemon := executor.NewDaemon(currentVersion(), idleTimeout)
	defer daemon.Close()
	if err := daemon.ServeListener(ctx, listener); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func isDefaultSocketPath(path string) bool {
	defaultPath, err := filepath.Abs(defaultSocketPath())
	if err != nil {
		return false
	}
	absolutePath, err := filepath.Abs(path)
	return err == nil && filepath.Clean(absolutePath) == filepath.Clean(defaultPath)
}

func ensureDaemon(ctx context.Context, socket string, idleTimeout time.Duration) (net.Conn, error) {
	path, err := expandSocketPath(socket)
	if err != nil {
		return nil, err
	}
	if _, err := pingSocket(ctx, path); err == nil {
		return dialSocket(ctx, path)
	}
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace non-socket path %s", path)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("remove stale executor socket: %w", err)
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("inspect executor socket path: %w", statErr)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create executor socket directory: %w", err)
	}
	if err := startBackgroundDaemon(path, idleTimeout); err != nil {
		return nil, err
	}
	deadline := time.NewTimer(5 * time.Second)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer deadline.Stop()
	defer ticker.Stop()
	var lastErr error
	for {
		_, pingErr := pingSocket(ctx, path)
		if pingErr == nil {
			return dialSocket(ctx, path)
		}
		lastErr = pingErr
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("executor daemon did not start at %s: %w", path, lastErr)
		case <-ticker.C:
		}
	}
}

func pingSocket(ctx context.Context, path string) (executor.PingResult, error) {
	connectCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	conn, err := dialSocket(connectCtx, path)
	if err != nil {
		return executor.PingResult{}, err
	}
	dialer := func(context.Context) (io.ReadWriteCloser, error) { return conn, nil }
	client, ping, err := executor.ConnectRemote(connectCtx, dialer)
	if err != nil {
		_ = conn.Close()
		return executor.PingResult{}, err
	}
	_ = client.Close()
	if ping.Version != currentVersion() {
		return executor.PingResult{}, fmt.Errorf("executor daemon version mismatch: running %q, need %q", ping.Version, currentVersion())
	}
	return ping, nil
}

func dialSocket(ctx context.Context, path string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}

func startBackgroundDaemon(socket string, idleTimeout time.Duration) error {
	executable, err := executorExecutable()
	if err != nil {
		return fmt.Errorf("locate executor binary: %w", err)
	}
	command := exec.Command(executable, "daemon", "--socket", socket, "--idle-timeout", idleTimeout.String())
	command.Stdin = nil
	command.Stdout = nil
	command.Stderr = nil
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return fmt.Errorf("start executor daemon: %w", err)
	}
	if err := command.Process.Release(); err != nil {
		return fmt.Errorf("detach executor daemon: %w", err)
	}
	return nil
}

func proxyStdio(conn net.Conn, input io.Reader, output io.Writer) error {
	copyInput := make(chan error, 1)
	copyOutput := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, input)
		if closeWriter, ok := conn.(interface{ CloseWrite() error }); ok {
			if closeErr := closeWriter.CloseWrite(); err == nil {
				err = closeErr
			}
		}
		copyInput <- err
	}()
	go func() {
		_, err := io.Copy(output, conn)
		copyOutput <- err
	}()
	select {
	case err := <-copyOutput:
		_ = conn.Close()
		if errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	case err := <-copyInput:
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
			_ = conn.Close()
			return err
		}
		outputErr := <-copyOutput
		_ = conn.Close()
		if errors.Is(outputErr, io.ErrClosedPipe) || errors.Is(outputErr, net.ErrClosed) {
			return nil
		}
		return outputErr
	}
}

func expandSocketPath(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}
