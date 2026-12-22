package component

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const (
	maxListDisplayItems   = 80
	maxOutputDisplayLines = 120
)

func toolArgStrings(args map[string]any, key string) []string {
	if args == nil {
		return nil
	}
	raw, ok := args[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func nonEmptyLines(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	raw := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func unwrapStdoutStderr(result string) (stdout, stderr string) {
	if resp, ok := parseToolJSONResponse(result); ok {
		return resp.Stdout, resp.Stderr
	}
	return result, ""
}

// --- 1. grep ---

func extractGrepPatternAndPath(args []string) (pattern, path string) {
	options := true
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if options && arg == "--" {
			options = false
			continue
		}
		if options && (arg == "-e" || arg == "--regexp") {
			if i+1 < len(args) {
				i++
				if pattern == "" {
					pattern = args[i]
				}
			}
			continue
		}
		if options && (arg == "-f" || arg == "--file" || arg == "-m" || arg == "-A" || arg == "-B" || arg == "-C" || arg == "--include" || arg == "--exclude" || arg == "--exclude-dir") {
			if i+1 < len(args) {
				i++
			}
			continue
		}
		if options && strings.HasPrefix(arg, "-") && arg != "-" {
			continue
		}
		if pattern == "" {
			pattern = arg
			continue
		}
		if path == "" {
			path = arg
		}
	}
	return pattern, path
}

type grepFileGroup struct {
	file    string
	matches []grepMatchLine
}

type grepMatchLine struct {
	lineNo string
	text   string
}

func parseGrepMatches(stdout string) (groups []grepFileGroup, totalMatches int) {
	lines := nonEmptyLines(stdout)
	if len(lines) == 0 {
		return nil, 0
	}
	groupIdx := make(map[string]int)
	for _, line := range lines {
		totalMatches++
		file, lineNo, text := splitGrepLine(line)
		idx, exists := groupIdx[file]
		if !exists {
			idx = len(groups)
			groupIdx[file] = idx
			groups = append(groups, grepFileGroup{file: file})
		}
		groups[idx].matches = append(groups[idx].matches, grepMatchLine{lineNo: lineNo, text: text})
	}
	return groups, totalMatches
}

func splitGrepLine(line string) (file, lineNo, text string) {
	first := strings.IndexByte(line, ':')
	if first <= 0 {
		return "", "", line
	}
	candidate := line[:first]
	rest := line[first+1:]
	// If candidate is purely digits (grep -n on single file without filename)
	if isAllDigits(candidate) {
		return "", candidate, rest
	}
	second := strings.IndexByte(rest, ':')
	if second > 0 && isAllDigits(rest[:second]) {
		return candidate, rest[:second], rest[second+1:]
	}
	return candidate, "", rest
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func summarizeGrepTool(item transcript.Item) string {
	args := toolArgStrings(parseToolArgsMap(item.Tool.Arguments), "args")
	pattern, path := extractGrepPatternAndPath(args)
	head := "Grep"
	if pattern != "" {
		head = fmt.Sprintf("Grep %q", safeTranscriptText(pattern))
	}
	if path != "" {
		head += " " + safeTranscriptText(path)
	}
	if item.State == transcript.StateRunning || item.State == transcript.StateFailed {
		return head
	}
	stdout, _ := unwrapStdoutStderr(item.Tool.Result)
	groups, total := parseGrepMatches(stdout)
	if total == 0 {
		return head + " (No matches)"
	}
	fileCount := 0
	for _, g := range groups {
		if g.file != "" {
			fileCount++
		}
	}
	matchWord := "matches"
	if total == 1 {
		matchWord = "match"
	}
	if fileCount > 0 {
		fileWord := "files"
		if fileCount == 1 {
			fileWord = "file"
		}
		return fmt.Sprintf("%s (%d %s in %d %s)", head, total, matchWord, fileCount, fileWord)
	}
	return fmt.Sprintf("%s (%d %s)", head, total, matchWord)
}

func renderExpandedGrep(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	stdout, stderr := unwrapStdoutStderr(item.Tool.Result)
	groups, total := parseGrepMatches(stdout)

	var out []string
	if total == 0 && strings.TrimSpace(stderr) == "" {
		return []string{renderMutedDiffLine("No matches", wrapWidth, ascii)}
	}

	fileStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#93C5FD"))
	lineNoStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(diffLineNoFg))
	warnStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorWarning))

	shownLines := 0
	shownMatches := 0
	for _, g := range groups {
		if shownLines >= maxOutputDisplayLines {
			break
		}
		if g.file != "" {
			header := truncateSingleLine(safeTranscriptText(g.file), wrapWidth)
			if !ascii {
				header = fileStyle.Render(header)
			}
			out = append(out, header)
			shownLines++
		}
		for _, m := range g.matches {
			if shownLines >= maxOutputDisplayLines {
				break
			}
			prefix := "  "
			if m.lineNo != "" {
				if ascii {
					prefix = fmt.Sprintf("  %s: ", m.lineNo)
				} else {
					prefix = "  " + lineNoStyle.Render(m.lineNo+":") + " "
				}
			}
			prefixW := ansi.StringWidth(prefix)
			if prefixW >= wrapWidth {
				out = append(out, truncateSingleLine(prefix, wrapWidth))
			} else {
				avail := wrapWidth - prefixW
				body := truncateSingleLine(sanitizeCodeLine(m.text), avail)
				out = append(out, prefix+body)
			}
			shownLines++
			shownMatches++
		}
	}
	if total > shownMatches {
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		out = append(out, renderMutedDiffLine(fmt.Sprintf("%s +%d more matches", ellipsis, total-shownMatches), wrapWidth, ascii))
	}
	if strings.TrimSpace(stderr) != "" {
		wrapped := sealANSILines(ansi.Wrap(safeTranscriptText(strings.TrimRight(stderr, "\n")), wrapWidth, " "))
		for _, l := range strings.Split(wrapped, "\n") {
			if !ascii {
				l = warnStyle.Render(l)
			}
			out = append(out, l)
		}
	}
	return out
}

