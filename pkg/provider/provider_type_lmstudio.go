package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
)

// lmStudioModelsResponse maps to the response from LM Studio's /v1/models endpoint (OpenAI compatible).
type lmStudioModelsResponse struct {
	Data []struct {
		Id string `json:"id"`
	} `json:"data"`
}

// LmStudioPing verifies that LM Studio's OpenAI-compatible endpoint is reachable.
func LmStudioPing(c *http.Client, p *ProviderConfig) error {
	if p.BaseURL == "" {
		return fmt.Errorf("no base URL provided for LmStudio provider")
	}

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/models", p.BaseURL), nil)
	if err != nil {
		return fmt.Errorf("failed to create LM Studio health request: %w", err)
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to ping LM Studio: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("LM Studio health check returned status %d", resp.StatusCode)
	}
	return nil
}

// LmStudioGetModelIds returns a list of available models for the LM Studio (lmstudio) provider.
func LmStudioGetModelIds(c *http.Client, p *ProviderConfig) ([]string, error) {
	// Start with BaseURL from the initialized pointer, fallback to providerCfg, or fallback to default
	url := p.BaseURL
	if url == "" {
		err := fmt.Errorf("no base URL provided for LmStudio provider")
		return nil, err
	}

	req, err := http.NewRequest("GET", fmt.Sprintf("%s/models", url), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request for lmstudio models: %w", err)
	}

	// Add Bearer matching for upstream gateways if a key was provided
	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query lmstudio /models: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code from lmstudio: %d", resp.StatusCode)
	}

	var parsedResponse lmStudioModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsedResponse); err != nil {
		return nil, fmt.Errorf("failed to decode lmstudio response: %w", err)
	}

	models := make([]string, 0, len(parsedResponse.Data))
	for _, m := range parsedResponse.Data {
		models = append(models, m.Id)
	}

	return models, nil
}

// lmStudioApiModelsResponse maps to the response from LM Studio's native /api/v1/models endpoint.
type lmStudioApiModelsResponse struct {
	Models []struct {
		Key              string `json:"key"`
		MaxContextLength int    `json:"max_context_length"`
		Publisher        string `json:"publisher"`
		Architecture     string `json:"architecture"`
	} `json:"models"`
}

// LmStudioGetModelInfo retrieves the model information for a specific model using the provided getter function.
func LmStudioGetModelInfo(c *http.Client, p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	if p.BaseURL == "" {
		err := fmt.Errorf("no base URL provided for LmStudio provider")
		return nil, err
	}

	// Wait, we need to convert the standard OpenAI URL base (e.g. http://localhost:16144/v1)
	// into the LM Studio native endpoint (http://localhost:16144/api/v1/models) to fetch full specs natively.
	// We'll fallback to standard OpenAI attributes if the /api/v1 query fails (for some proxies)

	// Create native endpoint. Example: /v1 -> /api/v1/models. If they didn't map /v1, map properly.
	var nativeURL string
	if len(p.BaseURL) > 3 && p.BaseURL[len(p.BaseURL)-3:] == "/v1" {
		nativeURL = p.BaseURL[:len(p.BaseURL)-3] + "/api/v1/models"
	} else {
		nativeURL = p.BaseURL + "/api/v1/models" // Best guess fallback
	}

	req, err := http.NewRequest("GET", nativeURL, nil)
	if err != nil {
		return runLmStudioOpenAIFallback(c, p, model)
	}

	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		// Fallback to OpenAI standard if their native system is blocked or unmapped
		return runLmStudioOpenAIFallback(c, p, model)
	}
	defer resp.Body.Close()

	var parsedResponse lmStudioApiModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsedResponse); err != nil {
		return runLmStudioOpenAIFallback(c, p, model)
	}

	// Find the targeted model array
	for _, m := range parsedResponse.Models {
		if m.Key == model {
			return &ProviderModelInfo{
				Id:          model,
				ContextSize: m.MaxContextLength,
				Attributes: map[string]interface{}{
					"publisher":    m.Publisher,
					"architecture": m.Architecture,
				},
			}, nil
		}
	}

	// Exists in openAI /models array, but not native /api/v1 array? Very rare, fallback just in case
	return runLmStudioOpenAIFallback(c, p, model)
}

func runLmStudioOpenAIFallback(c *http.Client, p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	url := fmt.Sprintf("%s/models/%s", p.BaseURL, model)

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request for lmstudio model info: %w", err)
	}

	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to query lmstudio /models/%s: %w", model, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code from lmstudio: %d", resp.StatusCode)
	}

	var parsedResponse struct {
		Id      string `json:"id"`
		OwnedBy string `json:"owned_by"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&parsedResponse); err != nil {
		return nil, fmt.Errorf("failed to decode lmstudio model info response: %w", err)
	}

	info := ProviderModelInfo{
		Id: parsedResponse.Id,
		Attributes: map[string]interface{}{
			"owned_by": parsedResponse.OwnedBy,
		},
	}

	return &info, nil
}

// LmStudioLoadModel loads a specific model into memory via the native LM Studio API.
func LmStudioLoadModel(c *http.Client, p *ProviderConfig, model string) error {
	if p.BaseURL == "" {
		return fmt.Errorf("no base URL provided for LmStudio provider")
	}

	var nativeURL string
	if len(p.BaseURL) > 3 && p.BaseURL[len(p.BaseURL)-3:] == "/v1" {
		nativeURL = p.BaseURL[:len(p.BaseURL)-3] + "/api/v1/models/load"
	} else {
		nativeURL = p.BaseURL + "/api/v1/models/load"
	}

	// Payload expected for LM Studio native /api/v1/models/load
	payload := []byte(fmt.Sprintf(`{"model": "%s", "echo_load_config": true}`, model))

	req, err := http.NewRequest("POST", nativeURL, bytes.NewBuffer(payload))
	if err != nil {
		return fmt.Errorf("failed to create request for lmstudio load: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to query lmstudio /api/v1/models/load: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code from lmstudio during load: %d", resp.StatusCode)
	}

	return nil
}

// LmStudioUnloadModel unloads a specific model from memory via the native LM Studio API.
func LmStudioUnloadModel(c *http.Client, p *ProviderConfig, model string) error {
	if p.BaseURL == "" {
		return fmt.Errorf("no base URL provided for LmStudio provider")
	}

	var nativeURL string
	if len(p.BaseURL) > 3 && p.BaseURL[len(p.BaseURL)-3:] == "/v1" {
		nativeURL = p.BaseURL[:len(p.BaseURL)-3] + "/api/v1/models/unload"
	} else {
		nativeURL = p.BaseURL + "/api/v1/models/unload"
	}

	// Payload expected for LM Studio native /api/v1/models/unload
	payload := []byte(fmt.Sprintf(`{"model": "%s"}`, model))

	req, err := http.NewRequest("POST", nativeURL, bytes.NewBuffer(payload))
	if err != nil {
		return fmt.Errorf("failed to create request for lmstudio unload: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	key := p.APIKey
	if key != "" {
		req.Header.Add("Authorization", "Bearer "+key)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to query lmstudio /api/v1/models/unload: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code from lmstudio during unload: %d", resp.StatusCode)
	}

	return nil
}
