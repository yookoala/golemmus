package tool_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestGlobSearch_Interface(t *testing.T) {
	var _ tool.Tool = tool.NewGlobSearch()

	gs := tool.NewGlobSearch()
	info := gs.Info()
	if info.Type != "function" {
		t.Errorf("expected type 'function', got %q", info.Type)
	}
	if info.Function == nil || info.Function.Name != "glob_search" {
		t.Errorf("expected function name 'glob_search', got %v", info.Function)
	}
}

func TestGlobSearch_Use(t *testing.T) {
	ctx := context.Background()
	gs := tool.NewGlobSearch()

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "file1.log"), []byte("log1"), 0644)
	os.WriteFile(filepath.Join(dir, "file2.log"), []byte("log2"), 0644)
	os.WriteFile(filepath.Join(dir, "file3.txt"), []byte("txt"), 0644)

	out, err := gs.Use(ctx, fmt.Sprintf(`{"pattern":%q}`, filepath.Join(dir, "*.log")))
	if err != nil {
		t.Fatalf("gs.Use failed: %v", err)
	}
	if !strings.Contains(out.(string), "file1.log") || !strings.Contains(out.(string), "file2.log") {
		t.Errorf("unexpected matches: %q", out)
	}
	if strings.Contains(out.(string), "file3.txt") {
		t.Errorf("unexpected file3.txt in matches: %q", out)
	}
}

func TestGlobSearch_Errors(t *testing.T) {
	ctx := context.Background()
	gs := tool.NewGlobSearch()

	tests := []struct {
		name string
		args string
	}{
		{"invalid JSON", `{invalid-json`},
		{"empty args", `{}`},
		{"missing pattern", `{"other":"value"}`},
		{"empty pattern", `{"pattern":""}`},
		{"no matches", `{"pattern":"/non/existent/dir/*.xyz"}`},
		{"malformed pattern", `{"pattern":"[-]"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := gs.Use(ctx, tt.args)
			if err == nil {
				t.Errorf("expected error for args %s", tt.args)
			}
		})
	}
}

func writeTestFiles(t *testing.T, root string, relPaths []string) {
	t.Helper()
	for _, rel := range relPaths {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(rel), 0644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

func parseLines(out any) []string {
	s := strings.TrimSpace(out.(string))
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func TestGlobSearch_DoublestarPatterns(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, []string{
		"main.go",
		".env",
		".github/workflows/ci.yml",
		".git/HEAD",
		".git/objects/abc",
		"folder/a.txt",
		"folder/sub/b.txt",
		"folder/sub/deep/c.txt",
		"pkg/a/b.go",
		"pkg/c.go",
		"a/b/x.txt",
		"a/c/d/b/x.txt",
		"a/c/d/b/y.md",
	})

	ctx := tool.WithWorkDir(context.Background(), dir)
	gs := tool.NewGlobSearch()

	t.Run("folder/**", func(t *testing.T) {
		out, err := gs.Use(ctx, `{"pattern":"folder/**"}`)
		if err != nil {
			t.Fatalf("folder/** failed: %v", err)
		}
		got := parseLines(out)
		want := []string{
			filepath.FromSlash("folder/a.txt"),
			filepath.FromSlash("folder/sub"),
			filepath.FromSlash("folder/sub/b.txt"),
			filepath.FromSlash("folder/sub/deep"),
			filepath.FromSlash("folder/sub/deep/c.txt"),
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("folder/** = %v, want %v", got, want)
		}
	})

	t.Run("**/*.go matches root and nested", func(t *testing.T) {
		out, err := gs.Use(ctx, `{"pattern":"**/*.go"}`)
		if err != nil {
			t.Fatalf("**/*.go failed: %v", err)
		}
		got := parseLines(out)
		want := []string{
			"main.go",
			filepath.FromSlash("pkg/a/b.go"),
			filepath.FromSlash("pkg/c.go"),
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("**/*.go = %v, want %v", got, want)
		}
	})

	t.Run("a/**/b/*.txt matches zero and multiple segments", func(t *testing.T) {
		out, err := gs.Use(ctx, `{"pattern":"a/**/b/*.txt"}`)
		if err != nil {
			t.Fatalf("a/**/b/*.txt failed: %v", err)
		}
		got := parseLines(out)
		want := []string{
			filepath.FromSlash("a/b/x.txt"),
			filepath.FromSlash("a/c/d/b/x.txt"),
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("a/**/b/*.txt = %v, want %v", got, want)
		}
	})

	t.Run("matches dotfiles and dotdirs but skips .git by default", func(t *testing.T) {
		out, err := gs.Use(ctx, `{"pattern":"**/*"}`)
		if err != nil {
			t.Fatalf("**/* failed: %v", err)
		}
		got := strings.Join(parseLines(out), "\n")
		if !strings.Contains(got, ".env") {
			t.Errorf("expected .env in matches, got:\n%s", got)
		}
		if !strings.Contains(got, filepath.FromSlash(".github/workflows/ci.yml")) {
			t.Errorf("expected .github/workflows/ci.yml in matches, got:\n%s", got)
		}
		if strings.Contains(got, ".git"+string(filepath.Separator)) || strings.Contains(got, "\n.git\n") || strings.HasPrefix(got, ".git\n") {
			t.Errorf("expected .git to be skipped by default, got:\n%s", got)
		}
	})

	t.Run("explicit .git/** matches inside .git", func(t *testing.T) {
		out, err := gs.Use(ctx, `{"pattern":".git/**"}`)
		if err != nil {
			t.Fatalf(".git/** failed: %v", err)
		}
		got := parseLines(out)
		want := []string{
			filepath.FromSlash(".git/HEAD"),
			filepath.FromSlash(".git/objects"),
			filepath.FromSlash(".git/objects/abc"),
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf(".git/** = %v, want %v", got, want)
		}
	})

	t.Run("malformed doublestar pattern returns error", func(t *testing.T) {
		if _, err := gs.Use(ctx, `{"pattern":"a/**/[-]"}`); err == nil {
			t.Fatal("expected error for malformed doublestar pattern")
		}
	})
}

func TestGlobSearch_DoublestarPermissions(t *testing.T) {
	dir := t.TempDir()
	writeTestFiles(t, dir, []string{
		"public/a.txt",
		"public/sub/b.txt",
		"private/secret.txt",
		"private/deep/hidden.txt",
	})

	ctx := tool.WithSecurityContext(context.Background(), &tool.SecurityContext{
		WorkDir: dir,
		Rules: []tool.PermissionRule{
			{Action: "glob_search", Resource: "**", Effect: tool.EffectAllow},
			{Action: "glob_search", Resource: "private", Effect: tool.EffectDeny},
			{Action: "glob_search", Resource: "private/**", Effect: tool.EffectDeny},
		},
	})
	gs := tool.NewGlobSearch()

	t.Run("prunes denied subdirectory", func(t *testing.T) {
		out, err := gs.Use(ctx, `{"pattern":"**/*.txt"}`)
		if err != nil {
			t.Fatalf("**/*.txt failed: %v", err)
		}
		got := parseLines(out)
		want := []string{
			filepath.FromSlash("public/a.txt"),
			filepath.FromSlash("public/sub/b.txt"),
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("**/*.txt = %v, want %v", got, want)
		}
	})

	t.Run("denies walking denied root directly", func(t *testing.T) {
		if _, err := gs.Use(ctx, `{"pattern":"private/**"}`); err == nil {
			t.Fatal("expected permission error for private/**")
		}
	})
}
