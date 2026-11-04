package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/chzyer/readline"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

func newConfigCommand() *cobra.Command {
	var colorMode string
	command := &cobra.Command{
		Use:   "config",
		Short: "Open the interactive configuration wizard",
		Long:  `Interactively bootstrap configurations parsing YAML context setups securely.`,
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			runConfigWizard()
		},
	}
	command.PersistentFlags().StringVar(&colorMode, "color", "auto", "Colorize output: auto, always, or never")
	command.AddCommand(newConfigHelpCommand(&colorMode))
	return command
}

func newConfigHelpCommand(colorMode *string) *cobra.Command {
	command := &cobra.Command{
		Use:   "help",
		Short: "Describe all supported config.yaml options",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printConfigHelp(cmd.OutOrStdout(), *colorMode)
		},
	}
	return command
}

func newProxyConfigCommand() *cobra.Command {
	var colorMode string
	command := &cobra.Command{
		Use:   "config",
		Short: "Inspect proxy configuration reference",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printProxyConfigHelp(cmd.OutOrStdout(), colorMode)
		},
	}
	command.PersistentFlags().StringVar(&colorMode, "color", "auto", "Colorize output: auto, always, or never")
	command.AddCommand(newProxyConfigHelpCommand(&colorMode))
	return command
}

func newProxyConfigHelpCommand(colorMode *string) *cobra.Command {
	return &cobra.Command{
		Use:   "help",
		Short: "Describe all supported proxy.yaml options",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return printProxyConfigHelp(cmd.OutOrStdout(), *colorMode)
		},
	}
}

func printProxyConfigHelp(out io.Writer, colorMode string) error {
	colorize, err := shouldColorizeConfigHelp(out, colorMode)
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(out, renderProxyConfigHelp(colorize))
	return err
}

func printConfigHelp(out io.Writer, colorMode string) error {
	colorize, err := shouldColorizeConfigHelp(out, colorMode)
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(out, renderConfigHelp(colorize))
	return err
}

func shouldColorizeConfigHelp(out io.Writer, colorMode string) (bool, error) {
	switch colorMode {
	case "always":
		return true, nil
	case "never":
		return false, nil
	case "", "auto":
	default:
		return false, fmt.Errorf("invalid --color value %q (must be auto, always, or never)", colorMode)
	}

	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false, nil
	}
	if forceColor := os.Getenv("FORCE_COLOR"); forceColor != "" && forceColor != "0" {
		return true, nil
	}
	if file, ok := out.(interface{ Fd() uintptr }); ok {
		fd := file.Fd()
		return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd), nil
	}
	return false, nil
}

func renderConfigHelp(colorize bool) string {
	return renderHelpText(configHelpText, colorize)
}

func renderProxyConfigHelp(colorize bool) string {
	return renderHelpText(proxyConfigHelpText, colorize)
}

func renderHelpText(raw string, colorize bool) string {
	if !colorize {
		return raw
	}
	const yamlFence = "```yaml\n"
	start := strings.Index(raw, yamlFence)
	if start < 0 {
		return colorizeConfigHelpProse(raw)
	}
	end := strings.Index(raw[start+len(yamlFence):], "\n```")
	if end < 0 {
		return colorizeConfigHelpProse(raw[:start]) + colorizeConfigHelpYAML(raw[start:])
	}
	end += start + len(yamlFence)
	prose := colorizeConfigHelpProse(raw[:start])
	yaml := colorizeConfigHelpYAML(raw[start : end+len("\n```")])
	return prose + yaml + raw[end+len("\n```"):]
}

func colorizeConfigHelpProse(prose string) string {
	const (
		boldCyan   = "\x1b[1;36m"
		boldGreen  = "\x1b[1;32m"
		boldYellow = "\x1b[1;33m"
		muted      = "\x1b[38;5;245m"
	)
	const reset = "\x1b[0m"
	headings := map[string]struct{}{}
	for _, heading := range []string{
		"Configuration files", "Top-level options", "Providers: providers.<key>", "Database: database",
		"Sessions and automatic context compaction: session", "Example config.yaml", "Example proxy.yaml",
	} {
		headings[heading] = struct{}{}
	}
	var output strings.Builder
	for index, line := range strings.Split(prose, "\n") {
		if index > 0 {
			output.WriteByte('\n')
		}
		if _, ok := headings[line]; ok {
			output.WriteString(boldCyan + line + reset)
			continue
		}
		if match := configHelpOptionHeader.FindStringSubmatch(line); match != nil {
			output.WriteString("  " + boldYellow + match[1] + reset + " " + muted + match[2] + reset)
			continue
		}
		line = strings.ReplaceAll(line, "Scheme A", boldGreen+"Scheme A"+reset)
		line = strings.ReplaceAll(line, "Scheme B", boldGreen+"Scheme B"+reset)
		output.WriteString(line)
	}
	return output.String()
}

var configHelpOptionHeader = regexp.MustCompile(`^  ([a-z0-9_.]+) (\([^)]+\))$`)

func colorizeConfigHelpYAML(block string) string {
	const (
		muted      = "\x1b[38;5;245m"
		cyan       = "\x1b[36m"
		boldYellow = "\x1b[1;33m"
		green      = "\x1b[32m"
		magenta    = "\x1b[35m"
		reset      = "\x1b[0m"
	)
	var output strings.Builder
	for index, line := range strings.Split(block, "\n") {
		if index > 0 {
			output.WriteByte('\n')
		}
		switch {
		case line == "```yaml" || line == "```":
			output.WriteString(muted + line + reset)
		case strings.HasPrefix(strings.TrimSpace(line), "#"):
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			output.WriteString(indent + muted + strings.TrimLeft(line, " \t") + reset)
		default:
			output.WriteString(colorizeConfigHelpYAMLLine(line, cyan, boldYellow, green, magenta, reset))
		}
	}
	return output.String()
}

