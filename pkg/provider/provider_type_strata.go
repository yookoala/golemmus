package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type strataModelsResponse struct {
	Data []struct {
		Id string `json:"id"`
	} `json:"data"`
}

type strataStatusResponse struct {
	Service        string `json:"service"`
	Model          string `json:"model"`
	Loaded         bool   `json:"loaded"`
	AutoLoad       bool   `json:"auto_load"`
	Engine         string `json:"engine"`
	UptimeSeconds  int    `json:"uptime_s"`
	CacheMaxTokens int    `json:"cache_max_tokens"`
	Context        struct {
		Native       int `json:"native"`
		MaxPositions int `json:"max_positions"`
	} `json:"context"`
	Dialects    []string               `json:"dialects"`
	Activity    map[string]interface{} `json:"activity"`
	LastTimings map[string]interface{} `json:"last_timings"`
	Machine     map[string]interface{} `json:"machine"`
	VRAM        map[string]interface{} `json:"vram"`
}

type strataPropsResponse struct {
	DefaultGenerationSettings struct {
		ContextSize int    `json:"n_ctx"`
		Model       string `json:"model"`
	} `json:"default_generation_settings"`
	ModelPath  string `json:"model_path"`
	TotalSlots int    `json:"total_slots"`
	BuildInfo  string `json:"build_info"`
}

func strataURL(p *ProviderConfig, path string) (string, error) {
	if p.BaseURL == "" {
		return "", fmt.Errorf("no base URL provided for strata provider")
	}

	baseURL, err := url.Parse(p.BaseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base URL for strata provider: %w", err)
	}

	// Normalize root URL by removing trailing "/v1" or "/v1/" if present.
	// This allows users to configure BaseURL as either "http://localhost:8080"
	// or "http://localhost:8080/v1" while ensuring consistent paths for
	// both root endpoints (/health, /props, /metrics) and /v1 endpoints.
	root := *baseURL
	trimmedPath := strings.TrimSuffix(root.Path, "/")
	if trimmedPath != "/providers/v1" {
		trimmedPath = strings.TrimSuffix(trimmedPath, "/v1")
	}
	root.Path = trimmedPath
	if root.RawPath != "" {
		trimmedRawPath := strings.TrimSuffix(root.RawPath, "/")
		if trimmedRawPath != "/providers/v1" {
			trimmedRawPath = strings.TrimSuffix(trimmedRawPath, "/v1")
		}
		root.RawPath = trimmedRawPath
	}

	return root.JoinPath(path).String(), nil
}

func strataRequest(c *http.Client, p *ProviderConfig, method, path string, body interface{}, result interface{}) error {
	endpoint, err := strataURL(p, path)
	if err != nil {
		return err
	}

	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to encode strata request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequest(method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("failed to create strata request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to execute strata request %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusConflict {
		var errResp struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		if errResp.Error.Message != "" {
			return fmt.Errorf("strata model is busy: %s", errResp.Error.Message)
		}
		return fmt.Errorf("strata model is busy or a request is running/queued (status 409)")
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		var errResp struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		if errResp.Error.Message != "" {
			return fmt.Errorf("strata error (%d): %s", resp.StatusCode, errResp.Error.Message)
		}
		return fmt.Errorf("unexpected status code from strata %s: %d", path, resp.StatusCode)
	}

	if result != nil {
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
			return fmt.Errorf("failed to decode strata response %s: %w", path, err)
		}
	}
	return nil
}

// StrataPing verifies that Strata is reachable and ready.
func StrataPing(c *http.Client, p *ProviderConfig) error {
	endpoint, err := strataURL(p, "health")
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create strata health request: %w", err)
	}
	if p.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to ping strata: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("strata health check returned status %d", resp.StatusCode)
	}
	return nil
}

// StrataGetModelIds returns a list of available models for the Strata provider.
func StrataGetModelIds(c *http.Client, p *ProviderConfig) ([]string, error) {
	var response strataModelsResponse
	if err := strataRequest(c, p, http.MethodGet, "v1/models", nil, &response); err != nil {
		return nil, err
	}

	models := make([]string, 0, len(response.Data))
	for _, model := range response.Data {
		if model.Id != "" {
			models = append(models, model.Id)
		}
	}

	// Fallback to GET /health if /v1/models returned an empty list (e.g. unloaded state)
	if len(models) == 0 {
		var healthResp struct {
			Model string `json:"model"`
		}
		if err := strataRequest(c, p, http.MethodGet, "health", nil, &healthResp); err == nil && healthResp.Model != "" {
			models = append(models, healthResp.Model)
		}
	}

	return models, nil
}

// StrataGetModelInfo retrieves metadata and system stats for a model served by Strata.
func StrataGetModelInfo(c *http.Client, p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	var status strataStatusResponse
	err := strataRequest(c, p, http.MethodGet, "v1/status", nil, &status)
	if err == nil {
		contextSize := status.Context.MaxPositions
		if contextSize <= 0 {
			contextSize = status.Context.Native
		}
		if contextSize <= 0 {
			contextSize = status.CacheMaxTokens
		}

		attrs := make(map[string]interface{})
		attrs["loaded"] = status.Loaded
		attrs["auto_load"] = status.AutoLoad
		if status.Engine != "" {
			attrs["engine"] = status.Engine
		}
		if status.UptimeSeconds > 0 {
			attrs["uptime_s"] = status.UptimeSeconds
		}
		if status.Machine != nil {
			attrs["machine"] = status.Machine
		}
		if status.Activity != nil {
			attrs["activity"] = status.Activity
		}
		if status.LastTimings != nil {
			attrs["last_timings"] = status.LastTimings
		}
		if status.VRAM != nil {
			attrs["vram"] = status.VRAM
		}

		modelID := model
		if modelID == "" && status.Model != "" {
			modelID = status.Model
		}

		return &ProviderModelInfo{
			Id:          modelID,
			ContextSize: contextSize,
			Attributes:  attrs,
		}, nil
	}

	// Fallback to /props if /v1/status query is not supported
	var props strataPropsResponse
	if propsErr := strataRequest(c, p, http.MethodGet, "props", nil, &props); propsErr == nil {
		modelID := model
		if modelID == "" && props.DefaultGenerationSettings.Model != "" {
			modelID = props.DefaultGenerationSettings.Model
		}
		attrs := make(map[string]interface{})
		if props.ModelPath != "" {
			attrs["model_path"] = props.ModelPath
		}
		if props.BuildInfo != "" {
			attrs["build_info"] = props.BuildInfo
		}
		attrs["total_slots"] = props.TotalSlots

		return &ProviderModelInfo{
			Id:          modelID,
			ContextSize: props.DefaultGenerationSettings.ContextSize,
			Attributes:  attrs,
		}, nil
	}

	return nil, err
}

// StrataLoadModel requests Strata to load the specified model into GPU memory.
func StrataLoadModel(c *http.Client, p *ProviderConfig, model string) error {
	payload := map[string]interface{}{}
	if model != "" {
		payload["model"] = model
	}

	var result map[string]interface{}
	return strataRequest(c, p, http.MethodPost, "v1/load", payload, &result)
}

// StrataUnloadModel requests Strata to unload the specified model from GPU memory.
func StrataUnloadModel(c *http.Client, p *ProviderConfig, model string) error {
	payload := map[string]interface{}{}
	if model != "" {
		payload["model"] = model
	}

	var result map[string]interface{}
	return strataRequest(c, p, http.MethodPost, "v1/unload", payload, &result)
}