// --- 2. find & 3. glob_search ---

func summarizeFindTool(item transcript.Item) string {
	args := toolArgStrings(parseToolArgsMap(item.Tool.Arguments), "args")
	head := "Find"
	if len(args) > 0 {
		head = "Find " + safeTranscriptText(strings.Join(args, " "))
	}
	if item.State == transcript.StateRunning || item.State == transcript.StateFailed {
		return head
	}
	stdout, _ := unwrapStdoutStderr(item.Tool.Result)
	paths := nonEmptyLines(stdout)
	word := "paths"
	if len(paths) == 1 {
		word = "path"
	}
	return fmt.Sprintf("%s (%d %s)", head, len(paths), word)
}

func renderExpandedFind(item transcript.Item, wrapWidth int) []string {
	stdout, stderr := unwrapStdoutStderr(item.Tool.Result)
	paths := nonEmptyLines(stdout)
	return renderPathList(paths, stderr, "No files found", wrapWidth)
}

func summarizeGlobSearchTool(item transcript.Item) string {
	pattern := toolArgString(parseToolArgsMap(item.Tool.Arguments), "pattern")
	head := "Glob"
	if pattern != "" {
		head = "Glob " + safeTranscriptText(pattern)
	}
	if item.State == transcript.StateRunning || item.State == transcript.StateFailed {
		return head
	}
	paths := nonEmptyLines(item.Tool.Result)
	word := "files"
	if len(paths) == 1 {
		word = "file"
	}
	return fmt.Sprintf("%s (%d %s)", head, len(paths), word)
}

func renderExpandedGlobSearch(item transcript.Item, wrapWidth int) []string {
	paths := nonEmptyLines(item.Tool.Result)
	return renderPathList(paths, "", "No files found", wrapWidth)
}

func renderPathList(paths []string, stderr, emptyMsg string, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	if len(paths) == 0 && strings.TrimSpace(stderr) == "" {
		return []string{renderMutedDiffLine(emptyMsg, wrapWidth, ascii)}
	}
	limit := min(len(paths), maxListDisplayItems)
	out := make([]string, 0, limit+2)
	for i := 0; i < limit; i++ {
		line := "  " + safeTranscriptText(paths[i])
		out = append(out, truncateSingleLine(line, wrapWidth))
	}
	if len(paths) > limit {
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		out = append(out, renderMutedDiffLine(fmt.Sprintf("%s +%d more", ellipsis, len(paths)-limit), wrapWidth, ascii))
	}
	if strings.TrimSpace(stderr) != "" {
		warnStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorWarning))
		wrapped := sealANSILines(ansi.Wrap(safeTranscriptText(strings.TrimRight(stderr, "\n")), wrapWidth, " "))
		for _, l := range strings.Split(wrapped, "\n") {
			if !ascii {
				l = warnStyle.Render(l)
			}
			out = append(out, l)
		}
	}
	return out
}

// --- 4. git ---

