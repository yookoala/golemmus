package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/hub"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/proxy"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestConfigHelpCommandDocumentsAndParsesExample(t *testing.T) {
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newConfigCommand())
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"config", "help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute config help: %v", err)
	}

	for _, section := range []string{
		"default_provider", "proxy_url", "api_key", "listen", "providers",
		"model_self_management", "database", "backup_interval", "backup_keep",
		"session", "retention", "compaction", "threshold", "refresh_turns", "session.rules",
		"rules", "provider_type",
		"copilot", "golemmus connect", "auth.yaml", "COPILOT_GITHUB_TOKEN", "GH_TOKEN",
		"GITHUB_TOKEN", "not proxyable",
	} {
		if !strings.Contains(output.String(), section) {
			t.Errorf("config help output does not document %q", section)
		}
	}

	const exampleStart = "```yaml\n"
	const exampleEnd = "\n```"
	content := output.String()
	start := strings.Index(content, exampleStart)
	if start < 0 {
		t.Fatal("config help output does not contain a YAML example")
	}
	start += len(exampleStart)
	end := strings.Index(content[start:], exampleEnd)
	if end < 0 {
		t.Fatal("config help YAML example is missing its closing fence")
	}
	exampleFile := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(exampleFile, []byte(content[start:start+end]), 0600); err != nil {
		t.Fatalf("write config help example: %v", err)
	}
	cfg, err := config.Load(exampleFile)
	if err != nil {
		t.Fatalf("parse config help example: %v", err)
	}
	if len(cfg.Session.Rules) != 3 || cfg.Session.Rules[0].Compaction.Threshold == nil || cfg.Session.Rules[1].Compaction.Threshold == nil || cfg.Session.Rules[2].Compaction.Auto == nil {
		t.Fatalf("config help example does not use session.rules with nested compaction overrides: %+v", cfg.Session.Rules)
	}
	if strings.Contains(content, "compaction.rules") {
		t.Fatal("config help documents the obsolete session.compaction.rules path")
	}
	copilotProvider, ok := cfg.Providers["copilot"]
	if !ok || copilotProvider.Type != "copilot" {
		t.Fatalf("config help example does not document a copilot provider: %+v", cfg.Providers)
	}
	if copilotProvider.APIKey != "" || copilotProvider.BaseURL != "" {
		t.Fatalf("copilot example should not need api_key or base_url: %+v", copilotProvider)
	}
}

func TestConfigWithoutSubcommandPrintsSubcommandHelp(t *testing.T) {
	command := newConfigCommand()
	if command.Run != nil || command.RunE != nil {
		t.Fatal("naked config command must not launch the wizard")
	}
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatalf("execute naked config command: %v", err)
	}
	for _, want := range []string{"help", "wizard"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("config help missing %q: %s", want, output.String())
		}
	}
}

func TestConfigWizardCreatesConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.yaml")
	output := executeConfigWizard(t, path, "9\n", "never")
	if !strings.Contains(output, "Mode:   CREATE") {
		t.Fatalf("wizard did not show CREATE mode:\n%s", output)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("wizard did not create config file: %v", err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("created config is invalid: %v", err)
	}
}

func TestConfigWizardAcceptsShortConfigFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "short-flag.yaml")
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newConfigCommand())
	var output bytes.Buffer
	root.SetIn(strings.NewReader("9\n"))
	root.SetOut(&output)
	root.SetArgs([]string{"config", "wizard", "-c", path, "--color=never"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute config wizard with -c: %v", err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("short --config alias did not create valid config: %v", err)
	}
}

func TestConfigWizardEditsAllSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const initial = `# preserved header
default_provider: old
providers:
  old:
    type: ollama
database:
  backup_interval: 24h
  backup_keep: 7
session:
  retention: 30d
  compaction:
    auto: true
    threshold: 80%
    refresh_turns: 5
`
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	input := strings.Join([]string{
		"1", "local", "Local Provider", "ollama", "", "provider-key", "qwen", "qwen,qwen-coder", "y",
		"2", "old",
		"3", "local", "https://proxy.example", "proxy-key", "127.0.0.1:8090",
		"4", "6h", "3",
		"5", "14d", "false", "70%", "9",
		"6", "1", "qwen-*", "", "60%",
		"6", "2", "gpt-*", "remote", "openai", "false", "16k",
		"7", "9",
	}, "\n") + "\n"
	output := executeConfigWizard(t, path, input, "never")
	if !strings.Contains(output, "Mode:   EDIT") {
		t.Fatalf("wizard did not show EDIT mode:\n%s", output)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("load edited config: %v", err)
	}
	local, exists := cfg.Providers["local"]
	if !exists || local.Name != "Local Provider" || local.Type != "ollama" || local.BaseURL != "http://localhost:11434" || local.APIKey != "provider-key" || local.Model != "qwen" || len(local.Models) != 2 || !local.ModelSelfManagement {
		t.Fatalf("provider config = %+v, exists %t", local, exists)
	}
	if _, exists := cfg.Providers["old"]; exists {
		t.Fatal("removed provider remains in config")
	}
	if cfg.DefaultProvider != "local" || cfg.ProxyURL != "https://proxy.example" || cfg.APIKey != "proxy-key" || cfg.Listen != "127.0.0.1:8090" {
		t.Fatalf("top-level config = %+v", cfg)
	}
	if cfg.Database.BackupInterval != "6h" || cfg.Database.BackupKeep == nil || *cfg.Database.BackupKeep != 3 {
		t.Fatalf("database config = %+v", cfg.Database)
	}
	if cfg.Session.Retention != "14d" || cfg.Session.Compaction.Auto == nil || *cfg.Session.Compaction.Auto || cfg.Session.Compaction.RefreshTurns != 9 || len(cfg.Session.Rules) != 2 {
		t.Fatalf("session config = %+v", cfg.Session)
	}
	if got := cfg.Session.Rules[0].Match[0].ID; got != "qwen-*" {
		t.Errorf("Scheme A match = %q", got)
	}
	if got := cfg.Session.Rules[1].Match[0]; got.ID != "gpt-*" || got.Provider != "remote" || got.ProviderType != "openai" {
		t.Errorf("Scheme B match = %+v", got)
	}
	contents, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(contents), "# preserved header") {
		t.Fatalf("existing comment not preserved: err=%v contents:\n%s", err, contents)
	}
	if !strings.Contains(output, "CURRENT CONFIGURATION") {
		t.Fatal("menu action 7 did not display YAML preview")
	}
}

func TestConfigWizardReadOnlyPrintsResultWithoutWritingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const initial = "default_provider: \"\"\nproviders: {}\n"
	if err := os.WriteFile(path, []byte(initial), 0400); err != nil {
		t.Fatal(err)
	}
	output := executeConfigWizard(t, path, "3\nlocal\nhttps://proxy.example\nsecret\n127.0.0.1:9000\n9\n", "never")
	if !strings.Contains(output, "READ-ONLY (STDOUT)") || !strings.Contains(output, "--- RESULTING CONFIG.YAML ---") {
		t.Fatalf("read-only wizard output missing mode or result:\n%s", output)
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != initial {
		t.Fatalf("read-only mode changed disk file: err=%v contents=%q", err, contents)
	}
	resultStart := strings.Index(output, "--- RESULTING CONFIG.YAML ---")
	result := output[resultStart+len("--- RESULTING CONFIG.YAML ---"):]
	if !strings.Contains(result, "proxy_url: https://proxy.example") || !strings.Contains(result, "api_key: secret") || !strings.Contains(result, "listen: 127.0.0.1:9000") {
		t.Fatalf("read-only output does not contain updated YAML:\n%s", result)
	}
}

func TestConfigWizardExitWithoutSaving(t *testing.T) {
	t.Run("edit mode leaves existing file untouched", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		const initial = "default_provider: old\nproviders: {}\n"
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}

		output := executeConfigWizard(t, path, "3\nlocal\nhttps://proxy.example\nsecret\n127.0.0.1:9000\n0\n", "never")
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(contents) != initial {
			t.Fatalf("discard changed existing config: got %q, want %q", contents, initial)
		}
		if !strings.Contains(output, "0. Exit without Saving") || !strings.Contains(output, "[Canceled] Exited without saving changes.") {
			t.Fatalf("wizard did not show or report the discard action:\n%s", output)
		}
	})

	t.Run("create mode leaves target uncreated", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nested", "config.yaml")
		output := executeConfigWizard(t, path, "3\nlocal\nhttps://proxy.example\nsecret\n127.0.0.1:9000\n0\n", "never")
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("discard created config file: %v", err)
		}
		if !strings.Contains(output, "[Canceled] Exited without saving changes.") {
			t.Fatalf("wizard did not report discard:\n%s", output)
		}
	})

	t.Run("read-only mode does not print YAML to stdout", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		const initial = "default_provider: \"\"\nproviders: {}\n"
		if err := os.WriteFile(path, []byte(initial), 0400); err != nil {
			t.Fatal(err)
		}
		stdoutPath := filepath.Join(t.TempDir(), "stdout")
		stdout, err := os.Create(stdoutPath)
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		if err := runConfigWizardWithIO(path, strings.NewReader("3\nlocal\nhttps://proxy.example\nsecret\n127.0.0.1:9000\n0\n"), stdout, &stderr, "never"); err != nil {
			stdout.Close()
			t.Fatalf("run read-only wizard: %v", err)
		}
		if err := stdout.Close(); err != nil {
			t.Fatal(err)
		}
		result, err := os.ReadFile(stdoutPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(result) != 0 {
			t.Fatalf("discard printed YAML to stdout: %q", result)
		}
		contents, err := os.ReadFile(path)
		if err != nil || string(contents) != initial {
			t.Fatalf("discard changed read-only config: err=%v contents=%q", err, contents)
		}
		if !strings.Contains(stderr.String(), "READ-ONLY (STDOUT)") || !strings.Contains(stderr.String(), "[Canceled] Exited without saving changes.") {
			t.Fatalf("read-only wizard did not report discard:\n%s", stderr.String())
		}
	})
}

func TestConfigWizardReadOnlyMissingTargetPrintsValidInitialYAML(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0500); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "config.yaml")
	output := executeConfigWizard(t, path, "9\n", "never")
	if !strings.Contains(output, "READ-ONLY (STDOUT)") || !strings.Contains(output, "default_provider:") || !strings.Contains(output, "providers:") {
		t.Fatalf("read-only missing target did not print initial config YAML:\n%s", output)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("read-only mode created target file: %v", err)
	}
}

func TestConfigWizardReadOnlyRedirectKeepsStdoutAsYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("default_provider: \"\"\nproviders: {}\n"), 0400); err != nil {
		t.Fatal(err)
	}
	stdoutPath := filepath.Join(t.TempDir(), "stdout.yaml")
	stdout, err := os.Create(stdoutPath)
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if err := runConfigWizardWithIO(path, strings.NewReader("9\n"), stdout, &stderr, "auto"); err != nil {
		stdout.Close()
		t.Fatalf("run read-only wizard: %v", err)
	}
	if err := stdout.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := os.ReadFile(stdoutPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(result), "default_provider:") || strings.Contains(string(result), "Actions") || !strings.Contains(stderr.String(), "READ-ONLY (STDOUT)") {
		t.Fatalf("redirected stdout/UI separation failed: stdout=%q stderr=%q", result, stderr.String())
	}
	if _, err := config.ParseBytes(result); err != nil {
		t.Fatalf("redirected stdout is not valid YAML: %v", err)
	}
}

