package tool

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

type EditFile struct{}

func NewEditFile() *EditFile { return &EditFile{} }

func (t *EditFile) Info() llms.Tool {
	return llms.Tool{Type: "function", Function: &llms.FunctionDefinition{
		Name:        "edit_file",
		Description: "Patches one existing file. Accepts unified diff or *** Begin Patch with *** Update File: filename and @@ context/removal/addition hunks. Paths must match filename; add/delete/rename are not supported. All hunks must match before any change is saved.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"filename": map[string]any{"type": "string", "description": "Path to the existing file to update"},
				"patch":    map[string]any{"type": "string", "description": "Inline Begin Patch update or unified diff"},
			},
			"required": []string{"filename", "patch"},
		},
	}}
}

func (t *EditFile) Describe(ctx context.Context, input string) string {
	filename, ok := describeString(describeArgs(input), "filename")
	if !ok {
		return "Edit file without filename"
	}
	return fmt.Sprintf("Edit file %q", filename)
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
	patch, ok := describeString(args, "patch")
	if !ok {
		return "", ErrorResponse{Message: "missing or invalid 'patch' argument"}
	}
	if err := editFile(ctx, filename, patch); err != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error editing file: %s", err)}
	}
	return SuccessResponse{Message: "file edited"}, nil
}