var gitLogHashRe = regexp.MustCompile(`^(commit\s+[0-9a-f]{7,40}|[0-9a-f]{7,40})(\s|$)`)

func gitSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a
	}
	return ""
}

func summarizeGitTool(item transcript.Item) string {
	args := toolArgStrings(parseToolArgsMap(item.Tool.Arguments), "args")
	if len(args) == 0 {
		return "Git"
	}
	return "Git " + safeTranscriptText(strings.Join(args, " "))
}

func renderExpandedGit(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	args := toolArgStrings(parseToolArgsMap(item.Tool.Arguments), "args")
	sub := gitSubcommand(args)
	stdout, stderr := unwrapStdoutStderr(item.Tool.Result)

	if strings.TrimSpace(stdout) == "" && strings.TrimSpace(stderr) == "" {
		return []string{renderMutedDiffLine("(no output)", wrapWidth, ascii)}
	}

	var out []string
	rawLines := splitDiffLines(strings.ReplaceAll(stdout, "\r\n", "\n"))
	isDiff := (sub == "diff" || sub == "show") || looksLikeUnifiedDiff(rawLines)
	isStatus := sub == "status"
	isLog := sub == "log"

	if !isDiff && !isStatus && !isLog && len(args) > 0 {
		cmdHeader := "$ git " + safeTranscriptText(strings.Join(args, " "))
		out = append(out, renderMutedDiffLine(cmdHeader, wrapWidth, ascii))
	}

	limit := min(len(rawLines), maxOutputDisplayLines)
	for i := 0; i < limit; i++ {
		line := sanitizeCodeLine(rawLines[i])
		switch {
		case isDiff:
			out = append(out, styleGitDiffLine(line, wrapWidth, ascii))
		case isStatus:
			out = append(out, styleGitStatusLine(line, wrapWidth, ascii))
		case isLog:
			out = append(out, styleGitLogLine(line, wrapWidth, ascii))
		default:
			out = append(out, truncateSingleLine(line, wrapWidth))
		}
	}
	if len(rawLines) > limit {
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		out = append(out, renderMutedDiffLine(fmt.Sprintf("%s (truncated, %d more lines)", ellipsis, len(rawLines)-limit), wrapWidth, ascii))
	}
	if strings.TrimSpace(stderr) != "" {
		warnStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorWarning))
		wrapped := sealANSILines(ansi.Wrap(safeTranscriptText(strings.TrimRight(stderr, "\n")), wrapWidth, " "))
		for _, l := range strings.Split(wrapped, "\n") {
			if !ascii {
				l = warnStyle.Render(l)
			}
			out = append(out, l)
		}
	}
	return out
}

func looksLikeUnifiedDiff(lines []string) bool {
	for i := 0; i < len(lines) && i < 20; i++ {
		if strings.HasPrefix(lines[i], "diff --git ") || strings.HasPrefix(lines[i], "@@ ") {
			return true
		}
	}
	return false
}

func styleGitDiffLine(line string, width int, ascii bool) string {
	trunc := truncateSingleLine(line, width)
	if ascii {
		return trunc
	}
	switch {
	case strings.HasPrefix(line, "diff --git "), strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
		return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#22D3EE")).Render(trunc)
	case strings.HasPrefix(line, "@@ "):
		return lipgloss.NewStyle().Foreground(lipgloss.Color("#A78BFA")).Render(trunc)
	case strings.HasPrefix(line, "+"):
		return lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorSuccess)).Render(trunc)
	case strings.HasPrefix(line, "-"):
		return lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorFailure)).Render(trunc)
	default:
		return trunc
	}
}

func styleGitStatusLine(line string, width int, ascii bool) string {
	trunc := truncateSingleLine(line, width)
	if ascii || width < 2 || len(line) < 2 || len(trunc) < 2 || line[0] >= 0x80 || line[1] >= 0x80 {
		return trunc
	}
	code := line[:2]
	rest := trunc[2:]
	var color string
	switch {
	case strings.Contains(code, "D"):
		color = statusColorFailure
	case strings.Contains(code, "?") || strings.Contains(code, "A"):
		color = statusColorSuccess
	case strings.Contains(code, "M") || strings.Contains(code, "R"):
		color = statusColorWarning
	default:
		return trunc
	}
	return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(color)).Render(code) + rest
}

func styleGitLogLine(line string, width int, ascii bool) string {
	trunc := truncateSingleLine(line, width)
	if ascii {
		return trunc
	}
	if loc := gitLogHashRe.FindStringSubmatchIndex(trunc); loc != nil {
		hashPart := trunc[loc[2]:loc[3]]
		rest := trunc[loc[3]:]
		return lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorWarning)).Bold(true).Render(hashPart) + rest
	}
	return trunc
}

