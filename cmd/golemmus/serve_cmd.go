package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/web"
	"github.com/yookoala/golemmus/pkg/wire"
)

func newServeCommand() *cobra.Command {
	var (
		httpAddr     string
		hubAddr      string
		dirFlag      string
		tokenFlag    string
		allowOrigins []string
		staticDir    string
	)
	cmd := &cobra.Command{
		Use:           "serve",
		Short:         "Serve the Golemmus Web UI proxied to a local or remote hub",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServeGateway(cmd.Context(), serveGatewayOptions{
				HTTPAddr:     httpAddr,
				HubAddr:      hubAddr,
				Dir:          dirFlag,
				Token:        tokenFlag,
				AllowOrigins: allowOrigins,
				StaticDir:    staticDir,
				Logger:       slog.Default(),
			})
		},
	}

	cmd.Flags().StringVar(&httpAddr, "http", web.DefaultListenAddr, "HTTP listen address for Web UI and /ws gateway")
	cmd.Flags().StringVar(&hubAddr, "hub", "", "Target hub (unix socket path, host:port, ssh://[user@]host[:port][/path], or hub.remotes preset; defaults to local semi-persistent hub)")
	cmd.Flags().StringVar(&dirFlag, "dir", "", "Default session directory when auto-starting a local hub")
	cmd.Flags().StringVar(&tokenFlag, "token", "", "Authentication token for SSH gateway mode (overrides config hub.token and the token file)")
	cmd.Flags().StringSliceVar(&allowOrigins, "allow-origin", nil, "Additional allowed WebSocket Origin host/URL patterns (repeatable)")
	cmd.Flags().StringVar(&staticDir, "static-dir", "", "Serve static Web UI files from this directory instead of embedded assets")
	return cmd
}

type serveGatewayOptions struct {
	HTTPAddr     string
	HubAddr      string
	Dir          string
	Token        string
	AllowOrigins []string
	StaticDir    string
	Logger       *slog.Logger
}

func runServeGateway(ctx context.Context, opts serveGatewayOptions) error {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	cfg, err := config.Load(filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus", "config.yaml"))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("load config: %w", err)
	}

	sshTarget, localAddr, err := resolveServeHubTarget(opts.HubAddr, opts.Dir, cfg)
	if err != nil {
		return err
	}

	var handler web.StreamHandler
	if sshTarget != nil {
		configToken := ""
		if cfg != nil {
			configToken = cfg.Hub.Token
		}
		token, tokenErr := hub.ResolveToken(opts.Token, configToken)
		if tokenErr != nil {
			return fmt.Errorf("resolve gateway token: %w", tokenErr)
		}
		target := *sshTarget
		handler = func(clientStream io.ReadWriteCloser) {
			serveSSHGatewayStream(ctx, logger, clientStream, target, token)
		}
	} else {
		if localAddr == "" {
			workDir := strings.TrimSpace(opts.Dir)
			if workDir == "" {
				if cwd, cwdErr := os.Getwd(); cwdErr == nil {
					workDir = cwd
				}
			}
			transport, startErr := startOrConnectLocalHub(ctx, logger, workDir, "", "", config.HubModeSemiPersistent)
			if startErr != nil {
				return fmt.Errorf("connect or start local hub: %w", startErr)
			}
			localAddr = transport.address
			// Keep the anchor connection open for the lifetime of `golemmus serve`
			// so an auto-started `--exit-when-idle` local hub stays alive.
			defer func() { _ = transport.Close() }()
		}
		addr := localAddr
		handler = func(clientStream io.ReadWriteCloser) {
			serveLocalGatewayStream(logger, clientStream, addr)
		}
	}

	srv, err := web.NewServer(web.Config{
		ListenAddr:    opts.HTTPAddr,
		AllowOrigins:  opts.AllowOrigins,
		StaticDir:     opts.StaticDir,
		StreamHandler: handler,
		Logger:        logger,
	})
	if err != nil {
		return err
	}
	return srv.ListenAndServe(ctx)
}

func resolveServeHubTarget(rawHub, flagDir string, cfg *config.Config) (*sshHubTarget, string, error) {
	rawHub = strings.TrimSpace(rawHub)
	flagDir = strings.TrimSpace(flagDir)
	if rawHub == "" {
		return nil, "", nil
	}
	if cfg != nil && cfg.Hub.Remotes != nil {
		if preset, ok := cfg.Hub.Remotes[rawHub]; ok {
			t := sshHubTarget{
				PresetName: rawHub,
				Host:       strings.TrimSpace(preset.Host),
				User:       strings.TrimSpace(preset.User),
				Port:       preset.Port,
				KeyFile:    strings.TrimSpace(preset.KeyFile),
				Dir:        strings.TrimSpace(preset.Dir),
			}
			if flagDir != "" {
				t.Dir = flagDir
			}
			if err := validateSSHGatewayTarget(t); err != nil {
				return nil, "", err
			}
			return &t, "", nil
		}
	}
	if parsed, isSSH, parseErr := parseSSHHubURI(rawHub); isSSH {
		if parseErr != nil {
			return nil, "", parseErr
		}
		if flagDir != "" {
			parsed.Dir = flagDir
		}
		if err := validateSSHGatewayTarget(parsed); err != nil {
			return nil, "", err
		}
		return &parsed, "", nil
	}
	return nil, rawHub, nil
}

