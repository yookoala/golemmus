package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/web"
	"github.com/yookoala/golemmus/pkg/wire"
)

func dialAuthenticatedHub(socketPath, flagToken string) (net.Conn, *bufio.Reader, error) {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		socketPath = hub.DefaultSocketPath()
	}
	conn, err := dialUnixSocket(socketPath)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to hub socket %s: %w", socketPath, err)
	}
	configToken, _ := hubConfigSettings()
	token, err := hub.ResolveToken(flagToken, configToken)
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("resolve hub token: %w", err)
	}
	reader, err := authenticateBridgeConn(conn, token)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, reader, nil
}

func newPairCommand() *cobra.Command {
	var (
		socketPath string
		token      string
		webURL     string
		ttl        time.Duration
		userID     string
		label      string
		noQR       bool
	)
	cmd := &cobra.Command{
		Use:           "pair",
		Short:         "Generate a one-time pairing URL and QR code for a Web UI client",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, reader, err := dialAuthenticatedHub(socketPath, token)
			if err != nil {
				return err
			}
			defer conn.Close()

			params := wire.PairCreateParams{
				TTLSeconds: int(ttl.Seconds()),
				UserID:     userID,
				Label:      label,
				WebURL:     webURL,
			}
			resp, err := sendHubRPC(conn, reader, "pair-create-1", wire.MethodPairCreate, params)
			if err != nil {
				return err
			}
			var res wire.PairCreateResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				return fmt.Errorf("decode pair_create result: %w", err)
			}

			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Pairing Code: %s\n", res.Code)
			_, _ = fmt.Fprintf(out, "Expires:      %s\n", res.ExpiresAt.Local().Format(time.RFC3339))
			if res.PairingURL != "" {
				_, _ = fmt.Fprintf(out, "Pairing URL:  %s\n", res.PairingURL)
			}
			if res.WSURL != "" && res.WSURL != res.PairingURL {
				_, _ = fmt.Fprintf(out, "Local WS URL: %s\n", res.WSURL)
			}
			qrTarget := res.PairingURL
			if qrTarget == "" {
				qrTarget = res.WSURL
			}
			if !noQR && qrTarget != "" {
				if qrText, qrErr := web.RenderTerminalQR(qrTarget); qrErr == nil {
					_, _ = fmt.Fprintf(out, "\n%s\n", qrText)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	cmd.Flags().StringVar(&webURL, "web-url", "", "Override the base Web UI URL for the pairing link")
	cmd.Flags().DurationVar(&ttl, "ttl", hub.DefaultPairingCodeTTL, "Pairing code lifetime (up to 30m)")
	cmd.Flags().StringVar(&userID, "user", "", "User ID to assign to the paired device")
	cmd.Flags().StringVar(&label, "label", "", "Friendly device label (e.g. 'Chrome on Android')")
	cmd.Flags().BoolVar(&noQR, "no-qr", false, "Suppress printing the terminal QR code")
	return cmd
}

func newApproveCommand() *cobra.Command {
	var (
		socketPath string
		token      string
		userID     string
		label      string
	)
	cmd := &cobra.Command{
		Use:           "approve <verify-code>",
		Short:         "Approve a pending Web UI pairing request by its 6-digit verification code",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, reader, err := dialAuthenticatedHub(socketPath, token)
			if err != nil {
				return err
			}
			defer conn.Close()

			resp, err := sendHubRPC(conn, reader, "pair-approve-1", wire.MethodPairApprove, wire.PairApproveParams{
				Code:   args[0],
				UserID: userID,
				Label:  label,
			})
			if err != nil {
				return err
			}
			var res wire.PairApproveResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				return fmt.Errorf("decode pair_approve result: %w", err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Approved device %s (%s) for user %s\n", res.Device.Name, res.Device.ID, res.Device.UserID)
			return nil
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	cmd.Flags().StringVar(&userID, "user", "", "Override user ID for the paired device")
	cmd.Flags().StringVar(&label, "label", "", "Override device label")
	return cmd
}

func newDenyCommand() *cobra.Command {
	var (
		socketPath string
		token      string
	)
	cmd := &cobra.Command{
		Use:           "deny <verify-code>",
		Short:         "Deny a pending Web UI pairing request",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, reader, err := dialAuthenticatedHub(socketPath, token)
			if err != nil {
				return err
			}
			defer conn.Close()

			if _, err := sendHubRPC(conn, reader, "pair-deny-1", wire.MethodPairDeny, wire.PairDenyParams{
				Code: args[0],
			}); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Denied pairing request %s\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	return cmd
}

func newDevicesCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "devices",
		Short: "Manage paired Web UI devices",
	}
	cmd.AddCommand(newDevicesListCommand())
	cmd.AddCommand(newDevicesRevokeCommand())
	return cmd
}

func newDevicesListCommand() *cobra.Command {
	var (
		socketPath     string
		token          string
		includeRevoked bool
	)
	cmd := &cobra.Command{
		Use:           "list",
		Short:         "List paired devices",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, reader, err := dialAuthenticatedHub(socketPath, token)
			if err != nil {
				return err
			}
			defer conn.Close()

			resp, err := sendHubRPC(conn, reader, "devices-list-1", wire.MethodDevicesList, wire.DevicesListParams{
				IncludeRevoked: includeRevoked,
			})
			if err != nil {
				return err
			}
			var res wire.DevicesListResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				return fmt.Errorf("decode devices_list result: %w", err)
			}
			out := cmd.OutOrStdout()
			if len(res.Devices) == 0 {
				_, _ = fmt.Fprintln(out, "No paired devices.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tNAME\tUSER\tLAST USED\tSTATUS")
			for _, dev := range res.Devices {
				status := "active"
				if dev.RevokedAt != nil {
					status = "revoked"
				}
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
					dev.ID,
					dev.Name,
					dev.UserID,
					dev.LastUsedAt.Local().Format(time.RFC3339),
					status,
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	cmd.Flags().BoolVar(&includeRevoked, "all", false, "Include revoked devices")
	return cmd
}

func newDevicesRevokeCommand() *cobra.Command {
	var (
		socketPath string
		token      string
	)
	cmd := &cobra.Command{
		Use:           "revoke <device-id>",
		Short:         "Revoke a paired device token and disconnect its active sessions",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			conn, reader, err := dialAuthenticatedHub(socketPath, token)
			if err != nil {
				return err
			}
			defer conn.Close()

			resp, err := sendHubRPC(conn, reader, "devices-revoke-1", wire.MethodDevicesRevoke, wire.DevicesRevokeParams{
				DeviceID: args[0],
			})
			if err != nil {
				return err
			}
			var res wire.DevicesRevokeResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				return fmt.Errorf("decode devices_revoke result: %w", err)
			}
			if !res.Revoked {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Device %s was not active or not found.\n", args[0])
				return nil
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Revoked device %s (disconnected %d active connection(s))\n", args[0], res.Disconnected)
			return nil
		},
	}
	cmd.Flags().StringVar(&socketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	return cmd
}
