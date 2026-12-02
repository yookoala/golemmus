package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/proxy"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/ui/tui/connect"
	"github.com/yookoala/golemmus/pkg/wire"
)

var (
	versionTag string
	commitHash string
)

// tuiHubAddress is the `golemmus tui --hub <path|host:port>` target: when set
// the TUI dials that hub daemon instead of autostarting its private one.
var tuiHubAddress string

func main() {
	logFile, err := configureFileLogger()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing file logging: %v\n", err)
		os.Exit(1)
	}
	defer logFile.Close()

	var rootCmd = &cobra.Command{
		Use:   "golemmus",
		Short: "Golemmus is an interactive LLM conversation agent",
		Long:  `A fast and flexible terminal agent linking multiple LLM providers seamlessly.`,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rootCmd.SetContext(ctx)

	rootCmd.AddCommand(newTUICommand())
	rootCmd.AddCommand(newHubCommand())
	rootCmd.AddCommand(newProxyCommand())
	rootCmd.AddCommand(newConfigCommand())
	rootCmd.AddCommand(newSessionCommand())
	rootCmd.AddCommand(newConnectCommand())
	rootCmd.AddCommand(newVersionCommand())

	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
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

func currentVersion() string {
	return resolveVersion(versionTag, commitHash, debug.ReadBuildInfo)
}

func newVersionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version tag or commit hash of golemmus",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), currentVersion())
			return err
		},
	}
}

func newProxyCommand() *cobra.Command {
	var configPath, listenAddr string
	command := &cobra.Command{
		Use:   "proxy",
		Short: "Run the provider proxy server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runProxyServer(cmd.Context(), configPath, listenAddr, cmd.OutOrStdout())
		},
	}
	command.Flags().StringVarP(&configPath, "config", "c", "", "Path to the proxy configuration file")
	command.Flags().StringVarP(&listenAddr, "listen", "l", "", "Proxy listen address")
	command.AddCommand(newProxyConfigCommand())
	return command
}

func runProxyServer(ctx context.Context, configPath, listenAddr string, out io.Writer) error {
	var cfg *config.Config
	var err error
	if configPath == "" {
		configDir := filepath.Join(os.ExpandEnv("$HOME"), ".config", "golemmus")
		configPath = filepath.Join(configDir, "proxy.yaml")
		cfg, err = config.Load(configPath)
		if os.IsNotExist(err) {
			cfg, err = config.Load(filepath.Join(configDir, "config.yaml"))
		}
	} else {
		cfg, err = config.Load(configPath)
	}
	if err != nil {
		return fmt.Errorf("load proxy config: %w", err)
	}
	if listenAddr == "" {
		listenAddr = cfg.Listen
	}
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8090"
	}
	handler, err := proxy.NewHandler(cfg)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listenAddr, err)
	}
	if out == nil {
		out = io.Discard
	}
	if _, err := fmt.Fprintf(out, "Provider proxy listening on %s\n", listener.Addr()); err != nil {
		_ = listener.Close()
		return fmt.Errorf("write proxy startup message: %w", err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("shut down proxy server: %w", err)
		}
		err := <-serveErr
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func newSessionCommand() *cobra.Command {
	var olderThan string
	var directory string
	prune := &cobra.Command{
		Use:   "prune",
		Short: "Delete expired conversation sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			retention, err := sessionRetention(olderThan)
			if err != nil {
				return err
			}
			database, err := setupDb(slog.Default())
			if err != nil {
				return err
			}
			defer func() {
				sqlDB, _ := database.DB.DB()
				if sqlDB != nil {
					_ = sqlDB.Close()
				}
			}()
			count, err := database.PruneConversationSessions(retention, directory)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Pruned %d conversation sessions.\n", count)
			return nil
		},
	}
	prune.Flags().StringVar(&olderThan, "older-than", "", "Delete sessions older than this duration")
	prune.Flags().StringVar(&directory, "directory", "", "Restrict pruning to this directory")

	var from, to string
	migrate := &cobra.Command{
		Use:   "migrate",
		Short: "Move conversation sessions between directories",
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" || to == "" {
				return fmt.Errorf("--from and --to are required")
			}
			database, err := setupDb(slog.Default())
			if err != nil {
				return err
			}
			defer func() {
				sqlDB, _ := database.DB.DB()
				if sqlDB != nil {
					_ = sqlDB.Close()
				}
			}()
			count, err := database.MigrateConversationSessions(from, to)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Migrated %d conversation sessions.\n", count)
			return nil
		},
	}
	migrate.Flags().StringVar(&from, "from", "", "Source directory")
	migrate.Flags().StringVar(&to, "to", "", "Destination directory")

	var listDirectory string
	var listAll bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List conversation sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			if listAll && listDirectory != "" {
				return fmt.Errorf("--directory and --all are mutually exclusive")
			}
			scope := listDirectory
			if listAll {
				scope = ""
			} else if scope == "" {
				working, err := os.Getwd()
				if err != nil {
					return err
				}
				scope = working
			}
			database, err := setupDb(slog.Default())
			if err != nil {
				return err
			}
			defer func() {
				sqlDB, _ := database.DB.DB()
				if sqlDB != nil {
					_ = sqlDB.Close()
				}
			}()
			listed, err := database.ListConversationSessions(scope)
			if err != nil {
				return err
			}
			for _, session := range listed {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", session.UpdatedAt.Local().Format(time.DateTime), session.ID, session.Directory, session.Preview)
			}
			return nil
		},
	}
	list.Flags().StringVar(&listDirectory, "directory", "", "Restrict listing to this directory")
	list.Flags().BoolVar(&listAll, "all", false, "List sessions from every directory")
	session := &cobra.Command{Use: "session", Short: "Manage conversation sessions", Args: cobra.NoArgs}
	session.AddCommand(prune, migrate, list)
	return session
}