func TestConfigWizardColorModes(t *testing.T) {
	always := executeConfigWizard(t, filepath.Join(t.TempDir(), "always.yaml"), "9\n", "always")
	never := executeConfigWizard(t, filepath.Join(t.TempDir(), "never.yaml"), "9\n", "never")
	for _, style := range []string{
		"\x1b[1;36mGolemmus Configuration Wizard\x1b[0m",
		"\x1b[1;36mTop-Level & Proxy\x1b[0m",
		"\x1b[1;33mdefault_provider\x1b[0m",
		"\x1b[35m80%\x1b[0m",
	} {
		if !strings.Contains(always, style) {
			t.Errorf("--color=always output missing style %q:\n%s", style, always)
		}
	}
	if strings.Contains(never, "\x1b[") {
		t.Fatalf("--color=never emitted ANSI sequences:\n%s", never)
	}
}

func TestConfigWizardDoesNotRevealExistingAPIKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const initial = `api_key: proxy-super-secret
providers:
  local:
    type: ollama
    api_key: provider-super-secret
`
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	output := executeConfigWizard(t, path, "3\n\n\n\n\n9\n", "never")
	for _, secret := range []string{"proxy-super-secret", "provider-super-secret"} {
		if strings.Contains(output, secret) {
			t.Errorf("wizard output exposed %q:\n%s", secret, output)
		}
	}
	contents, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(contents), "proxy-super-secret") || !strings.Contains(string(contents), "provider-super-secret") {
		t.Fatalf("blank secret prompts did not preserve existing keys: err=%v contents=%s", err, contents)
	}
}

func executeConfigWizard(t *testing.T, path, input, colorMode string) string {
	t.Helper()
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newConfigCommand())
	var output, errorOutput bytes.Buffer
	root.SetIn(strings.NewReader(input))
	root.SetOut(&output)
	root.SetErr(&errorOutput)
	root.SetArgs([]string{"config", "wizard", "--config", path, "--color=" + colorMode})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute config wizard: %v; stderr=%s", err, errorOutput.String())
	}
	return output.String()
}

func TestConfigHelpCommandRejectsExtraArguments(t *testing.T) {
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newConfigCommand())
	root.SetArgs([]string{"config", "help", "extra"})
	if err := root.Execute(); err == nil {
		t.Fatal("config help accepted an unexpected argument")
	}
}

func TestProxyConfigHelpCommandDocumentsAndValidatesExample(t *testing.T) {
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newProxyCommand())
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"proxy", "config", "help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute proxy config help: %v", err)
	}

	for _, option := range []string{
		"proxy.yaml", "listen", "api_key", "default_provider", "providers", "base_url", "model_self_management",
		"copilot", "not proxyable",
	} {
		if !strings.Contains(output.String(), option) {
			t.Errorf("proxy config help output does not document %q", option)
		}
	}

	content := output.String()
	const exampleStart = "```yaml\n"
	const exampleEnd = "\n```"
	start := strings.Index(content, exampleStart)
	if start < 0 {
		t.Fatal("proxy config help output does not contain a YAML example")
	}
	start += len(exampleStart)
	end := strings.Index(content[start:], exampleEnd)
	if end < 0 {
		t.Fatal("proxy config help YAML example is missing its closing fence")
	}
	exampleFile := filepath.Join(t.TempDir(), "proxy.yaml")
	if err := os.WriteFile(exampleFile, []byte(content[start:start+end]), 0600); err != nil {
		t.Fatalf("write proxy config help example: %v", err)
	}
	cfg, err := config.Load(exampleFile)
	if err != nil {
		t.Fatalf("parse proxy config help example: %v", err)
	}
	if _, err := proxy.NewHandler(cfg); err != nil {
		t.Fatalf("create proxy handler from help example: %v", err)
	}
}

func TestProxyConfigHelpPersistentColorFlag(t *testing.T) {
	var outputs []string
	for _, args := range [][]string{
		{"proxy", "config", "--color=always", "help"},
		{"proxy", "config", "help", "--color=always"},
	} {
		root := &cobra.Command{Use: "golemmus"}
		root.AddCommand(newProxyCommand())
		var output bytes.Buffer
		root.SetOut(&output)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("execute %v: %v", args, err)
		}
		outputs = append(outputs, output.String())
	}
	if outputs[0] != outputs[1] {
		t.Fatal("color flag before and after help produced different output")
	}
	if !strings.Contains(outputs[0], "\x1b[") {
		t.Fatal("--color=always did not colorize proxy config help")
	}
	plain := executeProxyConfigHelp(t, "never")
	if stripped := ansi.Strip(outputs[0]); stripped != plain {
		t.Fatal("stripping ANSI sequences did not reproduce plain proxy config help")
	}
	if !strings.Contains(outputs[0], "\x1b[1;36mExample proxy.yaml\x1b[0m") {
		t.Fatal("proxy YAML example heading was not highlighted")
	}
}

func TestProxyConfigHelpCommandRejectsInvalidColorAndExtraArguments(t *testing.T) {
	for _, args := range [][]string{
		{"proxy", "config", "help", "--color=invalid"},
		{"proxy", "config", "help", "extra"},
		{"proxy", "config", "extra"},
	} {
		root := &cobra.Command{Use: "golemmus"}
		root.AddCommand(newProxyCommand())
		root.SetArgs(args)
		if err := root.Execute(); err == nil {
			t.Errorf("proxy config command accepted unexpected arguments %v", args)
		} else if strings.Contains(strings.Join(args, " "), "color=invalid") && !strings.Contains(err.Error(), "invalid --color value") {
			t.Errorf("invalid color error = %v", err)
		}
	}
}

func executeProxyConfigHelp(t *testing.T, colorMode string) string {
	t.Helper()
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newProxyCommand())
	var output bytes.Buffer
	root.SetOut(&output)
	args := []string{"proxy", "config", "help"}
	if colorMode != "" {
		args = append(args, "--color="+colorMode)
	}
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("execute proxy config help: %v", err)
	}
	return output.String()
}

func TestConfigCommandHelpSubcommandCanBeExecutedDirectly(t *testing.T) {
	command := newConfigCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"help"})
	if err := command.Execute(); err != nil {
		t.Fatalf("execute config help directly: %v", err)
	}
	if !strings.Contains(output.String(), "default_provider") {
		t.Fatalf("direct config help output missing config reference: %q", output.String())
	}
}

func TestConfigHelpCommandColorModes(t *testing.T) {
	for _, test := range []struct {
		name      string
		colorMode string
		force     string
		noColor   string
		term      string
		wantColor bool
	}{
		{name: "auto defaults to plain for a buffer", wantColor: false},
		{name: "never disables color", colorMode: "never", force: "1", wantColor: false},
		{name: "always enables color", colorMode: "always", noColor: "1", wantColor: true},
		{name: "force color enables auto", force: "1", wantColor: true},
		{name: "no color takes precedence over force color", force: "1", noColor: "1", wantColor: false},
		{name: "dumb terminal takes precedence over force color", force: "1", term: "dumb", wantColor: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("FORCE_COLOR", test.force)
			t.Setenv("NO_COLOR", test.noColor)
			t.Setenv("TERM", test.term)

			root := &cobra.Command{Use: "golemmus"}
			root.AddCommand(newConfigCommand())
			var output bytes.Buffer
			root.SetOut(&output)
			args := []string{"config", "help"}
			if test.colorMode != "" {
				args = append(args, "--color="+test.colorMode)
			}
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatalf("execute config help: %v", err)
			}

			got := output.String()
			if gotColor := strings.Contains(got, "\x1b["); gotColor != test.wantColor {
				t.Fatalf("output has ANSI color = %t, want %t", gotColor, test.wantColor)
			}
			plain := ansi.Strip(got)
			if test.wantColor {
				exampleHeading := strings.Index(got, "Example config.yaml")
				yamlStart := strings.Index(got, "```yaml")
				if exampleHeading < 0 || yamlStart < 0 {
					t.Fatal("colorized output is missing the prose heading or YAML block")
				}
				yamlEnd := strings.Index(got[yamlStart+len("```yaml"):], "```")
				if yamlEnd < 0 {
					t.Fatal("colorized output is missing the closing YAML fence")
				}
				if !strings.Contains(got[:exampleHeading], "\x1b[") {
					t.Fatal("help prose was not colorized")
				}
				if !strings.Contains(got[yamlStart:yamlStart+len("```yaml")+yamlEnd], "\x1b[") {
					t.Fatal("YAML block was not colorized")
				}
				for _, style := range []string{
					"\x1b[1;36mConfiguration files", "\x1b[1;33mdefault_provider", "\x1b[38;5;245m(string)",
					"\x1b[1;32mScheme A", "\x1b[38;5;245m```yaml", "\x1b[36mdefault_provider",
					"\x1b[1;33m-\x1b[0m", "\x1b[32mopenai\x1b[0m", "\x1b[35m24h\x1b[0m",
					"\x1b[1;36mGitHub Copilot provider: type copilot", "\x1b[32mcopilot\x1b[0m",
				} {
					if !strings.Contains(got, style) {
						t.Errorf("colorized output is missing expected style %q", style)
					}
				}
				plainOutput := executeConfigHelp(t, "never")
				if stripped := ansi.Strip(got); stripped != plainOutput {
					t.Fatal("stripping ANSI sequences did not reproduce plain help text")
				}
			}
			assertConfigHelpExampleParses(t, plain)
		})
	}
}

func TestConfigHelpPersistentColorFlag(t *testing.T) {
	outputs := make([]string, 0, 2)
	for _, args := range [][]string{
		{"config", "--color=always", "help"},
		{"config", "help", "--color=always"},
	} {
		root := &cobra.Command{Use: "golemmus"}
		root.AddCommand(newConfigCommand())
		var output bytes.Buffer
		root.SetOut(&output)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("execute %v: %v", args, err)
		}
		outputs = append(outputs, output.String())
	}
	if outputs[0] != outputs[1] {
		t.Fatal("color flag before and after help produced different output")
	}
	if !strings.Contains(outputs[0], "\x1b[") {
		t.Fatal("--color=always did not colorize config help")
	}
	if strings.Contains(outputs[0], "\x1b[1;33mcompaction.\x1b[1;33m") {
		t.Fatal("colorized config help contains nested highlighting for compaction.auto")
	}

	command := newConfigCommand()
	var helpOutput bytes.Buffer
	command.SetOut(&helpOutput)
	command.SetArgs([]string{"--help"})
	if err := command.Execute(); err != nil {
		t.Fatalf("execute config --help: %v", err)
	}
	if !strings.Contains(helpOutput.String(), "--color") {
		t.Fatal("config --help does not list the persistent --color flag")
	}
}

func TestConfigHelpYAMLColorizationStylesCommentsWithoutChangingText(t *testing.T) {
	const plain = "# full-line comment\nkey: value # inline comment\n"
	colored := colorizeConfigHelpYAML(plain)
	if stripped := ansi.Strip(colored); stripped != plain {
		t.Fatalf("stripped YAML = %q, want %q", stripped, plain)
	}
	for _, style := range []string{"\x1b[38;5;245m# full-line comment", "\x1b[38;5;245m# inline comment"} {
		if !strings.Contains(colored, style) {
			t.Errorf("colorized YAML is missing comment style %q", style)
		}
	}
}

func executeConfigHelp(t *testing.T, colorMode string) string {
	t.Helper()
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newConfigCommand())
	var output bytes.Buffer
	root.SetOut(&output)
	args := []string{"config", "help"}
	if colorMode != "" {
		args = append(args, "--color="+colorMode)
	}
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("execute config help: %v", err)
	}
	return output.String()
}

