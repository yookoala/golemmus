package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/provider"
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

func TestConfigEnterKeyModeValidation(t *testing.T) {
	cfg, err := ParseBytes([]byte("default_provider: openai\nproviders: {}\ntui:\n  enter_key_mode: newline\n"))
	if err != nil {
		t.Fatalf("expected valid tui.enter_key_mode, got %v", err)
	}
	mode, err := cfg.EnterKeyMode()
	if err != nil || mode != "newline" {
		t.Fatalf("EnterKeyMode() = %q, %v; want newline, nil", mode, err)
	}

	if _, err := ParseBytes([]byte("default_provider: openai\nproviders: {}\ntui:\n  enter_key_mode: invalid\n")); err == nil {
		t.Fatal("expected invalid tui.enter_key_mode to fail validation")
	}
}

func TestConfigHubModeValidationAndRoundTrip(t *testing.T) {
	// Default when unset is semi-persistent.
	cfg, err := ParseBytes([]byte("default_provider: openai\nproviders: {}\n"))
	if err != nil {
		t.Fatalf("parse default config: %v", err)
	}
	if mode, err := cfg.HubMode(); err != nil || mode != HubModeSemiPersistent {
		t.Fatalf("default HubMode() = %q, %v; want %q, nil", mode, err, HubModeSemiPersistent)
	}

	// Explicit ephemeral, persistent, and semi-persistent succeed.
	for _, want := range []string{HubModeEphemeral, HubModePersistent, HubModeSemiPersistent} {
		c, err := ParseBytes([]byte("providers: {}\nhub:\n  mode: " + want + "\n"))
		if err != nil {
			t.Fatalf("ParseBytes(%q): %v", want, err)
		}
		if got, err := c.HubMode(); err != nil || got != want {
			t.Fatalf("HubMode() = %q, %v; want %q", got, err, want)
		}
	}

	// Invalid hub.mode fails validation.
	if _, err := ParseBytes([]byte("providers: {}\nhub:\n  mode: bogus\n")); err == nil {
		t.Fatal("expected invalid hub.mode to fail validation")
	}

	// UpdateHubModeBytes preserves comments and unrelated fields.
	raw := []byte("# user comment\ndefault_provider: openai\nproviders: {}\nhub:\n  # hub comment\n  work_dir: /tmp/work\n")
	updated, err := UpdateHubModeBytes(raw, HubModeEphemeral)
	if err != nil {
		t.Fatalf("UpdateHubModeBytes: %v", err)
	}
	if !strings.Contains(string(updated), "# user comment") || !strings.Contains(string(updated), "# hub comment") || !strings.Contains(string(updated), "work_dir: /tmp/work") {
		t.Fatalf("UpdateHubModeBytes lost comments or fields:\n%s", string(updated))
	}
	parsed, err := ParseBytes(updated)
	if err != nil {
		t.Fatalf("ParseBytes(updated): %v", err)
	}
	if got, _ := parsed.HubMode(); got != HubModeEphemeral {
		t.Fatalf("round-trip HubMode() = %q, want %q", got, HubModeEphemeral)
	}

	// UpdateHubModeFile creates missing file cleanly.
	path := filepath.Join(t.TempDir(), "sub", "config.yaml")
	if err := UpdateHubModeFile(path, HubModeSemiPersistent); err != nil {
		t.Fatalf("UpdateHubModeFile: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, _ := loaded.HubMode(); got != HubModeSemiPersistent {
		t.Fatalf("loaded HubMode() = %q, want %q", got, HubModeSemiPersistent)
	}
}

func TestConfigHubWebAndWebRTCEnabled(t *testing.T) {
	raw := []byte(`providers: {}
hub:
  mode: persistent
  web:
    listen: 127.0.0.1:9090
    web_url: https://example.com/app/
    allow_origins:
      - https://example.com
      - http://192.168.1.10:3000
    static_dir: /srv/golemmus-web
  webrtc:
    enabled: true
    hub_id: my-hub-id
    signal_url: https://ntfy.example.com
`)
	cfg, err := ParseBytes(raw)
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	if mode, err := cfg.HubMode(); err != nil || mode != HubModePersistent {
		t.Fatalf("HubMode() = %q, %v; want %q", mode, err, HubModePersistent)
	}
	if cfg.Hub.Web.Listen != "127.0.0.1:9090" {
		t.Fatalf("Hub.Web.Listen = %q, want 127.0.0.1:9090", cfg.Hub.Web.Listen)
	}
	if cfg.Hub.Web.WebURL != "https://example.com/app/" {
		t.Fatalf("Hub.Web.WebURL = %q, want https://example.com/app/", cfg.Hub.Web.WebURL)
	}
	if len(cfg.Hub.Web.AllowOrigins) != 2 || cfg.Hub.Web.AllowOrigins[0] != "https://example.com" || cfg.Hub.Web.AllowOrigins[1] != "http://192.168.1.10:3000" {
		t.Fatalf("Hub.Web.AllowOrigins = %v", cfg.Hub.Web.AllowOrigins)
	}
	if cfg.Hub.Web.StaticDir != "/srv/golemmus-web" {
		t.Fatalf("Hub.Web.StaticDir = %q, want /srv/golemmus-web", cfg.Hub.Web.StaticDir)
	}
	if !cfg.Hub.WebRTC.Enabled {
		t.Fatal("Hub.WebRTC.Enabled = false, want true")
	}
	if cfg.Hub.WebRTC.HubID != "my-hub-id" || cfg.Hub.WebRTC.SignalURL != "https://ntfy.example.com" {
		t.Fatalf("Hub.WebRTC = %+v", cfg.Hub.WebRTC)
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

func TestInMemoryYAMLMutationHelpersPreserveCommentsAndValidate(t *testing.T) {
	const initial = `# root comment
default_provider: old # keep this comment
providers:
  old:
    type: ollama
  local:
    type: stale # preserve provider field comment
    vendor_option: keep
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
    - match: "old-*"
      compaction:
        auto: false
`

	data, err := UpsertProviderBytes([]byte(initial), "local", provider.ProviderConfig{
		Name: "Local models", Type: "ollama", BaseURL: "http://localhost:11434", APIKey: "token",
		Model: "qwen", Models: []string{"qwen", "llama"}, ModelSelfManagement: true,
	})
	if err != nil {
		t.Fatalf("upsert provider: %v", err)
	}
	for _, want := range []string{
		"# root comment", "# keep this comment", "# preserve provider field comment", "vendor_option: keep", "name: Local models", "models:", "- qwen", "model_self_management: true",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("upserted YAML missing %q:\n%s", want, data)
		}
	}
	data, err = UpdateTopLevelBytes(data, "local", "https://proxy.example", "proxy-key", "127.0.0.1:8090")
	if err != nil {
		t.Fatalf("update top-level settings: %v", err)
	}
	keep := 3
	data, err = UpdateDatabaseBytes(data, "6h", &keep)
	if err != nil {
		t.Fatalf("update database settings: %v", err)
	}
	auto, refresh := false, 9
	data, err = UpdateSessionCompactionBytes(data, "14d", &auto, "12k", &refresh)
	if err != nil {
		t.Fatalf("update session settings: %v", err)
	}
	data, err = AddSessionRuleBytes(data, SessionRuleInput{
		Match: []CompactionMatch{{ID: "gpt-*", Provider: "remote", ProviderType: "openai"}},
		Auto:  boolPointer(true), Threshold: "16k",
	})
	if err != nil {
		t.Fatalf("add Scheme B session rule: %v", err)
	}
	data, err = AddSessionRuleBytes(data, SessionRuleInput{
		Match: []CompactionMatch{{ID: "qwen-*"}}, Threshold: "70%",
	})
	if err != nil {
		t.Fatalf("add Scheme A session rule: %v", err)
	}
	data, err = RemoveSessionRuleBytes(data, 0)
	if err != nil {
		t.Fatalf("remove session rule: %v", err)
	}
	data, err = RemoveProviderBytes(data, "old")
	if err != nil {
		t.Fatalf("remove provider: %v", err)
	}
	parsed, err := ParseBytes(data)
	if err != nil {
		t.Fatalf("parse mutated YAML: %v\n%s", err, data)
	}
	if parsed.DefaultProvider != "local" || parsed.ProxyURL != "https://proxy.example" || parsed.APIKey != "proxy-key" || parsed.Listen != "127.0.0.1:8090" {
		t.Fatalf("top-level settings = %+v", parsed)
	}
	providerConfig, ok := parsed.Providers["local"]
	if !ok || providerConfig.Name != "Local models" || len(providerConfig.Models) != 2 || !providerConfig.ModelSelfManagement {
		t.Fatalf("provider config = %+v, exists %t", providerConfig, ok)
	}
	if _, ok := parsed.Providers["old"]; ok {
		t.Fatal("removed provider remains")
	}
	if parsed.Database.BackupInterval != "6h" || parsed.Database.BackupKeep == nil || *parsed.Database.BackupKeep != 3 {
		t.Fatalf("database settings = %+v", parsed.Database)
	}
	if parsed.Session.Retention != "14d" || parsed.Session.Compaction.Auto == nil || *parsed.Session.Compaction.Auto || parsed.Session.Compaction.RefreshTurns != 9 || len(parsed.Session.Rules) != 2 {
		t.Fatalf("session settings = %+v", parsed.Session)
	}
	policy, err := parsed.SessionPolicy()
	if err != nil || len(policy.Compaction.Rules) != 2 || policy.Compaction.Rules[0].Match[0].Provider != "remote" {
		t.Fatalf("session policy = %+v, err %v", policy, err)
	}
	if !strings.Contains(string(data), "# root comment") || !strings.Contains(string(data), "# keep this comment") {
		t.Fatalf("mutations discarded comments:\n%s", data)
	}

	if _, err := UpdateDatabaseBytes(data, "not-a-duration", &keep); err == nil {
		t.Fatal("UpdateDatabaseBytes accepted an invalid backup interval")
	}
	if _, err := UpdateSessionCompactionBytes(data, "30d", nil, "101%", nil); err == nil {
		t.Fatal("UpdateSessionCompactionBytes accepted an invalid threshold")
	}
	if _, err := RemoveSessionRuleBytes(data, 99); err == nil {
		t.Fatal("RemoveSessionRuleBytes accepted an out-of-range index")
	}
}

func boolPointer(value bool) *bool { return &value }

func TestSessionMaxToolGenerationsConfig(t *testing.T) {
	// Default is 0 (unlimited).
	defPolicy, err := (Config{}).SessionPolicy()
	if err != nil {
		t.Fatalf("default SessionPolicy: %v", err)
	}
	if defPolicy.MaxToolGenerations != 0 {
		t.Fatalf("default MaxToolGenerations = %d, want 0 (unlimited)", defPolicy.MaxToolGenerations)
	}

	// Positive value is parsed and exposed in SessionPolicy.
	cfg, err := LoadBytes([]byte("session:\n  max_tool_generations: 40\n"))
	if err != nil {
		t.Fatalf("LoadBytes valid max_tool_generations: %v", err)
	}
	policy, err := cfg.SessionPolicy()
	if err != nil {
		t.Fatalf("SessionPolicy: %v", err)
	}
	if policy.MaxToolGenerations != 40 {
		t.Fatalf("MaxToolGenerations = %d, want 40", policy.MaxToolGenerations)
	}

	// Negative value is rejected.
	if _, err := LoadBytes([]byte("session:\n  max_tool_generations: -1\n")); err == nil {
		t.Fatal("LoadBytes accepted negative session.max_tool_generations")
	}
}

func TestUpsertProviderEmitsBlockYAMLFromFlowAndNullMappings(t *testing.T) {
	p := provider.ProviderConfig{
		Name:    "openai",
		Type:    "openai",
		BaseURL: "https://api.openai.com/v1",
		APIKey:  "sk-test",
		Model:   "gpt-4o",
	}

	t.Run("empty flow-style providers map", func(t *testing.T) {
		updated, err := UpsertProviderBytes([]byte("default_provider: \"\"\nproviders: {}\n"), "openai", p)
		if err != nil {
			t.Fatalf("UpsertProviderBytes: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "providers:\n  openai:\n") {
			t.Fatalf("expected block-style providers mapping, got:\n%s", got)
		}
		if strings.ContainsAny(got, "{}") {
			t.Fatalf("expected no flow-style braces in output, got:\n%s", got)
		}
		parsed, err := ParseBytes(updated)
		if err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, got)
		}
		if parsed.DefaultProvider != "openai" || parsed.Providers["openai"].BaseURL != p.BaseURL {
			t.Fatalf("round-trip mismatch: %+v", parsed)
		}
	})

	t.Run("null providers mapping preserves comments", func(t *testing.T) {
		raw := []byte("# header comment\ndefault_provider: \"\"\nproviders: # providers comment\n")
		updated, err := UpsertProviderBytes(raw, "openai", p)
		if err != nil {
			t.Fatalf("UpsertProviderBytes on null providers: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "# header comment") || !strings.Contains(got, "# providers comment") {
			t.Fatalf("comments lost:\n%s", got)
		}
		if !strings.Contains(got, "providers:") || !strings.Contains(got, "\n  openai:\n") {
			t.Fatalf("expected block-style providers mapping, got:\n%s", got)
		}
		if strings.ContainsAny(got, "{}") {
			t.Fatalf("expected no flow-style braces in output, got:\n%s", got)
		}
		if _, err := ParseBytes(updated); err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, got)
		}
	})

	t.Run("AddOrUpdateProvider on non-existent file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := AddOrUpdateProvider(path, "openai", p); err != nil {
			t.Fatalf("AddOrUpdateProvider: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		got := string(raw)
		if !strings.Contains(got, "providers:\n  openai:\n") || strings.ContainsAny(got, "{}") {
			t.Fatalf("expected block-style YAML on new file, got:\n%s", got)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.DefaultProvider != "openai" || cfg.Providers["openai"].Model != "gpt-4o" {
			t.Fatalf("loaded config mismatch: %+v", cfg)
		}
	})

	t.Run("repairs existing flow-style provider and preserves unknown fields and comments", func(t *testing.T) {
		raw := []byte("# keep comment\nproviders: {openai: {type: openai, base_url: http://old, vendor_option: keep}}\n")
		updated, err := UpsertProviderBytes(raw, "openai", p)
		if err != nil {
			t.Fatalf("UpsertProviderBytes on flow-style provider: %v", err)
		}
		got := string(updated)
		for _, want := range []string{
			"# keep comment",
			"providers:\n  openai:\n",
			"    vendor_option: keep",
			"    base_url: https://api.openai.com/v1",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("expected %q in output, got:\n%s", want, got)
			}
		}
		if strings.ContainsAny(got, "{}") {
			t.Fatalf("expected no flow-style braces in repaired output, got:\n%s", got)
		}
		parsed, err := ParseBytes(updated)
		if err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, got)
		}
		if parsed.Providers["openai"].BaseURL != p.BaseURL {
			t.Fatalf("round-trip base_url = %q, want %q", parsed.Providers["openai"].BaseURL, p.BaseURL)
		}
	})

	t.Run("null provider entry converts to block mapping", func(t *testing.T) {
		raw := []byte("providers:\n  openai:\n")
		updated, err := UpsertProviderBytes(raw, "openai", p)
		if err != nil {
			t.Fatalf("UpsertProviderBytes on null provider entry: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "providers:\n  openai:\n") || strings.ContainsAny(got, "{}") {
			t.Fatalf("expected block-style YAML for null provider entry, got:\n%s", got)
		}
		parsed, err := ParseBytes(updated)
		if err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, got)
		}
		if parsed.Providers["openai"].BaseURL != p.BaseURL {
			t.Fatalf("round-trip base_url = %q, want %q", parsed.Providers["openai"].BaseURL, p.BaseURL)
		}
	})

	t.Run("flow-style root converts to block YAML", func(t *testing.T) {
		raw := []byte("{providers: {openai: {type: openai, base_url: http://old}}}\n")
		updated, err := UpsertProviderBytes(raw, "openai", p)
		if err != nil {
			t.Fatalf("UpsertProviderBytes on flow-style root: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "providers:\n  openai:\n") || strings.ContainsAny(got, "{}") {
			t.Fatalf("expected block-style YAML from flow-style root, got:\n%s", got)
		}
		parsed, err := ParseBytes(updated)
		if err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, got)
		}
		if parsed.DefaultProvider != "openai" || parsed.Providers["openai"].BaseURL != p.BaseURL {
			t.Fatalf("round-trip mismatch: %+v", parsed)
		}
	})

	t.Run("non-null scalar providers still returns error", func(t *testing.T) {
		if _, err := UpsertProviderBytes([]byte("providers: \"bad\"\n"), "openai", p); err == nil || !strings.Contains(err.Error(), "providers must be a mapping") {
			t.Fatalf("UpsertProviderBytes(providers: \"bad\") err = %v, want providers must be a mapping", err)
		}
		if _, err := UpsertProviderBytes([]byte("providers:\n  openai: \"bad\"\n"), "openai", p); err == nil || !strings.Contains(err.Error(), "providers.openai must be a mapping") {
			t.Fatalf("UpsertProviderBytes(providers.openai: \"bad\") err = %v, want providers.openai must be a mapping", err)
		}
	})
}

