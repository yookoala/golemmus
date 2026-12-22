package component

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const maxReadDisplayLines = 120

func isSubagentSpawnTool(name string) bool {
	return name == "subagent_spawn" || name == "spawn_subagent"
}

func isSubagentSendTool(name string) bool {
	return name == "subagent_send"
}

// toolDisplayCacheFingerprint returns a lightweight string fingerprint of a
// ToolDisplay so transcript render caches invalidate when Display arrives or changes.
func toolDisplayCacheFingerprint(d *transcript.ToolDisplay) string {
	if d == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(d.Kind)
	if d.Truncated {
		b.WriteString("|T")
	}
	if d.Diff != nil {
		fmt.Fprintf(&b, "|D:%s:%s:%d:%d:+%d-%d:%d:%d:%d:%d",
			d.Diff.Path, d.Diff.Operation,
			d.Diff.OldStartLine, d.Diff.NewStartLine,
			d.Diff.LinesAdded, d.Diff.LinesRemoved,
			len(d.Diff.OldText), len(d.Diff.NewText),
			len(d.Diff.BeforeContext), len(d.Diff.AfterContext),
		)
	}
	if d.File != nil {
		fmt.Fprintf(&b, "|F:%s:%d-%d/%d:%d:%t:%d",
			d.File.Path, d.File.StartLine, d.File.EndLine, d.File.TotalLines,
			d.File.SizeBytes, d.File.IsDir, d.File.EntryCount,
		)
	}
	return b.String()
}

func parseToolArgsMap(arguments string) map[string]any {
	if strings.TrimSpace(arguments) == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(arguments), &m); err != nil {
		return nil
	}
	return m
}

func toolArgString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func toolArgInt(args map[string]any, key string) (int, bool) {
	if args == nil {
		return 0, false
	}
	if v, ok := args[key].(float64); ok {
		return int(v), true
	}
	return 0, false
}

type parsedToolResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Error   string `json:"error"`
	Stdout  string `json:"stdout"`
	Stderr  string `json:"stderr"`
}

func parseToolJSONResponse(raw string) (parsedToolResponse, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return parsedToolResponse{}, false
	}
	var resp parsedToolResponse
	if err := json.Unmarshal([]byte(trimmed), &resp); err != nil {
		return parsedToolResponse{}, false
	}
	if resp.Status == "" && resp.Message == "" && resp.Error == "" && resp.Stdout == "" && resp.Stderr == "" {
		return parsedToolResponse{}, false
	}
	return resp, true
}

func toolStatusPrefix(state transcript.State, runner string) string {
	switch state {
	case transcript.StateRunning:
		return renderSpinnerPrefix(runner)
	case transcript.StateSucceeded:
		return renderStatusCircle(statusColorSuccess)
	case transcript.StateFailed, transcript.StateIncomplete:
		return renderStatusCircle(statusColorFailure)
	case transcript.StateCanceled:
		return renderStatusCircle(statusColorWarning)
	default:
		return renderStatusCircle(statusColorNeutral)
	}
}

func formatDiffStatBadge(added, removed int, ascii bool) string {
	if added == 0 && removed == 0 {
		return ""
	}
	var parts []string
	if added > 0 {
		s := fmt.Sprintf("+%d", added)
		if !ascii {
			s = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorSuccess)).Render(s)
		}
		parts = append(parts, s)
	}
	if removed > 0 {
		s := fmt.Sprintf("-%d", removed)
		if !ascii {
			s = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorFailure)).Render(s)
		}
		parts = append(parts, s)
	}
	return "(" + strings.Join(parts, " ") + ")"
}

