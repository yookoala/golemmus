package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/provider"
)

func newConfigCommand() *cobra.Command {
	var colorMode string
	command := &cobra.Command{
		Use:   "config",
		Short: "Inspect or interactively configure config.yaml",
		Long:  `Inspect supported config.yaml options or open the interactive configuration wizard.`,
		Args:  cobra.NoArgs,
	}
	command.PersistentFlags().StringVar(&colorMode, "color", "auto", "Colorize output: auto, always, or never")
	command.AddCommand(newConfigHelpCommand(&colorMode))
	command.AddCommand(newConfigWizardCommand(&colorMode))
	return command
}

func newConfigWizardCommand(colorMode *string) *cobra.Command {
	var configPath string
	command := &cobra.Command{
		Use:   "wizard",
		Short: "Open the interactive config.yaml configuration wizard",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := resolveConfigWizardPath(configPath)
			if err != nil {
				return err
			}
			return runConfigWizardWithIO(path, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), *colorMode)
		},
	}
	command.Flags().StringVarP(&configPath, "config", "c", "", "Path to the config.yaml file")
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
		"Configuration files", "Top-level options", "Providers: providers.<key>",
		"GitHub Copilot provider: type copilot", "Database: database",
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
  tui.enter_key_mode (string, optional)
      Enter key behavior in the TUI input: submit (default) or newline.

Providers: providers.<key>
  name (string, optional)
      Human-readable label; defaults to the provider key.
  type (string)
      Provider adapter: ollama, lmstudio, llama-server, strata, openai, or
      copilot.
  base_url (string)
      Provider API base URL. Required for every provider type except copilot,
      where it is an optional override of the API URL returned by the Copilot
      session-token exchange. Omitting it for openai falls back to the
      official OpenAI endpoint for inference.
  api_key (string, optional)
      Upstream provider API key. Environment variables in values are expanded.
      Not used by copilot; see the GitHub Copilot provider section below.
  model (string, optional)
      Default model ID for this provider.
  models ([]string, optional)
      Static model IDs. If omitted, models are discovered dynamically; if set,
      they replace discovery, including discovery from the Copilot model
      catalog.
  model_self_management (bool, optional)
      Automatically load and unload models when switching models. Supported by
      ollama, lmstudio, and strata.
  extra (map, optional)
      Additional provider-specific attributes.

GitHub Copilot provider: type copilot
  Copilot signs in with a GitHub account token and exchanges it for
  short-lived Copilot session tokens, so providers.<key>.api_key is not
  used. Run golemmus connect (requires a terminal) to sign in through the
  GitHub device flow: credentials are stored at
  ${XDG_DATA_HOME:-$HOME/.local/share}/golemmus/auth.yaml (mode 0600), the
  GitHub account and Copilot subscription are validated without spending
  inference tokens, and a providers.copilot entry can optionally be added
  to config.yaml, which also sets default_provider: copilot when unset.
  When no auth.yaml entry exists, the GitHub token is taken from the
  environment in priority order: COPILOT_GITHUB_TOKEN, GH_TOKEN,
  GITHUB_TOKEN.
  The session-token exchange response selects the inference API URL so
  individual and business/enterprise accounts route correctly; base_url
  overrides it. A base_url override is used verbatim for chat inference,
  while model catalog requests trim a trailing /v1 before querying
  /models. Session tokens are cached in memory and never persisted.
  Models are discovered from the Copilot model catalog, limited to models
  enabled in the Copilot model picker. A static models list replaces that
  discovery, and session compaction overrides (for example a session.rules
  match with provider_type: copilot) adjust compaction when the catalog's
  context sizes need compensating.
  Copilot providers are not proxyable: golemmus proxy rejects providers
  of type copilot because their credentials are dynamic session tokens,
  not a static api_key the proxy can inject.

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
  max_tool_generations (int, optional)
      Maximum tool-calling generations per turn; defaults to 0 (unlimited) and
      must not be negative. Set a positive integer to cap tool rounds per turn.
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
  copilot:
    name: GitHub Copilot
    type: copilot # signed in with golemmus connect; remove this entry when the file is used for golemmus proxy