func validateSSHGatewayTarget(target sshHubTarget) error {
	if err := validateSSHField("host", target.Host, true); err != nil {
		return err
	}
	if err := validateSSHField("user", target.User, false); err != nil {
		return err
	}
	if target.KeyFile != "" {
		trimmed := strings.TrimSpace(target.KeyFile)
		if strings.HasPrefix(trimmed, "-") {
			return fmt.Errorf("SSH key_file %q must not start with '-'", trimmed)
		}
		if strings.ContainsAny(trimmed, "\r\n\x00") {
			return fmt.Errorf("SSH key_file %q contains invalid control characters", trimmed)
		}
	}
	if target.Port < 0 || target.Port > 65535 {
		return fmt.Errorf("SSH port %d out of valid range (1-65535)", target.Port)
	}
	return nil
}

func dialRawHubAddress(address string) (net.Conn, error) {
	network := "unix"
	if strings.Contains(address, ":") && !strings.Contains(address, "/") {
		network = "tcp"
	}
	return net.DialTimeout(network, address, 5*time.Second)
}

func serveLocalGatewayStream(logger *slog.Logger, clientStream io.ReadWriteCloser, address string) {
	defer clientStream.Close()
	hubConn, err := dialRawHubAddress(address)
	if err != nil {
		logger.Warn("web gateway failed to dial hub", "address", address, "error", err)
		reportGatewayDialError(clientStream, address, err)
		return
	}
	defer hubConn.Close()
	proxyBidirectional(clientStream, clientStream, hubConn)
}

func reportGatewayDialError(stream io.ReadWriteCloser, address string, dialErr error) {
	reader := bufio.NewReader(stream)
	timer := time.AfterFunc(2*time.Second, func() {
		_ = stream.Close()
	})
	defer timer.Stop()

	reqID := ""
	if line, err := reader.ReadBytes('\n'); err == nil {
		var req wire.Request
		if json.Unmarshal(line, &req) == nil {
			reqID = req.ID
		}
	}
	writeGatewayResponse(stream, wire.Response{
		ID:    reqID,
		Error: fmt.Sprintf("hub unavailable at %s: %v", address, dialErr),
	})
}

func serveSSHGatewayStream(ctx context.Context, logger *slog.Logger, clientStream io.ReadWriteCloser, target sshHubTarget, token string) {
	defer clientStream.Close()

	reader, ok := authenticateGatewayClient(clientStream, token)
	if !ok {
		return
	}

	args := buildSSHBridgeArgs(target)
	cmd := sshCommandFactory(args)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		logger.Warn("ssh gateway stdin pipe failed", "host", target.Host, "error", err)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		logger.Warn("ssh gateway stdout pipe failed", "host", target.Host, "error", err)
		return
	}
	stderrWriter := newSwitchableStderrWriter(nil, logger)
	stderrWriter.SetQuiet()
	cmd.Stderr = stderrWriter

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		logger.Warn("ssh gateway start failed", "host", target.Host, "error", err)
		return
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	remote := &stdioConn{
		stdin:  stdin,
		stdout: stdout,
		onClose: func() error {
			select {
			case <-waitDone:
				return nil
			case <-time.After(sshCloseWait):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-waitDone
				return nil
			}
		},
	}
	defer remote.Close()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = remote.Close()
			_ = clientStream.Close()
		case <-done:
		}
	}()
	defer close(done)

	proxyBidirectional(reader, clientStream, remote)
}

func authenticateGatewayClient(stream io.ReadWriteCloser, token string) (*bufio.Reader, bool) {
	reader := bufio.NewReader(stream)
	timer := time.AfterFunc(hub.AuthHandshakeTimeout, func() {
		_ = stream.Close()
	})
	defer timer.Stop()

	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, false
	}
	var req wire.Request
	if err := json.Unmarshal(line, &req); err != nil {
		writeGatewayResponse(stream, wire.Response{Error: "authentication failed"})
		return nil, false
	}
	var params wire.AuthParams
	tokenOK := req.Method == wire.MethodAuth &&
		json.Unmarshal(req.Params, &params) == nil &&
		subtle.ConstantTimeCompare([]byte(params.Token), []byte(token)) == 1
	if !tokenOK {
		writeGatewayResponse(stream, wire.Response{ID: req.ID, Error: "authentication failed"})
		return nil, false
	}
	res, _ := json.Marshal(wire.AuthResult{OK: true, ProtocolVersion: wire.ProtocolVersion})
	if !writeGatewayResponse(stream, wire.Response{ID: req.ID, Result: res}) {
		return nil, false
	}
	return reader, true
}

func writeGatewayResponse(w io.Writer, resp wire.Response) bool {
	encoded, err := json.Marshal(resp)
	if err != nil {
		return false
	}
	_, err = w.Write(append(encoded, '\n'))
	return err == nil
}

func proxyBidirectional(clientReader io.Reader, clientStream io.ReadWriteCloser, upstream io.ReadWriteCloser) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, clientReader)
		_ = upstream.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientStream, upstream)
		_ = clientStream.Close()
	}()
	wg.Wait()
}
