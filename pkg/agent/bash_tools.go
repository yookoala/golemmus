package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/tool"
)

func registerBashTools(registry *tool.Registry, manager *BashJobManager) {
	if registry == nil || manager == nil {
		return
	}
	registry.Register(&managedBashTool{base: tool.NewBashCmd(), manager: manager})
	if _, exists := registry.Get("bash_inspect"); !exists {
		registry.Register(&inspectBashTool{manager: manager})
	}
	if _, exists := registry.Get("bash_terminate"); !exists {
		registry.Register(&terminateBashTool{manager: manager})
	}
}

type managedBashTool struct {
	base    *tool.BashCmd
	manager *BashJobManager
}

// HandlesExecutor tells tool.Registry to invoke Use directly so BashJobManager
// can drive executor.BashRunner for streaming, backgrounding, and termination.
func (t *managedBashTool) HandlesExecutor() bool { return true }

func (t *managedBashTool) Info() llms.Tool {
	return t.base.Info()
}

func (t *managedBashTool) Describe(ctx context.Context, input string) string {
	return t.base.Describe(ctx, input)
}

func (t *managedBashTool) Use(ctx context.Context, input string) (any, error) {
	var params struct {
		Command     string `json:"command"`
		Description string `json:"description"`
		Background  bool   `json:"background"`
	}
	trimmed := strings.TrimSpace(input)
	if trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &params); err != nil {
			return "", tool.ErrorResponse{Message: fmt.Sprintf("error parsing tool arguments: %s", err)}
		}
	}
	if params.Command == "" {
		return "", tool.ErrorResponse{Message: "missing or invalid 'command' argument"}
	}
	if t.manager == nil {
		return t.base.Use(ctx, input)
	}
	return t.manager.Start(ctx, ToolCallIDFrom(ctx), params.Command, params.Description, params.Background, input)
}

type inspectBashTool struct {
	manager *BashJobManager
}

func (t *inspectBashTool) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "bash_inspect",
			Description: "Inspect the status and output of a running or completed background bash job.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job_id": map[string]any{
						"type":        "string",
						"description": "The bash job ID returned when the background command was started",
					},
					"stream": map[string]any{
						"type":        "string",
						"enum":        []string{"mixed", "stdout", "stderr"},
						"description": "Which output stream to return (default mixed)",
					},
					"tail_lines": map[string]any{
						"type":        "integer",
						"description": "Maximum number of trailing lines to return (default 100)",
					},
				},
				"required": []string{"job_id"},
			},
		},
	}
}

func (t *inspectBashTool) Describe(_ context.Context, input string) string {
	var params struct {
		JobID string `json:"job_id"`
	}
	if json.Unmarshal([]byte(input), &params) != nil || strings.TrimSpace(params.JobID) == "" {
		return "Inspect bash job"
	}
	return fmt.Sprintf("Inspect bash job %s", strings.TrimSpace(params.JobID))
}

func (t *inspectBashTool) Use(_ context.Context, input string) (any, error) {
	var params struct {
		JobID     string `json:"job_id"`
		Stream    string `json:"stream"`
		TailLines int    `json:"tail_lines"`
	}
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return "", tool.ErrorResponse{Message: fmt.Sprintf("decode bash_inspect arguments: %v", err)}
	}
	jobID := strings.TrimSpace(params.JobID)
	if jobID == "" {
		return "", tool.ErrorResponse{Message: "missing required 'job_id' argument"}
	}
	if t.manager == nil {
		return "", tool.ErrorResponse{Message: "bash job manager is not configured"}
	}
	snap, ok := t.manager.Inspect(jobID)
	if !ok {
		return "", tool.ErrorResponse{Message: fmt.Sprintf("bash job %q not found", jobID)}
	}
	stream := strings.ToLower(strings.TrimSpace(params.Stream))
	if stream == "" {
		stream = "mixed"
	}
	if stream != "mixed" && stream != "stdout" && stream != "stderr" {
		return "", tool.ErrorResponse{Message: fmt.Sprintf("invalid stream %q (must be mixed, stdout, or stderr)", stream)}
	}
	tailLines := params.TailLines
	if tailLines <= 0 {
		tailLines = 100
	}
	return map[string]any{
		"status":      "success",
		"job_id":      snap.JobID,
		"state":       snap.State,
		"background":  snap.Background,
		"exit_code":   snap.ExitCode,
		"error":       snap.Error,
		"description": snap.Description,
		"truncated":   snap.Truncated,
		"stream":      stream,
		"output":      filterAndTailChunks(snap.Chunks, stream, tailLines),
	}, nil
}

type terminateBashTool struct {
	manager *BashJobManager
}

func (t *terminateBashTool) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "bash_terminate",
			Description: "Terminate a running background bash job.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job_id": map[string]any{
						"type":        "string",
						"description": "The bash job ID to terminate",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Optional short reason for terminating the job",
					},
				},
				"required": []string{"job_id"},
			},
		},
	}
}

func (t *terminateBashTool) Describe(_ context.Context, input string) string {
	var params struct {
		JobID string `json:"job_id"`
	}
	if json.Unmarshal([]byte(input), &params) != nil || strings.TrimSpace(params.JobID) == "" {
		return "Terminate bash job"
	}
	return fmt.Sprintf("Terminate bash job %s", strings.TrimSpace(params.JobID))
}

func (t *terminateBashTool) Use(ctx context.Context, input string) (any, error) {
	var params struct {
		JobID  string `json:"job_id"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(input), &params); err != nil {
		return "", tool.ErrorResponse{Message: fmt.Sprintf("decode bash_terminate arguments: %v", err)}
	}
	jobID := strings.TrimSpace(params.JobID)
	if jobID == "" {
		return "", tool.ErrorResponse{Message: "missing required 'job_id' argument"}
	}
	if t.manager == nil {
		return "", tool.ErrorResponse{Message: "bash job manager is not configured"}
	}
	if err := t.manager.Terminate(ctx, jobID); err != nil {
		return "", tool.ErrorResponse{Message: err.Error()}
	}
	msg := fmt.Sprintf("Terminated bash job %s", jobID)
	if reason := strings.TrimSpace(params.Reason); reason != "" {
		msg += ": " + reason
	}
	return map[string]any{
		"status":  "success",
		"job_id":  jobID,
		"state":   "terminated",
		"message": msg,
	}, nil
}