func TestRemoveProviderBytesHandlesNullAndFlowMappings(t *testing.T) {
	t.Run("null providers is a no-op", func(t *testing.T) {
		updated, err := RemoveProviderBytes([]byte("default_provider: \"\"\nproviders:\n"), "openai")
		if err != nil {
			t.Fatalf("RemoveProviderBytes on null providers: %v", err)
		}
		if _, err := ParseBytes(updated); err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, updated)
		}
	})

	t.Run("flow-style providers converts remaining entries to block YAML", func(t *testing.T) {
		raw := []byte("providers: {a: {type: openai, base_url: http://a}, b: {type: openai, base_url: http://b}}\n")
		updated, err := RemoveProviderBytes(raw, "a")
		if err != nil {
			t.Fatalf("RemoveProviderBytes on flow-style providers: %v", err)
		}
		got := string(updated)
		if !strings.Contains(got, "providers:\n  b:\n    type: openai\n    base_url: http://b\n") {
			t.Fatalf("expected block-style remaining provider b, got:\n%s", got)
		}
		if strings.ContainsAny(got, "{}") {
			t.Fatalf("expected no flow-style braces in output, got:\n%s", got)
		}
		parsed, err := ParseBytes(updated)
		if err != nil {
			t.Fatalf("ParseBytes: %v\n%s", err, got)
		}
		if _, ok := parsed.Providers["a"]; ok {
			t.Fatalf("removed provider a still present: %+v", parsed.Providers)
		}
		if parsed.Providers["b"].BaseURL != "http://b" {
			t.Fatalf("remaining provider b mismatch: %+v", parsed.Providers["b"])
		}
	})

	t.Run("non-null scalar providers still returns error", func(t *testing.T) {
		if _, err := RemoveProviderBytes([]byte("providers: \"bad\"\n"), "openai"); err == nil || !strings.Contains(err.Error(), "providers must be a mapping") {
			t.Fatalf("RemoveProviderBytes(providers: \"bad\") err = %v, want providers must be a mapping", err)
		}
	})
}

