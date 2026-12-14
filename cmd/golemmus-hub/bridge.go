package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/wire"
)

type bridgeOptions struct {
	SocketPath  string
	Token       string
	NoAutostart bool
}

func newBridgeCommand() *cobra.Command {
	var opts bridgeOptions
	cmd := &cobra.Command{
		Use:   "bridge",
		Short: "Proxy stdio JSON-RPC to the local hub daemon Unix socket",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBridge(cmd.Context(), opts, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&opts.SocketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&opts.Token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	cmd.Flags().BoolVar(&opts.NoAutostart, "no-autostart", false, "Fail instead of starting a detached hub daemon when the socket is unreachable")
	return cmd
}

func runBridge(ctx context.Context, opts bridgeOptions, in io.Reader, out io.Writer) error {
	socketPath := opts.SocketPath
	if socketPath == "" {
		socketPath = hub.DefaultSocketPath()
	}
	configToken, _ := hubConfigSettings()
	token, err := hub.ResolveToken(opts.Token, configToken)
	if err != nil {
		return fmt.Errorf("bridge: resolve hub token: %w", err)
	}

	conn, err := dialOrAutostartHub(ctx, socketPath, opts.NoAutostart)
	if err != nil {
		return err
	}
	defer conn.Close()

	reader, err := authenticateBridgeConn(conn, token)
	if err != nil {
		return err
	}

	return proxyBridgeStreams(ctx, conn, reader, in, out)
}

func dialOrAutostartHub(ctx context.Context, socketPath string, noAutostart bool) (net.Conn, error) {
	conn, err := dialUnixSocket(socketPath)
	if err == nil {
		return conn, nil
	}
	if noAutostart {
		return nil, fmt.Errorf("bridge: connect to hub socket %s: %w", socketPath, err)
	}

	if spawnErr := spawnDetachedHub(socketPath); spawnErr != nil {
		// Another concurrent bridge may have started the hub; retry dialing
		// briefly before surfacing the spawn error.
		if retryConn, retryErr := waitForHubSocket(ctx, socketPath, 2*time.Second); retryErr == nil {
			return retryConn, nil
		}
		return nil, fmt.Errorf("bridge: start hub daemon: %w", spawnErr)
	}

	conn, err = waitForHubSocket(ctx, socketPath, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("bridge: hub daemon did not become ready at %s: %w", socketPath, err)
	}
	return conn, nil
}

func dialUnixSocket(socketPath string) (net.Conn, error) {
	return net.DialTimeout("unix", socketPath, 2*time.Second)
}

func waitForHubSocket(ctx context.Context, socketPath string, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		conn, err := dialUnixSocket(socketPath)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func spawnDetachedHub(socketPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate golemmus-hub executable: %w", err)
	}
	hubDir := filepath.Dir(socketPath)
	if err := os.MkdirAll(hubDir, 0700); err != nil {
		return fmt.Errorf("create hub directory: %w", err)
	}
	logPath := filepath.Join(hubDir, "hub.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open hub log: %w", err)
	}
	defer logFile.Close()

	cmd := exec.Command(exe, "--socket", socketPath, "--exit-when-idle")
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Release the detached daemon so it survives this bridge process exiting.
	_ = cmd.Process.Release()
	return nil
}

func authenticateBridgeConn(conn net.Conn, token string) (*bufio.Reader, error) {
	params, err := json.Marshal(wire.AuthParams{Token: token})
	if err != nil {
		return nil, fmt.Errorf("bridge: marshal auth params: %w", err)
	}
	req := wire.Request{
		ID:     "bridge-auth",
		Method: wire.MethodAuth,
		Params: params,
	}
	frame, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("bridge: marshal auth request: %w", err)
	}
	frame = append(frame, '\n')
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetDeadline(time.Time{})

	if _, err := conn.Write(frame); err != nil {
		return nil, fmt.Errorf("bridge: write auth frame: %w", err)
	}
	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("bridge: read auth response: %w", err)
	}
	var resp wire.Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, fmt.Errorf("bridge: decode auth response: %w", err)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("bridge: hub authentication failed: %s", resp.Error)
	}
	var authRes wire.AuthResult
	if len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, &authRes); err != nil {
			return nil, fmt.Errorf("bridge: decode auth result: %w", err)
		}
		if !authRes.OK {
			return nil, errors.New("bridge: hub authentication rejected")
		}
	}
	return reader, nil
}

func proxyBridgeStreams(ctx context.Context, conn net.Conn, reader *bufio.Reader, in io.Reader, out io.Writer) error {
	done := make(chan struct{}, 2)

	// Client stdin -> hub Unix socket.
	go func() {
		_, _ = io.Copy(conn, in)
		if unixConn, ok := conn.(*net.UnixConn); ok {
			_ = unixConn.CloseWrite()
		}
		done <- struct{}{}
	}()

	// Hub Unix socket -> client stdout.
	go func() {
		_, _ = io.Copy(out, reader)
		done <- struct{}{}
	}()

	select {
	case <-ctx.Done():
	case <-done:
	}
	// Closing conn unblocks the other copy goroutine and detaches cleanly
	// from the hub without sending a shutdown RPC.
	_ = conn.Close()
	return nil
}
