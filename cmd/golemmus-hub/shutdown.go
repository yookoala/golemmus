package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/wire"
)

type shutdownOptions struct {
	SocketPath string
	Token      string
	IfIdle     bool
	AsJSON     bool
}

type shutdownReport struct {
	Running      bool   `json:"running"`
	Busy         bool   `json:"busy,omitempty"`
	BusySessions int    `json:"busy_sessions,omitempty"`
	Shutdown     bool   `json:"shutdown"`
	Message      string `json:"message,omitempty"`
}

func newShutdownCommand() *cobra.Command {
	var opts shutdownOptions
	cmd := &cobra.Command{
		Use:   "shutdown",
		Short: "Gracefully shut down a running golemmus-hub daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			report, err := runShutdown(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if opts.AsJSON {
				encoded, err := json.Marshal(report)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), string(encoded))
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), report.Message)
			return err
		},
	}
	cmd.Flags().StringVar(&opts.SocketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&opts.Token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	cmd.Flags().BoolVar(&opts.IfIdle, "if-idle", false, "Only shut down if no sessions are currently active or attached")
	cmd.Flags().BoolVar(&opts.AsJSON, "json", false, "Output shutdown status as JSON")
	return cmd
}

func runShutdown(ctx context.Context, opts shutdownOptions) (shutdownReport, error) {
	socketPath := strings.TrimSpace(opts.SocketPath)
	if socketPath == "" {
		socketPath = hub.DefaultSocketPath()
	}

	conn, err := dialUnixSocket(socketPath)
	if err != nil {
		return shutdownReport{
			Running:  false,
			Shutdown: false,
			Message:  "golemmus-hub daemon is not running",
		}, nil
	}
	defer conn.Close()

	configToken, _ := hubConfigSettings()
	token, err := hub.ResolveToken(opts.Token, configToken)
	if err != nil {
		return shutdownReport{}, fmt.Errorf("shutdown: resolve hub token: %w", err)
	}

	reader, err := authenticateBridgeConn(conn, token)
	if err != nil {
		return shutdownReport{}, fmt.Errorf("shutdown: %w", err)
	}

	if opts.IfIdle {
		busyCount, err := countBusySessions(conn, reader)
		if err != nil {
			return shutdownReport{}, fmt.Errorf("shutdown: check active sessions: %w", err)
		}
		if busyCount > 0 {
			return shutdownReport{
				Running:      true,
				Busy:         true,
				BusySessions: busyCount,
				Shutdown:     false,
				Message:      fmt.Sprintf("golemmus-hub daemon has %d active session(s); skipping shutdown", busyCount),
			}, nil
		}
	}

	if _, err := sendHubRPC(conn, reader, "shutdown-req", wire.MethodShutdown, nil); err != nil {
		return shutdownReport{}, fmt.Errorf("shutdown: %w", err)
	}
	_ = conn.Close()

	waitForSocketClose(ctx, socketPath, 3*time.Second)

	return shutdownReport{
		Running:  true,
		Shutdown: true,
		Message:  "golemmus-hub daemon shut down",
	}, nil
}

func countBusySessions(conn net.Conn, reader *bufio.Reader) (int, error) {
	resp, err := sendHubRPC(conn, reader, "shutdown-sessions-list", wire.MethodSessionsList, wire.SessionsListParams{})
	if err != nil {
		if strings.Contains(err.Error(), "requires a hub with session persistence") {
			return 0, nil
		}
		return 0, err
	}
	var sessions []wire.SessionRuntimeInfo
	if len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, &sessions); err != nil {
			return 0, fmt.Errorf("decode sessions_list result: %w", err)
		}
	}
	busy := 0
	for _, s := range sessions {
		if s.Live || s.State == wire.SessionStateRunning || s.State == wire.SessionStateAttached {
			busy++
		}
	}
	return busy, nil
}

func sendHubRPC(conn net.Conn, reader *bufio.Reader, id, method string, params any) (wire.Response, error) {
	var rawParams json.RawMessage
	if params != nil {
		encoded, err := json.Marshal(params)
		if err != nil {
			return wire.Response{}, fmt.Errorf("marshal %s params: %w", method, err)
		}
		rawParams = encoded
	}
	req := wire.Request{
		ID:     id,
		Method: method,
		Params: rawParams,
	}
	frame, err := json.Marshal(req)
	if err != nil {
		return wire.Response{}, fmt.Errorf("marshal %s request: %w", method, err)
	}
	frame = append(frame, '\n')
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetDeadline(time.Time{})

	if _, err := conn.Write(frame); err != nil {
		return wire.Response{}, fmt.Errorf("write %s request: %w", method, err)
	}
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return wire.Response{}, fmt.Errorf("read %s response: %w", method, err)
		}
		var resp wire.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		if resp.ID != id {
			// Skip unsolicited notifications.
			continue
		}
		if resp.Error != "" {
			return resp, fmt.Errorf("%s failed: %s", method, resp.Error)
		}
		return resp, nil
	}
}

func waitForSocketClose(ctx context.Context, socketPath string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		c, err := net.DialTimeout("unix", socketPath, 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}
