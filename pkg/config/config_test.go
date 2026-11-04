package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadBackupPolicyDefaultsAndValidation(t *testing.T) {
	writeConfig := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return path
	}

	cfg, err := Load(writeConfig(t, "providers: {}\n"))
	if err != nil {
		t.Fatalf("load default config: %v", err)
	}
	policy, err := cfg.BackupPolicy()
	if err != nil {
		t.Fatalf("read default policy: %v", err)
	}
	if policy.Interval != 24*time.Hour || policy.Keep != 7 {
		t.Fatalf("default policy = %#v, want 24h and 7", policy)
	}

	cfg, err = Load(writeConfig(t, "database:\n  backup_interval: 6h\n  backup_keep: 3\n"))
	if err != nil {
		t.Fatalf("load overridden backup config: %v", err)
	}
	policy, err = cfg.BackupPolicy()
	if err != nil {
		t.Fatalf("read overridden policy: %v", err)
	}
	if policy.Interval != 6*time.Hour || policy.Keep != 3 {
		t.Fatalf("overridden policy = %#v, want 6h and 3", policy)
	}

	for _, content := range []string{
		"database:\n  backup_interval: not-a-duration\n",
		"database:\n  backup_interval: -1h\n",
		"database:\n  backup_keep: 0\n",
	} {
		if _, err := Load(writeConfig(t, content)); err == nil {
			t.Fatalf("Load(%q) succeeded, want validation error", content)
		}
	}

	cfg, err = Load(writeConfig(t, "database:\n  backup_interval: 0s\n  backup_keep: 0\n"))
	if err != nil {
		t.Fatalf("load disabled backup config: %v", err)
	}
	policy, err = cfg.BackupPolicy()
	if err != nil || policy.Interval != 0 {
		t.Fatalf("disabled policy = %#v, err = %v", policy, err)
	}
}

func TestLoadSessionRetentionDefaultsAndValidation(t *testing.T) {
	writeConfig := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return path
	}

	cfg, err := Load(writeConfig(t, "providers: {}\n"))
	if err != nil {
		t.Fatalf("load default config: %v", err)
	}
	policy, err := cfg.SessionPolicy()
	if err != nil {
		t.Fatalf("read default session policy: %v", err)
	}
	if policy.Retention != 30*24*time.Hour {
		t.Fatalf("default retention = %s, want 30 days", policy.Retention)
	}

	cfg, err = Load(writeConfig(t, "session:\n  retention: 12h\n"))
	if err != nil {
		t.Fatalf("load overridden session config: %v", err)
	}
	policy, err = cfg.SessionPolicy()
	if err != nil || policy.Retention != 12*time.Hour {
		t.Fatalf("overridden session policy = %#v, err = %v", policy, err)
	}

	for _, content := range []string{
		"session:\n  retention: not-a-duration\n",
		"session:\n  retention: 0s\n",
		"session:\n  retention: -1d\n",
	} {
		if _, err := Load(writeConfig(t, content)); err == nil {
			t.Fatalf("Load(%q) succeeded, want validation error", content)
		}
	}
}

func TestLoadProxySettingsFromEnvironment(t *testing.T) {
	t.Setenv("GOLEMMUS_LISTEN", "0.0.0.0:8090")
	t.Setenv("GOLEMMUS_PROXY_KEY", "proxy-secret")
	t.Setenv("GOLEMMUS_PROXY_URL", "http://proxy.example:8090")
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := "listen: ${GOLEMMUS_LISTEN}\napi_key: ${GOLEMMUS_PROXY_KEY}\nproxy_url: ${GOLEMMUS_PROXY_URL}\nproviders: {}\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load proxy settings: %v", err)
	}
	if cfg.Listen != "0.0.0.0:8090" || cfg.APIKey != "proxy-secret" || cfg.ProxyURL != "http://proxy.example:8090" {
		t.Fatalf("proxy settings = listen %q, api_key %q, proxy_url %q", cfg.Listen, cfg.APIKey, cfg.ProxyURL)
	}
}

