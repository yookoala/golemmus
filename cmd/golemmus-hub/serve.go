package main

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/web"
)

const defaultPairingWebURL = "https://golemmus.github.io/app/"

func newServeCommand() *cobra.Command {
	var (
		opts         hub.DaemonOptions
		httpAddr     string
		allowOrigins []string
		staticDir    string
		enableWebRTC bool
		signalURL    string
		webrtcManual bool
		hubIDFlag    string
		webURL       string
		noQR         bool
	)
	cmd := &cobra.Command{
		Use:           "serve",
		Short:         "Run the hub daemon with the embedded Web UI, WebSocket bridge, and optional WebRTC transport",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			configToken, configWorkDir := hubConfigSettings()
			opts.ConfigToken = configToken
			if opts.WorkDir == "" {
				opts.WorkDir = configWorkDir
			}
			var webrtcCfg config.HubWebRTCConfig
			if cfg, err := config.Load(remoteConfigPath()); err == nil && cfg != nil {
				webrtcCfg = cfg.Hub.WebRTC
			}
			if strings.TrimSpace(signalURL) == "" {
				signalURL = strings.TrimSpace(webrtcCfg.SignalURL)
			}
			if strings.TrimSpace(hubIDFlag) == "" {
				hubIDFlag = strings.TrimSpace(webrtcCfg.HubID)
			}
			if enableWebRTC && signalURL == "" && !webrtcManual {
				return fmt.Errorf("--webrtc requires --signal <wss://...> (or hub.webrtc.signal_url in config) or --webrtc-manual")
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

				if enableWebRTC || webrtcManual {
					host, hostErr := web.NewWebRTCHost(web.WebRTCHostConfig{
						HubID:         hubIDFlag,
						ICEServers:    webrtcCfg.ICEServers,
						StreamHandler: d.ServeStream,
						Logger:        logger,
					})
					if hostErr != nil {
						return hostErr
					}
					defer host.Close()

					baseURL := strings.TrimSpace(webURL)
					if baseURL == "" {
						baseURL = defaultPairingWebURL
					}
					pairingURL := web.BuildPairingURL(baseURL, signalURL, host.HubID(), host.Fingerprint())
					out := cmd.OutOrStdout()
					_, _ = fmt.Fprintf(out, "WebRTC Hub ID:          %s\n", host.HubID())
					_, _ = fmt.Fprintf(out, "WebRTC DTLS SHA-256 FP: %s\n", host.Fingerprint())
					if signalURL != "" {
						_, _ = fmt.Fprintf(out, "WebRTC Pairing URL:     %s\n", pairingURL)
						if !noQR {
							if qrText, qrErr := web.RenderTerminalQR(pairingURL); qrErr == nil {
								_, _ = fmt.Fprintf(out, "\n%s\n", qrText)
							}
						}
						go func() {
							_ = host.RunSignalingClient(webCtx, signalURL)
						}()
					}
					if webrtcManual {
						_, _ = fmt.Fprintln(out, "WebRTC manual SDP mode active: paste a base64/JSON offer line on stdin:")
						go func() {
							scanner := bufio.NewScanner(cmd.InOrStdin())
							scanner.Buffer(make([]byte, 64*1024), 512*1024)
							for scanner.Scan() {
								if webCtx.Err() != nil {
									return
								}
								line := strings.TrimSpace(scanner.Text())
								if line == "" {
									continue
								}
								ans, ansErr := host.HandleManualOffer(webCtx, line)
								if ansErr != nil {
									_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "manual SDP error: %v\n", ansErr)
									continue
								}
								_, _ = fmt.Fprintf(out, "WebRTC Answer (copy to browser):\n%s\n", ans)
							}
						}()
					}
				}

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
	cmd.Flags().BoolVar(&enableWebRTC, "webrtc", false, "Enable WebRTC DataChannel transport for remote static Web UI clients")
	cmd.Flags().StringVar(&signalURL, "signal", "", "WebSocket signaling relay URL for --webrtc (e.g. wss://signal.example.com/ws)")
	cmd.Flags().BoolVar(&webrtcManual, "webrtc-manual", false, "Enable air-gapped copy-paste SDP offer/answer mode on stdin/stdout")
	cmd.Flags().StringVar(&hubIDFlag, "hub-id", "", "Override the persisted WebRTC hub ID")
	cmd.Flags().StringVar(&webURL, "web-url", defaultPairingWebURL, "Base Web UI URL for the printed #signal=...&hub=...&fp=... pairing link")
	cmd.Flags().BoolVar(&noQR, "no-qr", false, "Suppress printing the terminal QR code for the WebRTC pairing URL")
	cmd.Flags().StringVar(&opts.ProxyURL, "proxy-url", "", "Fetch the daemon's provider configuration from this proxy URL at startup")
	cmd.Flags().StringVar(&opts.ProxyAPIKey, "proxy-api-key", "", "Bearer key for the --proxy-url provider proxy")
	return cmd
}
