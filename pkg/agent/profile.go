package agent

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/yookoala/golemmus/pkg/tool"
	"gopkg.in/yaml.v3"
)

type AgentProfile struct {
	Name        string
	Description string
	Model       string
	Permissions []tool.PermissionRule
	Prompt      string
	FilePath    string
}

type AgentProfileError struct {
	FilePath string
	Line     int
	Column   int
	Message  string
	lines    []string
}

func (e *AgentProfileError) Error() string { return e.FormatDiagnostic() }

func (e *AgentProfileError) FormattedSnippet() string {
	if e == nil || len(e.lines) == 0 {
		return ""
	}
	line := e.Line
	if line < 1 {
		line = 1
	}
	if line > len(e.lines) {
		line = len(e.lines)
	}
	column := e.Column
	if column < 1 {
		column = 1
	}
	start, end := max(1, line-2), min(len(e.lines), line+2)
	width := len(strconv.Itoa(end))
	var output strings.Builder
	for number := start; number <= end; number++ {
		fmt.Fprintf(&output, "%*d | %s\n", width, number, e.lines[number-1])
		if number == line {
			fmt.Fprintf(&output, "%s | %s^\n", strings.Repeat(" ", width), strings.Repeat(" ", column-1))
		}
	}
	return strings.TrimSuffix(output.String(), "\n")
}

func (e *AgentProfileError) FormatDiagnostic() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s:%d:%d: %s\n%s", e.FilePath, e.Line, e.Column, e.Message, e.FormattedSnippet())
}

type AgentProfileEntry struct {
	Name    string
	Profile *AgentProfile
	Err     *AgentProfileError
}

type agentProfileFrontmatter struct {
	Description string                `yaml:"description"`
	Model       string                `yaml:"model"`
	Permissions []tool.PermissionRule `yaml:"permissions"`
}

func DefaultAgentDirs(workDir string) []string {
	home, _ := os.UserHomeDir()
	return []string{
		filepath.Join(home, ".config", "golemmus", "agents"),
		filepath.Join(workDir, ".golemmus", "agents"),
	}
}

func ParseAgentProfile(filePath string, content []byte) (*AgentProfile, error) {
	lines := splitProfileLines(content)
	if len(lines) == 0 || lines[0] != "---" {
		return nil, newProfileError(filePath, lines, 1, 1, "missing opening --- frontmatter delimiter")
	}
	closing := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			closing = i
			break
		}
	}
	if closing < 0 {
		line := len(lines)
		column := len([]rune(lines[line-1])) + 1
		return nil, newProfileError(filePath, lines, line, column, "missing closing --- frontmatter delimiter")
	}
	frontmatter := strings.Join(lines[1:closing], "\n")
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &document); err != nil {
		line, column := yamlErrorLocation(err.Error(), strings.Split(frontmatter, "\n"))
		return nil, newProfileError(filePath, lines, line+1, column, err.Error())
	}
	if line, column, message := unknownProfileField(&document); message != "" {
		return nil, newProfileError(filePath, lines, line+1, column, message)
	}
	var config agentProfileFrontmatter
	decoder := yaml.NewDecoder(strings.NewReader(frontmatter))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		line, column := yamlErrorLocation(err.Error(), strings.Split(frontmatter, "\n"))
		return nil, newProfileError(filePath, lines, line+1, column, err.Error())
	}
	if line, column, message := invalidPermission(&document, config.Permissions); message != "" {
		return nil, newProfileError(filePath, lines, line+1, column, message)
	}
	name := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	body := strings.TrimSpace(strings.Join(lines[closing+1:], "\n"))
	return &AgentProfile{
		Name: name, Description: config.Description, Model: config.Model,
		Permissions: config.Permissions, Prompt: body, FilePath: filePath,
	}, nil
}

