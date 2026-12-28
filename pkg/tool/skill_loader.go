package tool

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/parser"
	"go.abhg.dev/goldmark/frontmatter"
)

// SkillInfo contains metadata about a discovered skill.
type SkillInfo struct {
	Name        string
	Description string
	Path        string
}

// BaseDir returns the directory containing the skill's SKILL.md file.
func (s SkillInfo) BaseDir() string {
	if s.Path == "" {
		return ""
	}
	return filepath.Dir(s.Path)
}

// SkillInfos is a map of skill names to SkillInfo.
type SkillInfos map[string]SkillInfo

func escapeXMLText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

func escapeXMLAttr(s string) string {
	s = escapeXMLText(s)
	s = strings.ReplaceAll(s, `"`, "&quot;")
	return s
}

// String implements the Stringer interface for SkillInfos to provide a
// deterministic XML catalog of available skills.
func (s SkillInfos) String() string {
	if len(s) == 0 {
		return ""
	}
	names := make([]string, 0, len(s))
	for name := range s {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	b.WriteString("<available_skills>\n")
	for _, name := range names {
		skill := s[name]
		b.WriteString("  <skill>\n")
		b.WriteString("    <name>")
		b.WriteString(escapeXMLText(name))
		b.WriteString("</name>\n")
		b.WriteString("    <description>")
		b.WriteString(escapeXMLText(strings.TrimSpace(skill.Description)))
		b.WriteString("</description>\n")
		if skill.Path != "" {
			b.WriteString("    <location>")
			b.WriteString(escapeXMLText(skill.Path))
			b.WriteString("</location>\n")
		}
		b.WriteString("  </skill>\n")
	}
	b.WriteString("</available_skills>")
	return b.String()
}

// SkillDirsForWorkdir returns the ordered skill discovery directories for a
// working directory in ascending precedence order (later entries override
// earlier ones):
//  1. $HOME/.agents/skills
//  2. $HOME/.claude/skills
//  3. $HOME/.config/golemmus/skills
//  4. <workDir>/.agents/skills
//  5. <workDir>/.claude/skills
//  6. <workDir>/.golemmus/skills
//
// Global roots are skipped if the user's home directory cannot be resolved.
// Duplicate cleaned paths (for example when workDir == $HOME) are deduplicated
// while preserving the higher-precedence (later) occurrence.
func SkillDirsForWorkdir(workDir string) []string {
	var raw []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		raw = append(raw,
			filepath.Join(home, ".agents", "skills"),
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".config", "golemmus", "skills"),
		)
	}
	if workDir != "" {
		raw = append(raw,
			filepath.Join(workDir, ".agents", "skills"),
			filepath.Join(workDir, ".claude", "skills"),
			filepath.Join(workDir, ".golemmus", "skills"),
		)
	}
	if len(raw) == 0 {
		return nil
	}

	cleaned := make([]string, len(raw))
	lastIdx := make(map[string]int, len(raw))
	for i, dir := range raw {
		c := filepath.Clean(dir)
		cleaned[i] = c
		lastIdx[c] = i
	}

	dirs := make([]string, 0, len(lastIdx))
	for i, c := range cleaned {
		if lastIdx[c] == i {
			dirs = append(dirs, c)
		}
	}
	return dirs
}

// DefaultSkillDirs returns the default directories searched for skills.
func DefaultSkillDirs() []string {
	return SkillDirsForWorkdir(".")
}

// DiscoverSkills searches the given directories for SKILL.md files.
// Symlinked skill directories are followed safely with cycle protection,
// discovered paths are normalized to absolute paths, and individual malformed
// SKILL.md files are skipped with a warning rather than aborting discovery.
func DiscoverSkills(dirs ...string) (skills SkillInfos, err error) {
	skills = make(SkillInfos)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		absRoot, absErr := filepath.Abs(dir)
		if absErr != nil {
			return nil, fmt.Errorf("error listing skills in %s: %w", dir, absErr)
		}
		info, statErr := os.Stat(absRoot)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				continue
			}
			return nil, fmt.Errorf("error listing skills in %s: %v", dir, statErr)
		}
		if !info.IsDir() {
			continue
		}
		visited := make(map[string]struct{})
		if walkErr := walkSkillDir(absRoot, visited, skills); walkErr != nil {
			return nil, fmt.Errorf("error listing skills in %s: %v", dir, walkErr)
		}
	}
	return skills, nil
}

func walkSkillDir(dir string, visited map[string]struct{}, skills SkillInfos) error {
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		canonical = filepath.Clean(dir)
	}
	if _, seen := visited[canonical]; seen {
		return nil
	}
	visited[canonical] = struct{}{}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		entryPath := filepath.Join(dir, name)
		isDir := entry.IsDir()
		if entry.Type()&os.ModeSymlink != 0 {
			targetInfo, statErr := os.Stat(entryPath)
			if statErr != nil {
				slog.Warn("skipping unreadable skill symlink", "path", entryPath, "error", statErr)
				continue
			}
			isDir = targetInfo.IsDir()
		}
		if isDir {
			if name == ".git" || name == "node_modules" {
				continue
			}
			if walkErr := walkSkillDir(entryPath, visited, skills); walkErr != nil {
				slog.Warn("skipping unreadable skill directory", "path", entryPath, "error", walkErr)
			}
			continue
		}
		if name != "SKILL.md" {
			continue
		}
		skill, parseErr := parseSkillFile(entryPath)
		if parseErr != nil {
			slog.Warn("skipping malformed skill file", "path", entryPath, "error", parseErr)
			continue
		}
		if skill == nil || strings.TrimSpace(skill.Name) == "" {
			slog.Warn("skipping skill file with empty name", "path", entryPath)
			continue
		}
		absPath, absErr := filepath.Abs(entryPath)
		if absErr == nil {
			skill.Path = absPath
		} else {
			skill.Path = entryPath
		}
		skills[skill.Name] = *skill
	}
	return nil
}

// stripSkillFrontmatter strips a leading YAML frontmatter block (--- ... ---)
// from a SKILL.md document, returning the markdown body.
func stripSkillFrontmatter(raw string) string {
	trimmed := strings.TrimPrefix(raw, "\uFEFF")
	if !strings.HasPrefix(trimmed, "---\n") && !strings.HasPrefix(trimmed, "---\r\n") {
		return raw
	}
	idx := strings.IndexByte(trimmed, '\n')
	if idx < 0 {
		return raw
	}
	rest := trimmed[idx+1:]
	for len(rest) > 0 {
		lineEnd := strings.IndexByte(rest, '\n')
		var line string
		if lineEnd < 0 {
			line = rest
			rest = ""
		} else {
			line = rest[:lineEnd]
			rest = rest[lineEnd+1:]
		}
		if strings.TrimRight(line, "\r") == "---" {
			return strings.TrimLeft(rest, "\r\n")
		}
	}
	return raw
}

func parseSkillFile(path string) (*SkillInfo, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	md := goldmark.New(
		goldmark.WithExtensions(&frontmatter.Extender{}),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
		),
	)

	var buf bytes.Buffer
	skill := &SkillInfo{}
	ctx := parser.NewContext()

	if err := md.Convert(content, &buf, parser.WithContext(ctx)); err != nil {
		return nil, fmt.Errorf("markdown parsing failed: %w", err)
	}

	metaData := frontmatter.Get(ctx)
	if metaData == nil {
		return nil, fmt.Errorf("malformed skill file '%s': frontmatter section (---) not found at the top of the file", path)
	}

	err = metaData.Decode(skill)
	if err != nil {
		return nil, fmt.Errorf("failed to decode frontmatter: %w", err)
	}

	return skill, nil
}