func TestConfigHelpCommandRejectsInvalidColor(t *testing.T) {
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newConfigCommand())
	root.SetArgs([]string{"config", "help", "--color=invalid"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "invalid --color value") {
		t.Fatalf("invalid color mode error = %v", err)
	}
}

func assertConfigHelpExampleParses(t *testing.T, content string) {
	t.Helper()
	const exampleStart = "```yaml\n"
	const exampleEnd = "\n```"
	start := strings.Index(content, exampleStart)
	if start < 0 {
		t.Fatal("config help output does not contain a YAML example")
	}
	start += len(exampleStart)
	end := strings.Index(content[start:], exampleEnd)
	if end < 0 {
		t.Fatal("config help YAML example is missing its closing fence")
	}
	exampleFile := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(exampleFile, []byte(content[start:start+end]), 0600); err != nil {
		t.Fatalf("write config help example: %v", err)
	}
	if _, err := config.Load(exampleFile); err != nil {
		t.Fatalf("parse config help example: %v", err)
	}
}

func TestSimTUIStartupSkipsDatabaseAndProviderSetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	called := false
	runTUICommandWithRunner("simulation stream", "", true, 13, 5*time.Millisecond, 10, 20, "", "", func(prompt string, client tui.AgentClient, databases ...*db.DB) error {
		called = true
		if prompt != "simulation stream" {
			t.Errorf("simulation prompt = %q, want selected mock prompt", prompt)
		}
		if _, ok := client.(*tui.SimAgentClient); !ok {
			t.Errorf("client type = %T, want simulation client", client)
		}
		if len(databases) != 0 {
			t.Errorf("simulation startup received %d databases, want none", len(databases))
		}
		return nil
	})
	if !called {
		t.Fatal("simulation startup did not invoke TUI runner")
	}
	databasePath := filepath.Join(home, ".local", "share", "golemmus", "golemmus.db")
	if _, err := os.Stat(databasePath); !os.IsNotExist(err) {
		t.Fatalf("simulation startup created a database: err=%v", err)
	}
}

func TestSimTUIStartupForwardsModelNames(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var modelEvent *agent.ModelState
	runTUICommandWithRunner("simulation stream", "", true, 13, 5*time.Millisecond, 10, 20, "Custom Model", "Custom Provider", func(prompt string, client tui.AgentClient, databases ...*db.DB) error {
		simClient, ok := client.(*tui.SimAgentClient)
		if !ok {
			t.Errorf("client type = %T, want simulation client", client)
			return nil
		}
		events, cancel := simClient.Subscribe()
		defer cancel()
		select {
		case event := <-events:
			if event.Kind != agent.EventKindModelState || event.ModelState == nil {
				t.Fatalf("first event = %+v, want model state", event)
			}
			modelEvent = event.ModelState
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for model state event")
		}
		return nil
	})
	if modelEvent == nil {
		t.Fatal("runner received no model state")
	}
	if modelEvent.ModelID != "Custom Model" || modelEvent.ProviderName != "Custom Provider" {
		t.Fatalf("model state = %+v, want Custom Model/Custom Provider", modelEvent)
	}
}

func TestTUICommandFlags(t *testing.T) {
	command := newTUICommand()
	if command.Use != "tui" {
		t.Fatalf("tui command use = %q, want %q", command.Use, "tui")
	}
	if command.Args == nil || command.Args(command, []string{"unexpected"}) == nil {
		t.Fatal("tui command must reject positional arguments")
	}

	wantFlags := map[string]struct {
		defaultValue string
		typeName     string
	}{
		"prompt":        {"", "string"},
		"system-prompt": {"", "string"},
		"resume":        {"false", "bool"},
		"agent":         {"", "string"},
		"hub":                {"", "string"},
		"hub-mode":           {"", "string"},
		"dir":                {"", "string"},
		"skip-version-check": {"false", "bool"},
		"proxy":              {"", "string"},
		"proxy-api-key":      {"", "string"},
	}
	flags := command.Flags()
	count := 0
	flags.VisitAll(func(flag *pflag.Flag) {
		count++
		want, ok := wantFlags[flag.Name]
		if !ok {
			t.Errorf("unexpected tui flag --%s", flag.Name)
		} else {
			if flag.DefValue != want.defaultValue {
				t.Errorf("--%s default = %q, want %q", flag.Name, flag.DefValue, want.defaultValue)
			}
			if flag.Value.Type() != want.typeName {
				t.Errorf("--%s type = %q, want %q", flag.Name, flag.Value.Type(), want.typeName)
			}
		}
	})
	if count != len(wantFlags) {
		t.Errorf("tui flag count = %d, want %d", count, len(wantFlags))
	}
}

