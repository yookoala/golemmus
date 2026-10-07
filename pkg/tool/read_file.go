package tool

import (
	"context"
	"fmt"
	"os"

	"github.com/tmc/langchaingo/llms"
)

// ReadFile reads the contents of a file.
type ReadFile struct{}

// ReadFileTool is an alias for ReadFile.
type ReadFileTool = ReadFile

// NewReadFile creates a new ReadFile tool instance.
func NewReadFile() *ReadFile {
	return &ReadFile{}
}

// Info returns the function calling schema for ReadFile.
func (t *ReadFile) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "read_file",
			Description: "Reads the contents of a file.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{
						"type":        "string",
						"description": "The path to the file to read",
					},
				},
				"required": []string{"filename"},
			},
		},
	}
}

// Describe describes the intended read_file call.
func (t *ReadFile) Describe(ctx context.Context, input string) string {
	_ = ctx
	filename, ok := describeString(describeArgs(input), "filename")
	if !ok {
		return "Read file without filename"
	}
	return fmt.Sprintf("Read file %q", filename)
}

// Use executes the read_file tool.
func (t *ReadFile) Use(ctx context.Context, input string) (any, error) {
	_ = ctx
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return "", ErrorResponse{Message: "missing or invalid 'filename' argument"}
	}

	data, err := os.ReadFile(filename)
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error reading file: %s", err)}
	}
	return string(data), nil
}
