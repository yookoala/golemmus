// Package auth stores short-lived provider credentials in auth.yaml, kept
// separate from the long-lived static provider settings in config.yaml.
package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// KindGitHubOAuth identifies an entry obtained through the GitHub OAuth device flow.
const KindGitHubOAuth = "github-oauth"

// Entry is a single provider credential. Entries are keyed by provider type id
// in the Store.
type Entry struct {
	Kind         string    `yaml:"kind"`
	AccessToken  string    `yaml:"access_token,omitempty"`
	RefreshToken string    `yaml:"refresh_token,omitempty"`
	ExpiresAt    time.Time `yaml:"expires_at,omitempty"`
	Account      string    `yaml:"account,omitempty"`
}

// Store maps provider type ids to their credential entries.
type Store map[string]Entry

// DefaultPath returns the auth.yaml location:
// ${XDG_DATA_HOME:-$HOME/.local/share}/golemmus/auth.yaml
func DefaultPath() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, ".local", "share")
		}
	}
	return filepath.Join(base, "golemmus", "auth.yaml")
}

// Load reads auth.yaml from path. A missing file is an empty store.
func Load(path string) (Store, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Store{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read auth file: %w", err)
	}
	store := Store{}
	if err := yaml.Unmarshal(data, &store); err != nil {
		return nil, fmt.Errorf("corrupt auth file %s: %w", path, err)
	}
	return store, nil
}

// Save writes the store to path as YAML with a 0700 directory and a 0600 file.
func Save(path string, store Store) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create auth directory: %w", err)
	}
	// MkdirAll only applies the mode when creating the directory; a
	// pre-existing loose directory must also become private.
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("chmod auth directory: %w", err)
	}
	data, err := yaml.Marshal(store)
	if err != nil {
		return fmt.Errorf("encode auth file: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write auth file: %w", err)
	}
	// os.WriteFile only applies the mode when creating the file; credentials
	// must stay private even when overwriting a looser existing file.
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod auth file: %w", err)
	}
	return nil
}
