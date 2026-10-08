package tool_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestEdit(t *testing.T) {
	var _ tool.Tool = tool.NewEditFile()
	if info := tool.NewEditFile().Info(); info.Function.Name != "edit_file" {
		t.Fatalf("schema = %+v", info)
	}
	for _, test := range []struct {
		name, original, oldText, newText, want string
		wantError                              bool
	}{
		{"literal replacement", "hello $name\n", "$name", "world", "hello world\n", false},
		{"multiline replacement", "one\ntwo\nthree\n", "two\n", "TWO\n", "one\nTWO\nthree\n", false},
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
			input, err := json.Marshal(map[string]string{"filename": filename, "old_text": test.oldText, "new_text": test.newText})
			if err != nil {
				t.Fatal(err)
			}
			_, err = tool.NewEditFile().Use(context.Background(), string(input))
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, want error=%v", err, test.wantError)
			}
			got, err := os.ReadFile(filename)
			if err != nil || string(got) != test.want {
				t.Fatalf("file = %q, %v; want %q", got, err, test.want)
			}
			info, err := os.Stat(filename)
			if err != nil || info.Mode().Perm() != 0750 {
				t.Fatalf("permissions changed: %v, %v", info, err)
			}
		})
	}
}

func TestEditRejectsCanceledAndNonRegularTargets(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(filename, []byte("one\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(filename, link); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		ctx      context.Context
		filename string
	}{{ctx, filename}, {context.Background(), dir}, {context.Background(), link}} {
		input, err := json.Marshal(map[string]string{"filename": test.filename, "old_text": "one", "new_text": "two"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tool.NewEditFile().Use(test.ctx, string(input)); err == nil {
			t.Fatalf("accepted canceled or non-regular edit of %q", test.filename)
		}
	}
	got, err := os.ReadFile(filename)
	if err != nil || string(got) != "one\n" {
		t.Fatalf("original changed: %q, %v", got, err)
	}
}

func TestEditInvalidArguments(t *testing.T) {
	for _, input := range []string{"{", `{}`, `{"filename":""}`, `{"filename":"missing","old_text":"old"}`, `{"filename":"missing","old_text":"old","new_text":null}`, `{"filename":"missing","old_text":"","new_text":"new"}`} {
		if _, err := tool.NewEditFile().Use(context.Background(), input); err == nil {
			t.Fatalf("accepted invalid input %s", input)
		}
	}
}