func formatDisplayByteSize(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// renderRichToolSummary returns a human-readable Line-0 summary for supported
// tools, or ("", false) to fall back to the default toolSummary formatting.
func renderRichToolSummary(item transcript.Item, runner string) (string, bool) {
	if item.Tool == nil {
		return "", false
	}
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	var body string
	switch item.Tool.Name {
	case "edit_file":
		body = summarizeEditFileTool(item, ascii)
	case "write_file":
		body = summarizeWriteFileTool(item, ascii)
	case "append_file":
		body = summarizeAppendFileTool(item, ascii)
	case "delete_file":
		body = summarizeDeleteFileTool(item, ascii)
	case "read":
		body = summarizeReadFileTool(item)
	case "grep":
		body = summarizeGrepTool(item)
	case "find":
		body = summarizeFindTool(item)
	case "glob_search":
		body = summarizeGlobSearchTool(item)
	case "git":
		body = summarizeGitTool(item)
	case "bash_inspect", "inspect_bash":
		body = summarizeInspectBashTool(item)
	case "bash_terminate", "terminate_bash":
		body = summarizeTerminateBashTool(item)
	case "subagent_send":
		body = summarizeSendSubagentTool(item)
	case "subagent_inspect", "inspect_subagent":
		body = summarizeInspectSubagentTool(item)
	case "subagent_terminate", "terminate_subagent":
		body = summarizeTerminateSubagentTool(item)
	case "list_skills":
		body = summarizeListSkillsTool(item)
	case "skill":
		body = summarizeSkillTool(item)
	case "golemmus_models":
		body = summarizeGolemmusModelsTool(item)
	case "golemmus_agents":
		body = summarizeGolemmusAgentsTool(item)
	case "golemmus_agents_md":
		body = summarizeGolemmusAgentsMDTool()
	default:
		return "", false
	}
	if body == "" {
		return "", false
	}

	prefix := toolStatusPrefix(item.State, runner)
	switch item.State {
	case transcript.StateFailed:
		errText := extractToolErrorSummary(item)
		if errText != "" {
			return prefix + " " + body + ": " + errText, true
		}
		return prefix + " " + body, true
	case transcript.StateCanceled:
		return prefix + " " + body + " (canceled)", true
	case transcript.StateIncomplete:
		return prefix + " " + body + " (incomplete)", true
	default:
		return prefix + " " + body, true
	}
}

func extractToolErrorSummary(item transcript.Item) string {
	if item.Tool == nil {
		return ""
	}
	if resp, ok := parseToolJSONResponse(item.Tool.Result); ok && resp.Error != "" {
		return firstNonEmptyLine(safeTranscriptText(resp.Error))
	}
	if item.Tool.Error != "" {
		return firstNonEmptyLine(safeTranscriptText(item.Tool.Error))
	}
	return ""
}

func summarizeEditFileTool(item transcript.Item, ascii bool) string {
	var path string
	var added, removed int
	if item.Tool.Display != nil && item.Tool.Display.Diff != nil {
		d := item.Tool.Display.Diff
		path = d.Path
		added, removed = d.LinesAdded, d.LinesRemoved
	} else {
		args := parseToolArgsMap(item.Tool.Arguments)
		path = toolArgString(args, "filename")
		oldText := toolArgString(args, "old_text")
		newText := toolArgString(args, "new_text")
		if oldText != "" || newText != "" {
			added, removed = countDiffLinesSimple(oldText, newText)
		}
	}
	if path == "" {
		return "Edit file"
	}
	if badge := formatDiffStatBadge(added, removed, ascii); badge != "" {
		return fmt.Sprintf("Edit %s %s", safeTranscriptText(path), badge)
	}
	return fmt.Sprintf("Edit %s", safeTranscriptText(path))
}

func summarizeWriteFileTool(item transcript.Item, ascii bool) string {
	var path, op string
	var added, removed int
	if item.Tool.Display != nil && item.Tool.Display.Diff != nil {
		d := item.Tool.Display.Diff
		path = d.Path
		op = d.Operation
		added, removed = d.LinesAdded, d.LinesRemoved
	} else {
		args := parseToolArgsMap(item.Tool.Arguments)
		path = toolArgString(args, "filename")
		content := toolArgString(args, "content")
		op = "create"
		added = len(splitDiffLines(content))
	}
	verb := "Write"
	if op == "overwrite" {
		verb = "Overwrite"
	}
	if path == "" {
		return verb + " file"
	}
	if op == "overwrite" {
		if badge := formatDiffStatBadge(added, removed, ascii); badge != "" {
			return fmt.Sprintf("%s %s %s", verb, safeTranscriptText(path), badge)
		}
		return fmt.Sprintf("%s %s", verb, safeTranscriptText(path))
	}
	if added > 0 {
		stat := fmt.Sprintf("+%d lines", added)
		if added == 1 {
			stat = "+1 line"
		}
		if !ascii {
			stat = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorSuccess)).Render(stat)
		}
		return fmt.Sprintf("%s %s (%s)", verb, safeTranscriptText(path), stat)
	}
	return fmt.Sprintf("%s %s", verb, safeTranscriptText(path))
}

