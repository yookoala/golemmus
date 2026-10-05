package tool

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/tmc/langchaingo/llms"
)

// GitCmd executes a git command.
type GitCmd struct{}

// GitCmdTool is an alias for GitCmd.
type GitCmdTool = GitCmd

// NewGitCmd creates a new GitCmd tool instance.
func NewGitCmd() *GitCmd {
	return &GitCmd{}
}

// Info returns the function calling schema for GitCmd.
func (t *GitCmd) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "git_cmd",
			Description: "Executes a git command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Arguments for the git command",
					},
				},
				"required": []string{"args"},
			},
		},
	}
}

// Use executes the git_cmd tool.
func (t *GitCmd) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	argsInterface, ok := args["args"].([]interface{})
	if !ok {
		return "", ErrorResponse{Message: "Error: missing or invalid 'args'"}
	}
	var strArgs []string
	for _, arg := range argsInterface {
		if str, ok := arg.(string); ok {
			strArgs = append(strArgs, str)
		}
	}
	cmd := exec.CommandContext(ctx, "git", strArgs...)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error: %v\noutput: %s", err, out)}
	}
	return string(out), nil
}
