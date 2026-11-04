package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

type spawnSubagentTool struct {
	manager *SubagentManager
}

func (spawnSubagentTool) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "spawn_subagent",
			Description: "Starts a subagent. By default, wait for the final result; set background=true to return immediately and receive a notification on completion.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt":        map[string]any{"type": "string", "description": "Task instructions for the subagent"},
					"agent":         map[string]any{"type": "string", "description": "Optional stock agent profile name"},
					"system_prompt": map[string]any{"type": "string", "description": "Optional custom system prompt"},
					"model":         map[string]any{"type": "string", "description": "Optional provider/model override"},
					"background":    map[string]any{"type": "boolean", "description": "Run in background and return immediately (default false waits for completion)"},
					"permissions": map[string]any{
						"type": "array",
						"items": map[string]any{"type": "object", "properties": map[string]any{
							"action": map[string]any{"type": "string"}, "resource": map[string]any{"type": "string"}, "effect": map[string]any{"type": "string", "enum": []string{"allow", "deny"}},
						}, "required": []string{"action", "resource", "effect"}},
					},
				},
				"required": []string{"prompt"},
			},
		},
	}
}

func (spawnSubagentTool) Describe(_ context.Context, input string) string {
	var params SpawnSubagentParams
	if json.Unmarshal([]byte(input), &params) != nil || strings.TrimSpace(params.Prompt) == "" {
		return "Spawn a subagent without a valid task prompt"
	}
	name := params.Agent
	if name == "" {
		name = "default profile"
	}
	return fmt.Sprintf("Spawn a subagent for %q using %s", params.Prompt, name)
}

func (t *spawnSubagentTool) Use(ctx context.Context, input string) (any, error) {
	var params SpawnSubagentParams
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return nil, fmt.Errorf("decode spawn_subagent arguments: %w", err)
	}
	if t == nil || t.manager == nil {
		return nil, fmt.Errorf("subagent manager is not configured")
	}
	return t.manager.Spawn(ctx, params)
}
