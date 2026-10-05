package tool

import (
	"context"
	"fmt"
	"os"
	"path"

	"github.com/tmc/langchaingo/llms"
)

// WriteFile writes content to a file.
type WriteFile struct{}

// WriteFileTool is an alias for WriteFile.
type WriteFileTool = WriteFile

// NewWriteFile creates a new WriteFile tool instance.
func NewWriteFile() *WriteFile {
	return &WriteFile{}
}

// Info returns the function calling schema for WriteFile.
func (t *WriteFile) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "write_file",
			Description: "Writes content to a file.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{
						"type": "string",
					},
					"content": map[string]any{
						"type": "string",
					},
				},
				"required": []string{"filename", "content"},
			},
		},
	}
}

// Use executes the write_file tool.
func (t *WriteFile) Use(ctx context.Context, input string) (string, error) {
	_ = ctx
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return "", fmt.Errorf("Error: missing or invalid 'filename' argument")
	}

	content, ok := args["content"].(string)
	if !ok {
		return "", fmt.Errorf("Error: missing 'content' argument")
	}

	var info os.FileInfo
	dir := path.Dir(filename)
	if _, err = os.Stat(dir); os.IsNotExist(err) {
		os.MkdirAll(dir, 0755)
	} else if err != nil {
		return "", fmt.Errorf("Error checking directory: %s", err.Error())
	} else if info, err = os.Stat(dir); err != nil {
		return "", fmt.Errorf("Error checking directory: %s", err.Error())
	} else if !info.IsDir() {
		return "", fmt.Errorf("Error: %s is not a directory", dir)
	}

	err = os.WriteFile(filename, []byte(content), 0644)
	if err != nil {
		return "", fmt.Errorf("Error writing file: %s", err.Error())
	}
	return "", nil
}
