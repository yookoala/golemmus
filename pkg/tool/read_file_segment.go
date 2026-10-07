package tool

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

// ReadFileSegment reads a one-based line segment of a file.
type ReadFileSegment struct{}

// ReadFileSegmentTool is an alias for ReadFileSegment.
type ReadFileSegmentTool = ReadFileSegment

// NewReadFileSegment creates a new ReadFileSegment tool instance.
func NewReadFileSegment() *ReadFileSegment {
	return &ReadFileSegment{}
}

// Info returns the function calling schema for ReadFileSegment.
func (t *ReadFileSegment) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "read_file_segment",
			Description: "Reads a one-based line segment of a file.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"filename":        map[string]any{"type": "string", "description": "The path to the file to read"},
					"starting_line":   map[string]any{"type": "integer", "description": "The one-based first line to read"},
					"number_of_lines": map[string]any{"type": "integer", "description": "The number of lines to read; omit to read through EOF"},
				},
				"required": []string{"filename", "starting_line"},
			},
		},
	}
}

// Describe describes the intended read_file_segment call.
func (t *ReadFileSegment) Describe(ctx context.Context, input string) string {
	_ = ctx
	args := describeArgs(input)
	filename, ok := describeString(args, "filename")
	if !ok {
		return "Read file segment without filename"
	}
	startingLine, ok := args["starting_line"].(float64)
	if !ok || startingLine < 1 || startingLine != float64(int(startingLine)) {
		return fmt.Sprintf("Read file %q without starting line", filename)
	}
	if numberOfLines, exists := args["number_of_lines"].(float64); exists && numberOfLines >= 1 && numberOfLines == float64(int(numberOfLines)) {
		return fmt.Sprintf("Read %d lines from file %q starting at line %d", int(numberOfLines), filename, int(startingLine))
	}
	return fmt.Sprintf("Read file %q starting at line %d", filename, int(startingLine))
}

// Use executes the read_file_segment tool.
func (t *ReadFileSegment) Use(ctx context.Context, input string) (any, error) {
	_ = ctx
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	filename, ok := args["filename"].(string)
	if !ok || filename == "" {
		return "", ErrorResponse{Message: "missing or invalid 'filename' argument"}
	}
	startingLine, ok := args["starting_line"].(float64)
	if !ok || startingLine < 1 || startingLine != float64(int(startingLine)) {
		return "", ErrorResponse{Message: "'starting_line' must be a positive integer"}
	}
	numberOfLines := 0
	if value, exists := args["number_of_lines"]; exists {
		lines, ok := value.(float64)
		if !ok || lines < 1 || lines != float64(int(lines)) {
			return "", ErrorResponse{Message: "'number_of_lines' must be a positive integer"}
		}
		numberOfLines = int(lines)
	}

	file, openErr := os.Open(filename)
	if openErr != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error reading file: %s", openErr)}
	}
	defer file.Close()

	var lines []string
	scanner := bufio.NewScanner(file)
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		if lineNumber < int(startingLine) {
			continue
		}
		if numberOfLines > 0 && len(lines) == numberOfLines {
			break
		}
		lines = append(lines, scanner.Text())
	}
	if err = scanner.Err(); err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error reading file: %s", err)}
	}
	if len(lines) == 0 {
		return "", ErrorResponse{Message: "starting line is beyond end of file"}
	}
	return strings.Join(lines, "\n"), nil
}
