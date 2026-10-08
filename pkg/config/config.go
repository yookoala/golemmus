package config

import (
	"fmt"
	"os"
	"time"

	"github.com/yookoala/golemmus/pkg/provider"
	"gopkg.in/yaml.v3"
)

type Config struct {
	DefaultProvider string                             `yaml:"default_provider"`
	Providers       map[string]provider.ProviderConfig `yaml:"providers"`
	Database        DatabaseConfig                     `yaml:"database"`
}

type DatabaseConfig struct {
	BackupInterval string `yaml:"backup_interval"`
	BackupKeep     *int   `yaml:"backup_keep"`
}

type BackupPolicy struct {
	Interval time.Duration
	Keep     int
}

func DefaultBackupPolicy() BackupPolicy {
	return BackupPolicy{Interval: 24 * time.Hour, Keep: 7}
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
	cfg := Config{Database: DatabaseConfig{BackupInterval: DefaultBackupPolicy().Interval.String(), BackupKeep: &defaultKeep}}
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, err
	}
	if _, err := cfg.BackupPolicy(); err != nil {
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
