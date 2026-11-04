package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/chzyer/readline"
	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

func newConfigCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "config",
		Short: "Open the interactive configuration wizard",
		Long:  `Interactively bootstrap configurations parsing YAML context setups securely.`,
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			runConfigWizard()
		},
	}
	command.AddCommand(newConfigHelpCommand())
	return command
}

func newConfigHelpCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "help",
		Short: "Describe all supported config.yaml options",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printConfigHelp(cmd.OutOrStdout())
		},
	}
}

func printConfigHelp(out io.Writer) error {
	_, err := fmt.Fprint(out, configHelpText)
	return err
}

const configHelpText = `Configuration files
  Main configuration: ~/.config/golemmus/config.yaml
  Optional proxy configuration: ~/.config/golemmus/proxy.yaml. The proxy command
  uses this file when present and falls back to config.yaml; --config selects a
  different file.
  Values may expand environment variables using ${VAR} or $VAR syntax, for
  example: api_key: ${OPENAI_API_KEY}.

Top-level options
  default_provider (string)
      Key of the default provider under providers.
  proxy_url (string, optional)
      URL of a golemmus proxy server to load providers from. GOLEMMUS_PROXY_URL
      or the --proxy flag overrides this value.
  api_key (string, optional)
      Bearer token for authenticating with a golemmus proxy. GOLEMMUS_PROXY_API_KEY
      or the --proxy-api-key flag overrides this value.
  listen (string, optional)
      Address for golemmus proxy to listen on; defaults to 127.0.0.1:8090.

Providers: providers.<key>
  name (string, optional)
      Human-readable label; defaults to the provider key.
  type (string)
      Provider adapter: ollama, lmstudio, llama-server, strata, or openai.
  base_url (string)
      Provider API base URL.
  api_key (string, optional)
      Upstream provider API key. Environment variables in values are expanded.
  model (string, optional)
      Default model ID for this provider.
  models ([]string, optional)
      Static model IDs. If omitted, models are discovered dynamically.
  model_self_management (bool, optional)
      Automatically load and unload models when switching models. Supported by
      ollama, lmstudio, and strata.
  extra (map, optional)
      Additional provider-specific attributes.

Database: database
  backup_interval (duration, optional)
      Interval between automatic SQLite backups; defaults to 24h. Set to 0s to
      disable automatic backups.
  backup_keep (int, optional)
      Number of backup files to retain; defaults to 7 and must be at least 1
      while backups are enabled.

Sessions and automatic context compaction: session
  retention (duration, optional)
      Expiration window for golemmus session prune; defaults to 30d. Supports d
      for days (for example 30d) or Go duration units (for example 720h).
  compaction.auto (bool, optional)
      Enable automatic context compaction; defaults to true.
  compaction.threshold (string or int, optional)
      Context size at which compaction starts; defaults to 80%. A percentage
      must end in % and be greater than 0 and no more than 100 (for example
      80%). A positive integer is an absolute token limit (for example 16000).
      A k/K suffix also specifies tokens and may be fractional (for example
      16k or 12.5k). Bare floating-point values such as 0.8 are not allowed.
  compaction.refresh_turns (int, optional)
      Re-inspect the provider ContextSize every N turns; defaults to 5 and must
      not be negative. Zero uses the default refresh interval.
  compaction.rules ([]rule, optional)
      Ordered overrides for auto and/or threshold. Later matching rules win.
      Each rule's match can use either of these forms:
        Scheme A — model ID pattern string, such as "lmstudio-community/*" or
        "qwen4-*". * and ? are wildcards and patterns match model IDs across
        providers.
        Scheme B — mapping with id, provider, and/or provider_type. id matches
        the model ID and defaults to "*" when omitted; provider matches the
        providers.<key> config key; provider_type matches that provider's type.
        These string fields also support * and ? wildcards.

Example config.yaml
` + "```yaml\n" + `default_provider: openai
providers:
  openai:
    name: OpenAI
    type: openai
    base_url: https://api.openai.com/v1
    api_key: ${OPENAI_API_KEY}
    models: [gpt-4o-mini]
  local:
    type: ollama
    base_url: http://localhost:11434
    model_self_management: true
database:
  backup_interval: 24h
  backup_keep: 7
session:
  retention: 30d
  compaction:
    auto: true
    threshold: 80%
    refresh_turns: 5
    rules:
      - match:
          - "lmstudio-community/*"
          - "google/*"
        threshold: 16k
      - match:
          - id: "openai/*"
            provider: ollama-local
          - id: "qwen-*"
            provider: llama-server
        threshold: 12k
      - match:
          - provider_type: ollama
        auto: false
` + "```\n"

