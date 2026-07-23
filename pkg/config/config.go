package config

import (
	"os"

	"github.com/yookoala/golemmus/pkg/provider"
	"gopkg.in/yaml.v3"
)

type Config struct {
	DefaultProvider string                             `yaml:"default_provider"`
	Providers       map[string]provider.ProviderConfig `yaml:"providers"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// Create a new expanded string to support env variables like ${OPENAI_API_KEY}
	expanded := os.ExpandEnv(string(data))

	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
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