func sessionRetention(value string) (time.Duration, error) {
	if value == "" {
		cfg, err := loadAppConfig(slog.Default())
		if err == nil && cfg != nil {
			policy, policyErr := cfg.SessionPolicy()
			if policyErr != nil {
				return 0, policyErr
			}
			return policy.Retention, nil
		}
		return config.DefaultSessionPolicy().Retention, nil
	}
	if strings.HasSuffix(value, "d") {
		days, err := strconv.ParseInt(strings.TrimSuffix(value, "d"), 10, 64)
		if err != nil {
			return 0, err
		}
		value = strconv.FormatInt(days*24, 10) + "h"
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("--older-than must be a positive duration")
	}
	return duration, nil
}

// newConnectCommand wires the standalone provider connect TUI. It requires a
// terminal: there is no headless mode in v1.
func newConnectCommand() *cobra.Command {
	var configPath string
	command := &cobra.Command{
		Use:   "connect",
		Short: "Connect a provider with the connect TUI",
		Long: `Interactively connect a provider: GitHub Copilot device-flow sign-in, credential
storage in auth.yaml, token-free provider validation, and an optional
providers.copilot entry in config.yaml. Requires a terminal.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stdinIsTerminal() {
				return errors.New("connect requires a terminal; run it interactively")
			}
			return connect.Run(connect.Options{ConfigPath: configPath})
		},
	}
	command.Flags().StringVarP(&configPath, "config", "c", "", "Path to the config file offered for the providers.copilot entry")
	return command
}

// stdinIsTerminal reports whether stdin is an interactive character device.
func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func configureFileLogger() (*os.File, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	directory := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(directory, "golemmus.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(file, nil)))
	return file, nil
}

func newTUICommand() *cobra.Command {
	var prompt string
	var systemPrompt string
	var resume bool
	var agentName string
	var proxyURL, proxyAPIKey string
	command := &cobra.Command{
		Use:   "tui",
		Short: "Start the conversation agent TUI",
		Long:  `Boot up the interactive terminal user interface. Use --prompt to set the initial prompt message.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("the tui command no longer takes a message argument; use --prompt")
			}
			return nil
		},
		Run: func(cmd *cobra.Command, args []string) {
			runTUICommand(prompt, systemPrompt, false, 0, 0, 0, 0, func(message string, client tui.AgentClient, databases ...*db.DB) error {
				data := make([]tui.DataClient, 0, len(databases))
				for _, database := range databases {
					data = append(data, database)
				}
				return tui.Run(message, client, data...)
			}, resume, proxyURL, proxyAPIKey, "", "", agentName)
		},
	}
	command.Flags().StringVar(&prompt, "prompt", "", "Initial prompt message")
	command.Flags().StringVar(&systemPrompt, "system-prompt", "", "System prompt for the agent")
	command.Flags().BoolVar(&resume, "resume", false, "Resume the newest conversation session for the current directory")
	command.Flags().StringVar(&agentName, "agent", "", "Named agent profile to activate")
	command.Flags().StringVar(&tuiHubAddress, "hub", "", "Connect to an existing hub daemon at a unix socket path or host:port address instead of autostarting a private hub")
	command.Flags().StringVar(&proxyURL, "proxy", "", "Connect to a provider proxy URL")
	command.Flags().StringVar(&proxyAPIKey, "proxy-api-key", "", "Authenticate to the provider proxy")
	command.AddCommand(newTUICommandMock())
	return command
}

