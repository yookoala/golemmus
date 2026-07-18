package config

import (
	"os"

	"gopkg.in/yaml.v3"
)

type Config struct {
	DefaultProvider string              `yaml:"default_provider"`
	Providers       map[string]Provider `yaml:"providers"`
}

type Provider struct {
	Name    string                 `yaml:"name"` // Optional: Human-readable name. Will default to the provider's key if empty.
	Type    string                 `yaml:"type"` // e.g., "openai", "ollama"
	BaseURL string                 `yaml:"base_url"`
	APIKey  string                 `yaml:"api_key"`
	Models  []string               `yaml:"models"` // Optional: Hardcoded list of models.
	Model   string                 `yaml:"model"`
	Extra   map[string]interface{} `yaml:"extra,omitempty"`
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
