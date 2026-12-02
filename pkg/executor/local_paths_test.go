package executor_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/yookoala/golemmus/pkg/executor"
)

func TestExpandListAndCompleteLocalPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	someapp := filepath.Join(home, ".config", "someapp")
	confD := filepath.Join(someapp, "conf.d")
	if err := os.MkdirAll(confD, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(someapp, "config.json")
	if err := os.WriteFile(cfgFile, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	notesFile := filepath.Join(someapp, "notes.txt")
	if err := os.WriteFile(notesFile, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	// ExpandLocalPath: ~, ~/, $HOME/, ${HOME}/
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"~", home},
		{"~/.config/someapp/config.json", cfgFile},
		{"$HOME/.config/someapp/config.json", cfgFile},
		{"${HOME}/.config/someapp/config.json", cfgFile},
		{"/etc/hosts", "/etc/hosts"},
	} {
		got, err := executor.ExpandLocalPath(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ExpandLocalPath(%q) = %q, %v; want %q, nil", tc.raw, got, err, tc.want)
		}
	}

	// ListLocalPaths with ~/ prefix and dirsOnly == false
	allItems, exact, isDir, err := executor.ListLocalPaths("~/.config/someapp/", false)
	if err != nil {
		t.Fatalf("ListLocalPaths(~/.config/someapp/, false): %v", err)
	}
	if !exact || !isDir {
		t.Fatalf("exact=%v isDir=%v; want true, true", exact, isDir)
	}
	wantAll := []string{
		"~/.config/someapp/conf.d/",
		"~/.config/someapp/config.json",
		"~/.config/someapp/notes.txt",
	}
	if !reflect.DeepEqual(allItems, wantAll) {
		t.Fatalf("ListLocalPaths all = %#v, want %#v", allItems, wantAll)
	}

	// ListLocalPaths with $HOME/ prefix and dirsOnly == true
	onlyDirs, exact, isDir, err := executor.ListLocalPaths("$HOME/.config/someapp/", true)
	if err != nil || !exact || !isDir {
		t.Fatalf("ListLocalPaths($HOME/..., true) = %v, %v, %v, %v", onlyDirs, exact, isDir, err)
	}
	wantDirs := []string{"$HOME/.config/someapp/conf.d/"}
	if !reflect.DeepEqual(onlyDirs, wantDirs) {
		t.Fatalf("ListLocalPaths dirsOnly = %#v, want %#v", onlyDirs, wantDirs)
	}

	// Exact file match check
	_, exactFile, fileIsDir, err := executor.ListLocalPaths("~/.config/someapp/config.json", false)
	if err != nil || !exactFile || fileIsDir {
		t.Fatalf("exact file check = exact:%v isDir:%v err:%v; want true, false, nil", exactFile, fileIsDir, err)
	}

	// CompleteLocalPath: ambiguous prefix ("conf" matches both "conf.d/" and "config.json")
	confSuggestions, _, _, err := executor.ListLocalPaths("~/.config/someapp/conf", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := executor.CompleteLocalPath("~/.config/someapp/conf", confSuggestions); got != "~/.config/someapp/conf" {
		t.Fatalf("CompleteLocalPath(ambiguous conf) = %q, want unchanged %q", got, "~/.config/someapp/conf")
	}

	// CompleteLocalPath: unique file prefix ("config" -> "config.json")
	configSuggestions, _, _, err := executor.ListLocalPaths("~/.config/someapp/config", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := executor.CompleteLocalPath("~/.config/someapp/config", configSuggestions); got != "~/.config/someapp/config.json" {
		t.Fatalf("CompleteLocalPath(unique config) = %q, want %q", got, "~/.config/someapp/config.json")
	}

	// CompleteLocalPath: unique directory prefix ("conf." -> "conf.d/")
	confDirSuggestions, _, _, err := executor.ListLocalPaths("~/.config/someapp/conf.", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := executor.CompleteLocalPath("~/.config/someapp/conf.", confDirSuggestions); got != "~/.config/someapp/conf.d/" {
		t.Fatalf("CompleteLocalPath(unique dir) = %q, want %q", got, "~/.config/someapp/conf.d/")
	}
}
