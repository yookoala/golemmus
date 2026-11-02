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

// Describe describes the intended skill call.
func (t *Skill) Describe(ctx context.Context, input string) string {
	_ = ctx
	name, ok := describeString(describeArgs(input), "name")
	if !ok {
		return "Use skill without name"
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

	content, readErr := os.ReadFile(skill.Path)
	if readErr != nil {
		return "", ErrorResponse{Message: fmt.Sprintf("error reading skill file: %s", readErr)}
	}

	return string(content), nil
}
