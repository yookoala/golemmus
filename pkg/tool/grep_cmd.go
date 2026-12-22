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

// GrepCmd executes a grep command.
type GrepCmd struct{}

// GrepCmdTool is an alias for GrepCmd.
type GrepCmdTool = GrepCmd

// NewGrepCmd creates a new GrepCmd tool instance.
func NewGrepCmd() *GrepCmd {
	return &GrepCmd{}
}

// Info returns the function calling schema for GrepCmd.
func (t *GrepCmd) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "grep",
			Description: "Executes a grep command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"args": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Arguments for the grep command",
					},
				},
				"required": []string{"args"},
			},
		},
	}
}

// Describe describes the intended grep call.
func (t *GrepCmd) Describe(ctx context.Context, input string) string {
	_ = ctx
	args, ok := describeStrings(describeArgs(input), "args")
	if !ok {
		return "Run grep command without arguments"
	}
	return fmt.Sprintf("Run grep command %q", "grep "+strings.Join(args, " "))
}

// Use executes the grep tool.
func (t *GrepCmd) Use(ctx context.Context, input string) (any, error) {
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
	for _, path := range grepPathOperands(strArgs) {
		if err := CheckPathPermission(ctx, "grep", path); err != nil {
			return "", ErrorResponse{Message: err.Error()}
		}
	}
	cmd := exec.CommandContext(ctx, "grep", strArgs...)
	cmd.Dir = effectiveWorkDir(ctx)
	if extra := EnvFrom(ctx); len(extra) > 0 {
		cmd.Env = MergeEnv(os.Environ(), extra)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil && (cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1) {
		return "", ErrorResponse{Message: fmt.Sprintf("error: %v", err), Stdout: stdout.String(), Stderr: stderr.String()}
	}
	return SuccessResponse{Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

func grepPathOperands(args []string) []string {
	var paths []string
	hasPattern := false
	options := true
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if options && arg == "--" {
			options = false
			continue
		}
		if options && (arg == "-e" || arg == "--regexp" || arg == "-f" || arg == "--file") {
			if i+1 < len(args) {
				i++
				if arg == "-f" || arg == "--file" {
					paths = append(paths, args[i])
				}
				if arg == "-e" || arg == "--regexp" {
					hasPattern = true
				}
			}
			continue
		}
		if options && strings.HasPrefix(arg, "-") && arg != "-" {
			continue
		}
		if !hasPattern {
			hasPattern = true
			continue
		}
		paths = append(paths, arg)
	}
	if len(paths) == 0 {
		return []string{"."}
	}
	return paths
}
