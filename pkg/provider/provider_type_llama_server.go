package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type llamaServerModelsResponse struct {
	Data []struct {
		Id string `json:"id"`
	} `json:"data"`
}

type llamaServerPropsResponse struct {
	DefaultGenerationSettings struct {
		ContextSize int    `json:"n_ctx"`
		Model       string `json:"model"`
	} `json:"default_generation_settings"`
	ModelPath  string `json:"model_path"`
	TotalSlots int    `json:"total_slots"`
}

func llamaServerURL(p *ProviderConfig, path string) (string, error) {
	if p.BaseURL == "" {
		return "", fmt.Errorf("no base URL provided for llama-server provider")
	}

	if _, err := trimProviderV1URL(p.BaseURL); err != nil {
		return "", fmt.Errorf("invalid base URL for llama-server provider: %w", err)
	}
	return trimProviderV1BaseURL(p.BaseURL) + "/" + strings.TrimLeft(path, "/"), nil
}

func llamaServerRequest(c *http.Client, p *ProviderConfig, path string, result interface{}) error {
	endpoint, err := llamaServerURL(p, path)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create llama-server request: %w", err)
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to query llama-server %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code from llama-server %s: %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return fmt.Errorf("failed to decode llama-server %s response: %w", path, err)
	}
	return nil
}

// LlamaServerPing verifies that llama-server is reachable and ready.
func LlamaServerPing(c *http.Client, p *ProviderConfig) error {
	endpoint, err := llamaServerURL(p, "health")
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create llama-server health request: %w", err)
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to ping llama-server: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("llama-server health check returned status %d", resp.StatusCode)
	}
	return nil
}

// LlamaServerGetModelIds returns the models exposed by llama-server's OpenAI-compatible API.
func LlamaServerGetModelIds(c *http.Client, p *ProviderConfig) ([]string, error) {
	var response llamaServerModelsResponse
	if err := llamaServerRequest(c, p, "v1/models", &response); err != nil {
		return nil, err
	}

	models := make([]string, 0, len(response.Data))
	for _, model := range response.Data {
		models = append(models, model.Id)
	}
	return models, nil
}

// LlamaServerGetModelInfo returns metadata for the model loaded by llama-server.
func LlamaServerGetModelInfo(c *http.Client, p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	var props llamaServerPropsResponse
	if err := llamaServerRequest(c, p, "props", &props); err != nil {
		return nil, err
	}

	return &ProviderModelInfo{
		Id:          model,
		ContextSize: props.DefaultGenerationSettings.ContextSize,
		Attributes: map[string]interface{}{
			"model_path":  props.ModelPath,
			"total_slots": props.TotalSlots,
		},
	}, nil
}

// LlamaServerLoadModel reports that model lifecycle is managed by the server process.
func LlamaServerLoadModel(_ *http.Client, _ *ProviderConfig, _ string) error {
	return fmt.Errorf("llama-server does not support loading models at runtime; restart it with the desired model")
}

// LlamaServerUnloadModel reports that model lifecycle is managed by the server process.
func LlamaServerUnloadModel(_ *http.Client, _ *ProviderConfig, _ string) error {
	return fmt.Errorf("llama-server does not support unloading models at runtime; stop the server process instead")
}