// --- 5. bash_inspect (legacy: inspect_bash) & 6. bash_terminate (legacy: terminate_bash) ---

type inspectBashPayload struct {
	JobID       string `json:"job_id"`
	State       string `json:"state"`
	ExitCode    *int   `json:"exit_code"`
	Stream      string `json:"stream"`
	Output      string `json:"output"`
	Truncated   bool   `json:"truncated"`
	Description string `json:"description"`
}

func parseInspectBash(result string) (inspectBashPayload, bool) {
	var p inspectBashPayload
	if err := json.Unmarshal([]byte(strings.TrimSpace(result)), &p); err != nil {
		return p, false
	}
	if p.JobID == "" && p.State == "" && p.Output == "" {
		return p, false
	}
	return p, true
}

func summarizeInspectBashTool(item transcript.Item) string {
	jobID := toolArgString(parseToolArgsMap(item.Tool.Arguments), "job_id")
	if p, ok := parseInspectBash(item.Tool.Result); ok {
		if jobID == "" {
			jobID = p.JobID
		}
		meta := p.State
		if p.ExitCode != nil {
			if meta != "" {
				meta += fmt.Sprintf(", exit %d", *p.ExitCode)
			} else {
				meta = fmt.Sprintf("exit %d", *p.ExitCode)
			}
		}
		if meta != "" {
			return fmt.Sprintf("Inspect bash %s (%s)", safeTranscriptText(jobID), meta)
		}
	}
	if jobID != "" {
		return fmt.Sprintf("Inspect bash %s", safeTranscriptText(jobID))
	}
	return "Inspect bash"
}

func renderExpandedInspectBash(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	p, ok := parseInspectBash(item.Tool.Result)
	if !ok {
		return renderGenericExpandedToolBody(item, wrapWidth)
	}
	var metaParts []string
	if p.JobID != "" {
		metaParts = append(metaParts, "Job: "+safeTranscriptText(p.JobID))
	}
	if p.State != "" {
		metaParts = append(metaParts, "State: "+safeTranscriptText(p.State))
	}
	if p.Stream != "" {
		metaParts = append(metaParts, "Stream: "+safeTranscriptText(p.Stream))
	}
	if p.ExitCode != nil {
		metaParts = append(metaParts, "Exit: "+strconv.Itoa(*p.ExitCode))
	}
	if p.Truncated {
		metaParts = append(metaParts, "[truncated]")
	}
	var out []string
	if len(metaParts) > 0 {
		out = append(out, renderMutedDiffLine(strings.Join(metaParts, "  ·  "), wrapWidth, ascii))
	}
	if strings.TrimSpace(p.Output) == "" {
		out = append(out, renderMutedDiffLine("(no output)", wrapWidth, ascii))
		return out
	}
	lines := splitDiffLines(strings.ReplaceAll(p.Output, "\r\n", "\n"))
	limit := min(len(lines), maxOutputDisplayLines)
	for i := 0; i < limit; i++ {
		out = append(out, truncateSingleLine(sanitizeCodeLine(lines[i]), wrapWidth))
	}
	if len(lines) > limit {
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		out = append(out, renderMutedDiffLine(fmt.Sprintf("%s (truncated, %d more lines)", ellipsis, len(lines)-limit), wrapWidth, ascii))
	}
	return out
}

func summarizeTerminateBashTool(item transcript.Item) string {
	jobID := toolArgString(parseToolArgsMap(item.Tool.Arguments), "job_id")
	if jobID != "" {
		return fmt.Sprintf("Terminate bash %s", safeTranscriptText(jobID))
	}
	return "Terminate bash"
}

func renderExpandedTerminateBash(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	args := parseToolArgsMap(item.Tool.Arguments)
	reason := toolArgString(args, "reason")
	msg := ""
	if resp, ok := parseToolJSONResponse(item.Tool.Result); ok && resp.Message != "" {
		msg = resp.Message
	} else if jobID := toolArgString(args, "job_id"); jobID != "" {
		msg = "Terminated bash job " + jobID
	}
	var out []string
	if msg != "" {
		wrapped := sealANSILines(ansi.Wrap(safeTranscriptText(msg), wrapWidth, " "))
		out = append(out, strings.Split(wrapped, "\n")...)
	}
	if reason != "" && !strings.Contains(msg, reason) {
		out = append(out, renderMutedDiffLine("Reason: "+safeTranscriptText(reason), wrapWidth, ascii))
	}
	return out
}

