package tool

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tmc/langchaingo/llms"
)

const (
	maxSkillListedFiles = 30
	maxSkillFileBytes   = 512 * 1024
)

// Skill executes a specific skill.
type Skill struct {
	Dirs   []string
	Skills SkillInfos
}

// SkillTool is an alias for Skill.
type SkillTool = Skill

// NewSkill creates a new Skill tool instance.
func NewSkill(dirs ...string) *Skill {
	return &Skill{
		Dirs: dirs,
	}
}

// Info returns the function calling schema for Skill.
func (t *Skill) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "skill",
			Description: "Load a skill's instructions by name, or read a bundled file from the skill's directory (such as references/, scripts/, or assets/) by providing both 'name' and 'file'.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "The name of the skill to load",
					},
					"file": map[string]any{
						"type":        "string",
						"description": "Optional path of a bundled file inside the skill's directory to read (relative to the skill's base directory, e.g. 'references/guide.md', or an absolute path within that base directory)",
					},
				},
				"required": []string{"name"},
			},
		},
	}
}

// Describe describes the intended skill call.
func (t *Skill) Describe(ctx context.Context, input string) string {
	_ = ctx
	args := describeArgs(input)
	name, ok := describeString(args, "name")
	if !ok {
		return "Use skill without name"
	}
	if file, hasFile := describeString(args, "file"); hasFile {
		return fmt.Sprintf("Read file %q from skill %q", file, name)
	}
	return fmt.Sprintf("Use skill %q", name)
}

// Use executes the skill tool.
func (t *Skill) Use(ctx context.Context, input string) (any, error) {
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	name, ok := args["name"].(string)
	if !ok || name == "" {
		return "", ErrorResponse{Message: "missing or invalid 'name' argument"}
	}
	if err := CheckCommandPermission(ctx, "skill", name); err != nil {
		return "", ErrorResponse{Message: err.Error()}
	}

	skills := t.Skills
	if skills == nil {
		dirs := t.Dirs
		if len(dirs) == 0 {
			dirs = DefaultSkillDirs()
		}
		skills, err = DiscoverSkills(dirs...)
		if err != nil {
			return "", ErrorResponse{Message: fmt.Sprintf("error listing skills: %s", err)}
		}
	}

	skill, exists := skills[name]
	if !exists {
		return "", ErrorResponse{Message: fmt.Sprintf("skill not found: %s", name)}
	}

	if rawFile, hasFile := args["file"]; hasFile && rawFile != nil {
		filePath, ok := rawFile.(string)
		if !ok {
			return "", ErrorResponse{Message: "invalid 'file' argument: must be a string"}
		}
		if strings.TrimSpace(filePath) != "" {
			content, readErr := ReadSkillFile(skill, filePath)
			if readErr != nil {
				return "", ErrorResponse{Message: readErr.Error()}
			}
			return content, nil
		}
	}

	formatted, formatErr := FormatSkillContent(skill)
	if formatErr != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error reading skill file: %s", formatErr)}
	}

	return formatted, nil
}

// FormatSkillContent reads a skill's SKILL.md, strips its YAML frontmatter,
// and wraps it in <skill_content> with base directory metadata, sub-file usage
// guidance, and a deterministic listing of bundled files.
func FormatSkillContent(skill SkillInfo) (string, error) {
	raw, err := os.ReadFile(skill.Path)
	if err != nil {
		return "", err
	}
	body := strings.TrimSpace(stripSkillFrontmatter(string(raw)))
	baseDir := skill.BaseDir()
	if baseDir != "" {
		if absBase, absErr := filepath.Abs(baseDir); absErr == nil {
			baseDir = absBase
		}
	}
	files, truncated := listSkillFiles(baseDir, maxSkillListedFiles)

	var b strings.Builder
	b.WriteString("<skill_content name=\"")
	b.WriteString(escapeXMLAttr(skill.Name))
	b.WriteString("\">\n")
	b.WriteString("# Skill: ")
	b.WriteString(skill.Name)
	b.WriteString("\n\n")
	if body != "" {
		b.WriteString(body)
		b.WriteString("\n\n")
	}
	if baseDir != "" {
		b.WriteString("Base directory for this skill: ")
		b.WriteString(baseDir)
		b.WriteString("\n")
		b.WriteString("Relative paths in this skill (e.g., references/, scripts/, assets/) are relative to this base directory.\n")
		fmt.Fprintf(&b, "To read a bundled file from this skill (especially in sandbox or remote executors), call the `skill` tool with `name` and `file` (e.g., `skill(name=%q, file=\"references/guide.md\")`).\n", skill.Name)
	}
	if len(files) > 0 {
		b.WriteString("\n<skill_files>\n")
		for _, f := range files {
			b.WriteString("<file>")
			b.WriteString(escapeXMLText(f))
			b.WriteString("</file>\n")
		}
		if truncated {
			fmt.Fprintf(&b, "<!-- showing first %d files; additional files exist in this skill directory -->\n", maxSkillListedFiles)
		}
		b.WriteString("</skill_files>\n")
	}
	b.WriteString("</skill_content>")
	return b.String(), nil
}