func TestConfigHubExecutorDefaultsAndOverrides(t *testing.T) {
	// Zero value defaults
	var zero Config
	if zero.AllowLocalExecutor() {
		t.Fatal("default AllowLocalExecutor() = true, want false")
	}
	if got := zero.DefaultLightSandboxImage(); got != DefaultLightSandboxImage {
		t.Fatalf("default DefaultLightSandboxImage() = %q, want %q", got, DefaultLightSandboxImage)
	}

	// Minimal YAML preserves defaults
	cfg, err := LoadBytes([]byte("providers: {}\n"))
	if err != nil {
		t.Fatalf("LoadBytes default: %v", err)
	}
	if cfg.AllowLocalExecutor() {
		t.Fatal("loaded default AllowLocalExecutor() = true, want false")
	}
	if got := cfg.DefaultLightSandboxImage(); got != DefaultLightSandboxImage {
		t.Fatalf("loaded default DefaultLightSandboxImage() = %q, want %q", got, DefaultLightSandboxImage)
	}

	// Explicit YAML overrides
	overrideYAML := `
providers: {}
hub:
  executor:
    allow_local: true
    light_sandbox:
      default_image: "  ghcr.io/example/custom-dev:v1  "
`
	cfg, err = LoadBytes([]byte(overrideYAML))
	if err != nil {
		t.Fatalf("LoadBytes override: %v", err)
	}
	if !cfg.AllowLocalExecutor() {
		t.Fatal("overridden AllowLocalExecutor() = false, want true")
	}
	if got := cfg.DefaultLightSandboxImage(); got != "ghcr.io/example/custom-dev:v1" {
		t.Fatalf("overridden DefaultLightSandboxImage() = %q, want %q", got, "ghcr.io/example/custom-dev:v1")
	}
}