func newTUICommandMock() *cobra.Command {
	var simSeed int64
	var simInterval time.Duration
	var simMinParagraphs int
	var simMaxParagraphs int
	var simAutoStart bool
	var transcriptFile string
	var sessionTitle string
	var modelName string
	var modelProviderName string
	var conversation *component.ConversationModel
	command := &cobra.Command{
		Use:   "mock",
		Short: "Run the TUI with a deterministic simulation stream",
		Args:  cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if err := validateSimParagraphLimits(simMinParagraphs, simMaxParagraphs); err != nil {
				return err
			}
			if transcriptFile == "" {
				conversation = nil
				return nil
			}
			data, err := os.ReadFile(transcriptFile)
			if err != nil {
				return fmt.Errorf("--transcript-file: %w", err)
			}
			var snapshot transcript.Snapshot
			if err := json.Unmarshal(data, &snapshot); err != nil {
				return fmt.Errorf("--transcript-file: %w", err)
			}
			normalized, err := transcript.NormalizeInterrupted(snapshot)
			if err != nil {
				return fmt.Errorf("--transcript-file: %w", err)
			}
			conversation, err = component.RestoreConversationModel(normalized)
			if err != nil {
				return fmt.Errorf("--transcript-file: %w", err)
			}
			return nil
		},
		Run: func(cmd *cobra.Command, args []string) {
			tui.SetTitleSummarizer(nil)
			prompt := ""
			if simAutoStart {
				prompt = "simulation stream"
			}
			conv := conversation
			runTUI := func(message string, client tui.AgentClient, _ ...*db.DB) error {
				return tui.RunWithConversation(message, sessionTitle, client, conv)
			}
			runTUICommand(prompt, "", true, simSeed, simInterval, simMinParagraphs, simMaxParagraphs, runTUI, false, "", "", modelName, modelProviderName)
		},
	}
	command.Flags().Int64Var(&simSeed, "sim-stream-seed", tui.DefaultSimSeed, "Seed for simulation output")
	command.Flags().DurationVar(&simInterval, "sim-stream-interval", tui.DefaultSimInterval, "Delay between simulation chunks")
	command.Flags().IntVar(&simMinParagraphs, "sim-stream-min-paragraphs", tui.DefaultSimMinParagraphs, "Minimum paragraphs per simulation response")
	command.Flags().IntVar(&simMaxParagraphs, "sim-stream-max-paragraphs", tui.DefaultSimMaxParagraphs, "Maximum paragraphs per simulation response")
	command.Flags().BoolVar(&simAutoStart, "sim-stream-auto-start", true, "Start the simulation stream automatically at startup")
	command.Flags().StringVar(&transcriptFile, "transcript-file", "", "Path to a JSON transcript snapshot to prefill the TUI with")
	command.Flags().StringVar(&sessionTitle, "session-title", "", "Set the output title for this mock session")
	command.Flags().StringVar(&modelName, "model-name", tui.DefaultSimModelName, "Name of the simulated model")
	command.Flags().StringVar(&modelProviderName, "model-provider-name", tui.DefaultSimProviderName, "Name of the simulated model provider")
	return command
}

func validateSimParagraphLimits(minimum, maximum int) error {
	if minimum < 1 {
		return fmt.Errorf("--sim-stream-min-paragraphs must be at least 1")
	}
	if maximum < minimum {
		return fmt.Errorf("--sim-stream-max-paragraphs must be greater than or equal to --sim-stream-min-paragraphs")
	}
	return nil
}

