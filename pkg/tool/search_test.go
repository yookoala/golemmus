package tool

import (
	"reflect"
	"strings"
	"testing"
)

func TestTokenizeIdentifierText(t *testing.T) {
	cases := []struct {
		input string
		want  []string
	}{
		{"github_create_pull_request", []string{"github", "create", "pull", "request"}},
		{"createPullRequest", []string{"create", "pull", "request"}},
		{"HTTPServerStatus", []string{"http", "server", "status"}},
		{"kebab-case-tool", []string{"kebab", "case", "tool"}},
		{"mcp__github__list_issues", []string{"mcp", "github", "list", "issues"}},
		{"mcp:slack/post.message", []string{"mcp", "slack", "post", "message"}},
		{"", nil},
	}
	for _, tc := range cases {
		got := tokenizeIdentifierText(tc.input)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("tokenizeIdentifierText(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestParseDirectSelect(t *testing.T) {
	names, ok := ParseDirectSelect("select: git, subagent_spawn , git , find ")
	if !ok {
		t.Fatal("expected ParseDirectSelect to match")
	}
	want := []string{"git", "subagent_spawn", "find"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("ParseDirectSelect = %v, want %v", names, want)
	}

	if _, ok := ParseDirectSelect("SELECT:git"); !ok {
		t.Fatal("expected case-insensitive SELECT: prefix to match")
	}
	if _, ok := ParseDirectSelect("search git"); ok {
		t.Fatal("non-select query should not match")
	}
}

func TestSearchBM25RankingAndFieldWeights(t *testing.T) {
	docs := []ToolSearchDoc{
		{
			Name:        "bash_inspect",
			Source:      "builtin",
			Description: "Inspect a running background bash command and check output",
			ParamText:   "job_id identifier of background job",
		},
		{
			Name:        "github_create_pull_request",
			Source:      "mcp:github",
			Description: "Open a new pull request on a repository",
			ParamText:   "title body head base branch",
		},
		{
			Name:        "subagent_spawn",
			Source:      "subagent",
			Description: "Spawn a child agent to handle a delegated task",
			ParamText:   "prompt description agent model background",
		},
		{
			Name:        "git",
			Source:      "builtin",
			Description: "Run git commands like status, diff, log, and commit",
			ParamText:   "args subcommand",
		},
	}

	// Natural language query matches bash_inspect first.
	matches := SearchBM25(docs, "inspect running background command", 5)
	if len(matches) == 0 || matches[0].Name != "bash_inspect" {
		t.Fatalf("BM25 'inspect running background command' = %+v, want bash_inspect first", matches)
	}

	// Identifier splitting matches snake_case name.
	matches = SearchBM25(docs, "pull request", 5)
	if len(matches) == 0 || matches[0].Name != "github_create_pull_request" {
		t.Fatalf("BM25 'pull request' = %+v, want github_create_pull_request first", matches)
	}

	// Source field matching.
	matches = SearchBM25(docs, "mcp github", 5)
	if len(matches) == 0 || matches[0].Name != "github_create_pull_request" {
		t.Fatalf("BM25 'mcp github' = %+v, want github_create_pull_request first", matches)
	}

	// Name weight (3.0) beats description-only match.
	nameVsDesc := []ToolSearchDoc{
		{Name: "alpha", Description: "run git status and git diff"},
		{Name: "git", Description: "version control"},
	}
	matches = SearchBM25(nameVsDesc, "git", 5)
	if len(matches) != 2 || matches[0].Name != "git" {
		t.Fatalf("BM25 name weight ranking = %+v, want git first", matches)
	}

	// Limit truncation.
	matches = SearchBM25(docs, "background", 1)
	if len(matches) != 1 {
		t.Fatalf("BM25 limit=1 returned %d matches", len(matches))
	}
}

func TestSearchRegexRankingErrorsAndLengthGuard(t *testing.T) {
	docs := []ToolSearchDoc{
		{Name: "subagent_spawn", Source: "subagent", Description: "Spawn a subagent"},
		{Name: "subagent_inspect", Source: "subagent", Description: "Inspect a subagent"},
		{Name: "bash_inspect", Source: "builtin", Description: "Inspect bash job"},
		{Name: "git", Source: "builtin", Description: "Manage git repositories"},
		{Name: "notes", Source: "builtin", Description: "Mentions git in description only"},
	}

	matches, err := SearchRegex(docs, "subagent_.*", 5)
	if err != nil {
		t.Fatalf("SearchRegex subagent_.*: %v", err)
	}
	if len(matches) != 2 || matches[0].Name != "subagent_inspect" || matches[1].Name != "subagent_spawn" {
		t.Fatalf("SearchRegex subagent_.* = %+v", matches)
	}

	// Name match ranks above description-only match.
	matches, err = SearchRegex(docs, "git", 5)
	if err != nil {
		t.Fatalf("SearchRegex git: %v", err)
	}
	if len(matches) != 2 || matches[0].Name != "git" || matches[1].Name != "notes" {
		t.Fatalf("SearchRegex git = %+v, want git before notes", matches)
	}

	// Case-insensitive by default.
	matches, err = SearchRegex(docs, "BASH_INSPECT", 5)
	if err != nil || len(matches) != 1 || matches[0].Name != "bash_inspect" {
		t.Fatalf("SearchRegex case-insensitive = %+v, err=%v", matches, err)
	}

	// Invalid syntax returns error.
	if _, err := SearchRegex(docs, "[unclosed", 5); err == nil {
		t.Fatal("expected error for invalid regex syntax")
	}

	// Pattern > 200 chars rejected.
	longPattern := strings.Repeat("a", MaxRegexPatternLength+1)
	if _, err := SearchRegex(docs, longPattern, 5); err == nil || !strings.Contains(err.Error(), "200") {
		t.Fatalf("expected length guard error, got %v", err)
	}
}