func TestTUICommandRejectsPositionalMessage(t *testing.T) {
	command := newTUICommand()
	command.SetArgs([]string{"hello", "world"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--prompt") {
		t.Fatalf("execute tui with positional message error = %v, want --prompt hint", err)
	}
}

func TestTUIMockCommandFlags(t *testing.T) {
	command := newTUICommandMock()
	if command.Use != "mock" {
		t.Fatalf("mock command use = %q, want %q", command.Use, "mock")
	}
	if command.Args == nil || command.Args(command, []string{"unexpected"}) == nil {
		t.Fatal("mock command must reject positional arguments")
	}

	wantFlags := map[string]struct {
		defaultValue string
		typeName     string
	}{
		"sim-stream-seed":           {strconv.FormatInt(tui.DefaultSimSeed, 10), "int64"},
		"sim-stream-interval":       {tui.DefaultSimInterval.String(), "duration"},
		"sim-stream-min-paragraphs": {strconv.Itoa(tui.DefaultSimMinParagraphs), "int"},
		"sim-stream-max-paragraphs": {strconv.Itoa(tui.DefaultSimMaxParagraphs), "int"},
		"sim-stream-auto-start":     {"true", "bool"},
		"transcript-file":           {"", "string"},
		"session-title":             {"", "string"},
		"model-name":                {tui.DefaultSimModelName, "string"},
		"model-provider-name":       {tui.DefaultSimProviderName, "string"},
	}
	flags := command.Flags()
	count := 0
	flags.VisitAll(func(flag *pflag.Flag) {
		count++
		want, ok := wantFlags[flag.Name]
		if !ok {
			t.Errorf("unexpected mock flag --%s", flag.Name)
		} else {
			if flag.DefValue != want.defaultValue {
				t.Errorf("--%s default = %q, want %q", flag.Name, flag.DefValue, want.defaultValue)
			}
			if flag.Value.Type() != want.typeName {
				t.Errorf("--%s type = %q, want %q", flag.Name, flag.Value.Type(), want.typeName)
			}
		}
	})
	if count != len(wantFlags) {
		t.Errorf("mock flag count = %d, want %d", count, len(wantFlags))
	}
}

func TestTUIMockCommandTranscriptFilePreRunErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		missing bool
	}{
		{name: "missing file", missing: true},
		{name: "invalid JSON", content: "{"},
		{name: "invalid snapshot", content: `{"version":999}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.json")
			if !test.missing {
				if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			command := newTUICommandMock()
			if err := command.Flags().Set("transcript-file", path); err != nil {
				t.Fatalf("set transcript file flag: %v", err)
			}
			if err := command.PreRunE(command, nil); err == nil || !strings.Contains(err.Error(), "--transcript-file") {
				t.Fatalf("PreRunE error = %v, want --transcript-file error", err)
			}
		})
	}
}

func TestTUIRejectsSimulationFlags(t *testing.T) {
	for _, flag := range []string{
		"--sim-stream",
		"--sim-seed",
		"--sim-interval",
		"--sim-min-paragraphs",
		"--sim-max-paragraphs",
		"--sim-stream-seed",
		"--sim-stream-interval",
		"--sim-stream-min-paragraphs",
		"--sim-stream-max-paragraphs",
	} {
		t.Run(flag, func(t *testing.T) {
			command := newTUICommand()
			command.SetArgs([]string{flag})
			if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("execute tui with %s error = %v, want unknown flag", flag, err)
			}
		})
	}
}

type commandStartWriter chan string

func (w commandStartWriter) Write(data []byte) (int, error) {
	w <- string(data)
	return len(data), nil
}

func TestProxyCommandStartsAndShutsDownOnContextCancellation(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "proxy.yaml")
	if err := os.WriteFile(configPath, []byte("listen: 127.0.0.1:0\nproviders: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	command := newProxyCommand()
	command.SetContext(ctx)
	command.SetArgs([]string{"--config", configPath})
	started := make(commandStartWriter, 1)
	command.SetOut(started)
	done := make(chan error, 1)
	go func() { done <- command.Execute() }()
	select {
	case output := <-started:
		address := strings.TrimSpace(strings.TrimPrefix(output, "Provider proxy listening on "))
		if address == output {
			t.Fatalf("unexpected proxy startup output %q", output)
		}
		response, err := http.Get("http://" + address + "/providers")
		if err != nil {
			t.Fatalf("proxy did not start: %v", err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("proxy discovery status = %d", response.StatusCode)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy server did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("proxy command shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy command did not stop after cancellation")
	}
}

func TestSessionMaintenanceUsesRetentionAndPreservesLiveLeases(t *testing.T) {
	for _, test := range []struct {
		name          string
		configuration string
		olderThan     string
		retention     time.Duration
	}{
		{name: "default_30_days", retention: 30 * 24 * time.Hour},
		{name: "configured", configuration: "session:\n  retention: 12h\n", retention: 12 * time.Hour},
		{name: "explicit_override", configuration: "session:\n  retention: 12h\n", olderThan: "2d", retention: 48 * time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if test.configuration != "" {
				configurationDirectory := filepath.Join(home, ".config", "golemmus")
				if err := os.MkdirAll(configurationDirectory, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(configurationDirectory, "config.yaml"), []byte(test.configuration), 0600); err != nil {
					t.Fatal(err)
				}
			}
			duration, err := sessionRetention(test.olderThan)
			if err != nil || duration != test.retention {
				t.Fatalf("retention = %s, %v; want %s", duration, err, test.retention)
			}
			database, err := setupDb(slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := database.DB.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			directory, other := t.TempDir(), t.TempDir()
			create := func(directory, preview string, age time.Duration, leaseToken string, expiry time.Time) db.ConversationSession {
				t.Helper()
				session, err := database.CreateConversationSession(directory, db.SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: preview})
				if err != nil {
					t.Fatal(err)
				}
				changes := map[string]any{"updated_at": time.Now().Add(-age)}
				if leaseToken != "" {
					changes["lease_token"], changes["lease_expires_at"] = leaseToken, expiry
				}
				if err := database.Model(&db.ConversationSession{}).Where("id = ?", session.ID).UpdateColumns(changes).Error; err != nil {
					t.Fatal(err)
				}
				return session
			}
			old := create(directory, "old", test.retention*2, "", time.Time{})
			expired := create(directory, "expired", test.retention*2, "expired-owner", time.Now().Add(-time.Hour))
			recent := create(directory, "recent", test.retention/2, "", time.Time{})
			live := create(directory, "live", test.retention*2, "live-owner", time.Now().Add(time.Hour))
			outside := create(other, "outside", test.retention*2, "", time.Time{})
			command := newSessionCommand()
			arguments := []string{"prune", "--directory", directory}
			if test.olderThan != "" {
				arguments = append(arguments, "--older-than", test.olderThan)
			}
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetArgs(arguments)
			if err := command.Execute(); err != nil || !strings.Contains(output.String(), "Pruned 2 conversation sessions.") {
				t.Fatalf("prune = %q, %v", output.String(), err)
			}
			for _, session := range []db.ConversationSession{old, expired} {
				if _, err := database.GetConversationSession(session.ID, session.Directory); !errors.Is(err, db.ErrSessionNotFound) {
					t.Fatalf("expired session %s survived pruning: %v", session.ID, err)
				}
			}
			for _, session := range []db.ConversationSession{recent, live, outside} {
				if _, err := database.GetConversationSession(session.ID, session.Directory); err != nil {
					t.Fatalf("retained session %s was pruned: %v", session.ID, err)
				}
			}
			command = newSessionCommand()
			command.SetArgs([]string{"migrate", "--from", directory, "--to", other})
			if err := command.Execute(); !errors.Is(err, db.ErrSessionLeased) {
				t.Fatalf("migration did not refuse the live lease: %v", err)
			}
			for _, session := range []db.ConversationSession{recent, live, outside} {
				if _, err := database.GetConversationSession(session.ID, session.Directory); err != nil {
					t.Fatalf("refused migration changed session %s: %v", session.ID, err)
				}
			}
		})
	}
}

func TestSessionListCommandScopes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	directory, other := t.TempDir(), t.TempDir()
	t.Chdir(directory)
	database, err := setupDb(slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	homeSession, err := database.CreateConversationSession(directory, db.SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: "home session"})
	if err != nil {
		t.Fatal(err)
	}
	outside, err := database.CreateConversationSession(other, db.SessionSnapshot{History: []byte("history"), Transcript: []byte("transcript"), Preview: "outside session"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		arguments []string
		wantIDs   []string
		unwantIDs []string
	}{
		{name: "all_directories", arguments: []string{"list", "--all"}, wantIDs: []string{homeSession.ID, outside.ID}},
		{name: "explicit_directory", arguments: []string{"list", "--directory", other}, wantIDs: []string{outside.ID}, unwantIDs: []string{homeSession.ID}},
		{name: "default_run_directory", arguments: []string{"list"}, wantIDs: []string{homeSession.ID}, unwantIDs: []string{outside.ID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			command := newSessionCommand()
			command.SetOut(&output)
			command.SetArgs(test.arguments)
			if err := command.Execute(); err != nil {
				t.Fatalf("session list: %v", err)
			}
			for _, id := range test.wantIDs {
				if !strings.Contains(output.String(), id) {
					t.Fatalf("session list output %q lacks session %s", output.String(), id)
				}
			}
			for _, id := range test.unwantIDs {
				if strings.Contains(output.String(), id) {
					t.Fatalf("scoped session list output %q contains excluded session %s", output.String(), id)
				}
			}
		})
	}
}

func TestValidateSimParagraphLimits(t *testing.T) {
	for _, test := range []struct {
		name      string
		minimum   int
		maximum   int
		wantError string
	}{
		{name: "valid bounds", minimum: 10, maximum: 20},
		{name: "equal bounds", minimum: 4, maximum: 4},
		{name: "minimum below one", minimum: 0, maximum: 20, wantError: "--sim-stream-min-paragraphs must be at least 1"},
		{name: "maximum below minimum", minimum: 10, maximum: 9, wantError: "--sim-stream-max-paragraphs must be greater than or equal to --sim-stream-min-paragraphs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateSimParagraphLimits(test.minimum, test.maximum)
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("validation error = %v, want none", err)
				}
				return
			}
			if err == nil || err.Error() != test.wantError {
				t.Fatalf("validation error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestFileLoggerAppendsToPrivateLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, message := range []string{"first failure", "second failure"} {
		file, err := configureFileLogger()
		if err != nil {
			t.Fatal(err)
		}
		slog.Error(message, "tool", "read_file")
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(home, ".local", "share", "golemmus", "golemmus.log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected append-only logging, got %q", data)
	}
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry["level"] != "ERROR" || entry["tool"] != "read_file" {
			t.Fatalf("invalid log entry: %s", line)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("log permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestFileLoggerReportsDirectoryFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".local"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if file, err := configureFileLogger(); err == nil {
		file.Close()
		t.Fatal("expected a log directory error")
	}
}

func TestFormatTerminalPhase(t *testing.T) {
	tests := []struct {
		phase  agent.TurnPhase
		detail string
		want   string
	}{
		{agent.TurnPhaseNoRecentActivity, "10s", "[No activity for 10s]"},
		{agent.TurnPhaseCheckingProvider, "", "[Checking provider reachability]"},
		{agent.TurnPhaseProviderReachable, "", "[Provider reachable; active stream may still be stalled]"},
		{agent.TurnPhaseProviderUnavailable, "connection refused", "[Provider unavailable: connection refused]"},
		{agent.TurnPhaseCompacting, string(session.CompactionStagePriorContext), "[Compacting prior context]"},
		{agent.TurnPhaseCompacting, string(session.CompactionStageRecentWork), "[Compacting recent work]"},
		{agent.TurnPhaseCompacted, "", ""},
		{agent.TurnPhaseCanceled, "context canceled", "[Turn canceled: context canceled]"},
		{agent.TurnPhaseFailed, "bad response", "[Turn failed: bad response]"},
		{agent.TurnPhaseStreamingText, "", ""},
	}
	for _, test := range tests {
		if got := formatTerminalPhase(&agent.Event{Phase: test.phase, Detail: test.detail}); got != test.want {
			t.Errorf("phase %s: got %q, want %q", test.phase, got, test.want)
		}
	}
}

func TestTerminalReceivingEndsOnlyOnEndEvent(t *testing.T) {
	var receiving atomic.Bool
	receiving.Store(true)
	if finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseProviderUnavailable}) {
		t.Fatal("non-terminal ping diagnostic ended the turn")
	}
	if !receiving.Load() {
		t.Fatal("non-terminal ping diagnostic released the prompt")
	}
	if finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseCompacting}) {
		t.Fatal("non-terminal compaction phase ended the operation")
	}
	if !receiving.Load() {
		t.Fatal("compaction progress released the prompt")
	}
	if !finishTerminalEvent(&receiving, &agent.Event{Phase: agent.TurnPhaseCompacted, End: true}) {
		t.Fatal("terminal compaction did not end the operation")
	}
	if receiving.Load() {
		t.Fatal("terminal compaction did not release the prompt")
	}
}

func TestResolveVersion(t *testing.T) {
	for _, test := range []struct {
		name      string
		tag       string
		commit    string
		buildInfo *debug.BuildInfo
		buildOK   bool
		want      string
	}{
		{name: "tagged commit", tag: " v0.6.4 ", commit: " 2e84007 ", want: "v0.6.4 (2e84007)"},
		{name: "commit following a tag", tag: "v0.6.5+", commit: "3f15d22", want: "v0.6.5+ (3f15d22)"},
		{name: "untagged commit", commit: " 3f15d22 ", want: "3f15d22"},
		{name: "build info revision and version", buildInfo: &debug.BuildInfo{Main: debug.Module{Version: "v0.6.4"}, Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "2e84007abcdef"}}}, buildOK: true, want: "v0.6.4 (2e84007)"},
		{name: "build info revision only", buildInfo: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "3f15d22abcdef"}}}, buildOK: true, want: "3f15d22"},
		{name: "Go pseudo-version falls back to revision", buildInfo: &debug.BuildInfo{Main: debug.Module{Version: "v0.6.5-0.20261104101946-3f15d2209e37+dirty"}, Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "3f15d2209e37"}}}, buildOK: true, want: "3f15d22"},
		{name: "dev fallback", buildInfo: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, buildOK: true, want: "dev"},
		{name: "pseudo version is not a tag", buildInfo: &debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261104000000-abcdef123456"}}, buildOK: true, want: "dev"},
	} {
		t.Run(test.name, func(t *testing.T) {
			readBuildInfo := func() (*debug.BuildInfo, bool) { return test.buildInfo, test.buildOK }
			if got := resolveVersion(test.tag, test.commit, readBuildInfo); got != test.want {
				t.Errorf("resolveVersion() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestVersionCommand(t *testing.T) {
	oldTag, oldCommit := versionTag, commitHash
	versionTag, commitHash = "v0.6.4", "2e84007"
	t.Cleanup(func() { versionTag, commitHash = oldTag, oldCommit })

	command := newVersionCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	if err := command.Execute(); err != nil {
		t.Fatalf("execute version command: %v", err)
	}
	if got, want := output.String(), "v0.6.4 (2e84007)\n"; got != want {
		t.Errorf("version output = %q, want %q", got, want)
	}
}

func TestVersionCommandRejectsExtraArguments(t *testing.T) {
	command := newVersionCommand()
	command.SetArgs([]string{"extra"})
	if err := command.Execute(); err == nil {
		t.Fatal("version command accepted an unexpected argument")
	}
}

func TestConnectCommandRegistersAndWiresWithoutArguments(t *testing.T) {
	root := &cobra.Command{Use: "golemmus"}
	root.AddCommand(newConnectCommand())
	command, _, err := root.Find([]string{"connect"})
	if err != nil {
		t.Fatalf("find connect command: %v", err)
	}
	if command.Use != "connect" {
		t.Fatalf("connect command use = %q, want connect", command.Use)
	}
	if command.RunE == nil {
		t.Fatal("connect command has no RunE wiring")
	}
	if command.Args == nil || command.Args(command, []string{"unexpected"}) == nil {
		t.Fatal("connect command must reject positional arguments")
	}
	root.SetArgs([]string{"connect", "extra"})
	if err := root.Execute(); err == nil {
		t.Fatal("connect accepted extra arguments")
	}
}

func TestConnectCommandRequiresTerminal(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	os.Stdin = reader
	t.Cleanup(func() {
		os.Stdin = previous
		reader.Close()
		writer.Close()
	})

	command := newConnectCommand()
	var stderr bytes.Buffer
	command.SetErr(&stderr)
	// A pipe stdin is not a character device: the command must fail with the
	// terminal requirement instead of opening the connect TUI.
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "connect requires a terminal") {
		t.Fatalf("connect without a terminal error = %v, want a terminal requirement (stderr=%s)", err, stderr.String())
	}
}

// TestSocketHubServesRemoteClient exercises the production hub bootstrap of
// Phase 3: db → agent → hub runtime → hub daemon → unix socket → remote
// client with token auth. The first send must create the hub-side session
// row, run the turn over the socket, and persist the exchange.
func TestSocketHubServesRemoteClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{"content":"hub answer"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	database, err := db.InitDB(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	a := agent.NewAgent(agent.OptionsFromConfig(agent.AgentConfig{
		Context:          context.Background(),
		ActorType:        agent.ActorTypeAgent,
		AppConfig:        &config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test-model"}}},
		DB:               database,
		SessionDirectory: directory,
	})...)
	go a.Run()
	runtime, err := hub.NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("hub runtime: %v", err)
	}
	h, err := hub.New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	daemon := hub.NewDaemon(h, "bootstrap-token", 0)
	socketPath := filepath.Join(t.TempDir(), "hub.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- daemon.ServeListener(ctx, listener) }()

	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatalf("dial hub socket: %v", err)
	}
	client := tui.NewRemoteAgentClient(conn)
	if err := client.Authenticate("bootstrap-token"); err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if _, err := client.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach session: %v", err)
	}
	events, cancelEvents := client.Subscribe()
	defer cancelEvents()
	if err := client.Send(&agent.Request{Content: "hello hub bootstrap", TurnID: "turn-bootstrap"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	deadline := time.After(15 * time.Second)
	var completed bool
	for !completed {
		select {
		case event := <-events:
			if event == nil {
				t.Fatal("subscription closed before turn completion")
			}
			if event.Kind == agent.EventKindTurn && event.End {
				completed = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for hub turn completion")
		}
	}
	sessionID := runtime.SessionID()
	if sessionID == "" {
		t.Fatal("hub did not create the session row on first send")
	}
	var row db.ConversationSession
	persistDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(persistDeadline) {
		row, err = database.GetConversationSession(sessionID, directory)
		if err == nil && strings.Contains(string(row.Transcript), "hello hub bootstrap") && strings.Contains(string(row.History), "hello hub bootstrap") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil || !strings.Contains(string(row.Transcript), "hello hub bootstrap") {
		t.Fatalf("persisted row = %+v, err %v, want the bootstrap prompt", row, err)
	}
	if commands := client.Commands(); len(commands) == 0 {
		t.Fatalf("commands_list returned no commands")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client close: %v", err)
	}
	daemon.Close()
	cancel()
	select {
	case serveErr := <-serveDone:
		if serveErr != nil {
			t.Fatalf("hub serve loop: %v", serveErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("hub serve loop did not return after daemon close")
	}
	if persistenceErr := h.PersistenceError(); persistenceErr != nil {
		t.Fatalf("hub persistence error: %v", persistenceErr)
	}
	if _, err := database.LeaseConversationSession(sessionID, directory, "outsider", 30*time.Second); err != nil {
		t.Fatalf("outsider lease after hub close: %v", err)
	}
	_ = database.ReleaseConversationSessionLease(sessionID, "outsider")
	if err := a.Exit(); err != nil {
		t.Fatalf("agent exit: %v", err)
	}
}

// --- Phase 3 hub transport tests -------------------------------------------------

var testInitialHome = os.Getenv("HOME")

func goBuildCommand(outputPath, pkg string) *exec.Cmd {
	cmd := exec.Command("go", "build", "-o", outputPath, pkg)
	if testInitialHome != "" {
		env := make([]string, 0, len(os.Environ())+1)
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "HOME=") {
				env = append(env, entry)
			}
		}
		env = append(env, "HOME="+testInitialHome)
		cmd.Env = env
	}
	return cmd
}

// buildHubBinary compiles cmd/golemmus-hub into t.TempDir() so autostart and
// smoke tests can spawn the real golemmus-hub daemon binary.
func buildHubBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "golemmus-hub")
	if out, err := goBuildCommand(path, "../golemmus-hub").CombinedOutput(); err != nil {
		t.Fatalf("build golemmus-hub binary: %v\n%s", err, out)
	}
	return path
}

// buildGolemmusBinary compiles cmd/golemmus into t.TempDir() for PTY smoke
// tests that drive the TUI executable.
func buildGolemmusBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "golemmus")
	if out, err := goBuildCommand(path, ".").CombinedOutput(); err != nil {
		t.Fatalf("build golemmus binary: %v\n%s", err, out)
	}
	return path
}

func writeTestHubConfig(t *testing.T, home, providerURL, hubToken string) {
	t.Helper()
	t.Setenv("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR", "1")
	configDir := filepath.Join(home, ".config", "golemmus")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("config dir: %v", err)
	}
	body := fmt.Sprintf("default_provider: test\nproviders:\n  test:\n    base_url: %s\n    api_key: dummy\n    model: test-model\n", providerURL)
	if hubToken != "" {
		body += fmt.Sprintf("hub:\n  token: %s\n", hubToken)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(body), 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func mockStreamServer(t *testing.T, text string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{"content":"`+text+`"},"finish_reason":"stop"}]}`)
	}))
}