func summarizeAppendFileTool(item transcript.Item, ascii bool) string {
	var path string
	var added int
	if item.Tool.Display != nil && item.Tool.Display.Diff != nil {
		d := item.Tool.Display.Diff
		path = d.Path
		added = d.LinesAdded
	} else {
		args := parseToolArgsMap(item.Tool.Arguments)
		path = toolArgString(args, "filename")
		added = len(splitDiffLines(toolArgString(args, "text")))
	}
	if path == "" {
		return "Append file"
	}
	if added > 0 {
		stat := fmt.Sprintf("+%d lines", added)
		if added == 1 {
			stat = "+1 line"
		}
		if !ascii {
			stat = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorSuccess)).Render(stat)
		}
		return fmt.Sprintf("Append %s (%s)", safeTranscriptText(path), stat)
	}
	return fmt.Sprintf("Append %s", safeTranscriptText(path))
}

func summarizeDeleteFileTool(item transcript.Item, ascii bool) string {
	var path string
	if item.Tool.Display != nil {
		if item.Tool.Display.File != nil {
			f := item.Tool.Display.File
			path = f.Path
			if f.IsDir {
				label := fmt.Sprintf("%d entries", f.EntryCount)
				if f.EntryCount == 1 {
					label = "1 entry"
				}
				return fmt.Sprintf("Delete %s/ (%s)", strings.TrimSuffix(safeTranscriptText(path), "/"), label)
			}
		}
		if item.Tool.Display.Diff != nil {
			d := item.Tool.Display.Diff
			if path == "" {
				path = d.Path
			}
			if d.LinesRemoved > 0 {
				stat := fmt.Sprintf("-%d lines", d.LinesRemoved)
				if d.LinesRemoved == 1 {
					stat = "-1 line"
				}
				if !ascii {
					stat = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorFailure)).Render(stat)
				}
				return fmt.Sprintf("Delete %s (%s)", safeTranscriptText(path), stat)
			}
		}
		if item.Tool.Display.File != nil && item.Tool.Display.File.SizeBytes > 0 {
			return fmt.Sprintf("Delete %s (%s)", safeTranscriptText(path), formatDisplayByteSize(item.Tool.Display.File.SizeBytes))
		}
	}
	if path == "" {
		args := parseToolArgsMap(item.Tool.Arguments)
		path = toolArgString(args, "path")
	}
	if path == "" {
		return "Delete file"
	}
	return fmt.Sprintf("Delete %s", safeTranscriptText(path))
}

