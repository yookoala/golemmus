package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/chzyer/readline"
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

	var runCmd = &cobra.Command{
		Use:   "run [message]",
		Short: "Start the conversation agent terminal",
		Long:  `Boot up the conversational terminal. If an argument is provided, it serves as the initial prompt message.`,
		Run: func(cmd *cobra.Command, args []string) {
			firstMessage := ""
			if len(args) > 0 {
				firstMessage = args[0]
			}
			runAgentCommand(firstMessage)
		},
	}

	var systemPrompt string
	var tuiCmd = &cobra.Command{
		Use:   "tui [message]",
		Short: "Start the conversation agent TUI",
		Long:  `Boot up the interactive terminal user interface. If an argument is provided, it serves as the initial prompt message.`,
		Run: func(cmd *cobra.Command, args []string) {
			firstMessage := ""
			if len(args) > 0 {
				firstMessage = strings.Join(args, " ")
			}
			runTUICommand(firstMessage, systemPrompt)
		},
	}
	tuiCmd.Flags().StringVar(&systemPrompt, "system-prompt", "", "System prompt for the agent")

	var configCmd = &cobra.Command{
		Use:   "config",
		Short: "Open the interactive configuration wizard",
		Long:  `Interactively bootstrap configurations parsing YAML context setups securely.`,
		Run: func(cmd *cobra.Command, args []string) {
			runConfigWizard()
		},
	}

	rootCmd.AddCommand(runCmd)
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
	l := slog.Default()
	a, firstMessage, err := setupAgent(firstMessage, l, false)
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
	if err := tui.Run(firstMessage, a); err != nil {
		l.Error("TUI failed", "error", err)
		fmt.Fprintf(os.Stderr, "Error running TUI: %v\n", err)
		return
	}
}

func runAgentCommand(firstMessage string) {
	l := slog.Default()
	a, firstMessage, err := setupAgent(firstMessage, l, true)
	if err != nil {
		l.Error(err.Error())
		fmt.Fprintf(os.Stderr, "Error initializing agent: %v\n", err)
		os.Exit(1)
	}
	go a.Run()
	runTerminal(a, l, firstMessage)
}

func setupAgent(firstMessage string, l *slog.Logger, promptForModel bool) (*agent.Agent, string, error) {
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

	configDir := os.ExpandEnv("$HOME/.config/golemmus")
	configPath := filepath.Join(configDir, "config.yaml")

	cfg, err := config.Load(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Fallback to legacy env loading
			l.Warn("Config file not found, falling back to environment variables", "path", configPath)
		} else {
			return nil, firstMessage, fmt.Errorf("error loading config: %w", err)
		}
	} else {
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

	// Initialize the Database in XDG_DATA_HOME or fallback to $HOME/.local/share/golemmus
	dbDir := os.ExpandEnv("$HOME/.local/share/golemmus")
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		l.Error("Failed to create db directory", "error", err)
	}
	dbPath := filepath.Join(dbDir, "golemmus.db")

	database, err := db.InitDB(dbPath)
	if err != nil {
		l.Error("Failed to initialize database", "error", err)
		// We'll continue without a DB if it fails
	}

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
		} else if promptForModel && firstMessage == "" {
			// First run without cli prompt - Prompt the user right away
			firstMessage = "/model"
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

func runTerminal(a *agent.Agent, l *slog.Logger, firstMsg string) {
	defer a.Exit()
	fmt.Println("Enter your message (type 'exit' or 'quit' to quit):")

	rl, err := readline.New("> ")
	if err != nil {
		l.Error(err.Error())
		os.Exit(1)
	}
	defer rl.Close()

	// Capture interrupt signals
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	// Keep track of whether we are waiting for / receiving agent output
	var receiving atomic.Bool

	// Wait for interrupts in a separate goroutine
	go func() {
		for range sigCh {
			if receiving.Load() {
				// While communicating with LLM, interrupt just stops the generation
				a.Terminate()
			}
			// When not receiving, we let readline handle the Ctrl+C
			// naturally (it will return readline.ErrInterrupt).
		}
	}()

	prevType, prevHasOutput := agent.EventTypeNeutral, false

	// Main loop
	for {
		// Get request
		var text string
		var err error

		if firstMsg != "" {
			text = firstMsg
			fmt.Printf("> %s\n\n", firstMsg)
			firstMsg = "" // Clear firstMsg after sending it once
		} else {
			text, err = rl.Readline()
			if err != nil {
				if err == readline.ErrInterrupt || err.Error() == "EOF" {
					break // Graceful exit on Ctrl+C or Ctrl+D
				}
				l.Error(err.Error())
				os.Exit(1)
			}

			if text == "exit" || text == "quit" {
				break
			}
			if text == "" {
				continue
			}
		}

		// Implement specific terminal commands
		if text == "/model" {
			err := a.SelectModelUI(os.Stdout, func(prompt string) (agent.Readline, error) {
				return readline.New(prompt)
			})
			if err != nil {
				l.Error("Model selection error", "error", err)
			}
			continue
		}

		receiving.Store(true)
		if err := a.Send(&agent.Request{Content: text}); err != nil {
			receiving.Store(false)
			l.Error("Error sending request", "error", err)
			fmt.Printf("\n\033[31m[Error sending request: %s]\033[0m\n", err)
			continue
		}

		for {
			// Wait and output the responses
			o, err := a.Receive()
			if err != nil {
				// log the error and show some output to the user, but continue the loop to allow for further input.
				l.Error(err.Error())
				fmt.Printf("\n\033[31m[Error receiving response: %s]\033[0m\n", err.Error())
				continue
			}

			// Add separation between different types of output, but only if there was previous output.
			if prevType != o.Type && prevHasOutput {
				fmt.Print("\n\n") // Add a newline to separate different types of output
				//fmt.Printf("Switching output type from %s to %s", prevType, o.Type)
				prevHasOutput = false
			}
			prevType = o.Type

			phaseLine := formatTerminalPhase(o)
			if phaseLine != "" {
				fmt.Printf("\n%s\n", phaseLine)
				prevHasOutput = false
			}
			terminalFailure := o.End && (o.Phase == agent.TurnPhaseFailed || o.Phase == agent.TurnPhaseCanceled)

			if !terminalFailure {
				switch o.Type {
				case agent.EventTypeReasoning:
					// Do not print empty / filler reasoning output if there was no previous output
					// Note: for other output types, we may show animations of thinking if any character
					// is received at all.
					if prevHasOutput || (o.Content != "" && o.Content != "\n") {
						if !prevHasOutput {
							fmt.Printf("\033[37mThinking: ")
						}
						fmt.Printf("\033[38;5;245m%s\033[0m", o.Content)
						prevHasOutput = true
					}
				case agent.EventTypeToolCallRequest:
					// Ignore tool request calls in the output, as they are handled internally.
					// TODO: log them if needed for debugging.
				case agent.EventTypeToolCallResponse:
					fmt.Printf("\033[93m%s\033[0m", o.Content)
					if !prevHasOutput {
						prevHasOutput = true
					}
				case agent.EventTypeError:
					fmt.Printf("\n\033[31m%s\033[0m\n", o.Content)
					prevHasOutput = true
				default:
					fmt.Print(o.Content)
					if !prevHasOutput {
						prevHasOutput = true
					}
				}
			}
			if finishTerminalEvent(&receiving, o) {
				// Only unlock after the full output has been printed
				// to avoid interleaving with user input.
				fmt.Print("\n\n")
				break
			}
		}
	}
}
