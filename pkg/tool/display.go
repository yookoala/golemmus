package tool

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

const (
	DisplayKindDiff = "diff"
	DisplayKindFile = "file"

	maxDisplayPayloadBytes = 64 * 1024
	defaultDiffContext     = 3
)

// DisplayData carries UI-agnostic structured metadata alongside a tool's LLM
// output. It is strictly for UI/transcript display and is never serialized into
// the tool response string sent to the LLM.
type DisplayData struct {
	Kind      string       `json:"kind"`
	Diff      *DiffDisplay `json:"diff,omitempty"`
	File      *FileDisplay `json:"file,omitempty"`
	Truncated bool         `json:"truncated,omitempty"`
}

// DiffDisplay describes a file mutation for diff rendering.
type DiffDisplay struct {
	Path          string   `json:"path"`
	Operation     string   `json:"operation"` // "edit", "create", "overwrite", "append", "delete"
	OldStartLine  int      `json:"old_start_line,omitempty"`
	NewStartLine  int      `json:"new_start_line,omitempty"`
	BeforeContext []string `json:"before_context,omitempty"`
	AfterContext  []string `json:"after_context,omitempty"`
	OldText       string   `json:"old_text,omitempty"`
	NewText       string   `json:"new_text,omitempty"`
	LinesAdded    int      `json:"lines_added,omitempty"`
	LinesRemoved  int      `json:"lines_removed,omitempty"`
}