database:
  backup_interval: 24h
  backup_keep: 7
tui:
  enter_key_mode: submit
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
      Providers of type copilot are not proxyable and are rejected at
      startup: Copilot credentials are dynamic session tokens, not a static
      api_key the proxy can inject.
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

type configTargetMode int

const (
	configModeCreateWritable configTargetMode = iota
	configModeEditWritable
	configModeReadOnlyStdout
)

const initialConfigYAML = "default_provider: \"\"\nproviders: {}\n"

func resolveConfigWizardPath(path string) (string, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		return filepath.Join(home, ".config", "golemmus", "config.yaml"), nil
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	return filepath.Clean(os.ExpandEnv(path)), nil
}

// detectConfigTarget checks permission bits as well as attempting writes:
// effective root can write through filesystem permission bits in tests.
func detectConfigTarget(configPath string) (configTargetMode, []byte, error) {
	info, err := os.Stat(configPath)
	if err == nil {
		data, readErr := os.ReadFile(configPath)
		if readErr != nil {
			data = nil
		}
		if info.Mode().Perm()&0222 == 0 {
			return configModeReadOnlyStdout, data, nil
		}
		file, openErr := os.OpenFile(configPath, os.O_WRONLY|os.O_APPEND, 0)
		if openErr != nil {
			return configModeReadOnlyStdout, data, nil
		}
		_ = file.Close()
		return configModeEditWritable, data, nil
	}
	if !os.IsNotExist(err) {
		return configModeReadOnlyStdout, nil, nil
	}

	directory := filepath.Dir(configPath)
	ancestor := directory
	for {
		ancestorInfo, ancestorErr := os.Stat(ancestor)
		if ancestorErr == nil {
			if ancestorInfo.Mode().Perm()&0222 == 0 {
				return configModeReadOnlyStdout, nil, nil
			}
			break
		}
		if !os.IsNotExist(ancestorErr) {
			return configModeReadOnlyStdout, nil, nil
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return configModeReadOnlyStdout, nil, nil
		}
		ancestor = parent
	}
	if err := os.MkdirAll(directory, 0755); err != nil {
		return configModeReadOnlyStdout, nil, nil
	}
	probe, err := os.CreateTemp(directory, ".golemmus-write-check-*")
	if err != nil {
		return configModeReadOnlyStdout, nil, nil
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return configModeReadOnlyStdout, nil, nil
	}
	if err := os.Remove(name); err != nil {
		return configModeReadOnlyStdout, nil, nil
	}
	return configModeCreateWritable, nil, nil
}