func TestReasoningRetentionConfigValidationAndEditPreservation(t *testing.T) {
	validYAML := []byte(`default_provider: main
providers:
  main:
    type: openai
    base_url: http://localhost:8080/v1
    model: default-m
    reasoning_retention: intra-turn-only
    model_options:
      fast-m:
        reasoning_retention: discarded
      deep-m:
        reasoning_retention: full-history
`)
	cfg, err := LoadBytes(validYAML)
	if err != nil {
		t.Fatalf("LoadBytes valid: %v", err)
	}
	p := cfg.Providers["main"]
	if got, err := p.ResolveReasoningRetention("default-m"); err != nil || got != provider.ReasoningRetentionIntraTurnOnly {
		t.Fatalf("default-m retention = (%q, %v), want intra-turn-only", got, err)
	}
	if got, err := p.ResolveReasoningRetention("fast-m"); err != nil || got != provider.ReasoningRetentionDiscarded {
		t.Fatalf("fast-m retention = (%q, %v), want discarded", got, err)
	}
	if got, err := p.ResolveReasoningRetention("deep-m"); err != nil || got != provider.ReasoningRetentionFullHistory {
		t.Fatalf("deep-m retention = (%q, %v), want full-history", got, err)
	}

	// UpsertProviderBytes editing unrelated fields preserves reasoning_retention & model_options.
	updated, err := UpsertProviderBytes(validYAML, "main", provider.ProviderConfig{
		Name:    "Main Renamed",
		Type:    "openai",
		BaseURL: "http://localhost:9090/v1",
		Model:   "default-m",
	})
	if err != nil {
		t.Fatalf("UpsertProviderBytes: %v", err)
	}
	reparsed, err := ParseBytes(updated)
	if err != nil {
		t.Fatalf("ParseBytes after upsert: %v", err)
	}
	rp := reparsed.Providers["main"]
	if rp.ReasoningRetention != "intra-turn-only" || rp.ModelOptions["fast-m"].ReasoningRetention != "discarded" {
		t.Fatalf("UpsertProviderBytes lost reasoning retention settings: %+v", rp)
	}

	// Invalid provider-level retention fails LoadBytes and ParseBytes.
	badProviderYAML := []byte(`default_provider: main
providers:
  main:
    type: openai
    reasoning_retention: bogus
`)
	if _, err := LoadBytes(badProviderYAML); err == nil {
		t.Fatal("expected LoadBytes error for invalid provider reasoning_retention")
	}
	if _, err := ParseBytes(badProviderYAML); err == nil {
		t.Fatal("expected ParseBytes error for invalid provider reasoning_retention")
	}

	// Invalid model-level retention fails LoadBytes and ParseBytes.
	badModelYAML := []byte(`default_provider: main
providers:
  main:
    type: openai
    model_options:
      m1:
        reasoning_retention: invalid-mode
`)
	if _, err := LoadBytes(badModelYAML); err == nil {
		t.Fatal("expected LoadBytes error for invalid model_options reasoning_retention")
	}
	if _, err := ParseBytes(badModelYAML); err == nil {
		t.Fatal("expected ParseBytes error for invalid model_options reasoning_retention")
	}
}

