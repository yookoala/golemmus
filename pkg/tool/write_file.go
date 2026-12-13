package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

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
			Description: "Writes content to a file. Always emit 'filename' field before 'content' when invoking this tool",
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

func (t *WriteFile) summerizeInputString(input string) string {
	args, err := parseArgs(input)
	if err != nil {
		return fmt.Sprintf("(Error parsing input as JSON: %s)", err)
	}
	if content, ok := args["content"]; ok {
		if contentStr, ok := content.(string); ok && contentStr != "" {
			args["content"] = fmt.Sprintf("...(%d bytes string)...", len(contentStr))
		}
	}

	// Convert back to JSON string
	res, err := json.Marshal(args)
	if err != nil {
		return fmt.Sprintf("(Error marshaling input as JSON: %s)", err)
	}
	return string(res)
}

// Describe describes the intended write_file call.
func (t *WriteFile) Describe(ctx context.Context, input string) string {
	_ = ctx
	args := describeArgs(input)

	// Get all keys in args
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}

	filename, ok := describeString(args, "filename")
	if !ok {
		return fmt.Sprintf("Write file without filename. Raw request input: %s", t.summerizeInputString(input))
	}
	content, ok := args["content"].(string)
	if !ok {
		return fmt.Sprintf("Write file %q without content. Available variables: %v", filename, keys)
	}
	return fmt.Sprintf("Write %d bytes into file %q", len(content), filename)
}

// Use executes the write_file tool.
func (t *WriteFile) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return "", ErrorResponse{Message: "Error: missing or invalid 'filename' argument"}
	}

	content, ok := args["content"].(string)
	if !ok {
		return "", ErrorResponse{Message: "missing 'content' argument"}
	}
	if err := CheckPathPermission(ctx, "write_file", filename); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}
	rawFilename := filename
	filename = resolveToolPath(ctx, filename)

	var info os.FileInfo
	dir := filepath.Dir(filename)
	if _, err = os.Stat(dir); os.IsNotExist(err) {
		if err = os.MkdirAll(dir, 0755); err != nil {
			return "", ErrorResponse{Message: fmt.Sprintf("error creating directory: %s", err)}
		}
	} else if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error checking directory: %s", err)}
	} else if info, err = os.Stat(dir); err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error checking directory: %s", err)}
	} else if !info.IsDir() {
		return "", ErrorResponse{Message: fmt.Sprintf("error: %s is not a directory", dir)}
	}

	var (
		existed    bool
		priorBytes []byte
	)
	if existingInfo, statErr := os.Lstat(filename); statErr == nil && existingInfo.Mode().IsRegular() {
		existed = true
		if existingData, readErr := os.ReadFile(filename); readErr == nil {
			priorBytes = existingData
		}
	}

	err = os.WriteFile(filename, []byte(content), 0644)
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error writing file: %s", err)}
	}

	var diff DiffDisplay
	if existed {
		diff = DiffDisplay{
			Path:         rawFilename,
			Operation:    "overwrite",
			OldStartLine: 1,
			NewStartLine: 1,
		}
		if !isBinaryBytes(priorBytes) {
			oldStr := string(priorBytes)
			added, removed := diffLineCounts(oldStr, content)
			diff.OldText = oldStr
			diff.NewText = content
			diff.LinesAdded = added
			diff.LinesRemoved = removed
		} else {
			diff.NewText = content
			diff.LinesAdded = countTextLines(content)
		}
	} else {
		diff = DiffDisplay{
			Path:         rawFilename,
			Operation:    "create",
			NewStartLine: 1,
			NewText:      content,
			LinesAdded:   countTextLines(content),
		}
	}
	return RichResult{
		Output:  SuccessResponse{Message: "file created"},
		Display: newDiffDisplayData(diff, nil),
	}, nil
}