// listSkillFiles returns up to maxFiles relative POSIX paths for bundled files
// inside baseDir, excluding SKILL.md, .git, node_modules, and hidden VCS dirs.
// The returned slice is sorted deterministically; truncated is true if more
// files exist than maxFiles.
func listSkillFiles(baseDir string, maxFiles int) ([]string, bool) {
	if baseDir == "" || maxFiles <= 0 {
		return nil, false
	}
	evalBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return nil, false
	}
	var all []string
	visited := make(map[string]struct{})
	var walk func(curDir, relPrefix string)
	walk = func(curDir, relPrefix string) {
		canonical, err := filepath.EvalSymlinks(curDir)
		if err != nil {
			canonical = filepath.Clean(curDir)
		}
		if _, seen := visited[canonical]; seen {
			return
		}
		visited[canonical] = struct{}{}

		entries, err := os.ReadDir(curDir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			name := entry.Name()
			entryPath := filepath.Join(curDir, name)
			rel := name
			if relPrefix != "" {
				rel = relPrefix + "/" + name
			}
			isDir := entry.IsDir()
			if entry.Type()&os.ModeSymlink != 0 {
				evalTarget, symErr := filepath.EvalSymlinks(entryPath)
				if symErr != nil || !isStrictSubpath(evalBase, evalTarget) {
					continue
				}
				info, statErr := os.Stat(evalTarget)
				if statErr != nil {
					continue
				}
				isDir = info.IsDir()
			}
			if isDir {
				if name == ".git" || name == ".hg" || name == ".svn" || name == "node_modules" {
					continue
				}
				walk(entryPath, rel)
				continue
			}
			if relPrefix == "" && name == "SKILL.md" {
				continue
			}
			all = append(all, rel)
		}
	}
	walk(baseDir, "")
	sort.Strings(all)
	if len(all) > maxFiles {
		return all[:maxFiles], true
	}
	return all, false
}

// ReadSkillFile reads a bundled file from inside skill.BaseDir().
// It accepts either a path relative to skill.BaseDir() or an absolute path
// strictly inside skill.BaseDir(), rejects path traversal and symlink escapes,
// and enforces a 512 KiB size limit.
func ReadSkillFile(skill SkillInfo, filePath string) (string, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return "", fmt.Errorf("file path must not be empty")
	}
	baseDir := skill.BaseDir()
	if baseDir == "" {
		return "", fmt.Errorf("skill %q has no base directory", skill.Name)
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve skill base directory: %w", err)
	}
	evalBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", fmt.Errorf("cannot resolve skill base directory: %w", err)
	}

	var candidate string
	if filepath.IsAbs(filePath) {
		candidate = filepath.Clean(filePath)
	} else {
		candidate = filepath.Join(absBase, filepath.FromSlash(filePath))
	}

	if !isStrictSubpath(absBase, candidate) && !isStrictSubpath(evalBase, candidate) {
		return "", fmt.Errorf("skill file path %q escapes skill base directory", filePath)
	}

	evalTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("error reading skill file %q: %w", filePath, err)
	}
	if !isStrictSubpath(evalBase, evalTarget) {
		return "", fmt.Errorf("skill file path %q escapes skill base directory via symlink", filePath)
	}

	info, err := os.Stat(evalTarget)
	if err != nil {
		return "", fmt.Errorf("error reading skill file %q: %w", filePath, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("skill file %q is a directory", filePath)
	}
	if info.Size() > maxSkillFileBytes {
		return "", fmt.Errorf("skill file %q exceeds maximum size of %d bytes (%d bytes)", filePath, maxSkillFileBytes, info.Size())
	}

	f, err := os.Open(evalTarget)
	if err != nil {
		return "", fmt.Errorf("error reading skill file %q: %w", filePath, err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxSkillFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("error reading skill file %q: %w", filePath, err)
	}
	if len(data) > maxSkillFileBytes {
		return "", fmt.Errorf("skill file %q exceeds maximum size of %d bytes", filePath, maxSkillFileBytes)
	}
	return string(data), nil
}

func isStrictSubpath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}
