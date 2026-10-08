package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/tool"
	"github.com/yookoala/golemmus/pkg/ui/tui"
)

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

	var systemPrompt string
	var simStream bool
	var simSeed int64
	var simInterval time.Duration
	var simMinParagraphs int
	var simMaxParagraphs int
	var tuiCmd = &cobra.Command{
		Use:   "tui [message]",
		Short: "Start the conversation agent TUI",
		Long:  `Boot up the interactive terminal user interface. If an argument is provided, it serves as the initial prompt message.`,
		Run: func(cmd *cobra.Command, args []string) {
			firstMessage := ""
			if len(args) > 0 {
				firstMessage = strings.Join(args, " ")
			}
			runTUICommandWithMode(firstMessage, systemPrompt, simStream, simSeed, simInterval, simMinParagraphs, simMaxParagraphs)
		},
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if !simStream {
				return nil
			}
			return validateSimParagraphLimits(simMinParagraphs, simMaxParagraphs)
		},
	}
	tuiCmd.Flags().StringVar(&systemPrompt, "system-prompt", "", "System prompt for the agent")
	tuiCmd.Flags().BoolVar(&simStream, "sim-stream", false, "Run a deterministic simulation stream without an AI provider")
	tuiCmd.Flags().Int64Var(&simSeed, "sim-seed", tui.DefaultSimSeed, "Seed for simulation output")
	tuiCmd.Flags().DurationVar(&simInterval, "sim-interval", tui.DefaultSimInterval, "Delay between simulation chunks")
	tuiCmd.Flags().IntVar(&simMinParagraphs, "sim-min-paragraphs", tui.DefaultSimMinParagraphs, "Minimum paragraphs per simulation response")
	tuiCmd.Flags().IntVar(&simMaxParagraphs, "sim-max-paragraphs", tui.DefaultSimMaxParagraphs, "Maximum paragraphs per simulation response")

	var configCmd = &cobra.Command{
		Use:   "config",
		Short: "Open the interactive configuration wizard",
		Long:  `Interactively bootstrap configurations parsing YAML context setups securely.`,
		Run: func(cmd *cobra.Command, args []string) {
			runConfigWizard()
		},
	}

	rootCmd.AddCommand(tuiCmd)
	rootCmd.AddCommand(configCmd)

	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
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

func runTUICommand(firstMessage, systemPrompt string) {
	runTUICommandWithMode(firstMessage, systemPrompt, false, 0, 0, tui.DefaultSimMinParagraphs, tui.DefaultSimMaxParagraphs)
}

func validateSimParagraphLimits(minimum, maximum int) error {
	if minimum < 1 {
		return fmt.Errorf("--sim-min-paragraphs must be at least 1")
	}
	if maximum < minimum {
		return fmt.Errorf("--sim-max-paragraphs must be greater than or equal to --sim-min-paragraphs")
	}
	return nil
}

func runTUICommandWithMode(firstMessage, systemPrompt string, simStream bool, simSeed int64, simInterval time.Duration, simMinParagraphs, simMaxParagraphs int) {
	runTUICommandWithRunner(firstMessage, systemPrompt, simStream, simSeed, simInterval, simMinParagraphs, simMaxParagraphs, tui.Run)
}

func runTUICommandWithRunner(firstMessage, systemPrompt string, simStream bool, simSeed int64, simInterval time.Duration, simMinParagraphs, simMaxParagraphs int, runTUI func(string, tui.AgentClient, ...*db.DB) error) {
	if simStream {
		prompt := firstMessage
		if prompt == "" {
			prompt = "simulation stream"
		}
		client := tui.NewSimAgentClient(tui.SimAgentConfig{
			Seed:          simSeed,
			Interval:      simInterval,
			MinParagraphs: simMinParagraphs,
			MaxParagraphs: simMaxParagraphs,
		})
		if err := runTUI(prompt, client); err != nil {
			slog.Error("TUI failed", "error", err)
			fmt.Fprintf(os.Stderr, "Error running TUI: %v\n", err)
		}
		return
	}
	l := slog.Default()
	cfg, err := loadAppConfig(l)
	if err != nil {
		l.Error("Failed to load configuration", "error", err)
		fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
		return
	}
	backupPolicy := config.DefaultBackupPolicy()
	if cfg != nil {
		backupPolicy, err = cfg.BackupPolicy()
		if err != nil {
			l.Error("Invalid backup configuration", "error", err)
			fmt.Fprintf(os.Stderr, "Error loading configuration: %v\n", err)
			return
		}
	}
	database, err := setupDb(l)
	if err != nil {
		l.Error("Failed to setup database", "error", err)
		fmt.Fprintf(os.Stderr, "Error setting up database: %v\n", err)
		os.Exit(1)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		l.Error("Failed to access database connection", "error", err)
		fmt.Fprintf(os.Stderr, "Error setting up database: %v\n", err)
		return
	}
	defer sqlDB.Close()
	backupScheduler := db.StartBackupScheduler(database, db.BackupOptions{
		Directory: filepath.Join(golemmusDataDir(), "backups"),
		Keep:      backupPolicy.Keep,
	}, backupPolicy.Interval, func(backupErr error) {
		l.Warn("Database backup failed", "error", backupErr)
	})
	defer backupScheduler.Stop()

	a, firstMessage, err := setupAgent(firstMessage, database, cfg, l)
	if err != nil {
		l.Error("Agent initialization failed", "error", err)
		fmt.Fprintf(os.Stderr, "Error initializing agent: %v\n", err)
		os.Exit(1)
	}
	agent.WithSystemPrompt(systemPrompt)(a)
	go a.Run()
	defer func() {
		a.Terminate()
		_ = a.Exit()
	}()
	if err := runTUI(firstMessage, a, database); err != nil {
		l.Error("TUI failed", "error", err)
		fmt.Fprintf(os.Stderr, "Error running TUI: %v\n", err)
		return
	}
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
	configPath := filepath.Join(os.ExpandEnv("$HOME/.config/golemmus"), "config.yaml")
	cfg, err := config.Load(configPath)
	if os.IsNotExist(err) {
		l.Warn("Config file not found, falling back to environment variables", "path", configPath)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	return cfg, nil
}

func setupAgent(firstMessage string, database *db.DB, cfg *config.Config, l *slog.Logger) (*agent.Agent, string, error) {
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

	opts := []agent.AgentOption{
		agent.WithContext(ctx),
		agent.WithActorType(agent.ActorTypeAgent),
		agent.WithAppConfig(cfg), // Attach the global config to agent state
		agent.WithLogger(l),
		agent.WithSkills(skills),
	}

	if database != nil {
		opts = append(opts, agent.WithDB(database))
	}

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
		if event.Detail == string(agent.CompactionStagePriorContext) {
			return "[Compacting prior context]"
		}
		if event.Detail == string(agent.CompactionStageRecentWork) {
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