// --- 7. subagent_inspect (legacy: inspect_subagent), 8. subagent_terminate (legacy: terminate_subagent) & subagent_send ---

func summarizeSendSubagentTool(item transcript.Item) string {
	args := parseToolArgsMap(item.Tool.Arguments)
	id := toolArgString(args, "subagent_id")
	desc := strings.Join(strings.Fields(safeTranscriptText(toolArgString(args, "description"))), " ")
	var res struct {
		SubagentID string `json:"subagent_id"`
		Status     string `json:"status"`
		Background bool   `json:"background"`
	}
	hasRes := json.Unmarshal([]byte(strings.TrimSpace(item.Tool.Result)), &res) == nil && (res.SubagentID != "" || res.Status != "")
	if id == "" && hasRes {
		id = res.SubagentID
	}
	base := "Send to subagent"
	if id != "" {
		base = fmt.Sprintf("Send to subagent %s", safeTranscriptText(id))
	}
	if desc != "" {
		base += ": " + desc
	}
	if hasRes && (res.Background || res.Status == "sent") {
		base += " (background)"
	}
	return base
}

func renderExpandedSendSubagent(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	args := parseToolArgsMap(item.Tool.Arguments)
	id := toolArgString(args, "subagent_id")
	prompt := toolArgString(args, "prompt")
	bgArg, _ := args["background"].(bool)

	var res struct {
		SubagentID string `json:"subagent_id"`
		Status     string `json:"status"`
		Output     string `json:"output"`
		Message    string `json:"message"`
		Error      string `json:"error"`
		Background bool   `json:"background"`
	}
	hasRes := json.Unmarshal([]byte(strings.TrimSpace(item.Tool.Result)), &res) == nil && (res.SubagentID != "" || res.Status != "" || res.Output != "" || res.Message != "" || res.Error != "")
	if id == "" && hasRes {
		id = res.SubagentID
	}

	var metaParts []string
	if id != "" {
		metaParts = append(metaParts, "Subagent: "+safeTranscriptText(id))
	}
	if hasRes && res.Status != "" {
		metaParts = append(metaParts, "Status: "+safeTranscriptText(res.Status))
	}
	if bgArg || (hasRes && res.Background) {
		metaParts = append(metaParts, "Mode: background")
	}

	var out []string
	if len(metaParts) > 0 {
		out = append(out, renderMutedDiffLine(strings.Join(metaParts, "  ·  "), wrapWidth, ascii))
	}
	if strings.TrimSpace(prompt) != "" {
		out = append(out, renderMutedDiffLine("Prompt:", wrapWidth, ascii))
		promptLines := splitDiffLines(strings.ReplaceAll(strings.TrimSpace(prompt), "\r\n", "\n"))
		limit := min(len(promptLines), 6)
		for i := 0; i < limit; i++ {
			out = append(out, truncateSingleLine("  "+sanitizeCodeLine(promptLines[i]), wrapWidth))
		}
		if len(promptLines) > limit {
			ellipsis := "…"
			if ascii {
				ellipsis = "..."
			}
			out = append(out, renderMutedDiffLine(fmt.Sprintf("  %s (%d more lines)", ellipsis, len(promptLines)-limit), wrapWidth, ascii))
		}
	}
	if hasRes {
		body := res.Output
		if body == "" {
			body = res.Message
		}
		if body == "" {
			body = res.Error
		}
		if strings.TrimSpace(body) != "" {
			out = append(out, renderMutedDiffLine("Result:", wrapWidth, ascii))
			resultLines := splitDiffLines(strings.ReplaceAll(strings.TrimSpace(body), "\r\n", "\n"))
			limit := min(len(resultLines), maxOutputDisplayLines)
			for i := 0; i < limit; i++ {
				out = append(out, truncateSingleLine("  "+sanitizeCodeLine(resultLines[i]), wrapWidth))
			}
			if len(resultLines) > limit {
				ellipsis := "…"
				if ascii {
					ellipsis = "..."
				}
				out = append(out, renderMutedDiffLine(fmt.Sprintf("  %s (truncated, %d more lines)", ellipsis, len(resultLines)-limit), wrapWidth, ascii))
			}
		}
	}
	return out
}

type inspectSubagentPayload struct {
	SubagentID     string   `json:"subagent_id"`
	Name           string   `json:"name"`
	Model          string   `json:"model"`
	Status         string   `json:"status"`
	Phase          string   `json:"phase"`
	IdleDuration   string   `json:"idle_duration"`
	RecentMessages []string `json:"recent_messages"`
	HealthWarnings []string `json:"health_warnings"`
}

