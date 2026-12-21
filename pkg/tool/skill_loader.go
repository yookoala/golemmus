package tool

import (
	"bytes"
	"fmt"
	"html/template"
	"os"
	"path/filepath"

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

// SkillInfos is a map of skill names to SkillInfo.
type SkillInfos map[string]SkillInfo

var availableSkillsTemplate = `<available_skills>
{{- range $name, $skill := . }}
  <skill>
	<name>{{ $name }}</name>
	<description>{{ $skill.Description }}</description>
  </skill>
{{- end }}
</available_skills>`

// String implements the Stringer interface for SkillInfos to provide a string representation of the skills.
func (s SkillInfos) String() string {
	var buf bytes.Buffer
	template.Must(template.New("availableSkills").Parse(availableSkillsTemplate)).Execute(&buf, s)
	return buf.String()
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
func DiscoverSkills(dirs ...string) (skills SkillInfos, err error) {
	skills = make(SkillInfos)
	for _, dir := range dirs {
		err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			if info.Name() == "SKILL.md" {
				skill, err := parseSkillFile(path)
				if err != nil {
					return err
				}
				skill.Path = path
				if skill != nil {
					skills[skill.Name] = *skill
				}
			}
			return nil
		})

		if err != nil {
			if os.IsNotExist(err) {
				err = nil
				continue
			}
			err = fmt.Errorf("error listing skills in %s: %v", dir, err)
			return
		}
	}
	return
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
