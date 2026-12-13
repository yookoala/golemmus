package tool

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

type EditFile struct{}

func NewEditFile() *EditFile { return &EditFile{} }

func (t *EditFile) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{
		Name:        "edit_file",
		Description: "Replaces one exact literal text occurrence in an existing file. The old_text must occur exactly once; use an empty new_text to delete it.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"filename": map[string]any{"type": "string", "description": "Path to the existing file"},
				"old_text": map[string]any{"type": "string", "description": "Exact text to find; must be non-empty and occur exactly once"},
				"new_text": map[string]any{"type": "string", "description": "Replacement text; may be empty"},
			},
			"required": []string{"filename", "old_text", "new_text"},
		},
	}}
}

func (t *EditFile) Describe(ctx context.Context, input string) string {
	args := describeArgs(input)
	filename, ok := describeString(args, "filename")
	if !ok {
		return "Edit file without filename"
	}
	oldText, ok := args["old_text"].(string)
	if !ok {
		return fmt.Sprintf("Edit file %q without old text", filename)
	}
	newText, ok := args["new_text"].(string)
	if !ok {
		return fmt.Sprintf("Edit file %q without new text", filename)
	}
	return fmt.Sprintf("Replace %d bytes with %d bytes in file %q", len(oldText), len(newText), filename)
}

func (t *EditFile) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}
	filename, ok := describeString(args, "filename")
	if !ok {
		return "", ErrorResponse{Message: "missing or invalid 'filename' argument"}
	}
	oldText, ok := args["old_text"].(string)
	if !ok || oldText == "" {
		return "", ErrorResponse{Message: "missing or invalid 'old_text' argument"}
	}
	newText, ok := args["new_text"].(string)
	if !ok {
		return "", ErrorResponse{Message: "missing or invalid 'new_text' argument"}
	}
	if err := CheckPathPermission(ctx, "edit_file", filename); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}
	rawFilename := filename
	filename = resolveToolPath(ctx, filename)
	original, err := editFile(ctx, filename, oldText, newText)
	if err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error editing file: %s", err)}
	}
	startLine, before, after, fullOld, fullNew := extractEditDiff(original, oldText, newText, defaultDiffContext)
	added, removed := diffLineCounts(fullOld, fullNew)
	display := newDiffDisplayData(DiffDisplay{
		Path:          rawFilename,
		Operation:     "edit",
		OldStartLine:  startLine,
		NewStartLine:  startLine,
		BeforeContext: before,
		AfterContext:  after,
		OldText:       fullOld,
		NewText:       fullNew,
		LinesAdded:    added,
		LinesRemoved:  removed,
	}, nil)
	return RichResult{
		Output:  SuccessResponse{Message: "file edited"},
		Display: display,
	}, nil
}

func editFile(ctx context.Context, filename, oldText, newText string) (string, error) {
	filename, err := filepath.Abs(filename)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(filename)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("target must be a regular file, not a directory or symlink")
	}
	original, err := os.ReadFile(filename)
	if err != nil {
		return "", err
	}
	if count := countLiteralMatches(string(original), oldText); count != 1 {
		return "", fmt.Errorf("old_text must occur exactly once; found %d matches", count)
	}
	updated := []byte(strings.Replace(string(original), oldText, newText, 1))
	if err := ctx.Err(); err != nil {
		return "", err
	}
	staged, err := os.CreateTemp(filepath.Dir(filename), ".golemmus-edit-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(staged.Name())
	if _, err = staged.Write(updated); err != nil {
		staged.Close()
		return "", err
	}
	if err = staged.Chmod(info.Mode().Perm()); err != nil {
		staged.Close()
		return "", err
	}
	if err = staged.Close(); err != nil {
		return "", err
	}
	currentInfo, err := os.Lstat(filename)
	if err != nil {
		return "", err
	}
	current, err := os.ReadFile(filename)
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, currentInfo) || !bytes.Equal(current, original) {
		return "", fmt.Errorf("target changed while editing file")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Rename(staged.Name(), filename); err != nil {
		return "", err
	}
	return string(original), nil
}

func countLiteralMatches(text, search string) int {
	count := 0
	for offset := 0; offset < len(text); {
		index := strings.Index(text[offset:], search)
		if index < 0 {
			break
		}
		count++
		offset += index + 1
	}
	return count
}
