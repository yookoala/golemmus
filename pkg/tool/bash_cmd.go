package tool

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

const maxBashDescriptionRunes = 80

// BashCmd executes a bash shell command.
type BashCmd struct{}

// BashCmdTool is an alias for BashCmd.
type BashCmdTool = BashCmd

// NewBashCmd creates a new BashCmd tool instance.
func NewBashCmd() *BashCmd {
	return &BashCmd{}
}

// Info returns the function calling schema for BashCmd.
func (t *BashCmd) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "bash",
			Description: "Executes a bash shell command. Set background=true to run asynchronously, return immediately, and be notified automatically when it completes.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The bash command block to execute",
					},
					"description": map[string]any{
						"type":        "string",
						"description": "Short 3-8 word summary of what this command does for display",
					},
					"background": map[string]any{
						"type":        "boolean",
						"description": "Run in background and return immediately; you will be notified automatically when it completes (default false waits for completion)",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

// SummarizeBashDescription collapses whitespace and truncates a bash description to 80 runes.
func SummarizeBashDescription(raw string) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if collapsed == "" {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= maxBashDescriptionRunes {
		return collapsed
	}
	return strings.TrimSpace(string(runes[:maxBashDescriptionRunes-1])) + "…"
}

// Describe describes the intended bash call.
func (t *BashCmd) Describe(ctx context.Context, input string) string {
	_ = ctx
	args := describeArgs(input)
	_, ok := describeString(args, "command")
	if !ok {
		return "Run bash command without command"
	}
	prefix := "Run bash command"
	if background, _ := args["background"].(bool); background {
		prefix = "Run background bash command"
	}
	rawDesc, _ := args["description"].(string)
	summary := SummarizeBashDescription(rawDesc)
	if summary == "" {
		return prefix
	}
	return fmt.Sprintf("%s: %s", prefix, summary)
}

// Use executes the bash tool.
func (t *BashCmd) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	command, ok := args["command"].(string)
	if !ok || command == "" {
		return "", ErrorResponse{Message: "missing or invalid 'command' argument"}
	}
	if err := CheckCommandPermission(ctx, "bash", command); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.Dir = effectiveWorkDir(ctx)
	if extra := EnvFrom(ctx); len(extra) > 0 {
		cmd.Env = MergeEnv(os.Environ(), extra)
	}
	configureBashProcessGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error executing bash command: %v", err), Stdout: stdout.String(), Stderr: stderr.String()}
	}
	return SuccessResponse{Stdout: stdout.String(), Stderr: stderr.String()}, nil
}