// warnHubPathIgnoredAgentFlags prints one warning per agent-configuration
// flag that cannot travel to the hub. --system-prompt and --agent travel on
// every hub path as AttachParams (pkg/wire), and since Phase 5 the provider-
// proxy flags travel too on the autostarted private daemon — forwarded as
// --proxy-url/--proxy-api-key when the child starts. What cannot travel is a
// proxy flag set against a shared --hub daemon, which is already configured;
// only those warn. Unset flags stay silent.
func warnHubPathIgnoredAgentFlags(out io.Writer, hubShared bool, proxyURL, proxyAPIKey string) {
	if !hubShared {
		return
	}
	const reason = "ignored: the hub daemon owns agent configuration"
	if strings.TrimSpace(proxyURL) != "" {
		fmt.Fprintf(out, "--proxy %s\n", reason)
	}
	if strings.TrimSpace(proxyAPIKey) != "" {
		fmt.Fprintf(out, "--proxy-api-key %s\n", reason)
	}
}

func runTUICommandWithRunner(firstMessage, systemPrompt string, simStream bool, simSeed int64, simInterval time.Duration, simMinParagraphs, simMaxParagraphs int, modelName, modelProviderName string, runTUI func(string, tui.AgentClient, ...*db.DB) error) {
	runTUICommandWithRunnerAndResume(firstMessage, systemPrompt, simStream, simSeed, simInterval, simMinParagraphs, simMaxParagraphs, modelName, modelProviderName, runTUI, false)
}

func runTUICommandWithRunnerAndResume(firstMessage, systemPrompt string, simStream bool, simSeed int64, simInterval time.Duration, simMinParagraphs, simMaxParagraphs int, modelName, modelProviderName string, runTUI func(string, tui.AgentClient, ...*db.DB) error, resume bool) {
	runTUICommand(firstMessage, systemPrompt, simStream, simSeed, simInterval, simMinParagraphs, simMaxParagraphs, runTUI, resume, "", "", modelName, modelProviderName)
}

func runTUICommand(firstMessage, systemPrompt string, simStream bool, simSeed int64, simInterval time.Duration, simMinParagraphs, simMaxParagraphs int, runTUI func(string, tui.AgentClient, ...*db.DB) error, resume bool, proxyURL, proxyAPIKey string, modelName, modelProviderName string, agentName ...string) {
	if simStream {
		client := tui.NewSimAgentClient(tui.SimAgentConfig{
			Seed:          simSeed,
			Interval:      simInterval,
			MinParagraphs: simMinParagraphs,
			MaxParagraphs: simMaxParagraphs,
			ModelName:     modelName,
			ProviderName:  modelProviderName,
		})
		if err := runTUI(firstMessage, client); err != nil {
			slog.Error("TUI failed", "error", err)
			fmt.Fprintf(os.Stderr, "Error running TUI: %v\n", err)
		}
		return
	}
	warnHubPathIgnoredAgentFlags(os.Stderr, tuiHubAddress != "", proxyURL, proxyAPIKey)
	l := slog.Default()
	cfg, err := loadHubPathAppConfig(l)
	if err != nil {
		l.Error("Failed to load configuration", "error", err)
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		return
	}
	enterKeyMode := "submit"
	if cfg != nil {
		enterKeyMode, err = cfg.EnterKeyMode()
		if err != nil {
			l.Error("Invalid TUI enter key mode", "error", err)
			fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
			return
		}
	}
	tui.SetDefaultEnterKeyMode(enterKeyMode)
	directory, err := canonicalWorkingDirectory()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving working directory: %v\n", err)
		return
	}
	var transport *hubTransport
	if tuiHubAddress != "" {
		transport, err = connectHubTransport(context.Background(), l, tuiHubAddress, directory)
	} else {
		transport, err = startPrivateHub(context.Background(), l, directory, proxyURL, proxyAPIKey)
	}
	if err != nil {
		l.Error("Hub connection failed", "error", err)
		fmt.Fprintf(os.Stderr, "Error connecting to the golemmus hub: %v\n", err)
		return
	}
	defer func() {
		if closeErr := transport.Close(); closeErr != nil {
			l.Warn("Hub transport shutdown failed", "error", closeErr)
		}
	}()
	// Phase 4: --system-prompt/--agent travel with the TUI's session attaches
	// (sessions_attach AttachParams); the hub applies them when it builds the
	// attached session's runtime.
	attachParams := wire.AttachParams{SystemPrompt: strings.TrimSpace(systemPrompt)}
	if len(agentName) > 0 {
		attachParams.AgentProfile = strings.TrimSpace(agentName[0])
	}
	transport.client.SetAttachParams(attachParams)
	tui.SetTitleSummarizer(nil)
	if cfg != nil {
		if providerConfig, ok := cfg.Providers[cfg.DefaultProvider]; ok {
			tui.SetTitleSummarizer(agent.NewSessionTitleSummarizer(providerConfig, providerConfig.Model))
		}
	}
	defer tui.SetTitleSummarizer(nil)
	if resume {
		if !resumeSessionOverHub(l, transport.client, directory) {
			fmt.Fprintln(os.Stderr, "No resumable conversation session found; starting fresh.")
		}
	}
	if err := tui.RunWithHub(firstMessage, transport.client); err != nil {
		l.Error("TUI failed", "error", err)
		fmt.Fprintf(os.Stderr, "Error running TUI: %v\n", err)
		return
	}
}

