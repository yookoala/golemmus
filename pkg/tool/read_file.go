package tool

import (
	"context"
	"fmt"
	"os"
	"strings"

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
			Name:        "read",
			Description: "Reads a file, optionally limited to an inclusive one-based line range. Omitted bounds mean first line or EOF.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename": map[string]any{
						"type":        "string",
						"description": "The path to the file to read",
					},
					"start_line": map[string]any{"type": "integer", "description": "First line to read (one-based); omit for line 1"},
					"end_line":   map[string]any{"type": "integer", "description": "Last line to read (inclusive); omit for EOF"},
				},
				"required": []string{"filename"},
			},
		},
	}
}

// Describe describes the intended read call.
func (t *ReadFile) Describe(ctx context.Context, input string) string {
	_ = ctx
	args := describeArgs(input)
	filename, ok := describeString(args, "filename")
	if !ok {
		return "Read file without filename"
	}
	start, hasStart := args["start_line"]
	end, hasEnd := args["end_line"]
	if hasStart && hasEnd {
		return fmt.Sprintf("Read file %q from line %v through line %v", filename, start, end)
	}
	if hasStart {
		return fmt.Sprintf("Read file %q starting at line %v", filename, start)
	}
	if hasEnd {
		return fmt.Sprintf("Read file %q through line %v", filename, end)
	}
	return fmt.Sprintf("Read file %q", filename)
}

// Use executes the read tool.
func (t *ReadFile) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return "", ErrorResponse{Message: "missing or invalid 'filename' argument"}
	}
	if err := CheckPathPermission(ctx, "read", filename); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}
	rawFilename := filename
	filename = resolveToolPath(ctx, filename)
	startLine, endLine := 1, 0
	for _, bound := range []struct {
		name  string
		value *int
	}{{"start_line", &startLine}, {"end_line", &endLine}} {
		if value, exists := args[bound.name]; exists {
			number, valid := value.(float64)
			if !valid || number < 1 || number != float64(int(number)) {
				return "", ErrorResponse{Message: fmt.Sprintf("'%s' must be a positive integer", bound.name)}
			}
			*bound.value = int(number)
		}
	}
	if endLine > 0 && endLine < startLine {
		return "", ErrorResponse{Message: "'end_line' must not precede 'start_line'"}
	}

	data, err := os.ReadFile(filename)
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error reading file: %s", err)}
	}
	text := string(data)
	totalLines := countTextLines(text)
	sizeBytes := int64(len(data))

	if _, hasStart := args["start_line"]; !hasStart && endLine == 0 {
		effectiveStart, effectiveEnd := 1, totalLines
		if totalLines == 0 {
			effectiveStart, effectiveEnd = 0, 0
		}
		return RichResult{
			Output: text,
			Display: &DisplayData{
				Kind: DisplayKindFile,
				File: &FileDisplay{
					Path:       rawFilename,
					StartLine:  effectiveStart,
					EndLine:    effectiveEnd,
					TotalLines: totalLines,
					SizeBytes:  sizeBytes,
				},
			},
		}, nil
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if startLine > len(lines) {
		return "", ErrorResponse{Message: "starting line is beyond end of file"}
	}
	if endLine == 0 || endLine > len(lines) {
		endLine = len(lines)
	}
	return RichResult{
		Output: strings.Join(lines[startLine-1:endLine], ""),
		Display: &DisplayData{
			Kind: DisplayKindFile,
			File: &FileDisplay{
				Path:       rawFilename,
				StartLine:  startLine,
				EndLine:    endLine,
				TotalLines: len(lines),
				SizeBytes:  sizeBytes,
			},
		},
	}, nil
}