func TestCompactionThresholdParsingAndDefaults(t *testing.T) {
	write := func(content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cases := []struct {
		value string
		want  int
	}{
		{"80%", 800}, {"60%", 600}, {"16000", 16000}, {"\"16000\"", 16000}, {"16k", 16000}, {"12.5K", 12500},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			cfg, err := Load(write("session:\n  compaction:\n    threshold: " + tc.value + "\n"))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			policy, err := cfg.SessionPolicy()
			if err != nil {
				t.Fatalf("SessionPolicy: %v", err)
			}
			trigger := policy.Compaction.TriggerTokens(1000)
			if trigger != tc.want {
				t.Fatalf("TriggerTokens(1000) = %d, want %d", trigger, tc.want)
			}
		})
	}
	cfg, err := Load(write("providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := cfg.SessionPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if !policy.Compaction.Auto || policy.Compaction.RefreshTurns != 5 || !policy.Compaction.Threshold.IsPercentage() || policy.Compaction.TriggerTokens(1000) != 800 {
		t.Fatalf("default compaction policy = %#v", policy.Compaction)
	}
	if got := DefaultSessionPolicy().Compaction.RefreshTurns; got != 5 {
		t.Fatalf("DefaultSessionPolicy refresh turns = %d, want 5", got)
	}
	zeroRefreshPath := write("session:\n  compaction:\n    refresh_turns: 0\n")
	zeroRefresh, err := Load(zeroRefreshPath)
	if err != nil {
		t.Fatal(err)
	}
	zeroPolicy, err := zeroRefresh.SessionPolicy()
	if err != nil || zeroPolicy.Compaction.RefreshTurns != 5 {
		t.Fatalf("zero refresh turns policy = %#v, err = %v", zeroPolicy.Compaction, err)
	}
}

func TestLoadRejectsInvalidCompactionThresholdsAndRules(t *testing.T) {
	for _, yamlValue := range []string{"0", "-1", "0.5", "0.8", "1.5", ".nan", "101%", "0%", "-5%", "0k", "-2k", "0.0001k"} {
		t.Run(yamlValue, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "session:\n  compaction:\n    threshold: " + yamlValue + "\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("Load accepted invalid threshold %q", yamlValue)
			}
		})
	}
	for _, extra := range []string{
		"refresh_turns: -1",
	} {
		t.Run(extra, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "session:\n  compaction:\n    " + extra + "\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("Load accepted invalid compaction rule/config:\n%s", content)
			}
		})
	}
	for _, rules := range []string{
		"- match: []\n  compaction:\n    auto: false",
		"- match: model-*\n  compaction: {}",
		"- match:\n    - provider: ' '\n  compaction:\n    auto: false",
		"- match:\n    - provider: x\n      extra: y\n  compaction:\n    auto: false",
	} {
		t.Run(rules, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "session:\n  rules:\n    " + strings.ReplaceAll(rules, "\n", "\n    ") + "\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("Load accepted invalid session rule/config:\n%s", content)
			}
		})
	}
	for _, test := range []struct {
		name, rules, wantError string
	}{
		{name: "empty match", rules: "- match: []\n  compaction:\n    auto: false", wantError: "session.rules[0].match must not be empty"},
		{name: "empty override", rules: "- match: model-*\n  compaction: {}", wantError: "session.rules[0].compaction must set auto or threshold"},
	} {
		t.Run(test.name+" error path", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "session:\n  rules:\n    " + strings.ReplaceAll(test.rules, "\n", "\n    ") + "\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("Load error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestCompactionRulesResolveBothMatchSchemesInOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := `session:
  compaction:
    auto: true
    threshold: 80%
  rules:
    - match: ["model/*", "qwen-?"]
      compaction:
        threshold: 60%
    - match:
        - id: "*"
          provider: "local-*"
        - provider_type: ollama
      compaction:
        auto: false
    - match:
        id: "model/*"
        provider: local-main
      compaction:
        auto: true
        threshold: 12k
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := cfg.ResolveCompactionPolicy("local-main", "ollama", "model/a")
	if err != nil {
		t.Fatal(err)
	}
	if !policy.Auto || policy.TriggerTokens(1000) != 12000 {
		t.Fatalf("later structured rule did not override: %#v", policy)
	}
	policy, err = cfg.ResolveCompactionPolicy("remote", "openai", "model/a")
	if err != nil || policy.TriggerTokens(1000) != 600 {
		t.Fatalf("string rule not matched across providers: %#v, %v", policy, err)
	}
	policy, err = cfg.ResolveCompactionPolicy("remote", "openai", "qwen-x")
	if err != nil || policy.TriggerTokens(1000) != 600 {
		t.Fatalf("question-mark wildcard did not match one character: %#v, %v", policy, err)
	}
	policy, err = cfg.ResolveCompactionPolicy("other", "ollama", "other-model")
	if err != nil || policy.Auto {
		t.Fatalf("provider_type rule not matched: %#v, %v", policy, err)
	}
	if policy.NeedsContextSize() {
		t.Fatal("disabled policy must not need context size")
	}
}

func TestLoadRejectsLegacyCompactionRulesPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := `session:
  compaction:
    rules:
      - match: model-*
        threshold: 12k
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "session.compaction.rules has moved to session.rules") {
		t.Fatalf("Load error = %v, want legacy rules migration error", err)
	}
}