func runConfigWizard() {
	fmt.Println("Golemmus Config Wizard")
	fmt.Println("======================")

	configDir := os.ExpandEnv("$HOME/.config/golemmus")
	configPath := filepath.Join(configDir, "config.yaml")

	rl, err := readline.New("> ")
	if err != nil {
		fmt.Printf("Error initializing terminal parser: %v\n", err)
		os.Exit(1)
	}
	defer rl.Close()

	if err := os.MkdirAll(configDir, 0755); err != nil {
		fmt.Printf("Failed to create config directory: %v\n", err)
		os.Exit(1)
	}

	for {
		// Load existing structure natively first
		fmt.Println("\nSetup Providers:")
		var existingCfg *config.Config
		cfg, err := config.Load(configPath)
		if err == nil {
			existingCfg = cfg
			for k, p := range existingCfg.Providers {
				fmt.Printf(" - %s [%s]\n", k, p.Type)
			}
		} else if !os.IsNotExist(err) {
			fmt.Printf("Error parsing existing config: %v\n", err)
		} else {
			fmt.Println(" (No providers configured locally)")
		}

		fmt.Println("\nActions:")
		fmt.Println("1. Add a Provider")
		if existingCfg != nil && len(existingCfg.Providers) > 0 {
			fmt.Println("2. Remove a Provider")
		}
		fmt.Println("9. Exit Configuration settings")

		choice, err := rl.Readline()
		if err != nil {
			break
		}

		switch choice {
		case "1":
			fmt.Print("\n--- ADD PROVIDER ---\n")
			rl.SetPrompt("Provider Key (e.g. 'home-server'): ")
			key, _ := rl.Readline()
			if key == "" {
				rl.SetPrompt("> ")
				continue
			}

			rl.SetPrompt("Human Name (e.g. 'Office Local LM Studio'): ")
			name, _ := rl.Readline()

			rl.SetPrompt("Type [ollama / lmstudio / llama-server / strata / openai]: ")
			pType, _ := rl.Readline()

			var defaultBase string
			switch pType {
			case "ollama":
				defaultBase = "http://localhost:11434"
			case "lmstudio":
				defaultBase = "http://localhost:1234/v1"
			case "llama-server":
				defaultBase = "http://localhost:8080"
			case "strata":
				defaultBase = "http://localhost:8080/v1"
			case "openai":
				defaultBase = "https://api.openai.com/v1"
			}

			promptOut := "Base URL"
			if defaultBase != "" {
				promptOut += fmt.Sprintf(" [%s]", defaultBase)
			}
			rl.SetPrompt(promptOut + ": ")
			baseURL, _ := rl.Readline()
			if baseURL == "" {
				baseURL = defaultBase
			}

			rl.SetPrompt("API Key (optional): ")
			apiKey, _ := rl.Readline()

			p := provider.ProviderConfig{
				Name:    name,
				Type:    pType,
				BaseURL: baseURL,
				APIKey:  apiKey,
			}

			if err := config.AddOrUpdateProvider(configPath, key, p); err != nil {
				fmt.Printf("Failed writing to yaml: %v\n", err)
			} else {
				fmt.Println("\n[Success] Added gracefully preserving configuration structure")
			}

		case "2":
			if existingCfg == nil || len(existingCfg.Providers) == 0 {
				fmt.Println("No providers to remove.")
				continue
			}
			rl.SetPrompt("Enter the exact key of provider to remove: ")
			key, _ := rl.Readline()

			if key != "" && existingCfg.Providers[key].Type != "" {
				if err := config.RemoveProvider(configPath, key); err != nil {
					fmt.Printf("Failed pruning yaml node: %v\n", err)
				} else {
					fmt.Printf("\n[Success] Removed provider '%s'.\n", key)
				}
			} else {
				fmt.Println("Provider key not found. Canceling...")
			}

		case "9", "exit", "quit":
			fmt.Println("Exiting config settings...")
			os.Exit(0)
		}

		rl.SetPrompt("> ")
	}
}