func TestConfigHubExecutorEnvPrecedenceExpansionAndValidation(t *testing.T) {
	// Empty/nil defaults
	var zero Config
	if got := zero.ExecutorEnv("local"); got != nil {
		t.Fatalf("zero.ExecutorEnv(local) = %v, want nil", got)
	}
	if got := zero.ExecutorEnv("light_sandbox"); got != nil {
		t.Fatalf("zero.ExecutorEnv(light_sandbox) = %v, want nil", got)
	}

	// _global only
	globalOnlyYAML := []byte(`
providers: {}
hub:
  executor:
    _global:
      env:
        TERM: xterm-256color
        GOPROXY: https://proxy.golang.org,direct
`)
	cfg, err := LoadBytes(globalOnlyYAML)
	if err != nil {
		t.Fatalf("LoadBytes global only: %v", err)
	}
	for _, kind := range []string{"local", "light_sandbox"} {
		got := cfg.ExecutorEnv(kind)
		if len(got) != 2 || got["TERM"] != "xterm-256color" || got["GOPROXY"] != "https://proxy.golang.org,direct" {
			t.Fatalf("ExecutorEnv(%q) = %v, want _global entries", kind, got)
		}
		// Mutating returned map must not affect config state.
		got["TERM"] = "mutated"
		if again := cfg.ExecutorEnv(kind); again["TERM"] != "xterm-256color" {
			t.Fatalf("ExecutorEnv(%q) did not clone map: got %q", kind, again["TERM"])
		}
	}

	// _global + local + light_sandbox overrides + ${VAR} expansion
	t.Setenv("TEST_GOLEMMUS_PROXY_TOKEN", "expanded-secret-token")
	mergedYAML := []byte(`
providers: {}
hub:
  executor:
    _global:
      env:
        COMMON: from-global
        OVERRIDE_LOCAL: from-global
        OVERRIDE_SANDBOX: from-global
        EXPANDED: "${TEST_GOLEMMUS_PROXY_TOKEN}"
    local:
      env:
        OVERRIDE_LOCAL: from-local
        LOCAL_ONLY: "1"
    light_sandbox:
      env:
        OVERRIDE_SANDBOX: from-sandbox
        SANDBOX_ONLY: "2"
`)
	cfg, err = LoadBytes(mergedYAML)
	if err != nil {
		t.Fatalf("LoadBytes merged: %v", err)
	}
	localEnv := cfg.ExecutorEnv("local")
	if localEnv["COMMON"] != "from-global" ||
		localEnv["OVERRIDE_LOCAL"] != "from-local" ||
		localEnv["OVERRIDE_SANDBOX"] != "from-global" ||
		localEnv["EXPANDED"] != "expanded-secret-token" ||
		localEnv["LOCAL_ONLY"] != "1" {
		t.Fatalf("local ExecutorEnv mismatch: %v", localEnv)
	}
	if _, exists := localEnv["SANDBOX_ONLY"]; exists {
		t.Fatalf("local ExecutorEnv unexpectedly contained SANDBOX_ONLY: %v", localEnv)
	}

	sandboxEnv := cfg.ExecutorEnv("light_sandbox")
	if sandboxEnv["COMMON"] != "from-global" ||
		sandboxEnv["OVERRIDE_LOCAL"] != "from-global" ||
		sandboxEnv["OVERRIDE_SANDBOX"] != "from-sandbox" ||
		sandboxEnv["EXPANDED"] != "expanded-secret-token" ||
		sandboxEnv["SANDBOX_ONLY"] != "2" {
		t.Fatalf("light_sandbox ExecutorEnv mismatch: %v", sandboxEnv)
	}
	if _, exists := sandboxEnv["LOCAL_ONLY"]; exists {
		t.Fatalf("light_sandbox ExecutorEnv unexpectedly contained LOCAL_ONLY: %v", sandboxEnv)
	}

	// Invalid key/value rejection in ValidateExecutorEnv, LoadBytes, and ParseBytes
	invalidCases := []struct {
		name string
		env  map[string]string
		yaml string
	}{
		{
			name: "empty key",
			env:  map[string]string{"": "val"},
			yaml: "providers: {}\nhub:\n  executor:\n    _global:\n      env:\n        \"\": val\n",
		},
		{
			name: "key contains equals",
			env:  map[string]string{"BAD=KEY": "val"},
			yaml: "providers: {}\nhub:\n  executor:\n    local:\n      env:\n        \"BAD=KEY\": val\n",
		},
		{
			name: "key contains newline",
			env:  map[string]string{"BAD\nKEY": "val"},
			yaml: "providers: {}\nhub:\n  executor:\n    light_sandbox:\n      env:\n        \"BAD\\nKEY\": val\n",
		},
		{
			name: "key contains carriage return",
			env:  map[string]string{"BAD\rKEY": "val"},
			yaml: "providers: {}\nhub:\n  executor:\n    _global:\n      env:\n        \"BAD\\rKEY\": val\n",
		},
		{
			name: "key contains nul",
			env:  map[string]string{"BAD\x00KEY": "val"},
			yaml: "providers: {}\nhub:\n  executor:\n    local:\n      env:\n        \"BAD\\0KEY\": val\n",
		},
		{
			name: "value contains newline",
			env:  map[string]string{"OK": "line1\nline2"},
			yaml: "providers: {}\nhub:\n  executor:\n    light_sandbox:\n      env:\n        OK: \"line1\\nline2\"\n",
		},
		{
			name: "value contains carriage return",
			env:  map[string]string{"OK": "line1\rline2"},
			yaml: "providers: {}\nhub:\n  executor:\n    _global:\n      env:\n        OK: \"line1\\rline2\"\n",
		},
		{
			name: "value contains nul",
			env:  map[string]string{"OK": "a\x00b"},
			yaml: "providers: {}\nhub:\n  executor:\n    local:\n      env:\n        OK: \"a\\0b\"\n",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateExecutorEnv(tc.env); err == nil {
				t.Fatalf("ValidateExecutorEnv(%v) = nil, want error", tc.env)
			}
			if _, err := LoadBytes([]byte(tc.yaml)); err == nil {
				t.Fatalf("LoadBytes accepted invalid env %s", tc.name)
			}
			if _, err := ParseBytes([]byte(tc.yaml)); err == nil {
				t.Fatalf("ParseBytes accepted invalid env %s", tc.name)
			}
		})
	}
}

