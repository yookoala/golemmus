package tool_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yookoala/golemmus/pkg/tool"
)

func TestEdit(t *testing.T) {
	var _ tool.Tool = tool.NewEditFile()
	if info := tool.NewEditFile().Info(); info.Function.Name != "edit_file" {
		t.Fatalf("schema = %+v", info)
	}
	for _, test := range []struct {
		name, original, patch, want string
		wantError                   bool
	}{
		{"begin", "one\ntwo\nthree\n", "*** Begin Patch\n*** Update File: %s\n@@\n one\n-two\n+TWO\n three\n*** End Patch\n", "one\nTWO\nthree\n", false},
		{"no final newline", "one", "*** Begin Patch\n*** Update File: %s\n@@\n-one\n+two\n*** End Patch", "two", false},
		{"multiple hunks", "one\ntwo\nthree\n", "*** Begin Patch\n*** Update File: %s\n@@\n-one\n+ONE\n@@\n-three\n+THREE\n*** End Patch", "ONE\ntwo\nTHREE\n", false},
		{"anchor", "section\none\n", "*** Begin Patch\n*** Update File: %s\n@@ section\n-one\n+two\n*** End Patch", "section\ntwo\n", false},
		{"eof insertion", "one\n", "*** Begin Patch\n*** Update File: %s\n@@\n+two\n*** End of File\n*** End Patch", "one\ntwo\n", false},
		{"unified", "one\ntwo\n", "--- %s\n+++ %[1]s\n@@ -1,2 +1,2 @@\n one\n-two\n+TWO\n", "one\nTWO\n", false},
		{"unified header-like content", "-- heading\n", "--- %s\n+++ %[1]s\n@@ -1 +1 @@\n--- heading\n+++ heading\n", "++ heading\n", false},
		{"unified later mismatch", "one\ntwo\nthree\n", "--- %s\n+++ %[1]s\n@@ -1 +1 @@\n-one\n+ONE\n@@ -3 +3 @@\n-missing\n+THREE\n", "one\ntwo\nthree\n", true},
		{"unified multiple files", "one\n", "--- %s\n+++ %[1]s\n@@ -1 +1 @@\n-one\n+two\n--- %[1]s.other\n+++ %[1]s.other\n@@ -1 +1 @@\n-one\n+two\n", "one\n", true},
		{"mismatch", "one\n", "*** Begin Patch\n*** Update File: %s\n@@\n-missing\n+two\n*** End Patch", "one\n", true},
		{"later mismatch", "one\ntwo\n", "*** Begin Patch\n*** Update File: %s\n@@\n-one\n+ONE\n@@\n-missing\n+three\n*** End Patch", "one\ntwo\n", true},
		{"other path", "one\n", "*** Begin Patch\n*** Update File: %s.other\n@@\n-one\n+two\n*** End Patch", "one\n", true},
		{"ambiguous", "one\none\n", "*** Begin Patch\n*** Update File: %s\n@@\n-one\n+two\n*** End Patch", "one\none\n", true},
		{"delete", "one\n", "*** Begin Patch\n*** Delete File: %s\n*** End Patch", "one\n", true},
		{"rename", "one\n", "*** Begin Patch\n*** Update File: %s\n*** Move to: other\n@@\n-one\n+two\n*** End Patch", "one\n", true},
		{"unified mismatch", "one\n", "--- %s\n+++ %[1]s\n@@ -1 +1 @@\n-missing\n+two\n", "one\n", true},
		{"unified other path", "one\n", "--- %s\n+++ %[1]s.other\n@@ -1 +1 @@\n-one\n+two\n", "one\n", true},
		{"invalid", "one\n", "invalid %s", "one\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if strings.HasPrefix(test.name, "unified") {
				if _, err := exec.LookPath("patch"); err != nil {
					t.Skip("patch executable not installed")
				}
			}
			filename := filepath.Join(t.TempDir(), "file.txt")
			if err := os.WriteFile(filename, []byte(test.original), 0750); err != nil {
				t.Fatal(err)
			}
			input, err := json.Marshal(map[string]string{"filename": filename, "patch": fmt.Sprintf(test.patch, filename)})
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
		patch := fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-one\n+two\n*** End Patch", test.filename)
		input, err := json.Marshal(map[string]string{"filename": test.filename, "patch": patch})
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
	for _, input := range []string{"{", `{}`, `{"filename":""}`, `{"filename":"missing","patch":1}`, `{"filename":"missing","patch":""}`, `{"filename":"missing","patch":"invalid"}`} {
		if _, err := tool.NewEditFile().Use(context.Background(), input); err == nil {
			t.Fatalf("accepted invalid input %s", input)
		}
	}
}
