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
			Name:        "subagent_spawn",
			Description: "Starts a subagent. By default, wait for the final result; set background=true to return immediately and receive a notification on completion.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"prompt":        map[string]any{"type": "string", "description": "Task instructions for the subagent"},
					"description":   map[string]any{"type": "string", "description": "Short 3-8 word summary of the task for display"},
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

const maxSubagentDescriptionRunes = 80

func (spawnSubagentTool) Describe(_ context.Context, input string) string {
	var params SpawnSubagentParams
	if json.Unmarshal([]byte(input), &params) != nil || strings.TrimSpace(params.Prompt) == "" {
		return "Spawn a subagent without a valid task prompt"
	}
	name := strings.TrimSpace(params.Agent)
	if name == "" {
		name = "default profile"
	}
	prefix := fmt.Sprintf("Spawn subagent (%s)", name)
	if params.Background {
		prefix = fmt.Sprintf("Spawn background subagent (%s)", name)
	}
	summary := summarizeSubagentDescription(params.Description)
	if summary == "" {
		return prefix
	}
	return fmt.Sprintf("%s: %s", prefix, summary)
}

func summarizeSubagentDescription(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= maxSubagentDescriptionRunes {
		return collapsed
	}
	return strings.TrimSpace(string(runes[:maxSubagentDescriptionRunes-1])) + "…"
}

func (t *spawnSubagentTool) Use(ctx context.Context, input string) (any, error) {
	var params SpawnSubagentParams
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return nil, fmt.Errorf("decode subagent_spawn arguments: %w", err)
	}
	if t == nil || t.manager == nil {
		return nil, fmt.Errorf("subagent manager is not configured")
	}
	return t.manager.Spawn(ctx, params)
}

type sendSubagentTool struct {
	manager *SubagentManager
}

func (sendSubagentTool) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "subagent_send",
			Description: "Send a follow-up prompt to an existing idle subagent, continuing its conversation history. By default waits for the final result; set background=true to return immediately and receive a notification on completion.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"subagent_id": map[string]any{"type": "string", "description": "The ID of the existing subagent to continue"},
					"prompt":      map[string]any{"type": "string", "description": "Follow-up instructions for the subagent"},
					"description": map[string]any{"type": "string", "description": "Short 3-8 word summary of the follow-up task for display"},
					"background":  map[string]any{"type": "boolean", "description": "Run in background and return immediately (default false waits for completion)"},
				},
				"required": []string{"subagent_id", "prompt"},
			},
		},
	}
}

func (sendSubagentTool) Describe(_ context.Context, input string) string {
	var params SendSubagentParams
	if json.Unmarshal([]byte(input), &params) != nil || strings.TrimSpace(params.SubagentID) == "" || strings.TrimSpace(params.Prompt) == "" {
		return "Send follow-up to a subagent without valid arguments"
	}
	prefix := fmt.Sprintf("Send follow-up to subagent %s", strings.TrimSpace(params.SubagentID))
	if params.Background {
		prefix = fmt.Sprintf("Send background follow-up to subagent %s", strings.TrimSpace(params.SubagentID))
	}
	summary := summarizeSubagentDescription(params.Description)
	if summary == "" {
		return prefix
	}
	return fmt.Sprintf("%s: %s", prefix, summary)
}

func (t *sendSubagentTool) Use(ctx context.Context, input string) (any, error) {
	var params SendSubagentParams
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return nil, fmt.Errorf("decode subagent_send arguments: %w", err)
	}
	if t == nil || t.manager == nil {
		return nil, fmt.Errorf("subagent manager is not configured")
	}
	return t.manager.Send(ctx, params)
}

type inspectSubagentTool struct {
	manager *SubagentManager
}

func (inspectSubagentTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{
		Name: "subagent_inspect", Description: "Inspect the live status, activity, and recent conversation of a subagent.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"subagent_id":  map[string]any{"type": "string", "description": "The ID of the subagent to inspect"},
				"recent_turns": map[string]any{"type": "integer", "description": "Number of recent non-system messages to include (default 4)"},
			},
			"required": []string{"subagent_id"},
		},
	}}
}

func (inspectSubagentTool) Describe(_ context.Context, input string) string {
	var params struct {
		SubagentID string `json:"subagent_id"`
	}
	if json.Unmarshal([]byte(input), &params) != nil || strings.TrimSpace(params.SubagentID) == "" {
		return "Inspect a subagent without a valid subagent ID"
	}
	return fmt.Sprintf("Inspect subagent %s", params.SubagentID)
}

func (t *inspectSubagentTool) Use(_ context.Context, input string) (any, error) {
	var params struct {
		SubagentID  string `json:"subagent_id"`
		RecentTurns int    `json:"recent_turns"`
	}
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return nil, fmt.Errorf("decode subagent_inspect arguments: %w", err)
	}
	if strings.TrimSpace(params.SubagentID) == "" {
		return nil, fmt.Errorf("subagent_id is required")
	}
	if t == nil || t.manager == nil {
		return nil, fmt.Errorf("subagent manager is not configured")
	}
	return t.manager.Inspect(params.SubagentID, params.RecentTurns)
}

type terminateSubagentTool struct {
	manager *SubagentManager
}

func (terminateSubagentTool) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{
		Name: "subagent_terminate", Description: "Cancel a subagent and all of its active descendants.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"subagent_id": map[string]any{"type": "string", "description": "The ID of the subagent to terminate"},
				"reason":      map[string]any{"type": "string", "description": "Optional explanation for cancellation"},
			},
			"required": []string{"subagent_id"},
		},
	}}
}

func (terminateSubagentTool) Describe(_ context.Context, input string) string {
	var params struct {
		SubagentID string `json:"subagent_id"`
	}
	if json.Unmarshal([]byte(input), &params) != nil || strings.TrimSpace(params.SubagentID) == "" {
		return "Terminate a subagent without a valid subagent ID"
	}
	return fmt.Sprintf("Terminate subagent %s", params.SubagentID)
}

func (t *terminateSubagentTool) Use(_ context.Context, input string) (any, error) {
	var params struct {
		SubagentID string `json:"subagent_id"`
		Reason     string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return nil, fmt.Errorf("decode subagent_terminate arguments: %w", err)
	}
	if strings.TrimSpace(params.SubagentID) == "" {
		return nil, fmt.Errorf("subagent_id is required")
	}
	if t == nil || t.manager == nil {
		return nil, fmt.Errorf("subagent manager is not configured")
	}
	return t.manager.Terminate(params.SubagentID, params.Reason)
}