func runConfigWizardWithIO(configPath string, in io.Reader, out, errOut io.Writer, colorMode string) error {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = io.Discard
	}
	colorize, err := shouldColorizeConfigHelp(out, colorMode)
	if err != nil {
		return err
	}
	mode, data, err := detectConfigTarget(configPath)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		data = []byte(initialConfigYAML)
	}
	uiOut := out
	if mode == configModeReadOnlyStdout && isRedirectedFileWriter(out) && errOut != nil {
		uiOut = errOut
	}
	reader := bufio.NewReader(in)
	for {
		printWizardHeader(uiOut, configPath, mode, colorize)
		cfg, parseErr := config.ParseBytes(data)
		if parseErr != nil {
			fmt.Fprintf(uiOut, "%s\n", wizardStyle("[Warning] Could not parse current YAML: "+parseErr.Error(), "\x1b[31m", colorize))
		}
		printWizardSummary(uiOut, cfg, colorize)
		printWizardMenu(uiOut, mode, colorize)
		choice, ok, readErr := readWizardLine(reader)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if !ok {
			return finishConfigWizard(configPath, mode, data, uiOut, out, colorize)
		}
		choice = strings.TrimSpace(choice)
		var updated []byte
		switch choice {
		case "1":
			updated, err = wizardUpsertProvider(reader, uiOut, data, colorize)
		case "2":
			updated, err = wizardRemoveProvider(reader, uiOut, data, colorize)
		case "3":
			updated, err = wizardUpdateTopLevel(reader, uiOut, data, colorize)
		case "4":
			updated, err = wizardUpdateDatabase(reader, uiOut, data, colorize)
		case "5":
			updated, err = wizardUpdateSession(reader, uiOut, data, colorize)
		case "6":
			updated, err = wizardManageRules(reader, uiOut, data, colorize)
		case "7":
			fmt.Fprintln(uiOut, wizardStyle("--- CURRENT CONFIGURATION ---", "\x1b[1;36m", colorize))
			writeConfigYAML(uiOut, data, colorize)
			continue
		case "9", "save", "exit", "quit":
			return finishConfigWizard(configPath, mode, data, uiOut, out, colorize)
		case "0", "abort", "discard":
			fmt.Fprintln(uiOut, wizardStyle("[Canceled] Exited without saving changes.", "\x1b[1;33m", colorize))
			return nil
		default:
			fmt.Fprintf(uiOut, "%s\n", wizardStyle("[Error] Choose an action from the menu.", "\x1b[31m", colorize))
			continue
		}
		if err != nil {
			fmt.Fprintf(uiOut, "%s\n", wizardStyle("[Error] "+err.Error(), "\x1b[31m", colorize))
			continue
		}
		if updated == nil {
			continue
		}
		data = updated
		fmt.Fprintln(uiOut, wizardStyle("[Success] Configuration updated.", "\x1b[1;32m", colorize))
	}
}

func isRedirectedFileWriter(out io.Writer) bool {
	file, ok := out.(interface{ Fd() uintptr })
	return ok && !isatty.IsTerminal(file.Fd()) && !isatty.IsCygwinTerminal(file.Fd())
}

func readWizardLine(reader *bufio.Reader) (string, bool, error) {
	line, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", false, err
	}
	if err == io.EOF && line == "" {
		return "", false, io.EOF
	}
	return strings.TrimRight(line, "\r\n"), true, err
}

func printWizardHeader(out io.Writer, path string, mode configTargetMode, colorize bool) {
	fmt.Fprintln(out, wizardStyle("Golemmus Configuration Wizard", "\x1b[1;36m", colorize))
	fmt.Fprintf(out, "Target: %s\n", path)
	switch mode {
	case configModeCreateWritable:
		fmt.Fprintf(out, "Mode:   %s\n", wizardStyle("CREATE", "\x1b[1;32m", colorize)+" — File does not exist yet; changes will create and save to "+path+".")
	case configModeEditWritable:
		fmt.Fprintf(out, "Mode:   %s\n", wizardStyle("EDIT", "\x1b[1;32m", colorize)+" — You have write permission; changes will update "+path+" in place (preserving comments).")
	default:
		fmt.Fprintf(out, "Mode:   %s\n", wizardStyle("READ-ONLY (STDOUT)", "\x1b[1;33m", colorize)+" — No write permission for "+path+"; changes are kept in memory and the resulting YAML will be printed to STDOUT when you exit.")
	}
}