func summarizeReadFileTool(item transcript.Item) string {
	if item.Tool.Display != nil && item.Tool.Display.File != nil {
		f := item.Tool.Display.File
		path := safeTranscriptText(f.Path)
		if path == "" {
			path = "file"
		}
		if f.TotalLines == 0 {
			return fmt.Sprintf("Read %s (empty)", path)
		}
		if f.StartLine > 0 && f.EndLine > 0 && (f.StartLine > 1 || f.EndLine < f.TotalLines) {
			shown := f.EndLine - f.StartLine + 1
			return fmt.Sprintf("Read %s:%d-%d (%d / %d lines)", path, f.StartLine, f.EndLine, shown, f.TotalLines)
		}
		if f.TotalLines == 1 {
			return fmt.Sprintf("Read %s (1 line)", path)
		}
		return fmt.Sprintf("Read %s (%d lines)", path, f.TotalLines)
	}
	args := parseToolArgsMap(item.Tool.Arguments)
	path := safeTranscriptText(toolArgString(args, "filename"))
	if path == "" {
		return "Read file"
	}
	start, hasStart := toolArgInt(args, "start_line")
	end, hasEnd := toolArgInt(args, "end_line")
	switch {
	case hasStart && hasEnd:
		return fmt.Sprintf("Read %s:%d-%d", path, start, end)
	case hasStart:
		return fmt.Sprintf("Read %s:%d-", path, start)
	case hasEnd:
		return fmt.Sprintf("Read %s:1-%d", path, end)
	default:
		return fmt.Sprintf("Read %s", path)
	}
}

func countDiffLinesSimple(oldText, newText string) (added, removed int) {
	ops := computeLineDiff(splitDiffLines(oldText), splitDiffLines(newText))
	for _, op := range ops {
		switch op.kind {
		case diffInsert:
			added++
		case diffDelete:
			removed++
		}
	}
	return added, removed
}

// renderExpandedToolLines renders an expanded non-bash, non-spawn_subagent tool
// invocation. Line 0 is always the single-line Option A toggle handle.
func renderExpandedToolLines(item transcript.Item, runner string, wrapWidth int) []string {
	if item.Tool == nil {
		return nil
	}
	header := truncateSingleLine(toolSummary(item, runner), wrapWidth)
	lines := []string{header}

	if item.State == transcript.StateFailed || item.Tool.Error != "" {
		errLines := renderToolErrorLines(item, wrapWidth)
		if len(errLines) > 0 {
			lines = append(lines, errLines...)
			return lines
		}
	}

	var body []string
	switch item.Tool.Name {
	case "edit_file", "write_file", "append_file":
		body = renderExpandedFileMutation(item, wrapWidth)
	case "delete_file":
		body = renderExpandedDeleteFile(item, wrapWidth)
	case "read":
		body = renderExpandedReadFile(item, wrapWidth)
	case "grep":
		body = renderExpandedGrep(item, wrapWidth)
	case "find":
		body = renderExpandedFind(item, wrapWidth)
	case "glob_search":
		body = renderExpandedGlobSearch(item, wrapWidth)
	case "git":
		body = renderExpandedGit(item, wrapWidth)
	case "bash_inspect", "inspect_bash":
		body = renderExpandedInspectBash(item, wrapWidth)
	case "bash_terminate", "terminate_bash":
		body = renderExpandedTerminateBash(item, wrapWidth)
	case "subagent_send":
		body = renderExpandedSendSubagent(item, wrapWidth)
	case "subagent_inspect", "inspect_subagent":
		body = renderExpandedInspectSubagent(item, wrapWidth)
	case "subagent_terminate", "terminate_subagent":
		body = renderExpandedTerminateSubagent(item, wrapWidth)
	case "list_skills":
		body = renderExpandedListSkills(item, wrapWidth)
	case "skill":
		body = renderExpandedMarkdownTool(item.Tool.Result, "", wrapWidth)
	case "golemmus_models":
		body = renderExpandedGolemmusModels(item, wrapWidth)
	case "golemmus_agents":
		body = renderExpandedGolemmusAgents(item, wrapWidth)
	case "golemmus_agents_md":
		body = renderExpandedMarkdownTool(item.Tool.Result, "No local AGENTS.md found.", wrapWidth)
	default:
		body = renderGenericExpandedToolBody(item, wrapWidth)
	}
	if len(body) > 0 {
		lines = append(lines, body...)
	}
	return lines
}