func useHubBinary(t *testing.T, path string) {
	t.Helper()
	previous := hubBinaryPath
	hubBinaryPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { hubBinaryPath = previous })
}

func TestResolveHubBinary(t *testing.T) {
	t.Run("prefers sibling next to executable over PATH", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "golemmus")
		siblingPath := filepath.Join(dir, "golemmus-hub")
		if err := os.WriteFile(siblingPath, []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
		got, err := resolveHubBinaryWith(
			func() (string, error) { return exePath, nil },
			func(string) (string, error) { return "/usr/local/bin/golemmus-hub", nil },
		)
		if err != nil {
			t.Fatalf("resolveHubBinaryWith() error = %v", err)
		}
		if got != siblingPath {
			t.Fatalf("resolveHubBinaryWith() = %q, want sibling %q", got, siblingPath)
		}
	})

	t.Run("ignores directory named golemmus-hub and falls back to PATH", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "golemmus")
		if err := os.Mkdir(filepath.Join(dir, "golemmus-hub"), 0755); err != nil {
			t.Fatal(err)
		}
		got, err := resolveHubBinaryWith(
			func() (string, error) { return exePath, nil },
			func(name string) (string, error) {
				if name != "golemmus-hub" {
					t.Fatalf("lookPath name = %q, want golemmus-hub", name)
				}
				return "/usr/local/bin/golemmus-hub", nil
			},
		)
		if err != nil {
			t.Fatalf("resolveHubBinaryWith() error = %v", err)
		}
		if got != "/usr/local/bin/golemmus-hub" {
			t.Fatalf("resolveHubBinaryWith() = %q, want PATH fallback", got)
		}
	})

	t.Run("returns clear error when neither sibling nor PATH has golemmus-hub", func(t *testing.T) {
		dir := t.TempDir()
		exePath := filepath.Join(dir, "golemmus")
		_, err := resolveHubBinaryWith(
			func() (string, error) { return exePath, nil },
			func(string) (string, error) { return "", exec.ErrNotFound },
		)
		if err == nil || !strings.Contains(err.Error(), "golemmus-hub") || !strings.Contains(err.Error(), "PATH") {
			t.Fatalf("resolveHubBinaryWith() error = %v, want actionable error mentioning golemmus-hub and PATH", err)
		}
	})
}

