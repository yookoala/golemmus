package tool

import (
	"context"
	"fmt"
	"os"

	"github.com/tmc/langchaingo/llms"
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
			Description: "Executes a specific skill.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "The name of the skill to execute",
					},
				},
				"required": []string{"name"},
			},
		},
	}
}

// Use executes the skill tool.
func (t *Skill) Use(ctx context.Context, input string) (string, error) {
	_ = ctx
	args, err := parseArgs(input)
	if err != nil {
		return "", err
	}

	name, ok := args["name"].(string)
	if !ok || name == "" {
		return "", fmt.Errorf("Error: missing or invalid 'name' argument")
	}

	skills := t.Skills
	if skills == nil {
		dirs := t.Dirs
		if len(dirs) == 0 {
			dirs = DefaultSkillDirs()
		}
		skills, err = DiscoverSkills(dirs...)
		if err != nil {
			return "", fmt.Errorf("Error listing skills: %s", err.Error())
		}
	}

	skill, exists := skills[name]
	if !exists {
		return "", fmt.Errorf("Skill not found: %s", name)
	}

	content, readErr := os.ReadFile(skill.Path)
	if readErr != nil {
		return "", fmt.Errorf("Error reading skill file: %s", readErr.Error())
	}

	return string(content), nil
}
