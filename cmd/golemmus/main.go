package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/chzyer/readline"
	"github.com/joho/godotenv"
	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
)

func main() {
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

	var configCmd = &cobra.Command{
		Use:   "config",
		Short: "Open the interactive configuration wizard",
		Long:  `Interactively bootstrap configurations parsing YAML context setups securely.`,
		Run: func(cmd *cobra.Command, args []string) {
			runConfigWizard()
		},
	}

	rootCmd.AddCommand(runCmd)
	rootCmd.AddCommand(configCmd)

	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func runAgentCommand(firstMessage string) {
	l := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(l)

	err := godotenv.Load()
	if err != nil {
		l.Error("Error loading .env file")
		os.Exit(1)
	}

	// Gather agent environment:
	// $HOME/.config/golemmus/skills
	// $PWD/skills
	skills, err := agent.ListSkills(
		os.ExpandEnv("$HOME/.agents/skills"),
		os.ExpandEnv("$HOME/.config/golemmus/skills"),
		"skills",
	)
	if err != nil {
		l.Error("Error listing skills", "error", err)
		os.Exit(1)
	}

	configDir := os.ExpandEnv("$HOME/.config/golemmus")
	configPath := filepath.Join(configDir, "config.yaml")

	agentCfg := new(agent.Config)

	cfg, err := config.Load(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Fallback to legacy env loading
			l.Warn("Config file not found, falling back to environment variables", "path", configPath)
			agentCfg.OpenaiApiKey = os.Getenv("OPENAI_API_KEY")
			agentCfg.OpenaiApiUrl = os.Getenv("OPENAI_API_URL")
			agentCfg.ModelString = os.Getenv("OPENAI_MODEL")
			if agentCfg.OpenaiApiUrl == "" {
				agentCfg.OpenaiApiUrl = "https://api.openai.com/v1"
			}
			if agentCfg.ModelString == "" {
				agentCfg.ModelString = "gpt-4o"
			}
		} else {
			l.Error("Error loading config", "error", err)
			os.Exit(1)
		}
	} else {
		// Load from yaml config
		providerName := cfg.DefaultProvider
		providerCfg, exists := cfg.Providers[providerName]
		if !exists {
			l.Error("Provider not found in config", "provider", providerName)
			os.Exit(1)
		}

		if providerCfg.Type != "openai" {
			// Eventually we will use the factory, for now map what we can to the old agent.Config
			l.Warn("Non-openai provider types are not fully supported yet, using as openai", "type", providerCfg.Type)
		}

		agentCfg.OpenaiApiKey = providerCfg.APIKey
		agentCfg.OpenaiApiUrl = providerCfg.BaseURL
		agentCfg.ModelString = providerCfg.Model

		if agentCfg.OpenaiApiUrl == "" {
			agentCfg.OpenaiApiUrl = "https://api.openai.com/v1"
		}
		if agentCfg.ModelString == "" {
			agentCfg.ModelString = "gpt-4o"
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
		agent.WithConfig(agentCfg),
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
		} else if firstMessage == "" {
			// First run without cli prompt - Prompt the user right away
			firstMessage = "/model"
		}
	}

	go a.Run()

	// Run terminal against the agent.
	runTerminal(a, l, firstMessage)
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
			models := a.ListAllModels()
			if len(models) == 0 {
				fmt.Println("No models configured.")
				continue
			}

			fmt.Println("\nAvailable models:")
			for i, m := range models {
				suffix := ""
				if m.IsActive {
					suffix = " <- selected now"
				}
				fmt.Printf("%d. %s (%s)%s\n", i+1, m.ID, m.ProviderName, suffix)
			}

			fmt.Println("\nEnter number to select [press Enter to cancel]: ")
			sel, err := readline.New("> ")
			if err != nil {
				if err != readline.ErrInterrupt && err.Error() != "EOF" {
					l.Error(err.Error())
				}
				continue
			}

			choiceStr, err := sel.Readline()
			sel.Close()
			if err != nil {
				if err == readline.ErrInterrupt || err.Error() == "EOF" {
					break // Graceful exit if they hit Ctrl+C/D here
				}
				continue
			}
			if choiceStr == "" {
				continue
			}

			var choice int
			if _, err := fmt.Sscanf(choiceStr, "%d", &choice); err == nil {
				if choice > 0 && choice <= len(models) {
					selModel := models[choice-1]
					if err := a.SwitchActiveModel(selModel.ProviderKey, selModel.ID); err != nil {
						fmt.Printf("Error switching: %v\n", err)
					} else {
						fmt.Printf("Switched to model: %s (%s)\n", selModel.ID, selModel.ProviderName)
					}
				} else {
					fmt.Println("Invalid selection.")
				}
			}
			continue
		}

		a.Send(&agent.Request{Content: text})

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
			default:
				fmt.Print(o.Content)
				if !prevHasOutput {
					prevHasOutput = true
				}
			}
			if o.End {
				// Only unlock after the full output has been printed
				// to avoid interleaving with user input.
				fmt.Print("\n\n")
				break
			}
		}
	}
}