func parseInspectSubagent(result string) (inspectSubagentPayload, bool) {
	var p inspectSubagentPayload
	if err := json.Unmarshal([]byte(strings.TrimSpace(result)), &p); err != nil {
		return p, false
	}
	if p.SubagentID == "" && p.Status == "" && p.Name == "" {
		return p, false
	}
	return p, true
}

func summarizeInspectSubagentTool(item transcript.Item) string {
	id := toolArgString(parseToolArgsMap(item.Tool.Arguments), "subagent_id")
	if p, ok := parseInspectSubagent(item.Tool.Result); ok {
		if id == "" {
			id = p.SubagentID
		}
		var parts []string
		if p.Status != "" {
			parts = append(parts, p.Status)
		}
		if n := len(p.RecentMessages); n > 0 {
			word := "turns"
			if n == 1 {
				word = "turn"
			}
			parts = append(parts, fmt.Sprintf("%d %s", n, word))
		}
		if len(parts) > 0 {
			return fmt.Sprintf("Inspect subagent %s (%s)", safeTranscriptText(id), strings.Join(parts, ", "))
		}
	}
	if id != "" {
		return fmt.Sprintf("Inspect subagent %s", safeTranscriptText(id))
	}
	return "Inspect subagent"
}

func renderExpandedInspectSubagent(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	p, ok := parseInspectSubagent(item.Tool.Result)
	if !ok {
		return renderGenericExpandedToolBody(item, wrapWidth)
	}
	var metaParts []string
	if p.SubagentID != "" {
		metaParts = append(metaParts, "Subagent: "+safeTranscriptText(p.SubagentID))
	}
	if p.Status != "" {
		metaParts = append(metaParts, "Status: "+safeTranscriptText(p.Status))
	}
	if p.Name != "" {
		metaParts = append(metaParts, "Profile: "+safeTranscriptText(p.Name))
	}
	if p.Phase != "" {
		metaParts = append(metaParts, "Phase: "+safeTranscriptText(p.Phase))
	}
	var out []string
	if len(metaParts) > 0 {
		out = append(out, renderMutedDiffLine(strings.Join(metaParts, "  ·  "), wrapWidth, ascii))
	}
	for _, w := range p.HealthWarnings {
		line := truncateSingleLine("⚠ "+safeTranscriptText(w), wrapWidth)
		if !ascii {
			line = lipgloss.NewStyle().Foreground(lipgloss.Color(statusColorWarning)).Render(line)
		}
		out = append(out, line)
	}
	if len(p.RecentMessages) == 0 {
		out = append(out, renderMutedDiffLine("(no recent turns)", wrapWidth, ascii))
		return out
	}
	badgeStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#93C5FD"))
	for _, msg := range p.RecentMessages {
		clean := strings.Join(strings.Fields(safeTranscriptText(msg)), " ")
		if role, rest, found := strings.Cut(clean, ":"); found && len(role) <= 16 {
			badge := "[" + strings.TrimSpace(role) + "]"
			if !ascii {
				badge = badgeStyle.Render(badge)
			}
			line := "  " + badge + " " + strings.TrimSpace(rest)
			out = append(out, truncateSingleLine(line, wrapWidth))
		} else {
			out = append(out, truncateSingleLine("  "+clean, wrapWidth))
		}
	}
	return out
}

func summarizeTerminateSubagentTool(item transcript.Item) string {
	id := toolArgString(parseToolArgsMap(item.Tool.Arguments), "subagent_id")
	if id != "" {
		return fmt.Sprintf("Terminate subagent %s", safeTranscriptText(id))
	}
	return "Terminate subagent"
}

func renderExpandedTerminateSubagent(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	args := parseToolArgsMap(item.Tool.Arguments)
	id := toolArgString(args, "subagent_id")
	reason := toolArgString(args, "reason")

	var res struct {
		SubagentID string `json:"subagent_id"`
		Status     string `json:"status"`
		Error      string `json:"error"`
	}
	msg := ""
	if json.Unmarshal([]byte(strings.TrimSpace(item.Tool.Result)), &res) == nil && (res.SubagentID != "" || res.Status != "") {
		if id == "" {
			id = res.SubagentID
		}
		status := res.Status
		if status == "" {
			status = "terminated"
		}
		msg = fmt.Sprintf("Terminated subagent %s (%s)", safeTranscriptText(id), safeTranscriptText(status))
	} else if id != "" {
		msg = fmt.Sprintf("Terminated subagent %s", safeTranscriptText(id))
	}
	var out []string
	if msg != "" {
		wrapped := sealANSILines(ansi.Wrap(msg, wrapWidth, " "))
		out = append(out, strings.Split(wrapped, "\n")...)
	}
	if reason != "" {
		out = append(out, renderMutedDiffLine("Reason: "+safeTranscriptText(reason), wrapWidth, ascii))
	}
	return out
}

