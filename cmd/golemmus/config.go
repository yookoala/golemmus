package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/chzyer/readline"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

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
