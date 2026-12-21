package provider

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/yookoala/golemmus/pkg/session"
)

// ReasoningRetention controls how reasoning content is preserved and replayed
// across conversation turns.
type ReasoningRetention = session.ReasoningRetention

const (
	ReasoningRetentionFullHistory   = session.ReasoningRetentionFullHistory
	ReasoningRetentionIntraTurnOnly = session.ReasoningRetentionIntraTurnOnly
	ReasoningRetentionDiscarded     = session.ReasoningRetentionDiscarded
)

// ModelOptionConfig holds per-model overrides on a ProviderConfig.
type ModelOptionConfig struct {
	ReasoningRetention string `yaml:"reasoning_retention,omitempty" json:"reasoning_retention,omitempty"`
}

func trimProviderV1URL(rawBaseURL string) (*url.URL, error) {
	u, err := url.Parse(rawBaseURL)
	if err != nil {
		return nil, err
	}
	root := *u
	escaped := strings.TrimSuffix(root.EscapedPath(), "/")
	if strings.HasSuffix(escaped, "/v1") && !(strings.HasPrefix(escaped, "/providers/") && strings.Count(escaped, "/") == 2) {
		escaped = strings.TrimSuffix(escaped, "/v1")
	}
	unescaped, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, err
	}
	root.Path = unescaped
	if escaped != unescaped {
		root.RawPath = escaped
	} else {
		root.RawPath = ""
	}
	return &root, nil
}

func trimProviderV1BaseURL(rawBaseURL string) string {
	u, err := trimProviderV1URL(rawBaseURL)
	if err != nil {
		trimmed := strings.TrimRight(rawBaseURL, "/")
		if strings.HasSuffix(trimmed, "/v1") && !strings.HasSuffix(trimmed, "/providers/v1") {
			return strings.TrimSuffix(trimmed, "/v1")
		}
		return trimmed
	}
	return strings.TrimRight(u.String(), "/")
}

type ProviderConfig struct {
	Name                string                       `yaml:"name" json:"name,omitempty"` // Optional: Human-readable name. Will default to the provider's key if empty.
	Type                string                       `yaml:"type" json:"type,omitempty"` // e.g., "openai", "ollama", "strata"
	BaseURL             string                       `yaml:"base_url" json:"base_url,omitempty"`
	APIKey              string                       `yaml:"api_key" json:"api_key,omitempty"`
	Models              []string                     `yaml:"models" json:"models,omitempty"` // Optional: Hardcoded list of models.
	Model               string                       `yaml:"model" json:"model,omitempty"`
	Extra               map[string]interface{}       `yaml:"extra,omitempty" json:"extra,omitempty"`
	ModelSelfManagement bool                         `yaml:"model_self_management" json:"model_self_management,omitempty"`
	ReasoningRetention  string                       `yaml:"reasoning_retention,omitempty" json:"reasoning_retention,omitempty"`
	ModelOptions        map[string]ModelOptionConfig `yaml:"model_options,omitempty" json:"model_options,omitempty"`
}

// ResolveReasoningRetention resolves the effective reasoning retention policy
// for model: ModelOptions[model].ReasoningRetention -> ProviderConfig.ReasoningRetention -> "full-history".
func (p *ProviderConfig) ResolveReasoningRetention(model string) (ReasoningRetention, error) {
	if p == nil {
		return ReasoningRetentionFullHistory, nil
	}
	if model != "" && p.ModelOptions != nil {
		if opt, ok := p.ModelOptions[model]; ok && strings.TrimSpace(opt.ReasoningRetention) != "" {
			return session.ParseReasoningRetention(opt.ReasoningRetention)
		}
	}
	return session.ParseReasoningRetention(p.ReasoningRetention)
}

// ValidateReasoningRetention validates provider-level and all model-level
// reasoning_retention values.
func (p *ProviderConfig) ValidateReasoningRetention() error {
	if p == nil {
		return nil
	}
	if _, err := session.ParseReasoningRetention(p.ReasoningRetention); err != nil {
		return err
	}
	for modelID, opt := range p.ModelOptions {
		if strings.TrimSpace(opt.ReasoningRetention) == "" {
			continue
		}
		if _, err := session.ParseReasoningRetention(opt.ReasoningRetention); err != nil {
			return fmt.Errorf("model_options.%s: %w", modelID, err)
		}
	}
	return nil
}