// TestPrivateHubAutostartLifecycle pins the private-hub child: `golemmus
// tui` autostart spawns exactly one hub child on an ephemeral socket with an
// ephemeral token, the client health-checks it via ping, a scripted turn
// persists through the child's database, and the graceful shutdown brings
// the child down with the socket unlinked, the row saved, and the lease
// released.
func TestPrivateHubAutostartLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := mockStreamServer(t, "autostart answer")
	defer server.Close()
	writeTestHubConfig(t, home, server.URL, "")

	binary := buildHubBinary(t)
	useHubBinary(t, binary)

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	transport, err := startPrivateHub(context.Background(), slog.Default(), directory, "", "")
	if err != nil {
		t.Fatalf("start private hub: %v", err)
	}
	if transport.child == nil {
		t.Fatal("autostart did not spawn a hub child")
	}
	// Phase 5 flag parity: autostart forwards --detach-grace (named default)
	// to the private hub child; --idle-timeout stays daemon-default.
	if _, ok := hubChildFlag(t, transport.child.Args, "detach-grace"); !ok {
		t.Fatalf("autostart child args = %v, want --detach-grace forwarded", transport.child.Args)
	}
	if _, ok := hubChildFlag(t, transport.child.Args, "idle-timeout"); ok {
		t.Fatalf("autostart child args = %v, want --idle-timeout left to the daemon default", transport.child.Args)
	}
	if _, err := os.Stat(transport.socketPath); err != nil {
		t.Fatalf("hub socket: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "golemmus", "hub", "token")); !os.IsNotExist(err) {
		t.Fatalf("token file state = %v, want none: the autostart token is ephemeral", err)
	}

	if _, err := transport.client.CreateSession(directory); err != nil {
		t.Fatalf("create session: %v", err)
	}
	events, cancelEvents := transport.client.Subscribe()
	defer cancelEvents()
	if err := transport.client.Send(&agent.Request{Content: "autostart prompt", TurnID: "turn-autostart"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	deadline := time.After(15 * time.Second)
	var completed bool
	for !completed {
		select {
		case event := <-events:
			if event == nil {
				t.Fatal("subscription closed before turn completion")
			}
			if event.Kind == agent.EventKindTurn && event.End {
				completed = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for the autostart hub turn")
		}
	}

	if err := transport.Close(); err != nil {
		t.Fatalf("transport close: %v", err)
	}
	if _, err := os.Stat(transport.socketPath); !os.IsNotExist(err) {
		t.Fatal("hub socket left behind after the child exited")
	}
	hubDataDir := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(hubDataDir, 0755); err != nil {
		t.Fatalf("create hub data directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("open hub database: %v", err)
	}
	rows, err := database.ListConversationSessions(directory)
	if err != nil {
		t.Fatalf("list rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows in %s = %d, want exactly one hub-owned row", directory, len(rows))
	}
	row := rows[0]
	if !strings.Contains(string(row.Transcript), "autostart prompt") || !strings.Contains(string(row.History), "autostart prompt") {
		t.Fatalf("persisted row = %+v, want the autostart prompt in transcript and history", row)
	}
	if row.LeaseToken != "" {
		t.Fatalf("row lease after shutdown = %q, want the lease released", row.LeaseToken)
	}
	if _, err := database.LeaseConversationSession(row.ID, directory, "outsider", 10*time.Second); err != nil {
		t.Fatalf("outsider lease after hub shutdown: %v", err)
	}
	_ = database.ReleaseConversationSessionLease(row.ID, "outsider")
}

// hubChildFlag reports whether one autostarted hub child was spawned with
// --name and a parseable duration value, returning that value.
func hubChildFlag(t *testing.T, args []string, name string) (time.Duration, bool) {
	t.Helper()
	for index, arg := range args {
		if arg == "--"+name && index+1 < len(args) {
			value, err := time.ParseDuration(args[index+1])
			if err != nil {
				t.Fatalf("--%s value = %q, want a parseable duration", name, args[index+1])
			}
			return value, true
		}
	}
	return 0, false
}

// TestPrivateHubCrashSurfacesCleanError kills the hub child mid-session: the
// client must report the broken transport within its timeout and the TUI
// shutdown path must return promptly instead of hanging on a dead child.
func TestPrivateHubCrashSurfacesCleanError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := mockStreamServer(t, "crash answer")
	defer server.Close()
	writeTestHubConfig(t, home, server.URL, "")

	binary := buildHubBinary(t)
	useHubBinary(t, binary)
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	transport, err := startPrivateHub(context.Background(), slog.Default(), directory, "", "")
	if err != nil {
		t.Fatalf("start private hub: %v", err)
	}
	if err := transport.socketFileState(); err != nil {
		t.Fatalf("hub socket before kill: %v", err)
	}
	pid := transport.pid
	if pid <= 0 {
		t.Fatalf("hub child pid = %d, want a live child", pid)
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill hub process group: %v", err)
	}

	var pingErr error
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pingErr = transport.client.Ping(); pingErr != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if pingErr == nil {
		t.Fatal("hub client kept answering after the hub was killed")
	}
	closed := make(chan error, 1)
	go func() { closed <- transport.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("transport close after hub crash: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("transport Close hung on the crashed hub child")
	}
}

// TestResumeOverSocketPicksNewestAvailable pins the hub-side resume pick
// over a real socket: an explicitly addressed hub (--hub) spawns no child,
// sessions_newest_available skips the row a foreign token leases, the
// restore handshake continues the older row, and an empty directory falls
// back to a fresh start without an error.
func TestResumeOverSocketPicksNewestAvailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := mockStreamServer(t, "resume answer")
	defer server.Close()
	writeTestHubConfig(t, home, server.URL, "resume-token")

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	hubDataDir := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(hubDataDir, 0755); err != nil {
		t.Fatalf("create hub data directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("open hub database: %v", err)
	}
	older := seedResumeRow(t, database, directory, "older resume row")
	newest := seedResumeRow(t, database, directory, "newest resume row")
	if _, err := database.LeaseConversationSession(newest.ID, directory, "outsider-token", time.Hour); err != nil {
		t.Fatalf("lease newest row to outsider: %v", err)
	}

	a := agent.NewAgent(agent.OptionsFromConfig(agent.AgentConfig{
		Context:          context.Background(),
		ActorType:        agent.ActorTypeAgent,
		AppConfig:        &config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test-model"}}},
		DB:               database,
		SessionDirectory: directory,
	})...)
	go a.Run()
	runtime, err := hub.NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("hub runtime: %v", err)
	}
	h, err := hub.New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	daemon := hub.NewDaemon(h, "resume-token", 0)
	socketPath := filepath.Join(t.TempDir(), "resume-hub.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go daemon.ServeListener(ctx, listener)
	defer func() {
		daemon.Close()
		cancel()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	transport, err := connectHubTransport(ctx, slog.Default(), socketPath, directory)
	if err != nil {
		t.Fatalf("connect hub transport: %v", err)
	}
	defer transport.Close()
	if transport.child != nil {
		t.Fatal("--hub mode spawned a hub child, want none")
	}
	client := transport.client

	summary, available, err := client.NewestAvailableSession(directory)
	if err != nil {
		t.Fatalf("sessions_newest_available: %v", err)
	}
	if !available || summary.ID != older.ID {
		t.Fatalf("newest available = %+v available=%v, want the older row %q (newest %q is outsider-leased)", summary, available, older.ID, newest.ID)
	}
	attach, err := client.AttachSession(summary.ID)
	if err != nil {
		t.Fatalf("attach session: %v", err)
	}
	if _, err := client.RestoreCommit(attach.AttachID); err != nil {
		t.Fatalf("restore commit: %v", err)
	}
	tail, err := client.TranscriptTail(50, "")
	if err != nil {
		t.Fatalf("transcript_tail after resume: %v", err)
	}
	var sawRestored bool
	for _, item := range tail.Window.Items {
		if strings.Contains(item.Text, "older resume row") {
			sawRestored = true
		}
	}
	if !sawRestored {
		t.Fatalf("resumed transcript = %+v, want the older row's item", tail.Window.Items)
	}

	freshDir, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("fresh directory: %v", err)
	}
	if resumed := resumeSessionOverHub(slog.Default(), client, freshDir); resumed {
		t.Fatal("resume over an empty directory reported a restored session, want the fresh fallback")
	}
}

func seedResumeRow(t *testing.T, database *db.DB, directory, text string) db.ConversationSession {
	t.Helper()
	history, err := session.EncodeHistory([]llms.MessageContent{
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: text}}},
	}, 0)
	if err != nil {
		t.Fatalf("encode seed history: %v", err)
	}
	snapshot := transcript.Snapshot{
		Version: transcript.SnapshotVersion,
		Turns:   []transcript.Turn{{ID: transcript.TurnID("seed-turn-" + text), State: transcript.StateSucceeded}},
		Items: []transcript.Item{{
			ID: transcript.ItemID("seed-item-" + text), TurnID: transcript.TurnID("seed-turn-" + text),
			Kind: transcript.KindNotice, Text: text, State: transcript.StateSucceeded,
		}},
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("encode seed transcript: %v", err)
	}
	row, err := database.CreateConversationSession(directory, db.SessionSnapshot{
		History: history, Transcript: data, Preview: text,
	})
	if err != nil {
		t.Fatalf("seed row %q: %v", text, err)
	}
	return row
}

// TestTwoSocketClientsShareHubEvents pins the Review Focus 1 fan-out contract
// over real sockets: both subscribed clients see both turns' completion
// events — a second connection must not starve the first hub client's event
// feed.
func TestTwoSocketClientsShareHubEvents(t *testing.T) {
	server := mockStreamServer(t, "shared hub answer")
	defer server.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	hubDataDir := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(hubDataDir, 0755); err != nil {
		t.Fatalf("create hub data directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("open hub database: %v", err)
	}
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	a := agent.NewAgent(agent.OptionsFromConfig(agent.AgentConfig{
		Context:          context.Background(),
		ActorType:        agent.ActorTypeAgent,
		AppConfig:        &config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test-model"}}},
		DB:               database,
		SessionDirectory: directory,
	})...)
	go a.Run()
	defer func() {
		a.Terminate()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()
	runtime, err := hub.NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("hub runtime: %v", err)
	}
	h, err := hub.New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	daemon := hub.NewDaemon(h, "fan-token", 0)
	socketPath := filepath.Join(t.TempDir(), "fan-hub.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		daemon.Close()
		cancel()
	}()
	go daemon.ServeListener(ctx, listener)

	clientA, err := tui.DialHub(socketPath, "fan-token")
	if err != nil {
		t.Fatalf("dial client A: %v", err)
	}
	defer clientA.Close()
	clientB, err := tui.DialHub(socketPath, "fan-token")
	if err != nil {
		t.Fatalf("dial client B: %v", err)
	}
	defer clientB.Close()

	if _, err := clientA.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach client A: %v", err)
	}
	if _, err := clientB.ViewSession(runtime.SessionID()); err != nil {
		t.Fatalf("view client B: %v", err)
	}

	eventsA, cancelA := clientA.Subscribe()
	defer cancelA()
	eventsB, cancelB := clientB.Subscribe()
	defer cancelB()

	awaitTurnEnd := func(events <-chan *agent.Event, turnID string) {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			select {
			case event := <-events:
				if event == nil {
					t.Fatal("subscription closed before turn completion")
				}
				if event.Kind == agent.EventKindTurn && event.End && event.TurnID == turnID {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn %s completion event", turnID)
			}
		}
	}
	drainQuiet := func(events <-chan *agent.Event) {
		for {
			select {
			case <-events:
			case <-time.After(300 * time.Millisecond):
				return
			}
		}
	}

	if err := clientA.Send(&agent.Request{Content: "fanout from A", TurnID: "fan-a"}); err != nil {
		t.Fatalf("send A: %v", err)
	}
	awaitTurnEnd(eventsB, "fan-a")
	awaitTurnEnd(eventsA, "fan-a")
	drainQuiet(eventsA)
	drainQuiet(eventsB)

	// Hand controller role from A to B; A stays attached as viewer and streams B's turn.
	if err := clientA.DetachSession(runtime.SessionID()); err != nil {
		t.Fatalf("detach A: %v", err)
	}
	if _, err := clientA.ViewSession(runtime.SessionID()); err != nil {
		t.Fatalf("view A: %v", err)
	}
	if _, err := clientB.AttachSession(runtime.SessionID()); err != nil {
		t.Fatalf("attach B: %v", err)
	}

	if err := clientB.Send(&agent.Request{Content: "fanout from B", TurnID: "fan-b"}); err != nil {
		t.Fatalf("send B: %v", err)
	}
	awaitTurnEnd(eventsA, "fan-b")
	awaitTurnEnd(eventsB, "fan-b")
}

// hubPathWarningFixture starts a daemon-backed hub socket and configures HOME
// so the TUI hub path can be exercised without a terminal: connect succeeds
// and the headless TUI run exits with an error. It returns the socket path.
func hubPathWarningFixture(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := mockStreamServer(t, "warning probe answer")
	t.Cleanup(server.Close)
	writeTestHubConfig(t, home, server.URL, "warning-token")
	hubDataDir := filepath.Join(home, ".local", "share", "golemmus")
	if err := os.MkdirAll(hubDataDir, 0755); err != nil {
		t.Fatalf("create hub data directory: %v", err)
	}
	database, err := db.InitDB(filepath.Join(hubDataDir, "golemmus.db"))
	if err != nil {
		t.Fatalf("open hub database: %v", err)
	}
	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	a := agent.NewAgent(agent.OptionsFromConfig(agent.AgentConfig{
		Context:          context.Background(),
		ActorType:        agent.ActorTypeAgent,
		AppConfig:        &config.Config{DefaultProvider: "test", Providers: map[string]provider.ProviderConfig{"test": {BaseURL: server.URL, APIKey: "dummy", Model: "test-model"}}},
		DB:               database,
		SessionDirectory: directory,
	})...)
	go a.Run()
	runtime, err := hub.NewRuntimeWithPersistence(a, database, directory)
	if err != nil {
		t.Fatalf("hub runtime: %v", err)
	}
	h, err := hub.New(runtime)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	daemon := hub.NewDaemon(h, "warning-token", 0)
	socketPath := filepath.Join(t.TempDir(), "warning-hub.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go daemon.ServeListener(ctx, listener)
	prevRunHubTUI := runHubTUI
	runHubTUI = func(string, tui.AgentClient, ...tui.DataClient) error { return nil }
	t.Cleanup(func() {
		runHubTUI = prevRunHubTUI
		daemon.Close()
		cancel()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	})
	return socketPath
}

// captureStderr reroutes os.Stderr through a pipe while run() executes and
// returns everything written to it.
func captureStderr(t *testing.T, run func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	previous := os.Stderr
	os.Stderr = writer
	collected := make(chan string, 1)
	go func() {
		var buffer bytes.Buffer
		_, _ = io.Copy(&buffer, reader)
		collected <- buffer.String()
	}()
	run()
	_ = writer.Close()
	os.Stderr = previous
	return <-collected
}

const hubIgnoredFlagReason = "ignored: the hub daemon owns agent configuration"

// TestHubTUIPathWarnsIgnoredAgentFlags pins the Phase-4 warning policy: on
// the socket-hub TUI path --system-prompt and --agent travel to the hub as
// AttachParams and stay silent, while the provider-proxy flags remain
// daemon-owned and each set flag must produce a stderr warning naming the flag.
func TestHubTUIPathWarnsIgnoredAgentFlags(t *testing.T) {
	socketPath := hubPathWarningFixture(t)
	previous := tuiHubAddress
	tuiHubAddress = socketPath
	t.Cleanup(func() { tuiHubAddress = previous })

	runnerCalled := false
	stderr := captureStderr(t, func() {
		runTUICommand("warn probe", "custom system prompt", false, 13, 5*time.Millisecond, 10, 20,
			func(string, tui.AgentClient, ...*db.DB) error { runnerCalled = true; return nil },
			false, "http://proxy.invalid", "proxy-key-value", "", "", "review-agent")
	})
	if runnerCalled {
		t.Error("hub-path run invoked the in-process runner, want the socket hub path")
	}
	for _, want := range []string{
		"--proxy " + hubIgnoredFlagReason,
		"--proxy-api-key " + hubIgnoredFlagReason,
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("hub-path stderr missing warning %q (stderr=%s)", want, stderr)
		}
	}
	for _, unwanted := range []string{
		"--system-prompt " + hubIgnoredFlagReason,
		"--agent " + hubIgnoredFlagReason,
	} {
		if strings.Contains(stderr, unwanted) {
			t.Errorf("hub-path stderr warns %q although the flag is forwarded as an attach param (stderr=%s)", unwanted, stderr)
		}
	}
}

// TestHubTUIPathWithoutAgentFlagsStaysWarningFree pins the no-flag case: a
// plain hub-path run must not emit agent-flag warnings.
func TestHubTUIPathWithoutAgentFlagsStaysWarningFree(t *testing.T) {
	socketPath := hubPathWarningFixture(t)
	previous := tuiHubAddress
	tuiHubAddress = socketPath
	t.Cleanup(func() { tuiHubAddress = previous })

	stderr := captureStderr(t, func() {
		runTUICommand("plain probe", "", false, 13, 5*time.Millisecond, 10, 20,
			func(string, tui.AgentClient, ...*db.DB) error { return nil },
			false, "", "", "", "")
	})
	if strings.Contains(stderr, hubIgnoredFlagReason) {
		t.Errorf("hub-path stderr carries an agent-flag warning without flags set (stderr=%s)", stderr)
	}
}

// TestSimTUIPathIgnoresAgentFlagWarningsOnNonHubPath pins the other side:
// the sim (non-hub) path keeps its old silent behavior even with the agent
// flags set.
func TestSimTUIPathNoAgentFlagWarnings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	runnerCalled := false
	stderr := captureStderr(t, func() {
		runTUICommand("simulation stream", "custom system prompt", true, 13, 5*time.Millisecond, 10, 20,
			func(prompt string, client tui.AgentClient, databases ...*db.DB) error {
				runnerCalled = true
				return nil
			},
			false, "http://proxy.invalid", "proxy-key-value", "", "", "review-agent")
	})
	if !runnerCalled {
		t.Fatal("sim path did not invoke the runner")
	}
	if strings.Contains(stderr, hubIgnoredFlagReason) {
		t.Errorf("sim path stderr carries an agent-flag warning (stderr=%s)", stderr)
	}
}