func TestCatalogPolicyDefaults(t *testing.T) {
	cfg, err := LoadBytes([]byte("providers: {}\n"))
	if err != nil {
		t.Fatalf("LoadBytes default: %v", err)
	}
	policy, err := cfg.CatalogPolicy()
	if err != nil {
		t.Fatalf("CatalogPolicy: %v", err)
	}
	if !policy.Enabled {
		t.Fatal("default Enabled = false, want true")
	}
	if policy.URL != DefaultCatalogURL {
		t.Fatalf("default URL = %q, want %q", policy.URL, DefaultCatalogURL)
	}
	if policy.Refresh != 24*time.Hour {
		t.Fatalf("default Refresh = %v, want 24h", policy.Refresh)
	}
	if !policy.AutoTag {
		t.Fatal("default AutoTag = false, want true")
	}
	if len(policy.Matches) != 0 {
		t.Fatalf("default Matches = %#v, want empty", policy.Matches)
	}
}

func TestCatalogPolicyOverrides(t *testing.T) {
	raw := []byte(`providers: {}
catalog:
  enabled: false
  url: https://example.com/models.json
  refresh: 12h
  auto_tag: false
  matches:
    - provider: local
      type: llama-server
      model: "unsloth/Qwen4-35B-A3B-GGUF:*"
      ref: unsloth/qwen4-35b-a3b
      tags:
        uncensored: "true"
        tier: fast
    - model: "gemma-4-12B*"
      ref: google/gemma-4-12b
`)
	cfg, err := LoadBytes(raw)
	if err != nil {
		t.Fatalf("LoadBytes: %v", err)
	}
	policy, err := cfg.CatalogPolicy()
	if err != nil {
		t.Fatalf("CatalogPolicy: %v", err)
	}
	if policy.Enabled {
		t.Fatal("Enabled = true, want false")
	}
	if policy.URL != "https://example.com/models.json" {
		t.Fatalf("URL = %q, want https://example.com/models.json", policy.URL)
	}
	if policy.Refresh != 12*time.Hour {
		t.Fatalf("Refresh = %v, want 12h", policy.Refresh)
	}
	if policy.AutoTag {
		t.Fatal("AutoTag = true, want false")
	}
	if len(policy.Matches) != 2 {
		t.Fatalf("len(Matches) = %d, want 2", len(policy.Matches))
	}
	m0 := policy.Matches[0]
	if m0.Provider != "local" || m0.Type != "llama-server" || m0.Model != "unsloth/Qwen4-35B-A3B-GGUF:*" || m0.Ref != "unsloth/qwen4-35b-a3b" {
		t.Fatalf("Matches[0] = %#v", m0)
	}
	if m0.Tags["uncensored"] != "true" || m0.Tags["tier"] != "fast" {
		t.Fatalf("Matches[0].Tags = %#v", m0.Tags)
	}
	m1 := policy.Matches[1]
	if m1.Provider != "" || m1.Type != "" || m1.Model != "gemma-4-12B*" || m1.Ref != "google/gemma-4-12b" || len(m1.Tags) != 0 {
		t.Fatalf("Matches[1] = %#v", m1)
	}
}

func TestCatalogPolicyRejectsBadRefresh(t *testing.T) {
	cases := []string{
		"providers: {}\ncatalog:\n  refresh: not-a-duration\n",
		"providers: {}\ncatalog:\n  refresh: 0s\n",
		"providers: {}\ncatalog:\n  refresh: -5m\n",
	}
	for _, raw := range cases {
		_, err := LoadBytes([]byte(raw))
		if err == nil {
			t.Fatalf("LoadBytes(%q) succeeded, want error", raw)
		}
		if !strings.Contains(err.Error(), "catalog.refresh") {
			t.Fatalf("error %q does not mention catalog.refresh", err.Error())
		}
		if _, err := ParseBytes([]byte(raw)); err == nil {
			t.Fatalf("ParseBytes(%q) succeeded, want error", raw)
		}
	}
}

