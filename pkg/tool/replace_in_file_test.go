package tool_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestReplaceInFile(t *testing.T) {
	var _ tool.Tool = tool.NewReplaceInFile()
	if info := tool.NewReplaceInFile().Info(); info.Function.Name != "replace_in_file" {
		t.Fatalf("schema = %+v", info)
	}
	for _, test := range []struct {
		name, original, oldText, newText, want string
		wantError                              bool
	}{
		{"literal replacement", "hello $name\n", "$name", "世界", "hello 世界\n", false},
		{"delete text", "one two", " ", "", "onetwo", false},
		{"missing text", "unchanged", "missing", "replacement", "unchanged", true},
		{"duplicate text", "same same", "same", "other", "same same", true},
		{"overlapping text", "aaa", "aa", "b", "aaa", true},
		{"empty old text", "unchanged", "", "replacement", "unchanged", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "file.txt")
			if err := os.WriteFile(filename, []byte(test.original), 0750); err != nil {
				t.Fatal(err)
			}
			input, err := json.Marshal(map[string]string{
				"filename": filename,
				"old_text": test.oldText,
				"new_text": test.newText,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = tool.NewReplaceInFile().Use(context.Background(), string(input))
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, want error=%v", err, test.wantError)
			}
			got, err := os.ReadFile(filename)
			if err != nil || string(got) != test.want {
				t.Fatalf("file = %q, %v; want %q", got, err, test.want)
			}
			info, err := os.Stat(filename)
			if err != nil || info.Mode().Perm() != 0750 {
				t.Fatalf("permissions = %v, %v; want 0750", info, err)
			}
		})
	}
}

func TestReplaceInFileRejectsInvalidArgumentsAndTargets(t *testing.T) {
	for _, input := range []string{
		"{",
		`{}`,
		`{"filename":"file","old_text":"old"}`,
		`{"filename":"file","old_text":"old","new_text":null}`,
		`{"filename":"missing","old_text":"old","new_text":"new"}`,
	} {
		if _, err := tool.NewReplaceInFile().Use(context.Background(), input); err == nil {
			t.Errorf("accepted invalid input %s", input)
		}
	}

	dir := t.TempDir()
	filename := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(filename, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(filename, link); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{dir, link} {
		input, err := json.Marshal(map[string]string{"filename": target, "old_text": "old", "new_text": "new"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tool.NewReplaceInFile().Use(context.Background(), string(input)); err == nil {
			t.Errorf("accepted non-regular target %q", target)
		}
	}
	if got, err := os.ReadFile(filename); err != nil || string(got) != "old" {
		t.Fatalf("target changed after rejected operation: %q, %v", got, err)
	}
}
