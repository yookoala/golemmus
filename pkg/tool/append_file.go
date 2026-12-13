package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tmc/langchaingo/llms"
)

// AppendFile appends text to a file, creating it if needed.
type AppendFile struct{}

// AppendFileTool is an alias for AppendFile.
type AppendFileTool = AppendFile

// NewAppendFile creates a new AppendFile tool instance.
func NewAppendFile() *AppendFile {
	return &AppendFile{}
}

// Info returns the function calling schema for AppendFile.
func (t *AppendFile) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "append_file",
			Description: "Appends text to a file, creating it if needed.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{"type": "string", "description": "The path to the file to append"},
					"text":     map[string]any{"type": "string", "description": "The text to append"},
				},
				"required": []string{"filename", "text"},
			},
		},
	}
}

// Describe describes the intended append_file call.
func (t *AppendFile) Describe(ctx context.Context, input string) string {
	_ = ctx
	args := describeArgs(input)
	filename, ok := describeString(args, "filename")
	if !ok {
		return "Append file without filename"
	}
	text, ok := args["text"].(string)
	if !ok {
		return fmt.Sprintf("Append to file %q without text", filename)
	}
	return fmt.Sprintf("Append %d bytes to file %q", len(text), filename)
}

// Use executes the append_file tool.
func (t *AppendFile) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return "", ErrorResponse{Message: "missing or invalid 'filename' argument"}
	}
	text, ok := args["text"].(string)
	if !ok {
		return "", ErrorResponse{Message: "missing 'text' argument"}
	}
	if err := CheckPathPermission(ctx, "append_file", filename); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}
	rawFilename := filename
	filename = resolveToolPath(ctx, filename)

	newStartLine := 1
	var beforeContext []string
	if existingInfo, statErr := os.Lstat(filename); statErr == nil && existingInfo.Mode().IsRegular() {
		if existingData, readErr := os.ReadFile(filename); readErr == nil && !isBinaryBytes(existingData) {
			existingStr := string(existingData)
			existingLines := splitLogicalLines(existingStr)
			newStartLine = len(existingLines) + 1
			if len(existingLines) > 0 {
				start := len(existingLines) - defaultDiffContext
				if start < 0 {
					start = 0
				}
				beforeContext = append([]string(nil), existingLines[start:]...)
			}
		}
	}

	if err = os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error creating directory: %s", err)}
	}
	file, openErr := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if openErr != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error opening file: %s", openErr)}
	}
	defer file.Close()
	if _, err = file.WriteString(text); err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error appending file: %s", err)}
	}
	display := newDiffDisplayData(DiffDisplay{
		Path:          rawFilename,
		Operation:     "append",
		NewStartLine:  newStartLine,
		BeforeContext: beforeContext,
		NewText:       text,
		LinesAdded:    countTextLines(text),
	}, nil)
	return RichResult{
		Output:  SuccessResponse{Message: "file appended"},
		Display: display,
	}, nil
}
