package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
)

// ollamaTagsResponse maps to the response from Ollama's /api/tags endpoint.
type ollamaTagsResponse struct {
	Models []struct {
		Name string `json:"name"`
	} `json:"models"`
}

// OllamaPing verifies that the Ollama daemon is reachable.
func OllamaPing(c *http.Client, p *ProviderConfig) error {
	if p.BaseURL == "" {
		return fmt.Errorf("no base URL provided for Ollama provider")
	}

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/api/version", p.BaseURL), nil)
	if err != nil {
		return fmt.Errorf("failed to create Ollama health request: %w", err)
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to ping Ollama: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("Ollama health check returned status %d", resp.StatusCode)
	}
	return nil
}

// OllamaGetModelIds returns a list of available models for the Ollama provider.
func OllamaGetModelIds(c *http.Client, p *ProviderConfig) ([]string, error) {
	// Start with BaseURL from the initialized pointer, fallback to providerCfg, or fallback to default
	url := p.BaseURL
	if url == "" {
		url = p.BaseURL
	}
	if url == "" {
		err := fmt.Errorf("no base URL provided for Ollama provider")
		return nil, err
	}

	req, err := http.NewRequest("GET", fmt.Sprintf("%s/api/tags", url), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request for ollama models: %w", err)
	}

	// Add Bearer matching for upstream gateways if a key was provided
	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query ollama /api/tags: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code from ollama: %d", resp.StatusCode)
	}

	var tags ollamaTagsResponse
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return nil, fmt.Errorf("failed to decode ollama response: %w", err)
	}

	models := make([]string, 0, len(tags.Models))
	for _, m := range tags.Models {
		models = append(models, m.Name)
	}

	return models, nil
}

// ollamaShowResponse maps to the response from Ollama's /api/show endpoint.
type ollamaShowResponse struct {
	Details   map[string]interface{} `json:"details"`
	ModelInfo map[string]interface{} `json:"model_info"`
}

// OllamaGetModelInfo returns attributes for a specific model in the Ollama provider.
func OllamaGetModelInfo(c *http.Client, p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	// For model attributes, we need to know where the Ollama server is.
	// We'll rely on the standard local default here, since OllamaShow doesn't take Provider pointer natively
	url := p.BaseURL

	// Payload expected for /api/show
	payload := []byte(fmt.Sprintf(`{"name": "%s"}`, model))

	req, err := http.NewRequest("POST", fmt.Sprintf("%s/api/show", url), bytes.NewBuffer(payload))
	if err != nil {
		return nil, fmt.Errorf("failed to create request for ollama show: %w", err)
	}
	if p.APIKey != "" {
		req.Header.Add("Authorization", "Bearer "+p.APIKey)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query ollama /api/show: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code from ollama: %d", resp.StatusCode)
	}

	var show ollamaShowResponse
	if err := json.NewDecoder(resp.Body).Decode(&show); err != nil {
		return nil, fmt.Errorf("failed to decode ollama show response: %w", err)
	}

	info := &ProviderModelInfo{
		Id:         model,
		Attributes: show.Details,
	}

	// Try to dynamically extract context length
	// Ollama embeds context length in model_info under different keys (llama.context_length, qwen.context_length, etc)
	for key, val := range show.ModelInfo {
		if floatVal, ok := val.(float64); ok {
			// Ends with .context_length?
			if len(key) >= 15 && key[len(key)-15:] == ".context_length" {
				info.ContextSize = int(floatVal)
				break
			}
		}
	}

	return info, nil
}

// OllamaLoadModel loads a specific model into memory.
func OllamaLoadModel(c *http.Client, p *ProviderConfig, model string) error {
	url := p.BaseURL
	if url == "" {
		return fmt.Errorf("no base URL provided for Ollama provider")
	}

	// Payload expected for /api/generate with keep_alive -1
	payload := []byte(fmt.Sprintf(`{"model": "%s", "keep_alive": -1}`, model))

	req, err := http.NewRequest("POST", fmt.Sprintf("%s/api/generate", url), bytes.NewBuffer(payload))
	if err != nil {
		return fmt.Errorf("failed to create request for ollama load: %w", err)
	}

	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to query ollama /api/generate for load: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code from ollama during load: %d", resp.StatusCode)
	}

	return nil
}

// OllamaUnloadModel unloads a specific model from memory.
func OllamaUnloadModel(c *http.Client, p *ProviderConfig, model string) error {
	url := p.BaseURL
	if url == "" {
		return fmt.Errorf("no base URL provided for Ollama provider")
	}

	// Payload expected for /api/generate with keep_alive 0
	payload := []byte(fmt.Sprintf(`{"model": "%s", "keep_alive": 0}`, model))

	req, err := http.NewRequest("POST", fmt.Sprintf("%s/api/generate", url), bytes.NewBuffer(payload))
	if err != nil {
		return fmt.Errorf("failed to create request for ollama unload: %w", err)
	}

	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to query ollama /api/generate for unload: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code from ollama during unload: %d", resp.StatusCode)
	}

	return nil
}