func TestCatalogPolicyRejectsBadRules(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "empty model",
			raw:  "providers: {}\ncatalog:\n  matches:\n    - ref: openai/gpt-4o\n",
			want: "matches[0]",
		},
		{
			name: "empty tag value",
			raw:  "providers: {}\ncatalog:\n  matches:\n    - model: \"foo*\"\n      tags:\n        quant: \"\"\n",
			want: "matches[0]",
		},
		{
			name: "second rule bad",
			raw:  "providers: {}\ncatalog:\n  matches:\n    - model: \"ok*\"\n    - model: \"  \"\n",
			want: "matches[1]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadBytes([]byte(tc.raw))
			if err == nil {
				t.Fatalf("LoadBytes succeeded, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestCatalogPolicyRuleValidation(t *testing.T) {
	// A tag-only rule with empty ref and empty provider/type is valid.
	raw := []byte(`providers: {}
catalog:
  matches:
    - model: "*-uncensored-*"
      tags:
        uncensored: "true"
`)
	cfg, err := LoadBytes(raw)
	if err != nil {
		t.Fatalf("LoadBytes tag-only rule: %v", err)
	}
	policy, err := cfg.CatalogPolicy()
	if err != nil {
		t.Fatalf("CatalogPolicy: %v", err)
	}
	if len(policy.Matches) != 1 {
		t.Fatalf("len(Matches) = %d, want 1", len(policy.Matches))
	}
	if policy.Matches[0].Provider != "" || policy.Matches[0].Type != "" || policy.Matches[0].Ref != "" {
		t.Fatalf("unexpected non-empty optional fields: %#v", policy.Matches[0])
	}
	if policy.Matches[0].Tags["uncensored"] != "true" {
		t.Fatalf("Tags = %#v", policy.Matches[0].Tags)
	}
}

func TestLazyLoadPolicyDefaultsAndYAML(t *testing.T) {
	cfg, err := LoadBytes([]byte("providers: {}\n"))
	if err != nil {
		t.Fatalf("LoadBytes defaults: %v", err)
	}
	policy, err := cfg.LazyLoadPolicy()
	if err != nil {
		t.Fatalf("LazyLoadPolicy defaults: %v", err)
	}
	want := DefaultLazyLoadPolicy()
	if policy.Mode != want.Mode ||
		policy.AutoThresholdPercent != want.AutoThresholdPercent ||
		policy.AutoMinTools != want.AutoMinTools ||
		policy.SearchMode != want.SearchMode ||
		policy.DefaultAlgorithm != want.DefaultAlgorithm ||
		policy.MaxResults != want.MaxResults {
		t.Fatalf("default policy = %+v, want %+v", policy, want)
	}

	raw := []byte(`providers: {}
tools:
  lazy_load:
    mode: always
    auto_threshold_percent: 25
    auto_min_tools: 8
    search_mode: regex
    max_results: 12
    always_load:
      - "git"
      - "mcp__github__*"
    defer:
      - "bash"
`)
	cfg, err = LoadBytes(raw)
	if err != nil {
		t.Fatalf("LoadBytes custom: %v", err)
	}
	policy, err = cfg.LazyLoadPolicy()
	if err != nil {
		t.Fatalf("LazyLoadPolicy custom: %v", err)
	}
	if policy.Mode != LazyLoadModeAlways ||
		policy.AutoThresholdPercent != 25 ||
		policy.AutoMinTools != 8 ||
		policy.SearchMode != ToolSearchModeRegex ||
		policy.DefaultAlgorithm != ToolSearchModeRegex ||
		policy.MaxResults != 12 {
		t.Fatalf("custom policy = %+v", policy)
	}
	if len(policy.AlwaysLoad) != 2 || policy.AlwaysLoad[0] != "git" || policy.AlwaysLoad[1] != "mcp__github__*" {
		t.Fatalf("AlwaysLoad = %v", policy.AlwaysLoad)
	}
	if len(policy.Defer) != 1 || policy.Defer[0] != "bash" {
		t.Fatalf("Defer = %v", policy.Defer)
	}
}

func TestLazyLoadPolicyValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "invalid mode",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    mode: sometimes\n",
			want: "tools.lazy_load.mode",
		},
		{
			name: "threshold too low",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    auto_threshold_percent: 0\n",
			want: "auto_threshold_percent",
		},
		{
			name: "threshold too high",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    auto_threshold_percent: 101\n",
			want: "auto_threshold_percent",
		},
		{
			name: "min tools zero",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    auto_min_tools: 0\n",
			want: "auto_min_tools",
		},
		{
			name: "invalid search mode",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    search_mode: fuzzy\n",
			want: "search_mode",
		},
		{
			name: "invalid default algorithm",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    default_algorithm: tfidf\n",
			want: "default_algorithm",
		},
		{
			name: "default algorithm conflicts with search mode",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    search_mode: bm25\n    default_algorithm: regex\n",
			want: "conflicts with search_mode",
		},
		{
			name: "max results too low",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    max_results: 0\n",
			want: "max_results",
		},
		{
			name: "max results too high",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    max_results: 21\n",
			want: "max_results",
		},
		{
			name: "empty always_load pattern",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    always_load:\n      - \"  \"\n",
			want: "always_load[0]",
		},
		{
			name: "empty defer pattern",
			raw:  "providers: {}\ntools:\n  lazy_load:\n    defer:\n      - \"\"\n",
			want: "defer[0]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadBytes([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadBytes error = %v, want substring %q", err, tc.want)
			}
			if _, err := ParseBytes([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseBytes error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestMCPConfigDefaultsAndValidation(t *testing.T) {
	validYAML := `
providers: {}
mcp:
  servers:
    github:
      command: npx
      args: ["-y", "@modelcontextprotocol/server-github"]
      env:
        GITHUB_TOKEN: "${GITHUB_TOKEN}"
      cwd: /tmp
    docs:
      url: https://docs.example.com/mcp
      headers:
        Authorization: "Bearer ${DOCS_API_KEY}"
      always_load: true
      timeout: 45s
      max_output_bytes: 16384
    legacy-sse:
      transport: sse
      url: http://localhost:8080/sse
    disabled_srv:
      enabled: false
`
	for _, fn := range []struct {
		name  string
		parse func([]byte) (*Config, error)
	}{
		{name: "LoadBytes", parse: LoadBytes},
		{name: "ParseBytes", parse: ParseBytes},
	} {
		t.Run(fn.name, func(t *testing.T) {
			cfg, err := fn.parse([]byte(validYAML))
			if err != nil {
				t.Fatalf("%s failed: %v", fn.name, err)
			}
			gh := cfg.MCP.Servers["github"]
			if !gh.IsEnabled() {
				t.Fatal("github should default to enabled=true")
			}
			if gh.AlwaysLoad {
				t.Fatal("github should default to always_load=false")
			}
			if got := gh.EffectiveTransport(); got != MCPTransportStdio {
				t.Fatalf("github EffectiveTransport() = %q, want %q", got, MCPTransportStdio)
			}
			if got, err := gh.EffectiveTimeout(); err != nil || got != DefaultMCPTimeout {
				t.Fatalf("github EffectiveTimeout() = %v, %v; want %v", got, err, DefaultMCPTimeout)
			}
			if got := gh.EffectiveMaxOutputBytes(); got != DefaultMCPMaxOutputBytes {
				t.Fatalf("github EffectiveMaxOutputBytes() = %d, want %d", got, DefaultMCPMaxOutputBytes)
			}

			docs := cfg.MCP.Servers["docs"]
			if !docs.IsEnabled() || !docs.AlwaysLoad {
				t.Fatalf("docs enabled=%v always_load=%v, want true/true", docs.IsEnabled(), docs.AlwaysLoad)
			}
			if got := docs.EffectiveTransport(); got != MCPTransportHTTP {
				t.Fatalf("docs EffectiveTransport() = %q, want %q", got, MCPTransportHTTP)
			}
			if got, err := docs.EffectiveTimeout(); err != nil || got != 45*time.Second {
				t.Fatalf("docs EffectiveTimeout() = %v, %v; want 45s", got, err)
			}
			if got := docs.EffectiveMaxOutputBytes(); got != 16384 {
				t.Fatalf("docs EffectiveMaxOutputBytes() = %d, want 16384", got)
			}

			sse := cfg.MCP.Servers["legacy-sse"]
			if got := sse.EffectiveTransport(); got != MCPTransportSSE {
				t.Fatalf("legacy-sse EffectiveTransport() = %q, want %q", got, MCPTransportSSE)
			}

			disabled := cfg.MCP.Servers["disabled_srv"]
			if disabled.IsEnabled() {
				t.Fatal("disabled_srv should have IsEnabled()=false")
			}
		})
	}

	// ParseBytes preserves ${VAR} placeholders unexpanded on disk.
	t.Setenv("DOCS_API_KEY", "super-secret")
	parsed, err := ParseBytes([]byte(validYAML))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	if got := parsed.MCP.Servers["docs"].Headers["Authorization"]; got != "Bearer ${DOCS_API_KEY}" {
		t.Fatalf("ParseBytes mutated placeholder header: got %q", got)
	}

	invalidCases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "invalid server name with dot",
			raw:  "providers: {}\nmcp:\n  servers:\n    bad.name:\n      command: echo\n",
			want: "invalid MCP server name",
		},
		{
			name: "invalid server name leading dash",
			raw:  "providers: {}\nmcp:\n  servers:\n    -bad:\n      command: echo\n",
			want: "invalid MCP server name",
		},
		{
			name: "both command and url",
			raw:  "providers: {}\nmcp:\n  servers:\n    both:\n      command: echo\n      url: https://example.com/mcp\n",
			want: "cannot set both command and url",
		},
		{
			name: "neither command nor url when enabled",
			raw:  "providers: {}\nmcp:\n  servers:\n    empty: {}\n",
			want: "must set either command",
		},
		{
			name: "invalid transport",
			raw:  "providers: {}\nmcp:\n  servers:\n    badt:\n      transport: grpc\n      url: https://example.com\n",
			want: "transport",
		},
		{
			name: "stdio with url",
			raw:  "providers: {}\nmcp:\n  servers:\n    mismatch:\n      transport: stdio\n      url: https://example.com\n",
			want: "cannot be combined with url",
		},
		{
			name: "http with command",
			raw:  "providers: {}\nmcp:\n  servers:\n    mismatch:\n      transport: http\n      command: echo\n",
			want: "cannot be combined with command",
		},
		{
			name: "non-http url scheme",
			raw:  "providers: {}\nmcp:\n  servers:\n    badscheme:\n      url: ftp://example.com/mcp\n",
			want: "http:// or https://",
		},
		{
			name: "url without host",
			raw:  "providers: {}\nmcp:\n  servers:\n    nohost:\n      url: https:///mcp\n",
			want: "http:// or https://",
		},
		{
			name: "non-positive timeout",
			raw:  "providers: {}\nmcp:\n  servers:\n    badto:\n      command: echo\n      timeout: 0s\n",
			want: "timeout must be positive",
		},
		{
			name: "invalid timeout syntax",
			raw:  "providers: {}\nmcp:\n  servers:\n    badto:\n      command: echo\n      timeout: forever\n",
			want: "timeout must be a duration",
		},
		{
			name: "non-positive max_output_bytes",
			raw:  "providers: {}\nmcp:\n  servers:\n    badmax:\n      command: echo\n      max_output_bytes: 0\n",
			want: "max_output_bytes must be positive",
		},
		{
			name: "invalid env key",
			raw:  "providers: {}\nmcp:\n  servers:\n    badenv:\n      command: echo\n      env:\n        \"A=B\": val\n",
			want: "mcp.servers.badenv.env",
		},
		{
			name: "invalid header newline",
			raw:  "providers: {}\nmcp:\n  servers:\n    badhdr:\n      url: https://example.com/mcp\n      headers:\n        X-Test: \"a\\nb\"\n",
			want: "mcp.servers.badhdr.headers",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadBytes([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadBytes error = %v, want substring %q", err, tc.want)
			}
			if _, err := ParseBytes([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseBytes error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