// FileDisplay describes file or directory metadata for file-oriented tools.
type FileDisplay struct {
	Path       string `json:"path"`
	StartLine  int    `json:"start_line,omitempty"`
	EndLine    int    `json:"end_line,omitempty"`
	TotalLines int    `json:"total_lines,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	IsDir      bool   `json:"is_dir,omitempty"`
	EntryCount int    `json:"entry_count,omitempty"`
}

// RichResult lets a Tool.Use implementation return both the exact LLM-facing
// Output and optional structured DisplayData for the UI/transcript.
type RichResult struct {
	Output  any
	Display *DisplayData
}

// UnwrapRichResult extracts the underlying LLM-facing output and optional
// DisplayData if v is a RichResult or *RichResult; otherwise it returns (v, nil).
func UnwrapRichResult(v any) (any, *DisplayData) {
	switch rich := v.(type) {
	case RichResult:
		return rich.Output, rich.Display
	case *RichResult:
		if rich != nil {
			return rich.Output, rich.Display
		}
		return nil, nil
	default:
		return v, nil
	}
}

// CloneDisplayData returns a deep copy of DisplayData (or nil if d is nil).
func CloneDisplayData(d *DisplayData) *DisplayData {
	if d == nil {
		return nil
	}
	cp := *d
	if d.Diff != nil {
		diffCopy := *d.Diff
		if len(d.Diff.BeforeContext) > 0 {
			diffCopy.BeforeContext = append([]string(nil), d.Diff.BeforeContext...)
		}
		if len(d.Diff.AfterContext) > 0 {
			diffCopy.AfterContext = append([]string(nil), d.Diff.AfterContext...)
		}
		cp.Diff = &diffCopy
	}
	if d.File != nil {
		fileCopy := *d.File
		cp.File = &fileCopy
	}
	return &cp
}

func newDiffDisplayData(diff DiffDisplay, file *FileDisplay) *DisplayData {
	truncated := capDiffDisplay(&diff, maxDisplayPayloadBytes)
	return &DisplayData{
		Kind:      DisplayKindDiff,
		Diff:      &diff,
		File:      file,
		Truncated: truncated,
	}
}

func capDiffDisplay(diff *DiffDisplay, maxBytes int) bool {
	if diff == nil || maxBytes <= 0 {
		return false
	}
	if len(diff.OldText)+len(diff.NewText) <= maxBytes {
		return false
	}
	truncated := false
	oldBudget := maxBytes / 2
	newBudget := maxBytes - oldBudget
	if len(diff.OldText) <= oldBudget {
		newBudget = maxBytes - len(diff.OldText)
	} else if len(diff.NewText) <= newBudget {
		oldBudget = maxBytes - len(diff.NewText)
	}
	if len(diff.OldText) > oldBudget {
		diff.OldText, _ = capDisplayText(diff.OldText, oldBudget)
		truncated = true
	}
	if len(diff.NewText) > newBudget {
		diff.NewText, _ = capDisplayText(diff.NewText, newBudget)
		truncated = true
	}
	return truncated
}

func capDisplayText(text string, limit int) (string, bool) {
	if limit <= 0 {
		if text == "" {
			return "", false
		}
		return "", true
	}
	if len(text) <= limit {
		return text, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	// Prefer breaking on a newline if one is reasonably close to the limit.
	if nl := strings.LastIndexByte(text[:cut], '\n'); nl > cut/2 {
		cut = nl + 1
	}
	return text[:cut], true
}

func countTextLines(text string) int {
	if text == "" {
		return 0
	}
	n := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		n++
	}
	return n
}

func splitLogicalLines(text string) []string {
	if text == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(text, "\n")
	return strings.Split(trimmed, "\n")
}

func isBinaryBytes(data []byte) bool {
	check := data
	if len(check) > 8192 {
		check = check[:8192]
	}
	return bytes.IndexByte(check, 0) >= 0
}

// diffLineCounts computes the number of added and removed lines between oldText and newText.
func diffLineCounts(oldText, newText string) (added, removed int) {
	oldLines := splitLogicalLines(oldText)
	newLines := splitLogicalLines(newText)
	if len(oldLines) == 0 {
		return len(newLines), 0
	}
	if len(newLines) == 0 {
		return 0, len(oldLines)
	}

	// Trim common prefix and suffix first so large identical sections are O(N).
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldRem := oldLines[prefix:]
	newRem := newLines[prefix:]
	suffix := 0
	for suffix < len(oldRem) && suffix < len(newRem) && oldRem[len(oldRem)-1-suffix] == newRem[len(newRem)-1-suffix] {
		suffix++
	}
	oldRem = oldRem[:len(oldRem)-suffix]
	newRem = newRem[:len(newRem)-suffix]

	if len(oldRem) == 0 {
		return len(newRem), 0
	}
	if len(newRem) == 0 {
		return 0, len(oldRem)
	}
	if len(oldRem)*len(newRem) > 200*200 {
		return len(newRem), len(oldRem)
	}

	// Standard space-optimized LCS length.
	prev := make([]int, len(newRem)+1)
	curr := make([]int, len(newRem)+1)
	for i := 1; i <= len(oldRem); i++ {
		for j := 1; j <= len(newRem); j++ {
			if oldRem[i-1] == newRem[j-1] {
				curr[j] = prev[j-1] + 1
			} else if prev[j] >= curr[j-1] {
				curr[j] = prev[j]
			} else {
				curr[j] = curr[j-1]
			}
		}
		prev, curr = curr, prev
		clear(curr)
	}
	lcs := prev[len(newRem)]
	return len(newRem) - lcs, len(oldRem) - lcs
}

// extractEditDiff expands a literal replacement in original to full-line boundaries
// and extracts 1-based start line + surrounding context lines.
func extractEditDiff(original, oldText, newText string, maxContext int) (startLine int, before, after []string, fullOld, fullNew string) {
	matchStart := strings.Index(original, oldText)
	if matchStart < 0 {
		return 1, nil, nil, oldText, newText
	}
	matchEnd := matchStart + len(oldText)

	// Expand to full line boundaries so diffs are always line-aligned.
	lineStart := 0
	if nl := strings.LastIndexByte(original[:matchStart], '\n'); nl >= 0 {
		lineStart = nl + 1
	}
	lineEnd := matchEnd
	if matchEnd == matchStart || original[matchEnd-1] != '\n' {
		if nl := strings.IndexByte(original[matchEnd:], '\n'); nl >= 0 {
			lineEnd = matchEnd + nl + 1
		} else {
			lineEnd = len(original)
		}
	}

	startLine = strings.Count(original[:lineStart], "\n") + 1
	fullOld = original[lineStart:lineEnd]
	fullNew = original[lineStart:matchStart] + newText + original[matchEnd:lineEnd]

	if lineStart > 0 && maxContext > 0 {
		beforeLines := splitLogicalLines(original[:lineStart])
		if len(beforeLines) > maxContext {
			beforeLines = beforeLines[len(beforeLines)-maxContext:]
		}
		before = append([]string(nil), beforeLines...)
	}
	if lineEnd < len(original) && maxContext > 0 {
		afterLines := splitLogicalLines(original[lineEnd:])
		if len(afterLines) > maxContext {
			afterLines = afterLines[:maxContext]
		}
		after = append([]string(nil), afterLines...)
	}
	return startLine, before, after, fullOld, fullNew
}
