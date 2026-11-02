package tool

import (
	"context"
	"fmt"

	"github.com/tmc/langchaingo/llms"
)

// ListSkills lists all available skills.
type ListSkills struct {
	Dirs   []string
	Skills SkillInfos
}

// ListSkillsTool is an alias for ListSkills.
type ListSkillsTool = ListSkills

// NewListSkills creates a new ListSkills tool instance.
func NewListSkills(dirs ...string) *ListSkills {
	return &ListSkills{
		Dirs: dirs,
	}
}

// Info returns the function calling schema for ListSkills.
func (t *ListSkills) Info() llms.Tool {
	return llms.Tool{
		Type: "function",
		Function: &llms.FunctionDefinition{
			Name:        "list_skills",
			Description: "Lists all available skills.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
				"required":   []string{},
			},
		},
	}
}

// Describe describes the intended list_skills call.
func (t *ListSkills) Describe(ctx context.Context, input string) string {
	_ = ctx
	_ = input
	return "List available skills"
}

// Use executes the list_skills tool.
func (t *ListSkills) Use(ctx context.Context, input string) (any, error) {
	_, err := parseArgs(input)
	if err != nil {
		return "", err
	}
	if err := CheckCommandPermission(ctx, "list_skills", "*"); err != nil {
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

	if len(skills) == 0 {
		return "No skills found.", nil
	}

	res := "Available skills:\n"
	for name, skill := range skills {
		res += fmt.Sprintf("- %s: %s\n", name, skill.Description)
	}
	return res, nil
}
