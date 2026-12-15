package main

import (
	"context"
	"log/slog"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/web"
)

func newServeCommand() *cobra.Command {
	var (
		opts         hub.DaemonOptions
		httpAddr     string
		allowOrigins []string
		staticDir    string
	)
	cmd := &cobra.Command{
		Use:           "serve",
		Short:         "Run the hub daemon with the embedded Web UI and WebSocket bridge",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			configToken, configWorkDir := hubConfigSettings()
			opts.ConfigToken = configToken
			if opts.WorkDir == "" {
				opts.WorkDir = configWorkDir
			}
			logger := opts.Logger
			if logger == nil {
				logger = slog.Default()
			}
			opts.OnServe = func(ctx context.Context, d *hub.Daemon) error {
				webSrv, err := web.NewServer(web.Config{
					ListenAddr:    httpAddr,
					AllowOrigins:  allowOrigins,
					StaticDir:     staticDir,
					StreamHandler: d.ServeStream,
					Logger:        logger,
				})
				if err != nil {
					return err
				}
				webCtx, webCancel := context.WithCancel(ctx)
				defer webCancel()
				go func() {
					select {
					case <-d.Done():
						webCancel()
					case <-webCtx.Done():
					}
				}()
				return webSrv.ListenAndServe(webCtx)
			}
			return hub.ServeDaemon(cmd.Context(), opts)
		},
	}

	cmd.Flags().StringVar(&httpAddr, "http", web.DefaultListenAddr, "HTTP listen address for Web UI and /ws bridge")
	cmd.Flags().StringVar(&opts.SocketPath, "socket", "", "Unix socket path (default ~/.local/share/golemmus/hub/hub.sock)")
	cmd.Flags().StringVar(&opts.Token, "token", "", "Authentication token (overrides config hub.token and the token file)")
	cmd.Flags().StringVar(&opts.WorkDir, "work-dir", "", "Hub default session directory")
	cmd.Flags().DurationVar(&opts.IdleTimeout, "idle-timeout", 0, "Exit after this long with no connections (0 disables)")
	cmd.Flags().DurationVar(&opts.DetachGrace, "detach-grace", hub.DefaultDetachGrace, "How long an idle, unattached session runtime stays warm in memory before eviction")
	cmd.Flags().StringSliceVar(&allowOrigins, "allow-origin", nil, "Additional allowed WebSocket Origin host/URL patterns (repeatable)")
	cmd.Flags().StringVar(&staticDir, "static-dir", "", "Serve static Web UI files from this directory instead of embedded assets")
	cmd.Flags().StringVar(&opts.ProxyURL, "proxy-url", "", "Fetch the daemon's provider configuration from this proxy URL at startup")
	cmd.Flags().StringVar(&opts.ProxyAPIKey, "proxy-api-key", "", "Bearer key for the --proxy-url provider proxy")
	return cmd
}