// ProviderType defines the interface that all provider types must implement.
// This allows for extensibility and support for multiple provider types.
type ProviderType interface {
	// GetId returns the type of the provider.
	GetId() string

	// Ping verifies that the provider endpoint is reachable and ready to accept requests.
	Ping(p *ProviderConfig) error

	// GetModelIds returns a list of ids of available models for the provider.
	GetModelIds(p *ProviderConfig) ([]string, error)

	// GetModelInfo returns attributes for a specific model.
	GetModelInfo(p *ProviderConfig, model string) (*ProviderModelInfo, error)

	// LoadModel loads the specified model into memory.
	LoadModel(p *ProviderConfig, model string) error

	// UnloadModel unloads the specified model from memory.
	UnloadModel(p *ProviderConfig, model string) error
}

// commonProviderType is a base implementation of the ProviderType interface.
// It can be used to create new provider types with minimal boilerplate.
type commonProviderType struct {
	// c is an HTTP client used for making requests to the provider's API.
	c *http.Client

	// id is the unique identifier for the provider type.
	id string

	// modelIdsGetter is a function that retrieves the model IDs for the provider.
	modelIdsGetter func(c *http.Client, p *ProviderConfig) ([]string, error)

	// pinger verifies that the provider endpoint is reachable.
	pinger func(c *http.Client, p *ProviderConfig) error

	// modelInfoGetter is a function that retrieves the model information for a specific model.
	modelInfoGetter func(c *http.Client, p *ProviderConfig, model string) (*ProviderModelInfo, error)

	// modelLoader is a function that loads a specific model into memory.
	modelLoader func(c *http.Client, p *ProviderConfig, model string) error

	// modelUnloader is a function that unloads a specific model from memory.
	modelUnloader func(c *http.Client, p *ProviderConfig, model string) error
}

// GetId returns the unique identifier for the provider type.
func (t *commonProviderType) GetId() string {
	return t.id
}

// Ping verifies that the provider endpoint is reachable.
func (t *commonProviderType) Ping(p *ProviderConfig) error {
	if t.pinger == nil {
		return nil
	}
	return t.pinger(t.c, p)
}

// GetModelIds retrieves the model IDs for the provider using the provided getter function.
func (t *commonProviderType) GetModelIds(providerCfg *ProviderConfig) ([]string, error) {
	if t.modelIdsGetter != nil {
		return t.modelIdsGetter(t.c, providerCfg)
	}
	return nil, nil
}

// GetModelInfo retrieves the model information for a specific model using the provided getter function.
func (t *commonProviderType) GetModelInfo(p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	if t.modelInfoGetter != nil {
		return t.modelInfoGetter(t.c, p, model)
	}
	return nil, nil
}

// LoadModel loads the specified model into memory using the provided loader function.
func (t *commonProviderType) LoadModel(p *ProviderConfig, model string) error {
	if t.modelLoader != nil {
		return t.modelLoader(t.c, p, model)
	}
	return nil
}

// UnloadModel unloads the specified model from memory using the provided unloader function.
func (t *commonProviderType) UnloadModel(p *ProviderConfig, model string) error {
	if t.modelUnloader != nil {
		return t.modelUnloader(t.c, p, model)
	}
	return nil
}

// InferenceResolver is an optional interface for provider types whose inference
// credentials are exchanged at runtime (e.g. short-lived session tokens) instead
// of living statically in ProviderConfig.
type InferenceResolver interface {
	ResolveInference(p *ProviderConfig) (apiKey string, baseURL string, headers map[string]string, err error)
}

// ResolveInferenceRoute returns the API key, base URL, and request headers to
// use when building the inference LLM for a provider. Types that implement
// InferenceResolver supply their own values; unregistered and static types fall
// back to the static config with no extra headers.
func ResolveInferenceRoute(pt ProviderType, cfg *ProviderConfig) (apiKey, baseURL string, headers map[string]string, err error) {
	if resolver, ok := pt.(InferenceResolver); ok {
		return resolver.ResolveInference(cfg)
	}
	if cfg == nil {
		return "", "", nil, fmt.Errorf("provider config is nil")
	}
	return cfg.APIKey, cfg.BaseURL, nil, nil
}

// ProviderModelInfo holds information about a specific model provided by a provider.
type ProviderModelInfo struct {
	Id          string                 `yaml:"id"`
	ContextSize int                    `yaml:"context_size"`
	Attributes  map[string]interface{} `yaml:"attributes,omitempty"`
}