func colorizeConfigHelpYAMLLine(line, cyan, boldYellow, green, magenta, reset string) string {
	content, comment := splitConfigHelpYAMLComment(line)
	leading := content[:len(content)-len(strings.TrimLeft(content, " \t"))]
	body := strings.TrimLeft(content, " \t")
	if body == "" {
		return line
	}

	listMarker := ""
	if strings.HasPrefix(body, "- ") {
		listMarker = boldYellow + "-" + reset + body[1:2]
		body = body[2:]
	}
	if keyMatch := configHelpYAMLKey.FindStringSubmatchIndex(body); keyMatch != nil {
		key := body[keyMatch[2]:keyMatch[3]]
		colon := body[keyMatch[4]:keyMatch[5]]
		value := body[keyMatch[1]:]
		return leading + listMarker + cyan + key + reset + colon + colorizeConfigHelpYAMLValue(value, green, magenta, reset) + comment
	}
	return leading + listMarker + colorizeConfigHelpYAMLValue(body, green, magenta, reset) + comment
}

var configHelpYAMLKey = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_-]*)(:)`)

func splitConfigHelpYAMLComment(line string) (string, string) {
	quoted := byte(0)
	for index := 0; index < len(line); index++ {
		switch line[index] {
		case '\'', '"':
			if quoted == 0 {
				quoted = line[index]
			} else if quoted == line[index] {
				quoted = 0
			}
		case '#':
			if quoted == 0 && (index == 0 || line[index-1] == ' ' || line[index-1] == '\t') {
				return line[:index], "\x1b[38;5;245m" + line[index:] + "\x1b[0m"
			}
		}
	}
	return line, ""
}

func colorizeConfigHelpYAMLValue(value, green, magenta, reset string) string {
	whitespace := value[:len(value)-len(strings.TrimLeft(value, " \t"))]
	trimmed := strings.TrimRight(value, " \t\r")
	trailing := value[len(trimmed):]
	scalar := strings.TrimSpace(trimmed)
	if scalar == "" {
		return value
	}
	color := green
	if scalar == "true" || scalar == "false" || configHelpNumericValue.MatchString(scalar) || configHelpDurationValue.MatchString(scalar) {
		color = magenta
	}
	return whitespace + color + scalar + reset + trailing
}

var (
	configHelpNumericValue  = regexp.MustCompile(`^[+-]?(?:\d+(?:\.\d+)?)(?:%|[kK])?$`)
	configHelpDurationValue = regexp.MustCompile(`^(?:\d+(?:\.\d+)?(?:ns|us|µs|ms|s|m|h|d))+$`)
)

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
  rules ([]rule, optional)
      session.rules are ordered overrides for automatic compaction and
      threshold; later matching rules win. Each rule has a match list and a
      nested compaction block that must set auto and/or threshold. The match can
      use either of these forms:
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
      compaction:
        threshold: 16k
    - match:
        - id: "openai/*"
          provider: ollama-local
        - id: "qwen-*"
          provider: llama-server
      compaction:
        threshold: 12k
    - match:
        - provider_type: ollama
      compaction:
        auto: false
` + "```\n"

const proxyConfigHelpText = `Configuration files
  Default proxy configuration: ~/.config/golemmus/proxy.yaml. If it is absent,
  golemmus proxy falls back to ~/.config/golemmus/config.yaml. The -c / --config
  flag selects a different file.
  Values may expand environment variables using ${VAR} or $VAR syntax, for
  example: api_key: ${PROXY_API_KEY}.

Top-level options
  listen (string, optional)
      TCP address for golemmus proxy; defaults to 127.0.0.1:8090. The -l / --listen
      flag overrides this value.
  api_key (string, optional)
      Shared bearer token required from clients connecting to the proxy. Clients
      send it in the Authorization: Bearer <api_key> header.
  default_provider (string)
      Key of the provider advertised as the default by GET /providers.

Providers: providers.<key>
  name (string, optional)
      Human-readable label; defaults to the provider key.
  type (string)
      Provider adapter: ollama, lmstudio, llama-server, strata, or openai.
  base_url (string)
      Upstream provider API base URL using http:// or https://. The proxy rewrites
      this to /providers/<key>/v1 in GET /providers responses.
  api_key (string, optional)
      Upstream provider API key injected when forwarding requests. It is stripped
      from GET /providers responses so upstream secrets are not exposed.
  model (string, optional)
      Default model ID advertised for this provider.
  models ([]string, optional)
      Static model IDs advertised for this provider.
  model_self_management (bool, optional)
      Advertise model load/unload management to clients when switching models.
  extra (map, optional)
      Additional provider-specific attributes kept private on the proxy server.

Example proxy.yaml
` + "```yaml\n" + `listen: 127.0.0.1:8090
api_key: ${PROXY_API_KEY}
default_provider: openai
providers:
  openai:
    name: OpenAI
    type: openai
    base_url: https://api.openai.com/v1
    api_key: ${OPENAI_API_KEY}
    models: [gpt-4o-mini]
  local:
    name: Local Ollama
    type: ollama
    base_url: http://localhost:11434
    model: llama3.2
    model_self_management: true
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
