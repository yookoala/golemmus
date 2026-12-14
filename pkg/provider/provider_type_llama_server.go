package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type llamaServerModelEntry struct {
	Id     string `json:"id"`
	Status struct {
		Value string   `json:"value"`
		Args  []string `json:"args"`
	} `json:"status"`
}

type llamaServerModelsResponse struct {
	Data []llamaServerModelEntry `json:"data"`
}

type llamaServerPropsResponse struct {
	Role                      string `json:"role"`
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

func buildLlamaServerPropsInfo(model string, props llamaServerPropsResponse) *ProviderModelInfo {
	attrs := map[string]interface{}{
		"model_path":  props.ModelPath,
		"total_slots": props.TotalSlots,
	}
	if props.Role != "" {
		attrs["role"] = props.Role
	}
	return &ProviderModelInfo{
		Id:          model,
		ContextSize: props.DefaultGenerationSettings.ContextSize,
		Attributes:  attrs,
	}
}

func parseLlamaServerCtxSizeArg(args []string) int {
	result := 0
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--ctx-size" || arg == "-c":
			if i+1 < len(args) {
				i++
				if n, err := strconv.Atoi(strings.TrimSpace(args[i])); err == nil && n >= 0 {
					result = n
				}
			}
		case strings.HasPrefix(arg, "--ctx-size="):
			val := strings.TrimPrefix(arg, "--ctx-size=")
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
				result = n
			}
		case strings.HasPrefix(arg, "-c="):
			val := strings.TrimPrefix(arg, "-c=")
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
				result = n
			}
		}
	}
	return result
}

// LlamaServerGetModelInfo returns metadata for the model served by llama-server
// in both classic single-model mode and multi-model router mode.
func LlamaServerGetModelInfo(c *http.Client, p *ProviderConfig, model string) (*ProviderModelInfo, error) {
	// 1. Primary live worker query: GET /props?model=<escaped>&autoload=false
	// (or bare GET /props when model == "").
	propsPath := "props"
	if model != "" {
		q := url.Values{}
		q.Set("model", model)
		q.Set("autoload", "false")
		propsPath = "props?" + q.Encode()
	}
	var props llamaServerPropsResponse
	step1Err := llamaServerRequest(c, p, propsPath, &props)
	if step1Err == nil && props.Role != "router" && props.DefaultGenerationSettings.ContextSize > 0 {
		return buildLlamaServerPropsInfo(model, props), nil
	}

	// 2. Router-mode preset fallback: GET /v1/models -> status.args.
	if model != "" {
		var modelsResp llamaServerModelsResponse
		if llamaServerRequest(c, p, "v1/models", &modelsResp) == nil {
			for _, entry := range modelsResp.Data {
				if entry.Id != model {
					continue
				}
				if entry.Status.Value != "" || len(entry.Status.Args) > 0 {
					attrs := make(map[string]interface{})
					if entry.Status.Value != "" {
						attrs["status"] = entry.Status.Value
					}
					if len(entry.Status.Args) > 0 {
						attrs["args"] = append([]string(nil), entry.Status.Args...)
					}
					return &ProviderModelInfo{
						Id:          model,
						ContextSize: parseLlamaServerCtxSizeArg(entry.Status.Args),
						Attributes:  attrs,
					}, nil
				}
				break
			}
		}
	}

	// 3. Single-model fallback: bare GET /props when Step 1 errored and router
	// mode was not confirmed.
	if model != "" && step1Err != nil {
		var bareProps llamaServerPropsResponse
		if llamaServerRequest(c, p, "props", &bareProps) == nil && bareProps.Role != "router" {
			return buildLlamaServerPropsInfo(model, bareProps), nil
		}
	}
	if step1Err == nil && props.Role != "router" {
		return buildLlamaServerPropsInfo(model, props), nil
	}
	if step1Err != nil {
		return nil, step1Err
	}
	return &ProviderModelInfo{Id: model}, nil
}

// LlamaServerLoadModel reports that model lifecycle is managed by the server process.
func LlamaServerLoadModel(_ *http.Client, _ *ProviderConfig, _ string) error {
	return fmt.Errorf("llama-server does not support loading models at runtime; restart it with the desired model")
}

// LlamaServerUnloadModel reports that model lifecycle is managed by the server process.
func LlamaServerUnloadModel(_ *http.Client, _ *ProviderConfig, _ string) error {
	return fmt.Errorf("llama-server does not support unloading models at runtime; stop the server process instead")
}
