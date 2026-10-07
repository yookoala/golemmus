package tool

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/tmc/langchaingo/llms"
)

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
			Name:        "bash_cmd",
			Description: "Executes a bash shell command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The bash command block to execute",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

// Describe describes the intended bash_cmd call.
func (t *BashCmd) Describe(ctx context.Context, input string) string {
	_ = ctx
	command, ok := describeString(describeArgs(input), "command")
	if !ok {
		return "Run bash command without command"
	}
	return fmt.Sprintf("Run bash command %q", command)
}

// Use executes the bash_cmd tool.
func (t *BashCmd) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	command, ok := args["command"].(string)
	if !ok || command == "" {
		return "", ErrorResponse{Message: "missing or invalid 'command' argument"}
	}
	cmd := exec.CommandContext(ctx, "bash", "-c", command)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error executing bash command: %v\nerror output: %s", err, out)}
	}
	return string(out), nil
}