// --- 9. list_skills & 10. skill ---

type parsedSkillEntry struct {
	name string
	desc string
}

func parseListSkillsOutput(raw string) []parsedSkillEntry {
	lines := nonEmptyLines(raw)
	var out []parsedSkillEntry
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		body := strings.TrimPrefix(trimmed, "- ")
		name, desc, _ := strings.Cut(body, ":")
		out = append(out, parsedSkillEntry{name: strings.TrimSpace(name), desc: strings.TrimSpace(desc)})
	}
	return out
}

func summarizeListSkillsTool(item transcript.Item) string {
	if item.State == transcript.StateRunning || item.State == transcript.StateFailed {
		return "List skills"
	}
	entries := parseListSkillsOutput(item.Tool.Result)
	return fmt.Sprintf("List skills (%d available)", len(entries))
}

func renderExpandedListSkills(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	entries := parseListSkillsOutput(item.Tool.Result)
	if len(entries) == 0 {
		return []string{renderMutedDiffLine("No skills found.", wrapWidth, ascii)}
	}
	nameStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#E2E8F0"))
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		name := safeTranscriptText(e.name)
		if !ascii {
			name = nameStyle.Render(name)
		}
		line := "  " + name
		if e.desc != "" {
			line += " — " + safeTranscriptText(e.desc)
		}
		out = append(out, truncateSingleLine(line, wrapWidth))
	}
	return out
}

func summarizeSkillTool(item transcript.Item) string {
	name := toolArgString(parseToolArgsMap(item.Tool.Arguments), "name")
	if name != "" {
		return fmt.Sprintf("Load skill %q", safeTranscriptText(name))
	}
	return "Load skill"
}

func renderExpandedMarkdownTool(raw string, emptyFallback string, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == emptyFallback {
		if emptyFallback != "" {
			return []string{renderMutedDiffLine(emptyFallback, wrapWidth, ascii)}
		}
		return []string{renderMutedDiffLine("(empty)", wrapWidth, ascii)}
	}
	rendered, _ := renderMarkdownWithTables(safeTranscriptText(raw), wrapWidth, lipgloss.NewStyle(), false, -1, true)
	lines := strings.Split(rendered, "\n")
	if len(lines) > maxOutputDisplayLines {
		extra := len(lines) - maxOutputDisplayLines
		lines = lines[:maxOutputDisplayLines]
		ellipsis := "…"
		if ascii {
			ellipsis = "..."
		}
		lines = append(lines, renderMutedDiffLine(fmt.Sprintf("%s (truncated, %d more lines)", ellipsis, extra), wrapWidth, ascii))
	}
	return lines
}

// --- 11. golemmus_models ---

type golemmusModelEntry struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Active   bool   `json:"active"`
}

func parseGolemmusModels(raw string) ([]golemmusModelEntry, bool) {
	var list []golemmusModelEntry
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &list); err != nil {
		return nil, false
	}
	return list, true
}

func summarizeGolemmusModelsTool(item transcript.Item) string {
	if item.State == transcript.StateRunning || item.State == transcript.StateFailed {
		return "List models"
	}
	if list, ok := parseGolemmusModels(item.Tool.Result); ok {
		return fmt.Sprintf("List models (%d configured)", len(list))
	}
	return "List models"
}

func renderExpandedGolemmusModels(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	list, ok := parseGolemmusModels(item.Tool.Result)
	if !ok {
		return renderGenericExpandedToolBody(item, wrapWidth)
	}
	if len(list) == 0 {
		return []string{renderMutedDiffLine("No models configured.", wrapWidth, ascii)}
	}
	type provGroup struct {
		name   string
		models []golemmusModelEntry
	}
	var groups []provGroup
	idxMap := make(map[string]int)
	for _, m := range list {
		prov := m.Provider
		if prov == "" {
			prov = "Other"
		}
		idx, exists := idxMap[prov]
		if !exists {
			idx = len(groups)
			idxMap[prov] = idx
			groups = append(groups, provGroup{name: prov})
		}
		groups[idx].models = append(groups[idx].models, m)
	}

	provStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#93C5FD"))
	activeStyle := lipgloss.NewStyle().Bold(true)
	var out []string
	for _, g := range groups {
		hdr := truncateSingleLine(safeTranscriptText(g.name), wrapWidth)
		if !ascii {
			hdr = provStyle.Render(hdr)
		}
		out = append(out, hdr)
		for _, m := range g.models {
			marker := "  "
			if m.Active {
				marker = renderStatusCircle(statusColorSuccess) + " "
			}
			label := safeTranscriptText(m.Model)
			if m.Active && !ascii {
				label = activeStyle.Render(label)
			}
			out = append(out, truncateSingleLine("  "+marker+label, wrapWidth))
		}
	}
	return out
}

