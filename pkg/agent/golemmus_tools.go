package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/tool"
)

type golemmusModelsTool struct{ agent *Agent }
type golemmusAgentsTool struct{ agent *Agent }
type golemmusAgentsMDTool struct{ agent *Agent }

func registerGolemmusTools(registry *tool.Registry, a *Agent) {
	if registry == nil || a == nil {
		return
	}
	registry.Register(&golemmusModelsTool{agent: a}, &golemmusAgentsTool{agent: a}, &golemmusAgentsMDTool{agent: a})
}

func (t *golemmusModelsTool) Info() llms.Tool {
	return golemmusToolInfo("golemmus_models", "Lists locally configured models and identifies the active model.", map[string]any{})
}

func (t *golemmusModelsTool) Describe(context.Context, string) string {
	return "List locally configured models"
}

func (t *golemmusModelsTool) Use(ctx context.Context, input string) (any, error) {
	if err := decodeGolemmusArgs(input, nil); err != nil {
		return "", err
	}
	if err := tool.CheckCommandPermission(ctx, "golemmus_models", "*"); err != nil {
		return "", tool.ErrorResponse{Message: err.Error()}
	}
	models := t.agent.modelRegistry.ListAllModels()
	if len(models) != 0 {
		items := make([]map[string]any, 0, len(models))
		for _, model := range models {
			providerName := model.ProviderName
			if providerName == "" {
				providerName = model.ProviderKey
			}
			item := map[string]any{
				"model":    model.ProviderKey + "/" + model.ID,
				"name":     modelDisplayName(model),
				"provider": providerName,
				"active":   model.IsActive,
			}
			if len(model.Tags) > 0 {
				item["tags"] = model.Tags
			}
			items = append(items, item)
		}
		return marshalGolemmus(items), nil
	}
	active := t.agent.ActiveModelState()
	if active.ProviderKey != "" && active.ModelID != "" {
		providerName := active.ProviderName
		if providerName == "" {
			providerName = active.ProviderKey
		}
		item := map[string]any{
			"model":    active.ProviderKey + "/" + active.ModelID,
			"name":     active.ModelID,
			"provider": providerName,
			"active":   true,
		}
		if resolver := t.agent.modelRegistry.ModelResolver(); resolver != nil {
			providerKey, provCfg, modelID := t.agent.modelRegistry.ActiveRouteIdentity()
			res := resolver.Resolve(providerKey, provCfg, modelID)
			if res.DisplayName != "" {
				item["name"] = res.DisplayName
			}
			if len(res.Tags) > 0 {
				item["tags"] = res.Tags
			}
		}
		return marshalGolemmus([]map[string]any{item}), nil
	}
	return "[]", nil
}

func (t *golemmusAgentsTool) Info() llms.Tool {
	return golemmusToolInfo("golemmus_agents", "Lists local agent profiles or shows one profile's full prompt and permissions.", map[string]any{
		"name": map[string]any{"type": "string", "description": "Optional local agent profile name to inspect."},
	})
}

func (t *golemmusAgentsTool) Describe(_ context.Context, input string) string {
	var args struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal([]byte(input), &args)
	if args.Name != "" {
		return "Inspect local agent profile " + args.Name
	}
	return "List local agent profiles"
}

func (t *golemmusAgentsTool) Use(ctx context.Context, input string) (any, error) {
	var args struct {
		Name string `json:"name"`
	}
	if err := decodeGolemmusArgs(input, &args); err != nil {
		return "", err
	}
	if err := tool.CheckCommandPermission(ctx, "golemmus_agents", "*"); err != nil {
		return "", tool.ErrorResponse{Message: err.Error()}
	}
	if args.Name != "" {
		return t.inspect(args.Name)
	}
	return t.list(), nil
}

func (t *golemmusAgentsTool) list() string {
	model := t.agent.defaultProfileModel()
	activeName := t.agent.spec.AgentState().Name
	entries := []map[string]any{{"name": "default", "description": "", "model": model, "active": activeName == "default"}}
	for _, entry := range DiscoverAgentProfiles(t.agent.spec.AgentDirs()...) {
		item := map[string]any{"name": entry.Name, "description": "", "model": "", "active": activeName == entry.Name}
		if entry.Profile != nil {
			item["description"] = entry.Profile.Description
			item["model"] = entry.Profile.Model
		}
		entries = append(entries, item)
	}
	return marshalGolemmus(entries)
}

func (t *golemmusAgentsTool) inspect(name string) (string, error) {
	if name == "default" {
		return marshalGolemmus(map[string]any{
			"name": "default", "description": "", "model": t.agent.defaultProfileModel(),
			"permissions": []tool.PermissionRule{}, "prompt": t.agent.spec.baseSysPrompt,
		}), nil
	}
	for _, entry := range DiscoverAgentProfiles(t.agent.spec.AgentDirs()...) {
		if entry.Name != name {
			continue
		}
		if entry.Err != nil {
			return "", fmt.Errorf("load agent profile %q: %w", name, entry.Err)
		}
		profile := entry.Profile
		return marshalGolemmus(map[string]any{
			"name": profile.Name, "description": profile.Description, "model": profile.Model,
			"permissions": profile.Permissions, "prompt": profile.Prompt,
		}), nil
	}
	return "", fmt.Errorf("agent profile %q not found", name)
}

func (a *Agent) defaultProfileModel() string {
	if cfg := a.modelRegistry.AppConfig(); cfg != nil {
		if providerCfg, ok := cfg.Providers[cfg.DefaultProvider]; ok && providerCfg.Model != "" {
			return cfg.DefaultProvider + "/" + providerCfg.Model
		}
	}
	state := a.ActiveModelState()
	return strings.Trim(strings.TrimSpace(state.ProviderKey+"/"+state.ModelID), "/")
}

func (t *golemmusAgentsMDTool) Info() llms.Tool {
	return golemmusToolInfo("golemmus_agents_md", "Reads the local startup directory's AGENTS.md harness instructions.", map[string]any{})
}

func (t *golemmusAgentsMDTool) Describe(context.Context, string) string {
	return "Read the local AGENTS.md file"
}

func (t *golemmusAgentsMDTool) Use(ctx context.Context, input string) (any, error) {
	if err := decodeGolemmusArgs(input, nil); err != nil {
		return "", err
	}
	if err := tool.CheckCommandPermission(ctx, "golemmus_agents_md", "*"); err != nil {
		return "", tool.ErrorResponse{Message: err.Error()}
	}
	content, err := os.ReadFile(filepath.Join(t.agent.spec.LocalWorkDir(), "AGENTS.md"))
	if os.IsNotExist(err) {
		return "No local AGENTS.md found.", nil
	}
	if err != nil {
		return "", fmt.Errorf("read local AGENTS.md: %w", err)
	}
	return string(content), nil
}

func golemmusToolInfo(name, description string, properties map[string]any) llms.Tool {
	required := []string{}
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name: name, Description: description,
			Parameters: map[string]any{"type": "object", "properties": properties, "required": required},
		},
	}
}

func decodeGolemmusArgs(input string, target any) error {
	if strings.TrimSpace(input) == "" {
		input = "{}"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &fields); err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	if fields == nil {
		return fmt.Errorf("tool arguments must be a JSON object")
	}
	if target == nil {
		if len(fields) != 0 {
			return fmt.Errorf("tool takes no arguments")
		}
		return nil
	}
	for key := range fields {
		if key != "name" {
			return fmt.Errorf("unknown tool argument %q", key)
		}
	}
	return json.Unmarshal([]byte(input), target)
}

func marshalGolemmus(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