func renderToolErrorLines(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	errStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorFailure))
	labelStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(diffMutedFg)).Bold(true)

	var errMsg, stdout, stderr, extraResult string
	if resp, ok := parseToolJSONResponse(item.Tool.Result); ok && (resp.Status == "error" || resp.Error != "") {
		errMsg = resp.Error
		stdout = resp.Stdout
		stderr = resp.Stderr
	} else if item.Tool.Result != "" && item.Tool.Result != item.Tool.Error {
		extraResult = item.Tool.Result
	}
	if errMsg == "" {
		errMsg = item.Tool.Error
	}
	if errMsg == "" && extraResult != "" {
		errMsg = extraResult
		extraResult = ""
	}

	var out []string
	if errMsg != "" {
		clean := safeTranscriptText(errMsg)
		wrapped := sealANSILines(ansi.Wrap(clean, wrapWidth, " "))
		for _, l := range strings.Split(wrapped, "\n") {
			if !ascii {
				l = errStyle.Render(l)
			}
			out = append(out, l)
		}
	}
	if strings.TrimSpace(stderr) != "" {
		label := "Stderr:"
		if !ascii {
			label = labelStyle.Render(label)
		}
		out = append(out, label)
		wrapped := sealANSILines(ansi.Wrap(safeTranscriptText(strings.TrimRight(stderr, "\n")), wrapWidth, " "))
		for _, l := range strings.Split(wrapped, "\n") {
			if !ascii {
				l = errStyle.Render(l)
			}
			out = append(out, l)
		}
	}
	if strings.TrimSpace(stdout) != "" {
		label := "Stdout:"
		if !ascii {
			label = labelStyle.Render(label)
		}
		out = append(out, label)
		wrapped := sealANSILines(ansi.Wrap(safeTranscriptText(strings.TrimRight(stdout, "\n")), wrapWidth, " "))
		out = append(out, strings.Split(wrapped, "\n")...)
	}
	if strings.TrimSpace(extraResult) != "" {
		label := "Result:"
		if !ascii {
			label = labelStyle.Render(label)
		}
		out = append(out, label)
		wrapped := sealANSILines(ansi.Wrap(safeTranscriptText(strings.TrimRight(extraResult, "\n")), wrapWidth, " "))
		out = append(out, strings.Split(wrapped, "\n")...)
	}
	return out
}

func renderExpandedFileMutation(item transcript.Item, wrapWidth int) []string {
	if item.Tool.Display != nil && item.Tool.Display.Diff != nil {
		diffLines := renderDiffDisplay(item.Tool.Display.Diff, item.Tool.Display.Truncated, wrapWidth)
		if len(diffLines) > 0 {
			return diffLines
		}
	}
	// Legacy fallback when Display is absent (e.g., older persisted transcripts or running state).
	args := parseToolArgsMap(item.Tool.Arguments)
	if args == nil {
		return renderGenericExpandedToolBody(item, wrapWidth)
	}
	var synth *transcript.ToolDiffDisplay
	switch item.Tool.Name {
	case "edit_file":
		synth = &transcript.ToolDiffDisplay{
			Path:      toolArgString(args, "filename"),
			Operation: "edit",
			OldText:   toolArgString(args, "old_text"),
			NewText:   toolArgString(args, "new_text"),
		}
	case "write_file":
		synth = &transcript.ToolDiffDisplay{
			Path:      toolArgString(args, "filename"),
			Operation: "create",
			NewText:   toolArgString(args, "content"),
		}
	case "append_file":
		synth = &transcript.ToolDiffDisplay{
			Path:      toolArgString(args, "filename"),
			Operation: "append",
			NewText:   toolArgString(args, "text"),
		}
	}
	if synth != nil && (synth.OldText != "" || synth.NewText != "") {
		return renderDiffDisplay(synth, false, wrapWidth)
	}
	return renderGenericExpandedToolBody(item, wrapWidth)
}