// --- 12. golemmus_agents ---

type golemmusAgentListEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Model       string `json:"model"`
	Active      bool   `json:"active"`
}

type golemmusAgentInspectEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Model       string `json:"model"`
	Prompt      string `json:"prompt"`
	Permissions []struct {
		Action   string `json:"action"`
		Resource string `json:"resource"`
		Effect   string `json:"effect"`
	} `json:"permissions"`
}

func summarizeGolemmusAgentsTool(item transcript.Item) string {
	name := toolArgString(parseToolArgsMap(item.Tool.Arguments), "name")
	if name != "" {
		return fmt.Sprintf("Inspect agent %q", safeTranscriptText(name))
	}
	if item.State == transcript.StateRunning || item.State == transcript.StateFailed {
		return "List agent profiles"
	}
	var list []golemmusAgentListEntry
	if json.Unmarshal([]byte(strings.TrimSpace(item.Tool.Result)), &list) == nil {
		return fmt.Sprintf("List agent profiles (%d)", len(list))
	}
	return "List agent profiles"
}

func renderExpandedGolemmusAgents(item transcript.Item, wrapWidth int) []string {
	ascii := lipgloss.ColorProfile() == termenv.Ascii
	trimmed := strings.TrimSpace(item.Tool.Result)
	if strings.HasPrefix(trimmed, "[") {
		var list []golemmusAgentListEntry
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return renderGenericExpandedToolBody(item, wrapWidth)
		}
		if len(list) == 0 {
			return []string{renderMutedDiffLine("No agent profiles found.", wrapWidth, ascii)}
		}
		nameStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#E2E8F0"))
		mutedStyle := lipgloss.NewStyle().Foreground(lipgloss.Color(diffMutedFg))
		out := make([]string, 0, len(list))
		for _, a := range list {
			marker := "  "
			if a.Active {
				marker = renderStatusCircle(statusColorSuccess) + " "
			}
			name := safeTranscriptText(a.Name)
			if !ascii {
				name = nameStyle.Render(name)
			}
			line := "  " + marker + name
			if a.Model != "" {
				m := "(" + safeTranscriptText(a.Model) + ")"
				if !ascii {
					m = mutedStyle.Render(m)
				}
				line += " " + m
			}
			if a.Description != "" {
				line += " — " + safeTranscriptText(a.Description)
			}
			out = append(out, truncateSingleLine(line, wrapWidth))
		}
		return out
	}

	var detail golemmusAgentInspectEntry
	if err := json.Unmarshal([]byte(trimmed), &detail); err != nil || detail.Name == "" {
		return renderGenericExpandedToolBody(item, wrapWidth)
	}
	var out []string
	var meta []string
	meta = append(meta, "Name: "+safeTranscriptText(detail.Name))
	if detail.Model != "" {
		meta = append(meta, "Model: "+safeTranscriptText(detail.Model))
	}
	out = append(out, renderMutedDiffLine(strings.Join(meta, "  ·  "), wrapWidth, ascii))
	if detail.Description != "" {
		out = append(out, truncateSingleLine("Description: "+safeTranscriptText(detail.Description), wrapWidth))
	}
	if len(detail.Permissions) > 0 {
		var perms []string
		for _, p := range detail.Permissions {
			perms = append(perms, fmt.Sprintf("%s %s(%s)", p.Effect, p.Action, p.Resource))
		}
		out = append(out, renderMutedDiffLine("Permissions: "+strings.Join(perms, ", "), wrapWidth, ascii))
	}
	if strings.TrimSpace(detail.Prompt) != "" {
		out = append(out, "")
		out = append(out, renderExpandedMarkdownTool(detail.Prompt, "", wrapWidth)...)
	}
	return out
}

// --- 13. golemmus_agents_md ---

func summarizeGolemmusAgentsMDTool() string {
	return "Read local AGENTS.md"
}
