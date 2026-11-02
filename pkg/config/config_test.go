package config

import (
	"os"
	"path/filepath"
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