func editFile(ctx context.Context, filename, patch string) error {
	filename, err := filepath.Abs(filename)
	if err != nil {
		return err
	}
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("target must be a regular file, not a directory or symlink")
	}
	original, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	var updated []byte
	if strings.HasPrefix(patch, "*** Begin Patch") {
		updated, err = applyBeginPatch(filename, original, patch)
	} else {
		updated, err = applyUnifiedPatch(ctx, filename, original, patch)
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	staged, err := os.CreateTemp(filepath.Dir(filename), ".golemmus-edit-*")
	if err != nil {
		return err
	}
	defer os.Remove(staged.Name())
	if _, err = staged.Write(updated); err != nil {
		staged.Close()
		return err
	}
	if err = staged.Chmod(info.Mode().Perm()); err != nil {
		staged.Close()
		return err
	}
	if err = staged.Close(); err != nil {
		return err
	}
	currentInfo, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	current, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	if !os.SameFile(info, currentInfo) || !bytes.Equal(current, original) {
		return fmt.Errorf("target changed while applying patch")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(staged.Name(), filename)
}

func patchPathMatches(filename, name string) bool {
	if name == "" || name == "/dev/null" {
		return false
	}
	resolved, err := filepath.Abs(name)
	return err == nil && resolved == filename
}

func applyUnifiedPatch(ctx context.Context, filename string, original []byte, patch string) ([]byte, error) {
	if err := validateUnifiedPatch(filename, patch); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "golemmus-patch-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	staged := filepath.Join(dir, "target")
	if err := os.WriteFile(staged, original, 0600); err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, "patch", "--batch", "--forward", "--fuzz=0", "--reject-file=-", staged)
	command.Dir = dir
	command.Stdin = strings.NewReader(patch)
	output, err := command.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("unified patch failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return os.ReadFile(staged)
}

var unifiedHunkHeader = regexp.MustCompile(`^@@ -[0-9]+(?:,([0-9]+))? \+[0-9]+(?:,([0-9]+))? @@`)

func validateUnifiedPatch(filename, patch string) error {
	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	index := 0
	for index < len(lines) && (strings.HasPrefix(lines[index], "diff --git ") || strings.HasPrefix(lines[index], "index ")) {
		index++
	}
	for _, header := range []struct{ prefix, strip string }{{"--- ", "a/"}, {"+++ ", "b/"}} {
		if index >= len(lines) || !strings.HasPrefix(lines[index], header.prefix) {
			return fmt.Errorf("expected exactly one unified diff file update")
		}
		name := strings.TrimPrefix(strings.SplitN(lines[index][4:], "\t", 2)[0], header.strip)
		if !patchPathMatches(filename, name) {
			return fmt.Errorf("patch path %q does not match filename", name)
		}
		index++
	}
	hunks := 0
	for index < len(lines) {
		header := unifiedHunkHeader.FindStringSubmatch(lines[index])
		if header == nil {
			return fmt.Errorf("expected unified hunk; multiple files and metadata operations are not supported")
		}
		counts := []int{1, 1}
		for countIndex, value := range header[1:] {
			if value != "" {
				number, err := strconv.Atoi(value)
				if err != nil {
					return fmt.Errorf("invalid unified hunk count")
				}
				counts[countIndex] = number
			}
		}
		index++
		for counts[0] > 0 || counts[1] > 0 {
			if index >= len(lines) || lines[index] == "" {
				return fmt.Errorf("incomplete unified hunk")
			}
			switch lines[index][0] {
			case ' ':
				counts[0]--
				counts[1]--
			case '-':
				counts[0]--
			case '+':
				counts[1]--
			case '\\':
				if lines[index] != `\ No newline at end of file` {
					return fmt.Errorf("invalid unified hunk marker")
				}
			default:
				return fmt.Errorf("invalid unified hunk line")
			}
			if counts[0] < 0 || counts[1] < 0 {
				return fmt.Errorf("unified hunk counts do not match")
			}
			index++
		}
		if index < len(lines) && lines[index] == `\ No newline at end of file` {
			index++
		}
		hunks++
	}
	if hunks == 0 {
		return fmt.Errorf("patch contains no hunks")
	}
	return nil
}

func applyBeginPatch(filename string, original []byte, patch string) ([]byte, error) {
	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	if len(lines) < 5 || lines[0] != "*** Begin Patch" || lines[len(lines)-1] != "*** End Patch" {
		return nil, fmt.Errorf("invalid Begin Patch envelope")
	}
	text := strings.Split(strings.TrimSuffix(string(original), "\n"), "\n")
	if len(original) == 0 {
		text = nil
	}
	trailingNewline := bytes.HasSuffix(original, []byte("\n"))
	cursor, changes := 0, 0
	for index := 1; index < len(lines)-1; {
		line := lines[index]
		if strings.HasPrefix(line, "*** Update File: ") {
			if !patchPathMatches(filename, strings.TrimPrefix(line, "*** Update File: ")) {
				return nil, fmt.Errorf("patch path does not match filename")
			}
			index++
			if index >= len(lines)-1 || !strings.HasPrefix(lines[index], "@@") {
				return nil, fmt.Errorf("file update requires a hunk")
			}
		} else if index == 1 {
			return nil, fmt.Errorf("only Update File operations are supported")
		}
		if lines[index] != "@@" && !strings.HasPrefix(lines[index], "@@ ") {
			return nil, fmt.Errorf("expected @@ hunk, got %q", lines[index])
		}
		anchor := strings.TrimPrefix(lines[index], "@@")
		if strings.HasPrefix(anchor, " ") {
			anchor = anchor[1:]
			found := false
			for position := cursor; position < len(text); position++ {
				if text[position] == anchor {
					cursor = position + 1
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("hunk anchor not found")
			}
		}
		index++
		var before, after []string
		atEOF, changed := false, false
		for index < len(lines)-1 && !strings.HasPrefix(lines[index], "@@") && !strings.HasPrefix(lines[index], "*** Update File: ") {
			line = lines[index]
			index++
			if line == "*** End of File" {
				atEOF = true
				break
			}
			if line == "" {
				return nil, fmt.Errorf("hunk lines require a context, removal, or addition prefix")
			}
			switch line[0] {
			case ' ':
				before = append(before, line[1:])
				after = append(after, line[1:])
			case '-':
				before = append(before, line[1:])
				changed = true
			case '+':
				after = append(after, line[1:])
				changed = true
			default:
				return nil, fmt.Errorf("unsupported hunk line %q", line)
			}
		}
		if !changed {
			return nil, fmt.Errorf("hunk contains no changes")
		}
		position := -1
		for candidate := cursor; candidate+len(before) <= len(text); candidate++ {
			if atEOF && candidate+len(before) != len(text) {
				continue
			}
			if equalPatchLines(text[candidate:candidate+len(before)], before) {
				if position != -1 {
					return nil, fmt.Errorf("ambiguous hunk; provide more context")
				}
				position = candidate
			}
		}
		if position == -1 {
			return nil, fmt.Errorf("hunk context does not match file")
		}
		replaced := append([]string{}, text[:position]...)
		replaced = append(replaced, after...)
		replaced = append(replaced, text[position+len(before):]...)
		text = replaced
		cursor = position + len(after)
		changes++
	}
	if changes == 0 {
		return nil, fmt.Errorf("patch contains no changes")
	}
	result := strings.Join(text, "\n")
	if trailingNewline && len(text) > 0 {
		result += "\n"
	}
	return []byte(result), nil
}

func equalPatchLines(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
