package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/provider"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen          string                             `yaml:"listen,omitempty"`
	APIKey          string                             `yaml:"api_key,omitempty"`
	ProxyURL        string                             `yaml:"proxy_url,omitempty"`
	DefaultProvider string                             `yaml:"default_provider"`
	Providers       map[string]provider.ProviderConfig `yaml:"providers"`
	Database        DatabaseConfig                     `yaml:"database"`
	Session         SessionConfig                      `yaml:"session"`
}

type DatabaseConfig struct {
	BackupInterval string `yaml:"backup_interval"`
	BackupKeep     *int   `yaml:"backup_keep"`
}

type SessionConfig struct {
	Retention string `yaml:"retention"`
}

type BackupPolicy struct {
	Interval time.Duration
	Keep     int
}

type SessionPolicy struct {
	Retention time.Duration
}

func DefaultBackupPolicy() BackupPolicy {
	return BackupPolicy{Interval: 24 * time.Hour, Keep: 7}
}

func DefaultSessionPolicy() SessionPolicy {
	return SessionPolicy{Retention: 30 * 24 * time.Hour}
}

func (cfg Config) SessionPolicy() (SessionPolicy, error) {
	retentionValue := cfg.Session.Retention
	if retentionValue == "" {
		retentionValue = "30d"
	}
	retention, err := parseSessionDuration(retentionValue)
	if err != nil {
		return SessionPolicy{}, fmt.Errorf("session.retention must be a duration: %w", err)
	}
	if retention <= 0 {
		return SessionPolicy{}, fmt.Errorf("session.retention must be positive")
	}
	return SessionPolicy{Retention: retention}, nil
}

func parseSessionDuration(value string) (time.Duration, error) {
	if strings.HasSuffix(value, "d") {
		days, err := strconv.ParseInt(strings.TrimSuffix(value, "d"), 10, 64)
		if err != nil {
			return 0, err
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(value)
}

func (cfg Config) BackupPolicy() (BackupPolicy, error) {
	defaults := DefaultBackupPolicy()
	intervalValue := cfg.Database.BackupInterval
	if intervalValue == "" {
		intervalValue = defaults.Interval.String()
	}
	interval, err := time.ParseDuration(intervalValue)
	if err != nil {
		return BackupPolicy{}, fmt.Errorf("database.backup_interval must be a duration: %w", err)
	}
	if interval < 0 {
		return BackupPolicy{}, fmt.Errorf("database.backup_interval must not be negative")
	}
	keep := defaults.Keep
	if cfg.Database.BackupKeep != nil {
		keep = *cfg.Database.BackupKeep
	}
	if interval > 0 && keep < 1 {
		return BackupPolicy{}, fmt.Errorf("database.backup_keep must be positive when backups are enabled")
	}
	return BackupPolicy{Interval: interval, Keep: keep}, nil
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// Create a new expanded string to support env variables like ${OPENAI_API_KEY}
	expanded := os.ExpandEnv(string(data))

	defaultKeep := DefaultBackupPolicy().Keep
	cfg := Config{
		Database: DatabaseConfig{BackupInterval: DefaultBackupPolicy().Interval.String(), BackupKeep: &defaultKeep},
		Session:  SessionConfig{Retention: "30d"},
	}
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, err
	}
	if _, err := cfg.BackupPolicy(); err != nil {
		return nil, err
	}
	if _, err := cfg.SessionPolicy(); err != nil {
		return nil, err
	}

	// Post-process to set default names from map keys
	for key, provider := range cfg.Providers {
		if provider.Name == "" {
			provider.Name = key
			cfg.Providers[key] = provider
		}
	}

	return &cfg, nil
}