func renderExpandedDeleteFile(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	if item.Tool.Display != nil {
		if item.Tool.Display.File != nil && item.Tool.Display.File.IsDir {
			f := item.Tool.Display.File
			msg := fmt.Sprintf("Deleted directory %s (%d entries)", safeTranscriptText(f.Path), f.EntryCount)
			return []string{renderMutedDiffLine(msg, wrapWidth, ascii)}
		}
		if item.Tool.Display.Diff != nil && item.Tool.Display.Diff.OldText != "" {
			return renderDiffDisplay(item.Tool.Display.Diff, item.Tool.Display.Truncated, wrapWidth)
		}
		if item.Tool.Display.File != nil {
			f := item.Tool.Display.File
			msg := fmt.Sprintf("Deleted %s (%s)", safeTranscriptText(f.Path), formatDisplayByteSize(f.SizeBytes))
			return []string{renderMutedDiffLine(msg, wrapWidth, ascii)}
		}
	}
	if item.Tool.Result != "" {
		return []string{renderMutedDiffLine(safeTranscriptText(item.Tool.Result), wrapWidth, ascii)}
	}
	return nil
}

func renderExpandedReadFile(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	if item.Tool.Result == "" {
		if item.State == transcript.StateRunning {
			return nil
		}
		return []string{renderMutedDiffLine("(empty file)", wrapWidth, ascii)}
	}

	startLine := 1
	if item.Tool.Display != nil && item.Tool.Display.File != nil && item.Tool.Display.File.StartLine > 0 {
		startLine = item.Tool.Display.File.StartLine
	} else if args := parseToolArgsMap(item.Tool.Arguments); args != nil {
		if s, ok := toolArgInt(args, "start_line"); ok && s > 0 {
			startLine = s
		}
	}

	rawLines := splitDiffLines(item.Tool.Result)
	if len(rawLines) == 0 {
		return []string{renderMutedDiffLine("(empty file)", wrapWidth, ascii)}
	}

	truncatedExtra := 0
	if len(rawLines) > maxReadDisplayLines {
		truncatedExtra = len(rawLines) - maxReadDisplayLines
		rawLines = rawLines[:maxReadDisplayLines]
	}

	maxLineNo := startLine + len(rawLines) - 1
	numW := max(2, digitWidth(maxLineNo))
	sep := " │ "
	if ascii {
		sep = " | "
	}
	gutterW := numW + ansi.StringWidth(sep)

	numStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(diffLineNoFg))
	divStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(diffDividerFg))

	out := make([]string, 0, len(rawLines)+1)
	for i, line := range rawLines {
		lineNo := fmt.Sprintf("%*d", numW, startLine+i)
		if gutterW >= wrapWidth {
			out = append(out, truncateSingleLine(lineNo+sep, wrapWidth))
			continue
		}
		codeW := wrapWidth - gutterW
		clean := sanitizeCodeLine(line)
		code := truncateSingleLine(clean, codeW)
		if ascii {
			out = append(out, lineNo+sep+code)
		} else {
			out = append(out, numStyle.Render(lineNo)+divStyle.Render(sep)+code)
		}
	}
	if truncatedExtra > 0 {
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		note := fmt.Sprintf("%s (truncated, %d more lines)", ellipsis, truncatedExtra)
		out = append(out, renderMutedDiffLine(note, wrapWidth, ascii))
	}
	return out
}

func renderGenericExpandedToolBody(item transcript.Item, wrapWidth int) []string {
	var parts []string
	if strings.TrimSpace(item.Tool.Arguments) != "" {
		parts = append(parts, "Arguments:", safeTranscriptText(item.Tool.Arguments))
	}
	if item.Tool.Result != "" {
		parts = append(parts, "Result:", safeTranscriptText(item.Tool.Result))
	}
	if item.Tool.Error != "" {
		parts = append(parts, "Error:", safeTranscriptText(item.Tool.Error))
	}
	if len(parts) == 0 {
		return nil
	}
	wrapped := sealANSILines(ansi.Wrap(strings.Join(parts, "\n"), wrapWidth, " "))
	return strings.Split(wrapped, "\n")
}