func printWizardSummary(out io.Writer, cfg *config.Config, colorize bool) {
	fmt.Fprintln(out, wizardStyle("Providers", "\x1b[1;36m", colorize))
	if cfg == nil || len(cfg.Providers) == 0 {
		fmt.Fprintf(out, "  %s\n", wizardStyle("(none configured)", "\x1b[38;5;245m", colorize))
	} else {
		for key, providerConfig := range cfg.Providers {
			defaultTag := ""
			if key == cfg.DefaultProvider {
				defaultTag = " " + wizardStyle("(default)", "\x1b[1;32m", colorize)
			}
			fmt.Fprintf(out, "  %s [%s]%s\n", wizardStyle(key, "\x1b[1;33m", colorize), wizardStyle(providerConfig.Type, "\x1b[35m", colorize), defaultTag)
		}
	}
	if cfg == nil {
		return
	}
	fmt.Fprintln(out, wizardStyle("Top-Level & Proxy", "\x1b[1;36m", colorize))
	writeWizardSummaryField(out, "default_provider", cfg.DefaultProvider, colorize)
	writeWizardSummaryField(out, "proxy_url", cfg.ProxyURL, colorize)
	apiKeyStatus := ""
	if cfg.APIKey != "" {
		apiKeyStatus = "(set)"
	}
	writeWizardSummaryField(out, "api_key", apiKeyStatus, colorize)
	writeWizardSummaryField(out, "listen", cfg.Listen, colorize)
	fmt.Fprintln(out, wizardStyle("Database Backups", "\x1b[1;36m", colorize))
	writeWizardSummaryField(out, "backup_interval", cfg.Database.BackupInterval, colorize)
	backupKeep := ""
	if cfg.Database.BackupKeep != nil {
		backupKeep = strconv.Itoa(*cfg.Database.BackupKeep)
	}
	writeWizardSummaryField(out, "backup_keep", backupKeep, colorize)
	fmt.Fprintln(out, wizardStyle("Session & Compaction", "\x1b[1;36m", colorize))
	writeWizardSummaryField(out, "retention", cfg.Session.Retention, colorize)
	if policy, err := cfg.SessionPolicy(); err == nil {
		writeWizardSummaryField(out, "compaction.auto", strconv.FormatBool(policy.Compaction.Auto), colorize)
		writeWizardSummaryField(out, "compaction.threshold", formatCompactionThreshold(policy.Compaction.Threshold), colorize)
		writeWizardSummaryField(out, "compaction.refresh_turns", strconv.Itoa(policy.Compaction.RefreshTurns), colorize)
	}
}

func writeWizardSummaryField(out io.Writer, key, value string, colorize bool) {
	styledValue := wizardStyle(value, "\x1b[35m", colorize)
	if value == "" {
		styledValue = wizardStyle("(not set)", "\x1b[38;5;245m", colorize)
	}
	fmt.Fprintf(out, "  %s: %s\n", wizardStyle(key, "\x1b[1;33m", colorize), styledValue)
}

func printWizardMenu(out io.Writer, mode configTargetMode, colorize bool) {
	fmt.Fprintln(out, wizardStyle("Actions", "\x1b[1;36m", colorize))
	for _, entry := range []struct{ number, label string }{
		{"1", "Add or Update a Provider"}, {"2", "Remove a Provider"}, {"3", "Configure Top-Level Settings"},
		{"4", "Configure Database Backups"}, {"5", "Configure Session & Compaction Defaults"},
		{"6", "Manage Session Rules"}, {"7", "View Current YAML"},
	} {
		fmt.Fprintf(out, "%s %s\n", wizardStyle(entry.number+".", "\x1b[1;33m", colorize), entry.label)
	}
	if mode == configModeReadOnlyStdout {
		fmt.Fprintf(out, "%s Print YAML to STDOUT & Exit\n", wizardStyle("9.", "\x1b[1;33m", colorize))
	} else {
		fmt.Fprintf(out, "%s Save & Exit\n", wizardStyle("9.", "\x1b[1;33m", colorize))
	}
	fmt.Fprintf(out, "%s Exit without Saving\n", wizardStyle("0.", "\x1b[1;33m", colorize))
}

func wizardStyle(text, code string, enabled bool) string {
	if !enabled {
		return text
	}
	return code + text + "\x1b[0m"
}

func writeConfigYAML(out io.Writer, data []byte, colorize bool) {
	text := string(data)
	if colorize {
		text = colorizeConfigHelpYAML(text)
	}
	_, _ = fmt.Fprint(out, text)
	if !strings.HasSuffix(text, "\n") {
		_, _ = fmt.Fprintln(out)
	}
}