func applyStartupAgent(a *agent.Agent, workDir, name string) error {
	if name == "" {
		return nil
	}
	if name == "default" {
		return a.ApplyAgentProfile(&agent.AgentProfile{Name: "default"})
	}
	for _, entry := range agent.DiscoverAgentProfiles(agent.DefaultAgentDirs(workDir)...) {
		if entry.Name != name {
			continue
		}
		if entry.Err != nil {
			return entry.Err
		}
		return a.ApplyAgentProfile(entry.Profile)
	}
	return fmt.Errorf("agent profile %q not found", name)
}

// canonicalWorkingDirectory resolves the TUI's session directory scope
// exactly like db.CanonicalDirectory without opening the database: the hub
// owns the DB on this path, the client only needs the scoped directory name.
func canonicalWorkingDirectory() (string, error) {
	absolute, err := filepath.Abs(".")
	if err != nil {
		return "", fmt.Errorf("resolve absolute directory: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", fmt.Errorf("resolve directory symlinks: %w", err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("stat directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("directory %s is not a directory", canonical)
	}
	return canonical, nil
}

func setupDb(l *slog.Logger) (database *db.DB, err error) {
	// Initialize the Database in XDG_DATA_HOME or fallback to $HOME/.local/share/golemmus
	dbDir := golemmusDataDir()
	if err = os.MkdirAll(dbDir, 0755); err != nil {
		l.Error("Failed to create db directory", "error", err)
		return
	}
	dbPath := filepath.Join(dbDir, "golemmus.db")

	return db.InitDB(dbPath)
}

func golemmusDataDir() string {
	return os.ExpandEnv("$HOME/.local/share/golemmus")
}

func loadAppConfig(l *slog.Logger) (*config.Config, error) {
	return loadAppConfigWithProxy(l, "", "")
}

// loadHubPathAppConfig reads the user config for the hub TUI path without the
// proxy FetchConfig pass: the daemon owns provider-proxy wiring (forwarded
// flags on autostart, --proxy-url on a shared daemon), so the client only
// needs the file's local settings — and fetching the proxy client-side would
// spend the very round trip the daemon now makes.
func loadHubPathAppConfig(l *slog.Logger) (*config.Config, error) {
	configPath := filepath.Join(os.ExpandEnv("$HOME/.config/golemmus"), "config.yaml")
	cfg, err := config.Load(configPath)
	if os.IsNotExist(err) {
		l.Warn("Config file not found, hub path runs on daemon-side configuration", "path", configPath)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	return cfg, nil
}

func loadAppConfigWithProxy(l *slog.Logger, proxyURL, proxyAPIKey string) (*config.Config, error) {
	configPath := filepath.Join(os.ExpandEnv("$HOME/.config/golemmus"), "config.yaml")
	cfg, err := config.Load(configPath)
	if os.IsNotExist(err) {
		l.Warn("Config file not found, falling back to environment variables", "path", configPath)
		cfg = nil
	} else if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if proxyURL == "" {
		proxyURL = os.Getenv("GOLEMMUS_PROXY_URL")
	}
	if proxyAPIKey == "" {
		proxyAPIKey = os.Getenv("GOLEMMUS_PROXY_API_KEY")
	}
	if cfg != nil {
		if proxyURL == "" {
			proxyURL = cfg.ProxyURL
		}
		if proxyAPIKey == "" {
			proxyAPIKey = cfg.APIKey
		}
	}
	if proxyURL == "" {
		return cfg, nil
	}
	proxyConfig, err := proxy.FetchConfig(context.Background(), nil, proxyURL, proxyAPIKey)
	if err != nil {
		return nil, fmt.Errorf("load config from provider proxy: %w", err)
	}
	if cfg == nil {
		return proxyConfig, nil
	}
	proxyConfig.Database = cfg.Database
	proxyConfig.Session = cfg.Session
	return proxyConfig, nil
}

func setupAgent(firstMessage, directory string, database *db.DB, cfg *config.Config, l *slog.Logger) (*agent.Agent, string, error) {
	// Gather agent environment:
	// $HOME/.config/golemmus/skills
	// $PWD/skills
	skills, err := tool.DiscoverSkills(
		os.ExpandEnv("$HOME/.agents/skills"),
		os.ExpandEnv("$HOME/.config/golemmus/skills"),
		"skills",
	)
	if err != nil {
		return nil, firstMessage, fmt.Errorf("error listing skills: %w", err)
	}

	if cfg != nil {
		// Load from yaml config
		providerName := cfg.DefaultProvider
		providerCfg, exists := cfg.Providers[providerName]
		if !exists {
			return nil, firstMessage, fmt.Errorf("provider %q not found in config", providerName)
		}

		if providerCfg.Type != "openai" {
			if _, exists := provider.Index.Get(providerCfg.Type); !exists {
				// We don't have a specific provider type registered for this, but maybe it's compatible
				l.Warn("Non-openai provider types are not fully supported yet, using as openai", "type", providerCfg.Type)
			}
		}
	}

	ctx := context.Background()

	opts := agent.OptionsFromConfig(agent.AgentConfig{
		Context:          ctx,
		ActorType:        agent.ActorTypeAgent,
		AppConfig:        cfg,
		Logger:           l,
		Skills:           skills,
		DB:               database,
		SessionDirectory: directory,
	})

	// Create a new agent with the provided configuration and logger
	a := agent.NewAgent(opts...)

	// Load DB selection history logic
	if database != nil {
		lastSelection, _ := database.GetLastChoice("model")
		if lastSelection != nil {
			a.RestoreLastModel()
		}
	}
	return a, firstMessage, nil
}

func formatTerminalPhase(event *agent.Event) string {
	if event == nil {
		return ""
	}
	switch event.Phase {
	case agent.TurnPhaseConnecting:
		return "[Connecting to provider]"
	case agent.TurnPhaseWaitingForModel:
		return "[Waiting for model]"
	case agent.TurnPhaseNoRecentActivity:
		return "[No activity for " + event.Detail + "]"
	case agent.TurnPhaseCheckingProvider:
		return "[Checking provider reachability]"
	case agent.TurnPhaseProviderReachable:
		return "[Provider reachable; active stream may still be stalled]"
	case agent.TurnPhaseProviderUnavailable:
		return "[Provider unavailable: " + event.Detail + "]"
	case agent.TurnPhaseCompacting:
		if event.Detail == string(session.CompactionStagePriorContext) {
			return "[Compacting prior context]"
		}
		if event.Detail == string(session.CompactionStageRecentWork) {
			return "[Compacting recent work]"
		}
		return "[Compacting conversation]"
	case agent.TurnPhaseCompacted:
		return event.Content
	case agent.TurnPhaseCanceled:
		if event.Detail == "" {
			return "[Turn canceled]"
		}
		return "[Turn canceled: " + event.Detail + "]"
	case agent.TurnPhaseFailed:
		if event.Detail == "" {
			return "[Turn failed]"
		}
		return "[Turn failed: " + event.Detail + "]"
	default:
		return ""
	}
}

func finishTerminalEvent(receiving *atomic.Bool, event *agent.Event) bool {
	if event == nil || !event.End {
		return false
	}
	receiving.Store(false)
	return true
}
