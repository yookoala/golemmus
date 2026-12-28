package tool_test

import (
	"reflect"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestExtractSkillMentions(t *testing.T) {
	skills := tool.SkillInfos{
		"code-review": {Name: "code-review"},
		"deploy.v2":   {Name: "deploy.v2"},
		"lint_go":     {Name: "lint_go"},
	}

	tests := []struct {
		name   string
		prompt string
		want   []string
	}{
		{
			name:   "empty prompt",
			prompt: "",
			want:   nil,
		},
		{
			name:   "start of prompt and mid-sentence",
			prompt: "@code-review please check this and run @lint_go.",
			want:   []string{"code-review", "lint_go"},
		},
		{
			name:   "deduplicates preserving first-appearance order",
			prompt: "Use @lint_go, then @code-review, then @lint_go again.",
			want:   []string{"lint_go", "code-review"},
		},
		{
			name:   "punctuation boundaries and dotted skill name",
			prompt: "Run (@deploy.v2), [@code-review], \"@lint_go\"!",
			want:   []string{"deploy.v2", "code-review", "lint_go"},
		},
		{
			name:   "dotted skill followed by sentence period",
			prompt: "Please apply @deploy.v2.",
			want:   []string{"deploy.v2"},
		},
		{
			name:   "ignores emails and unknown handles",
			prompt: "Email alice@code-review.com or ping @alice or @code-review@example.com",
			want:   nil,
		},
		{
			name:   "skips inline code spans",
			prompt: "Do not run `@code-review` or ``@lint_go`` here, only @deploy.v2",
			want:   []string{"deploy.v2"},
		},
		{
			name:   "skips fenced backtick and tilde code blocks",
			prompt: "Before @lint_go\n```md\n@code-review\n```\n~~~\n@deploy.v2\n~~~\nAfter",
			want:   []string{"lint_go"},
		},
		{
			name:   "unclosed backtick does not swallow later mention",
			prompt: "Typo ` here then @code-review",
			want:   []string{"code-review"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tool.ExtractSkillMentions(tc.prompt, skills)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ExtractSkillMentions(%q) = %v, want %v", tc.prompt, got, tc.want)
			}
		})
	}
}