func finishConfigWizard(path string, mode configTargetMode, data []byte, uiOut, out io.Writer, colorize bool) error {
	if mode == configModeReadOnlyStdout {
		if _, err := fmt.Fprintln(uiOut, wizardStyle("--- RESULTING CONFIG.YAML ---", "\x1b[1;36m", colorize)); err != nil {
			return err
		}
		return writeFinalConfigYAML(out, data, colorize)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	_, err := fmt.Fprintln(uiOut, wizardStyle("[Success] Configuration saved.", "\x1b[1;32m", colorize))
	return err
}

func writeFinalConfigYAML(out io.Writer, data []byte, colorize bool) error {
	text := string(data)
	if colorize {
		text = colorizeConfigHelpYAML(text)
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_, err := io.WriteString(out, text)
	return err
}

func askWizard(reader *bufio.Reader, out io.Writer, label, current string, clearable, colorize bool) (string, bool, error) {
	hint := ""
	if current != "" {
		hint = " " + wizardStyle("["+current+"]", "\x1b[38;5;245m", colorize)
	}
	if clearable {
		hint += " " + wizardStyle("(- clears)", "\x1b[38;5;245m", colorize)
	}
	if _, err := fmt.Fprintf(out, "%s%s: ", wizardStyle(label, "\x1b[1;33m", colorize), hint); err != nil {
		return "", false, err
	}
	line, ok, err := readWizardLine(reader)
	if !ok || err != nil && err != io.EOF {
		return "", ok, err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return current, true, nil
	}
	if clearable && line == "-" {
		return "", true, nil
	}
	return line, true, nil
}

func askSecretWizard(reader *bufio.Reader, out io.Writer, label, current string, colorize bool) (string, bool, error) {
	status := "(not set)"
	if current != "" {
		status = "(set; Enter keeps current value)"
	}
	if _, err := fmt.Fprintf(out, "%s %s (- clears): ", wizardStyle(label, "\x1b[1;33m", colorize), wizardStyle(status, "\x1b[38;5;245m", colorize)); err != nil {
		return "", false, err
	}
	line, ok, err := readWizardLine(reader)
	if !ok || err != nil && err != io.EOF {
		return "", ok, err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return current, true, nil
	}
	if line == "-" {
		return "", true, nil
	}
	return line, true, nil
}

func wizardUpsertProvider(reader *bufio.Reader, out io.Writer, data []byte, colorize bool) ([]byte, error) {
	key, ok, err := askWizard(reader, out, "Provider key", "", false, colorize)
	if err != nil || !ok {
		return nil, err
	}
	if key == "" {
		return nil, fmt.Errorf("provider key is required")
	}
	cfg, _ := config.ParseBytes(data)
	current := provider.ProviderConfig{}
	if cfg != nil {
		current = cfg.Providers[key]
	}
	name, ok, err := askWizard(reader, out, "Human name", current.Name, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	pType, ok, err := askWizard(reader, out, "Type (ollama, lmstudio, llama-server, strata, openai, copilot)", current.Type, false, colorize)
	if err != nil || !ok {
		return nil, err
	}
	baseDefault := defaultProviderBaseURL(pType)
	baseCurrent := current.BaseURL
	if baseCurrent == "" {
		baseCurrent = baseDefault
	}
	baseURL, ok, err := askWizard(reader, out, "Base URL", baseCurrent, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	apiKey, ok, err := askSecretWizard(reader, out, "API key", current.APIKey, colorize)
	if err != nil || !ok {
		return nil, err
	}
	model, ok, err := askWizard(reader, out, "Default model", current.Model, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	modelsCurrent := strings.Join(current.Models, ",")
	models, ok, err := askWizard(reader, out, "Static models (comma-separated)", modelsCurrent, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	selfCurrent := "n"
	if current.ModelSelfManagement {
		selfCurrent = "y"
	}
	self, ok, err := askWizard(reader, out, "Model self-management (y/N)", selfCurrent, false, colorize)
	if err != nil || !ok {
		return nil, err
	}
	modelList := []string{}
	for _, item := range strings.Split(models, ",") {
		if item = strings.TrimSpace(item); item != "" {
			modelList = append(modelList, item)
		}
	}
	return config.UpsertProviderBytes(data, key, provider.ProviderConfig{
		Name: name, Type: pType, BaseURL: baseURL, APIKey: apiKey, Model: model, Models: modelList,
		ModelSelfManagement: strings.EqualFold(self, "y") || strings.EqualFold(self, "yes"),
	})
}

func defaultProviderBaseURL(providerType string) string {
	switch providerType {
	case "ollama":
		return "http://localhost:11434"
	case "lmstudio":
		return "http://localhost:1234/v1"
	case "llama-server":
		return "http://localhost:8080"
	case "strata":
		return "http://localhost:8080/v1"
	case "openai":
		return "https://api.openai.com/v1"
	default:
		return ""
	}
}

func wizardRemoveProvider(reader *bufio.Reader, out io.Writer, data []byte, colorize bool) ([]byte, error) {
	cfg, err := config.ParseBytes(data)
	if err != nil {
		return nil, err
	}
	if len(cfg.Providers) == 0 {
		return nil, fmt.Errorf("no providers to remove")
	}
	key, ok, err := askWizard(reader, out, "Provider key to remove", "", false, colorize)
	if err != nil || !ok {
		return nil, err
	}
	if _, exists := cfg.Providers[key]; !exists {
		return nil, fmt.Errorf("provider %q not found", key)
	}
	return config.RemoveProviderBytes(data, key)
}

func wizardUpdateTopLevel(reader *bufio.Reader, out io.Writer, data []byte, colorize bool) ([]byte, error) {
	cfg, err := config.ParseBytes(data)
	if err != nil {
		return nil, err
	}
	defaultProvider, ok, err := askWizard(reader, out, "Default provider", cfg.DefaultProvider, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	proxyURL, ok, err := askWizard(reader, out, "Proxy URL", cfg.ProxyURL, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	apiKey, ok, err := askSecretWizard(reader, out, "Proxy API key", cfg.APIKey, colorize)
	if err != nil || !ok {
		return nil, err
	}
	listen, ok, err := askWizard(reader, out, "Listen address", cfg.Listen, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	return config.UpdateTopLevelBytes(data, defaultProvider, proxyURL, apiKey, listen)
}

func wizardUpdateDatabase(reader *bufio.Reader, out io.Writer, data []byte, colorize bool) ([]byte, error) {
	cfg, err := config.ParseBytes(data)
	if err != nil {
		return nil, err
	}
	interval, ok, err := askWizard(reader, out, "Backup interval", cfg.Database.BackupInterval, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	keepText := "7"
	if cfg.Database.BackupKeep != nil {
		keepText = strconv.Itoa(*cfg.Database.BackupKeep)
	}
	keepString, ok, err := askWizard(reader, out, "Backups to keep", keepText, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	var keep *int
	if keepString != "" {
		value, parseErr := strconv.Atoi(keepString)
		if parseErr != nil {
			return nil, fmt.Errorf("backup_keep must be an integer")
		}
		keep = &value
	}
	return config.UpdateDatabaseBytes(data, interval, keep)
}

func wizardUpdateSession(reader *bufio.Reader, out io.Writer, data []byte, colorize bool) ([]byte, error) {
	cfg, err := config.ParseBytes(data)
	if err != nil {
		return nil, err
	}
	retention, ok, err := askWizard(reader, out, "Session retention", cfg.Session.Retention, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	policy, err := cfg.SessionPolicy()
	if err != nil {
		return nil, err
	}
	autoDefault := strconv.FormatBool(policy.Compaction.Auto)
	autoText, ok, err := askWizard(reader, out, "Automatic compaction (true/false)", autoDefault, false, colorize)
	if err != nil || !ok {
		return nil, err
	}
	auto, err := strconv.ParseBool(autoText)
	if err != nil {
		return nil, fmt.Errorf("auto must be true or false")
	}
	thresholdDefault := formatCompactionThreshold(policy.Compaction.Threshold)
	threshold, ok, err := askWizard(reader, out, "Compaction threshold", thresholdDefault, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	refreshDefault := strconv.Itoa(policy.Compaction.RefreshTurns)
	refreshText, ok, err := askWizard(reader, out, "Refresh turns", refreshDefault, true, colorize)
	if err != nil || !ok {
		return nil, err
	}
	var refresh *int
	if refreshText != "" {
		value, parseErr := strconv.Atoi(refreshText)
		if parseErr != nil {
			return nil, fmt.Errorf("refresh_turns must be an integer")
		}
		refresh = &value
	}
	return config.UpdateSessionCompactionBytes(data, retention, &auto, threshold, refresh)
}

func formatCompactionThreshold(value config.CompactionThreshold) string {
	if value.IsPercentage() {
		return strconv.FormatFloat(value.Ratio()*100, 'f', -1, 64) + "%"
	}
	return strconv.Itoa(value.TokenLimit())
}

func wizardManageRules(reader *bufio.Reader, out io.Writer, data []byte, colorize bool) ([]byte, error) {
	cfg, err := config.ParseBytes(data)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "Session rules: %d\n1. Add Rule (Scheme A: model ID patterns)\n2. Add Rule (Scheme B: id / provider / provider_type)\n3. Remove Rule by number\n0. Back\n", len(cfg.Session.Rules))
	choice, ok, err := askWizard(reader, out, "Rule action", "0", false, colorize)
	if err != nil || !ok || choice == "0" {
		return nil, err
	}
	var matches []config.CompactionMatch
	switch choice {
	case "1":
		pattern, valid, askErr := askWizard(reader, out, "Model ID pattern", "", false, colorize)
		if askErr != nil || !valid {
			return nil, askErr
		}
		matches = []config.CompactionMatch{{ID: pattern}}
	case "2":
		id, valid, askErr := askWizard(reader, out, "Model ID pattern (optional)", "*", true, colorize)
		if askErr != nil || !valid {
			return nil, askErr
		}
		providerKey, valid, askErr := askWizard(reader, out, "Provider key (optional)", "", true, colorize)
		if askErr != nil || !valid {
			return nil, askErr
		}
		providerType, valid, askErr := askWizard(reader, out, "Provider type (optional)", "", true, colorize)
		if askErr != nil || !valid {
			return nil, askErr
		}
		matches = []config.CompactionMatch{{ID: id, Provider: providerKey, ProviderType: providerType}}
	case "3":
		indexText, valid, askErr := askWizard(reader, out, "Rule number", "", false, colorize)
		if askErr != nil || !valid {
			return nil, askErr
		}
		index, parseErr := strconv.Atoi(indexText)
		if parseErr != nil || index < 1 {
			return nil, fmt.Errorf("rule number must be a positive integer")
		}
		return config.RemoveSessionRuleBytes(data, index-1)
	default:
		return nil, fmt.Errorf("choose 1, 2, 3, or 0")
	}
	if len(matches) == 0 || matches[0].ID == "" && matches[0].Provider == "" && matches[0].ProviderType == "" {
		return nil, fmt.Errorf("at least one match field is required")
	}
	autoText, ok, err := askWizard(reader, out, "Override auto (true/false, blank for none)", "", false, colorize)
	if err != nil || !ok {
		return nil, err
	}
	var auto *bool
	if autoText != "" {
		value, parseErr := strconv.ParseBool(autoText)
		if parseErr != nil {
			return nil, fmt.Errorf("auto must be true or false")
		}
		auto = &value
	}
	threshold, ok, err := askWizard(reader, out, "Override threshold (blank for none)", "", false, colorize)
	if err != nil || !ok {
		return nil, err
	}
	return config.AddSessionRuleBytes(data, config.SessionRuleInput{Match: matches, Auto: auto, Threshold: threshold})
}
