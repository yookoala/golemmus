package agent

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

type SkillInfo struct {
	Name        string
	Description string
	Path        string
}

type SkillInfos map[string]SkillInfo

var availableSkillsTemplate = `<available_skills>
{{- range $name, $skill := . }}
  <skill>
	<name>{{ $name }}</name>
	<description>{{ $skill.Description }}</description>
  </skill>
{{- end }}
</available_skills>`

// String implements the Stringer interface for Skills to provide a string representation of the skills.
//
// Converts the skill map into OpenCode compatible xml format of
// available skills listing.
//
// Reference: https://opencode.ai/docs/skills/
func (s SkillInfos) String() string {
	var buf bytes.Buffer
	template.Must(template.New("availableSkills").Parse(availableSkillsTemplate)).Execute(&buf, s)
	return buf.String()
}

func ListSkills(dirs ...string) (skills SkillInfos, err error) {
	// Find all SKILL.md in the provided directories and return a
	// list of Skill structs. Folders are listed from most general
	// to most specific, so that more specific skills can override
	// more general ones. For example, if a skill is defined in both
	// the "skills" and "skills/custom" directories, the one in
	// "skills/custom" will take precedence.
	skills = make(SkillInfos)
	for _, dir := range dirs {
		// Find all SKILL.md files in the directory and its subdirectories.
		err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			if info.Name() == "SKILL.md" {
				// Read the skill file and parse it into a Skill struct.
				skill, err := parseSkillFile(path)
				if err != nil {
					return err
				}

				// Set the path of the skill to the full path of the SKILL.md file.
				skill.Path = path
				if skill != nil {
					skills[skill.Name] = *skill
				}
			}
			return nil
		})

		if err != nil {
			if os.IsNotExist(err) {
				// If skill not found, simply return without error
				err = nil // reset error to prevent false error reporting
				continue
			}
			// Show other errors
			err = fmt.Errorf("error listing skills in %s: %v", dir, err)
			return
		}
	}
	return
}

func parseSkillFile(path string) (*SkillInfo, error) {
	// Read the file and parse it into a Skill struct.
	// The file is expected to be in Markdown format, with the first
	// line being the skill name, the second line being the description,
	// and any subsequent lines being metadata in the form of key: value.
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	// Use goldmark to parse the markdown metadata only.
	md := goldmark.New(
		goldmark.WithExtensions(&frontmatter.Extender{}),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
		),
	)

	var buf bytes.Buffer
	skill := &SkillInfo{}
	ctx := parser.NewContext()

	// Convert Markdown. Must pass the context to Convert for frontmatter to capture data
	if err := md.Convert(content, &buf, parser.WithContext(ctx)); err != nil {
		return nil, fmt.Errorf("markdown parsing failed: %w", err)
	}

	metaData := frontmatter.Get(ctx)

	// Error: Fences are missing or malformed
	if metaData == nil {
		return nil, fmt.Errorf("malformed skill file '%s': frontmatter section (---) not found at the top of the file", path)
	}

	// Decode the frontmatter into the Skill struct
	err = metaData.Decode(skill)
	if err != nil {
		return nil, fmt.Errorf("failed to decode frontmatter: %w", err)
	}

	return skill, nil
}
