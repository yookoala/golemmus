package tool

import (
	"context"
	"fmt"
	"os"

	"github.com/tmc/langchaingo/llms"
)

// DeleteFile deletes a file or directory.
type DeleteFile struct{}

// DeleteFileTool is an alias for DeleteFile.
type DeleteFileTool = DeleteFile

// NewDeleteFile creates a new DeleteFile tool instance.
func NewDeleteFile() *DeleteFile {
	return &DeleteFile{}
}

// Info returns the function calling schema for DeleteFile.
func (t *DeleteFile) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "delete_file",
			Description: "Deletes a file or directory.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "The path to the file or directory to delete",
					},
				},
				"required": []string{"path"},
			},
		},
	}
}

// Describe describes the intended delete_file call.
func (t *DeleteFile) Describe(ctx context.Context, input string) string {
	_ = ctx
	target, ok := describeString(describeArgs(input), "path")
	if !ok {
		return "Delete file without path"
	}
	return fmt.Sprintf("Delete file %q", target)
}

// Use executes the delete_file tool.
func (t *DeleteFile) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	target, ok := args["path"].(string)
	if !ok || target == "" {
		return "", ErrorResponse{Message: "missing or invalid 'path' argument"}
	}
	if err := CheckPathPermission(ctx, "delete_file", target); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}

	err = os.RemoveAll(resolveToolPath(ctx, target))
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error deleting file/directory: %s", err)}
	}
	return "Successfully deleted: " + target, nil
}
