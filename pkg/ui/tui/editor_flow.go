package tui

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

type externalEditorResultMsg struct {
	Content string
	Err     error
}

// resolveEditorCommand resolves the external editor executable and arguments
// from $VISUAL, then $EDITOR, falling back to "vi".
func resolveEditorCommand(visual, editor string) (string, []string) {
	raw := strings.TrimSpace(visual)
	if raw == "" {
		raw = strings.TrimSpace(editor)
	}
	parts := splitEditorCommand(raw)
	if len(parts) == 0 {
		return "vi", nil
	}
	return parts[0], parts[1:]
}

// splitEditorCommand splits an editor command string into argv tokens,
// respecting single and double quotes as well as backslash escapes.
func splitEditorCommand(raw string) []string {
	var args []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	hasToken := false

	for _, r := range raw {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			hasToken = true
			continue
		}
		if r == '\\' && !inSingle {
			escaped = true
			continue
		}
		if r == '\'' && !inDouble {
			inSingle = !inSingle
			hasToken = true
			continue
		}
		if r == '"' && !inSingle {
			inDouble = !inDouble
			hasToken = true
			continue
		}
		if unicode.IsSpace(r) && !inSingle && !inDouble {
			if hasToken {
				args = append(args, cur.String())
				cur.Reset()
				hasToken = false
			}
			continue
		}
		cur.WriteRune(r)
		hasToken = true
	}
	if escaped {
		cur.WriteRune('\\')
		hasToken = true
	}
	if hasToken {
		args = append(args, cur.String())
	}
	return args
}

// normalizeExternalEditorContent normalizes CRLF line endings to LF and strips
// a single trailing editor-appended newline so saving a single-line or
// multiline draft in vi/nano/etc. does not add a spurious blank line at the end.
func normalizeExternalEditorContent(raw string) string {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	return strings.TrimSuffix(normalized, "\n")
}

func (m *BasicStateModel) openExternalEditor() (BasicStateModel, tea.Cmd) {
	tmp, err := os.CreateTemp("", "golemmus-draft-*.md")
	if err != nil {
		m.StatusText = "Editor failed"
		m.APIStatusText = fmt.Sprintf("create temp draft: %v", err)
		return *m, nil
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		m.StatusText = "Editor failed"
		m.APIStatusText = fmt.Sprintf("chmod temp draft: %v", err)
		return *m, nil
	}
	if _, err := tmp.WriteString(m.InputBox.Value()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		m.StatusText = "Editor failed"
		m.APIStatusText = fmt.Sprintf("write temp draft: %v", err)
		return *m, nil
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		m.StatusText = "Editor failed"
		m.APIStatusText = fmt.Sprintf("close temp draft: %v", err)
		return *m, nil
	}

	name, args := resolveEditorCommand(os.Getenv("VISUAL"), os.Getenv("EDITOR"))
	cmdArgs := append(append([]string(nil), args...), tmpPath)
	execCmd := exec.Command(name, cmdArgs...)

	return *m, tea.ExecProcess(execCmd, func(execErr error) tea.Msg {
		defer func() { _ = os.Remove(tmpPath) }()
		if execErr != nil {
			return externalEditorResultMsg{Err: execErr}
		}
		data, readErr := os.ReadFile(tmpPath)
		if readErr != nil {
			return externalEditorResultMsg{Err: readErr}
		}
		return externalEditorResultMsg{
			Content: normalizeExternalEditorContent(string(data)),
		}
	})
}

func (m *BasicStateModel) handleExternalEditorResult(msg externalEditorResultMsg) (BasicStateModel, tea.Cmd) {
	if msg.Err != nil {
		m.StatusText = "Editor failed"
		m.APIStatusText = msg.Err.Error()
		return *m, m.InputBox.Focus()
	}
	if msg.Content != m.InputBox.Value() {
		m.resetPromptHistoryNavigation()
		m.paletteSaveActive = false
		m.paletteSavedDraft = ""
		m.InputBox.ReplaceValueWithUndo(msg.Content)
		m.PromptDraft = m.InputBox.Value()
		m.saveCurrentSessionDraft()
		m.resize(m.ViewWidth, m.ViewHeight)
	}
	return *m, m.InputBox.Focus()
}