// TestSharedHubClientCloseKeepsDaemonAlive pins the Phase 4 shared-hub close
// semantics on a live daemon: closing a shared --hub client does not shut the
// daemon down — its runtime detaches with its lease still renewed through the
// grace period — the next client picks the same session back up, and an
// explicit shutdown final-saves and releases the row.
func TestSharedHubClientCloseKeepsDaemonAlive(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	server := mockStreamServer(t, "shared close answer")
	defer server.Close()
	writeTestHubConfig(t, home, server.URL, "shared-close-token")

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	socketPath := filepath.Join(t.TempDir(), "shared-close.sock")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- hub.ServeDaemon(ctx, hub.DaemonOptions{
			SocketPath:           socketPath,
			Token:                "shared-close-token",
			WorkDir:              directory,
			IdleTimeout:          0,
			DefaultLocalExecutor: true,
		})
	}()

	awaitTurnEvent := func(events <-chan *agent.Event, turnID string) {
		t.Helper()
		deadline := time.After(20 * time.Second)
		for {
			select {
			case event := <-events:
				if event != nil && event.Kind == agent.EventKindTurn && event.End && event.TurnID == turnID {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for turn %s", turnID)
			}
		}
	}

	transport, err := connectHubTransport(ctx, slog.Default(), socketPath, directory)
	if err != nil {
		t.Fatalf("connect shared hub: %v", err)
	}
	if transport.child != nil {
		t.Fatal("--hub transport spawned a hub child")
	}
	if _, err := transport.client.CreateSession(directory); err != nil {
		t.Fatalf("shared-hub create session: %v", err)
	}
	events, cancelEvents := transport.client.Subscribe()
	defer cancelEvents()
	if err := transport.client.Send(&agent.Request{Content: "shared close prompt", TurnID: "shared-close-turn"}); err != nil {
		t.Fatalf("shared-hub send: %v", err)
	}
	awaitTurnEvent(events, "shared-close-turn")

	database, err := db.InitDB(filepath.Join(home, ".local", "share", "golemmus", "golemmus.db"))
	if err != nil {
		t.Fatalf("open hub database: %v", err)
	}
	defer func() {
		if sqlDB, sqlErr := database.DB.DB(); sqlErr == nil {
			_ = sqlDB.Close()
		}
	}()

	var row db.ConversationSession
	waitForSharedRow := func(description string, check func(row db.ConversationSession) bool) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			rows, listErr := database.ListConversationSessions(directory)
			if listErr == nil && len(rows) == 1 && check(rows[0]) {
				row = rows[0]
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	waitForSharedRow("the shared session row under hub lease", func(candidate db.ConversationSession) bool {
		return candidate.LeaseToken != ""
	})
	sessionID, firstToken := row.ID, row.LeaseToken

	// Closing the shared client must not shut the daemon down.
	if err := transport.Close(); err != nil {
		t.Fatalf("close shared hub client: %v", err)
	}

	second, err := connectHubTransport(ctx, slog.Default(), socketPath, directory)
	if err != nil {
		t.Fatalf("reconnect to the shared hub after a client close: %v (the daemon must outlive its clients)", err)
	}
	defer second.Close()

	// The detached runtime's lease is still renewed with the same token.
	reloaded, err := database.GetConversationSession(row.ID, "")
	if err != nil {
		t.Fatalf("reload shared session: %v", err)
	}
	if reloaded.LeaseToken != firstToken || reloaded.LeaseExpiresAt == nil || !reloaded.LeaseExpiresAt.After(time.Now()) {
		t.Fatalf("session lease after the client close = %+v, want the hub lease renewed through the detach grace", reloaded)
	}

	// The next client re-attaches and continues the very same session.
	if _, err := second.client.AttachSession(row.ID); err != nil {
		t.Fatalf("re-attach shared session: %v", err)
	}
	secondEvents, cancelSecond := second.client.Subscribe()
	defer cancelSecond()
	if err := second.client.Send(&agent.Request{Content: "shared close continuation", TurnID: "shared-close-turn-2"}); err != nil {
		t.Fatalf("continuation send: %v", err)
	}
	awaitTurnEvent(secondEvents, "shared-close-turn-2")
	waitForSharedRow("both prompts persisted in the one session row", func(candidate db.ConversationSession) bool {
		return candidate.ID == sessionID &&
			strings.Contains(string(candidate.Transcript), "shared close prompt") &&
			strings.Contains(string(candidate.Transcript), "shared close continuation")
	})

	// An explicit shutdown final-saves, releases the lease, and ends the daemon.
	if err := second.client.Shutdown(); err != nil {
		t.Fatalf("shutdown RPC: %v", err)
	}
	select {
	case serveErr := <-serveDone:
		if serveErr != nil {
			t.Fatalf("daemon serve: %v", serveErr)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the daemon did not exit after the shutdown RPC")
	}
	final, err := database.GetConversationSession(row.ID, "")
	if err != nil {
		t.Fatalf("reload the final session row: %v", err)
	}
	if final.LeaseToken != "" || final.LeaseExpiresAt != nil {
		t.Fatalf("final session lease = %+v, want the shutdown lease release", final)
	}
	if !strings.Contains(string(final.Transcript), "shared close continuation") {
		t.Fatalf("final saved row = %q, want the continuation prompt persisted", final.Preview)
	}
}

// TestResumeOverHubCarriesAgentFlags pins the Phase 5 F5 client half: the
// --system-prompt/--agent configuration stored on the hub transport travels
// inside prepare_restore's AttachParams, so a resume that makes the hub build
// its default runtime builds it with the resuming client's agent config.
func TestResumeOverHubCarriesAgentFlags(t *testing.T) {
	hubSide, clientSide := net.Pipe()
	client := tui.NewRemoteAgentClient(clientSide)
	defer func() {
		clientSide.Close()
		hubSide.Close()
	}()

	directory, err := db.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical directory: %v", err)
	}
	resumedRow := wire.SessionSummary{ID: "flags-resume-row", Directory: directory}

	var framesMu sync.Mutex
	var prepareParams json.RawMessage
	responderDone := make(chan struct{})
	go func() {
		defer close(responderDone)
		decoder := json.NewDecoder(hubSide)
		encoder := json.NewEncoder(hubSide)
		for {
			var request wire.Request
			if err := decoder.Decode(&request); err != nil {
				return
			}
			var result any
			switch request.Method {
			case wire.MethodSessionsNewestAvailable:
				result = wire.NewestAvailableResult{Session: resumedRow, Available: true}
			case wire.MethodSessionsAttach:
				framesMu.Lock()
				prepareParams = append(json.RawMessage(nil), request.Params...)
				framesMu.Unlock()
				emptyWin := wire.Window{}
				result = wire.SessionsAttachResult{
					SessionID: resumedRow.ID,
					Role:      "controller",
					AttachID:  "flags-attach",
					Session:   &resumedRow,
					Window:    &emptyWin,
				}
			case wire.MethodRestoreCommit:
				result = wire.PrepareRestoreResult{AttachID: "flags-attach", Session: resumedRow, Window: wire.Window{}}
			default:
				result = map[string]bool{"ok": true}
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				return
			}
			if err := encoder.Encode(wire.Response{ID: request.ID, Result: encoded}); err != nil {
				return
			}
		}
	}()

	client.SetAttachParams(wire.AttachParams{SystemPrompt: "resume flags prompt", AgentProfile: "flags-agent"})
	if !resumeSessionOverHub(slog.Default(), client, directory) {
		t.Fatal("resume over hub did not resume the newest available row")
	}

	framesMu.Lock()
	captured := append(json.RawMessage(nil), prepareParams...)
	framesMu.Unlock()
	if len(captured) == 0 {
		t.Fatal("the resume flow sent no sessions_attach frame")
	}
	var attached wire.SessionsAttachParams
	if err := json.Unmarshal(captured, &attached); err != nil {
		t.Fatalf("decode captured sessions_attach params: %v", err)
	}
	if attached.SessionID != resumedRow.ID {
		t.Fatalf("sessions_attach session = %q, want %q", attached.SessionID, resumedRow.ID)
	}
	if attached.SystemPrompt != "resume flags prompt" || attached.AgentProfile != "flags-agent" {
		t.Fatalf("sessions_attach attach params = %+v, want the --system-prompt/--agent configuration", attached.AttachParams)
	}
	clientSide.Close()
	<-responderDone
}

// TestResumeSessionOverHubColdAndLiveAttach verifies that resumeSessionOverHub
// runs the shared AttachHubSession handshake for both cold restores
// (AttachID != "" -> restore_commit) and live detached sessions
// (AttachID == "" -> transcript_tail) WITHOUT prematurely sending
// events_subscribe, and that calling client.Subscribe() afterward sends
// events_subscribe with FromSeq == AttachSeq and SessionID == session.ID and
// delivers EventKindModelState snapshots to the subscriber.
func TestResumeSessionOverHubColdAndLiveAttach(t *testing.T) {
	t.Run("cold_restore", func(t *testing.T) {
		clientSide, serverSide := net.Pipe()
		client := tui.NewRemoteAgentClient(clientSide)
		defer client.Close()

		row := wire.SessionSummary{
			ID:        "sess-cold",
			Directory: "/work/cold",
			Title:     "Cold Session",
		}
		coldWindow := wire.Window{
			Turns: []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
			Items: []transcript.Item{{ID: "i1", TurnID: "t1", Kind: transcript.KindUserMessage, Text: "cold prompt", State: transcript.StateSucceeded}},
		}

		var mu sync.Mutex
		var methods []string
		var subParams wire.EventsSubscribeParams
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer serverSide.Close()
			decoder := json.NewDecoder(serverSide)
			encoder := json.NewEncoder(serverSide)
			for {
				var req wire.Request
				if err := decoder.Decode(&req); err != nil {
					return
				}
				mu.Lock()
				methods = append(methods, req.Method)
				mu.Unlock()
				var result any
				switch req.Method {
				case wire.MethodSessionsNewestAvailable:
					result = wire.NewestAvailableResult{Session: row, Available: true}
				case wire.MethodSessionsAttach:
					result = wire.SessionsAttachResult{
						SessionID: row.ID,
						Role:      "controller",
						AttachSeq: 7,
						AttachID:  "cold-attach-1",
					}
				case wire.MethodRestoreCommit:
					result = wire.PrepareRestoreResult{
						AttachID:   "cold-attach-1",
						Session:    row,
						Window:     coldWindow,
						TotalItems: 5,
					}
				case wire.MethodEventsSubscribe:
					mu.Lock()
					_ = json.Unmarshal(req.Params, &subParams)
					mu.Unlock()
					result = wire.EventsSubscribeResult{AttachSeq: 7}
				default:
					result = map[string]bool{"ok": true}
				}
				encoded, err := json.Marshal(result)
				if err != nil {
					return
				}
				if err := encoder.Encode(wire.Response{ID: req.ID, Result: encoded}); err != nil {
					return
				}
				if req.Method == wire.MethodEventsSubscribe {
					stateFrame, _ := json.Marshal(wire.EventFrame{
						Seq:  0,
						Kind: agent.EventKindModelState,
						ModelState: &agent.ModelState{
							ProviderKey:  "anthropic",
							ProviderName: "Anthropic",
							ModelID:      "claude-sonnet",
						},
					})
					if err := encoder.Encode(wire.Notification{Method: wire.NotifyEvent, Params: stateFrame}); err != nil {
						return
					}
				}
			}
		}()

		if !resumeSessionOverHub(slog.Default(), client, "/work/cold") {
			t.Fatal("resumeSessionOverHub returned false for cold restore")
		}
		attached, ok := client.InitialAttach()
		if !ok {
			t.Fatal("client.InitialAttach() = !ok after cold resume")
		}
		if attached.Attach.SessionID != "sess-cold" || attached.Attach.Role != "controller" {
			t.Fatalf("InitialAttach.Attach = %+v, want sess-cold/controller", attached.Attach)
		}
		if attached.Attach.Session == nil || attached.Attach.Session.Title != "Cold Session" {
			t.Fatalf("InitialAttach.Attach.Session = %+v, want Cold Session", attached.Attach.Session)
		}
		if len(attached.Window.Items) != 1 || attached.Window.Items[0].Text != "cold prompt" {
			t.Fatalf("InitialAttach.Window = %+v, want cold prompt item", attached.Window)
		}
		if !attached.HasMore {
			t.Fatal("InitialAttach.HasMore = false, want true (TotalItems=5 > len=1)")
		}

		// resumeSessionOverHub must NOT send events_subscribe prematurely.
		mu.Lock()
		gotMethods := append([]string(nil), methods...)
		mu.Unlock()
		wantBeforeSub := []string{
			wire.MethodSessionsNewestAvailable,
			wire.MethodSessionsAttach,
			wire.MethodRestoreCommit,
		}
		if len(gotMethods) != len(wantBeforeSub) {
			t.Fatalf("RPC sequence before Subscribe = %v, want %v", gotMethods, wantBeforeSub)
		}
		for i := range wantBeforeSub {
			if gotMethods[i] != wantBeforeSub[i] {
				t.Fatalf("RPC[%d] = %q, want %q (full=%v)", i, gotMethods[i], wantBeforeSub[i], gotMethods)
			}
		}

		// Calling client.Subscribe() sends events_subscribe with AttachSeq and
		// SessionID and delivers the Seq=0 ModelState snapshot to the subscriber.
		events, cancel := client.Subscribe()
		defer cancel()
		select {
		case ev := <-events:
			if ev.Kind != agent.EventKindModelState || ev.ModelState == nil || ev.ModelState.ModelID != "claude-sonnet" || ev.ModelState.ProviderName != "Anthropic" {
				t.Fatalf("delivered event = %+v, want ModelState Anthropic/claude-sonnet", ev)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ModelState event after Subscribe")
		}
		mu.Lock()
		gotSub := subParams
		mu.Unlock()
		if gotSub.SessionID != "sess-cold" || gotSub.FromSeq != 7 {
			t.Fatalf("events_subscribe params = %+v, want session=sess-cold from_seq=7", gotSub)
		}
		clientSide.Close()
		<-done
	})

	t.Run("live_detached", func(t *testing.T) {
		clientSide, serverSide := net.Pipe()
		client := tui.NewRemoteAgentClient(clientSide)
		defer client.Close()

		row := wire.SessionSummary{
			ID:        "sess-live",
			Directory: "/work/live",
			Title:     "Live Detached Session",
		}
		liveWindow := wire.Window{
			Turns: []transcript.Turn{{ID: "t2", State: transcript.StateSucceeded}},
			Items: []transcript.Item{{ID: "i2", TurnID: "t2", Kind: transcript.KindAssistantText, Text: "live tail item", State: transcript.StateSucceeded}},
		}

		var mu sync.Mutex
		var methods []string
		var subParams wire.EventsSubscribeParams
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer serverSide.Close()
			decoder := json.NewDecoder(serverSide)
			encoder := json.NewEncoder(serverSide)
			for {
				var req wire.Request
				if err := decoder.Decode(&req); err != nil {
					return
				}
				mu.Lock()
				methods = append(methods, req.Method)
				mu.Unlock()
				var result any
				switch req.Method {
				case wire.MethodSessionsNewestAvailable:
					result = wire.NewestAvailableResult{Session: row, Available: true}
				case wire.MethodSessionsAttach:
					// Live join: AttachID is empty and Session may be nil.
					result = wire.SessionsAttachResult{
						SessionID: row.ID,
						Role:      "controller",
						AttachSeq: 42,
					}
				case wire.MethodTranscriptTail:
					result = wire.TranscriptTailResult{
						Window:  liveWindow,
						HasMore: true,
					}
				case wire.MethodEventsSubscribe:
					mu.Lock()
					_ = json.Unmarshal(req.Params, &subParams)
					mu.Unlock()
					result = wire.EventsSubscribeResult{AttachSeq: 42}
				default:
					result = map[string]bool{"ok": true}
				}
				encoded, err := json.Marshal(result)
				if err != nil {
					return
				}
				if err := encoder.Encode(wire.Response{ID: req.ID, Result: encoded}); err != nil {
					return
				}
				if req.Method == wire.MethodEventsSubscribe {
					stateFrame, _ := json.Marshal(wire.EventFrame{
						Seq:  0,
						Kind: agent.EventKindModelState,
						ModelState: &agent.ModelState{
							ProviderKey:  "openai",
							ProviderName: "OpenAI",
							ModelID:      "gpt-5",
						},
					})
					if err := encoder.Encode(wire.Notification{Method: wire.NotifyEvent, Params: stateFrame}); err != nil {
						return
					}
				}
			}
		}()

		if !resumeSessionOverHub(slog.Default(), client, "/work/live") {
			t.Fatal("resumeSessionOverHub returned false for live detached session")
		}
		attached, ok := client.InitialAttach()
		if !ok {
			t.Fatal("client.InitialAttach() = !ok after live resume")
		}
		if attached.Attach.SessionID != "sess-live" || attached.Attach.Role != "controller" {
			t.Fatalf("InitialAttach.Attach = %+v, want sess-live/controller", attached.Attach)
		}
		if attached.Attach.Session == nil || attached.Attach.Session.Title != "Live Detached Session" {
			t.Fatalf("InitialAttach.Attach.Session = %+v, want backfilled summary with Live Detached Session", attached.Attach.Session)
		}
		if len(attached.Window.Items) != 1 || attached.Window.Items[0].Text != "live tail item" {
			t.Fatalf("InitialAttach.Window = %+v, want live tail item", attached.Window)
		}
		if !attached.HasMore {
			t.Fatal("InitialAttach.HasMore = false, want true")
		}

		// resumeSessionOverHub must NOT send events_subscribe prematurely.
		mu.Lock()
		gotMethods := append([]string(nil), methods...)
		mu.Unlock()
		wantBeforeSub := []string{
			wire.MethodSessionsNewestAvailable,
			wire.MethodSessionsAttach,
			wire.MethodTranscriptTail,
		}
		if len(gotMethods) != len(wantBeforeSub) {
			t.Fatalf("RPC sequence before Subscribe = %v, want %v", gotMethods, wantBeforeSub)
		}
		for i := range wantBeforeSub {
			if gotMethods[i] != wantBeforeSub[i] {
				t.Fatalf("RPC[%d] = %q, want %q (full=%v)", i, gotMethods[i], wantBeforeSub[i], gotMethods)
			}
		}

		// Calling client.Subscribe() sends events_subscribe with AttachSeq and
		// SessionID and delivers the Seq=0 ModelState snapshot to the subscriber.
		events, cancel := client.Subscribe()
		defer cancel()
		select {
		case ev := <-events:
			if ev.Kind != agent.EventKindModelState || ev.ModelState == nil || ev.ModelState.ModelID != "gpt-5" || ev.ModelState.ProviderName != "OpenAI" {
				t.Fatalf("delivered event = %+v, want ModelState OpenAI/gpt-5", ev)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ModelState event after Subscribe")
		}
		mu.Lock()
		gotSub := subParams
		mu.Unlock()
		if gotSub.SessionID != "sess-live" || gotSub.FromSeq != 42 {
			t.Fatalf("events_subscribe params = %+v, want session=sess-live from_seq=42", gotSub)
		}
		clientSide.Close()
		<-done
	})
}

func TestCreateSessionOverHubSetsInitialAttach(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	client := tui.NewRemoteAgentClient(clientSide)
	defer client.Close()

	var mu sync.Mutex
	var subParams wire.EventsSubscribeParams
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer serverSide.Close()
		reader := bufio.NewReader(serverSide)
		encoder := json.NewEncoder(serverSide)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var req wire.Request
			if err := json.Unmarshal(line, &req); err != nil {
				return
			}
			switch req.Method {
			case wire.MethodSessionsCreate:
				res, _ := json.Marshal(wire.SessionsAttachResult{
					SessionID:         "sess-fresh",
					Role:              "controller",
					AttachSeq:         7,
					SandboxInitiating: true,
					SandboxInitID:     "sb-fresh",
					Session:           &wire.SessionSummary{ID: "sess-fresh", Directory: "/work/fresh"},
				})
				_ = encoder.Encode(wire.Response{ID: req.ID, Result: res})
			case wire.MethodEventsSubscribe:
				var params wire.EventsSubscribeParams
				_ = json.Unmarshal(req.Params, &params)
				mu.Lock()
				subParams = params
				mu.Unlock()
				res, _ := json.Marshal(wire.EventsSubscribeResult{AttachSeq: params.FromSeq})
				_ = encoder.Encode(wire.Response{ID: req.ID, Result: res})
			}
		}
	}()

	if err := createSessionOverHub(client, "/work/fresh"); err != nil {
		t.Fatalf("createSessionOverHub: %v", err)
	}
	attached, ok := client.InitialAttach()
	if !ok {
		t.Fatal("client.InitialAttach() = !ok after fresh createSessionOverHub")
	}
	if attached.Attach.SessionID != "sess-fresh" || attached.Attach.Role != "controller" || attached.Attach.AttachSeq != 7 {
		t.Fatalf("InitialAttach.Attach = %+v, want sess-fresh/controller/seq=7", attached.Attach)
	}
	if !attached.Attach.SandboxInitiating || attached.Attach.SandboxInitID != "sb-fresh" {
		t.Fatalf("InitialAttach sandbox = (%v, %q), want (true, sb-fresh)", attached.Attach.SandboxInitiating, attached.Attach.SandboxInitID)
	}

	_, cancel := client.Subscribe()
	defer cancel()
	mu.Lock()
	gotSub := subParams
	mu.Unlock()
	if gotSub.SessionID != "sess-fresh" || gotSub.FromSeq != 7 {
		t.Fatalf("events_subscribe params = %+v, want session=sess-fresh from_seq=7", gotSub)
	}
	clientSide.Close()
	<-done
}
