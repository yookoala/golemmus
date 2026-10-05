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

// Use executes the read_file tool.
func (t *ReadFile) Use(ctx context.Context, input string) (string, error) {
	_ = ctx
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return "", fmt.Errorf("Error: missing or invalid 'filename' argument")
	}

	data, err := os.ReadFile(filename)
	if err != nil {
		return "", fmt.Errorf("Error reading file: %s", err.Error())
	}
	return string(data), nil
}
