package tool

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

// FindCmd executes a find command.
type FindCmd struct{}

// FindCmdTool is an alias for FindCmd.
type FindCmdTool = FindCmd

// NewFindCmd creates a new FindCmd tool instance.
func NewFindCmd() *FindCmd {
	return &FindCmd{}
}

// Info returns the function calling schema for FindCmd.
func (t *FindCmd) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "find",
			Description: "Executes a find command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Arguments for the find command",
					},
				},
				"required": []string{"args"},
			},
		},
	}
}

// Describe describes the intended find call.
func (t *FindCmd) Describe(ctx context.Context, input string) string {
	_ = ctx
	args, ok := describeStrings(describeArgs(input), "args")
	if !ok {
		return "Run find command without arguments"
	}
	return fmt.Sprintf("Run find command %q", "find "+strings.Join(args, " "))
}

// Use executes the find tool.
func (t *FindCmd) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	argsInterface, ok := args["args"].([]interface{})
	if !ok {
		return "", ErrorResponse{Message: "missing or invalid 'args'"}
	}
	var strArgs []string
	for _, arg := range argsInterface {
		if str, ok := arg.(string); ok {
			strArgs = append(strArgs, str)
		}
	}

	cmd := exec.CommandContext(ctx, "find", strArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error: %v", err), Stdout: stdout.String(), Stderr: stderr.String()}
	}
	return SuccessResponse{Stdout: stdout.String(), Stderr: stderr.String()}, nil
}