func DiscoverAgentProfiles(dirs ...string) []AgentProfileEntry {
	entries := make(map[string]AgentProfileEntry)
	for _, dir := range dirs {
		files, err := os.ReadDir(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				slog.Warn("unable to read agent profile directory", "path", dir, "error", err)
			}
			continue
		}
		for _, file := range files {
			if file.IsDir() || filepath.Ext(file.Name()) != ".md" {
				continue
			}
			name := strings.TrimSuffix(file.Name(), ".md")
			path := filepath.Join(dir, file.Name())
			content, readErr := os.ReadFile(path)
			if readErr != nil {
				profileErr := newProfileError(path, nil, 1, 1, readErr.Error())
				entries[name] = AgentProfileEntry{Name: name, Err: profileErr}
				slog.Warn("unable to read agent profile", "path", path, "error", readErr)
				continue
			}
			profile, parseErr := ParseAgentProfile(path, content)
			if parseErr != nil {
				profileErr := parseErr.(*AgentProfileError)
				entries[name] = AgentProfileEntry{Name: name, Err: profileErr}
				slog.Warn("invalid agent profile", "path", path, "error", parseErr)
				continue
			}
			entries[name] = AgentProfileEntry{Name: name, Profile: profile}
		}
	}
	result := make([]AgentProfileEntry, 0, len(entries))
	for _, entry := range entries {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func splitProfileLines(content []byte) []string {
	lines := strings.Split(string(content), "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}

func newProfileError(filePath string, lines []string, line, column int, message string) *AgentProfileError {
	return &AgentProfileError{FilePath: filePath, Line: line, Column: column, Message: message, lines: lines}
}

func unknownProfileField(document *yaml.Node) (line, column int, message string) {
	if len(document.Content) == 0 {
		return 0, 0, ""
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode {
		return root.Line, root.Column, "agent frontmatter must be a mapping"
	}
	allowed := map[string]bool{"description": true, "model": true, "permissions": true}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if !allowed[key.Value] {
			return key.Line, key.Column, fmt.Sprintf("unknown frontmatter field %q", key.Value)
		}
		if key.Value == "permissions" && value.Kind == yaml.SequenceNode {
			for _, rule := range value.Content {
				if rule.Kind != yaml.MappingNode {
					return rule.Line, rule.Column, "permission entry must be a mapping"
				}
				for j := 0; j+1 < len(rule.Content); j += 2 {
					field := rule.Content[j]
					if field.Value != "action" && field.Value != "resource" && field.Value != "effect" {
						return field.Line, field.Column, fmt.Sprintf("unknown permission field %q", field.Value)
					}
				}
			}
		}
	}
	return 0, 0, ""
}

func invalidPermission(document *yaml.Node, rules []tool.PermissionRule) (line, column int, message string) {
	var nodes []*yaml.Node
	if len(document.Content) > 0 {
		root := document.Content[0]
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value == "permissions" && root.Content[i+1].Kind == yaml.SequenceNode {
				nodes = root.Content[i+1].Content
				break
			}
		}
	}
	for i, rule := range rules {
		if rule.Effect != tool.EffectAllow && rule.Effect != tool.EffectDeny {
			line, column := permissionValueLocation(nodes, i, "effect")
			return line, column, "effect must be allow or deny"
		}
		knownAction := rule.Action == "*" || rule.Action == "read" || rule.Action == "edit" || rule.Action == "write" || rule.Action == "shell" || rule.Action == "subagent"
		for _, name := range []string{"read", "write_file", "edit_file", "append_file", "delete_file", "glob_search", "grep", "find", "git", "bash", "bash_inspect", "bash_terminate", "skill", "list_skills", "subagent_spawn", "subagent_send", "subagent_inspect", "subagent_terminate", "golemmus_models", "golemmus_agents", "golemmus_agents_md"} {
			knownAction = knownAction || rule.Action == name
		}
		if !knownAction || strings.TrimSpace(rule.Action) == "" {
			line, column := permissionValueLocation(nodes, i, "action")
			return line, column, "action must be a known tool, action group, or *"
		}
		if strings.TrimSpace(rule.Resource) == "" {
			line, column := permissionValueLocation(nodes, i, "resource")
			return line, column, "resource must not be empty"
		}
	}
	return 0, 0, ""
}

func permissionValueLocation(nodes []*yaml.Node, index int, field string) (int, int) {
	if index < len(nodes) {
		rule := nodes[index]
		for i := 0; i+1 < len(rule.Content); i += 2 {
			if rule.Content[i].Value == field {
				return rule.Content[i+1].Line, rule.Content[i+1].Column
			}
		}
		return rule.Line, rule.Column
	}
	return 1, 1
}

func yamlErrorLocation(message string, lines []string) (line, column int) {
	line = 1
	if index := strings.Index(message, "line "); index >= 0 {
		value := message[index+len("line "):]
		if end := strings.IndexByte(value, ':'); end >= 0 {
			if parsed, err := strconv.Atoi(value[:end]); err == nil {
				line = parsed
			}
		}
	}
	if quoteLine, quoteColumn, flowLine, flowColumn := unclosedYAMLToken(lines); quoteLine > 0 {
		return quoteLine, quoteColumn
	} else if flowLine > 0 && (strings.Contains(message, "expected") || strings.Contains(message, "end of stream")) {
		return flowLine, flowColumn
	}
	if line > len(lines) {
		line = len(lines)
	}
	column = 1
	if line > 0 && len(lines) >= line {
		text := []rune(lines[line-1])
		for i, char := range text {
			if char == ':' {
				column = i + 2
				for column <= len(text) && strings.ContainsRune(" \t", text[column-1]) {
					column++
				}
				return line, column
			}
			if !strings.ContainsRune(" \t", char) {
				column = i + 1
				break
			}
		}
	}
	return line, column
}

func unclosedYAMLToken(lines []string) (quoteLine, quoteColumn, flowLine, flowColumn int) {
	type position struct{ line, column int }
	var quote rune
	var quotePosition position
	type flowToken struct {
		char rune
		position
	}
	var stack []flowToken
	for lineIndex, line := range lines {
		runes := []rune(line)
		for i := 0; i < len(runes); i++ {
			char := runes[i]
			if quote != 0 {
				if quote == '"' && char == '\\' {
					i++
					continue
				}
				if char == quote {
					if quote == '\'' && i+1 < len(runes) && runes[i+1] == quote {
						i++
						continue
					}
					quote = 0
				}
				continue
			}
			if char == '#' && (i == 0 || runes[i-1] == ' ' || runes[i-1] == '\t') {
				break
			}
			if char == '\'' || char == '"' {
				previous := i - 1
				for previous >= 0 && (runes[previous] == ' ' || runes[previous] == '\t') {
					previous--
				}
				if previous >= 0 && runes[previous] != ':' && runes[previous] != '[' && runes[previous] != '{' && runes[previous] != ',' && runes[previous] != '-' {
					continue
				}
				quote = char
				quotePosition = position{lineIndex + 1, i + 1}
				continue
			}
			if char == '[' || char == '{' {
				stack = append(stack, flowToken{char: char, position: position{lineIndex + 1, i + 1}})
			} else if char == ']' || char == '}' {
				if len(stack) > 0 && ((stack[len(stack)-1].char == '[' && char == ']') || (stack[len(stack)-1].char == '{' && char == '}')) {
					stack = stack[:len(stack)-1]
				}
			}
		}
	}
	if quote != 0 {
		return quotePosition.line, quotePosition.column, 0, 0
	}
	if len(stack) > 0 {
		last := stack[len(stack)-1].position
		return 0, 0, last.line, last.column
	}
	return 0, 0, 0, 0
}
