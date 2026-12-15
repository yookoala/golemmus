package hub

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yookoala/golemmus/pkg/wire"
)

// ListLocalDirs lists subdirectories of params.Path on the local (hub) host.
// Empty Path defaults to the user's $HOME (falling back to cwd, then "/").
// Symlinks that resolve to directories are included; dotfiles are hidden unless
// params.ShowHidden is true.
func ListLocalDirs(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		if cwd, cwdErr := os.Getwd(); cwdErr == nil && cwd != "" {
			home = cwd
		} else {
			home = string(os.PathSeparator)
		}
	}
	if canonicalHome, evalErr := filepath.EvalSymlinks(home); evalErr == nil && canonicalHome != "" {
		home = canonicalHome
	}

	target := strings.TrimSpace(params.Path)
	if target == "" {
		target = home
	} else {
		expanded, expErr := expandHomeDir(target)
		if expErr != nil {
			return wire.HubDirsResult{}, expErr
		}
		target = expanded
	}
	absPath, err := filepath.Abs(target)
	if err != nil {
		return wire.HubDirsResult{}, fmt.Errorf("resolve directory %q: %w", params.Path, err)
	}
	resolved := filepath.Clean(absPath)
	if evalPath, evalErr := filepath.EvalSymlinks(resolved); evalErr == nil && evalPath != "" {
		resolved = evalPath
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return wire.HubDirsResult{}, fmt.Errorf("cannot access %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return wire.HubDirsResult{}, fmt.Errorf("%q is not a directory", resolved)
	}

	dirEntries, err := os.ReadDir(resolved)
	if err != nil {
		return wire.HubDirsResult{}, fmt.Errorf("cannot read directory %q: %w", resolved, err)
	}

	entries := make([]wire.HubDirEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		name := de.Name()
		hidden := strings.HasPrefix(name, ".")
		if hidden && !params.ShowHidden {
			continue
		}
		fullPath := filepath.Join(resolved, name)
		isDir := de.IsDir()
		if !isDir && (de.Type()&os.ModeSymlink != 0) {
			if st, statErr := os.Stat(fullPath); statErr == nil && st.IsDir() {
				isDir = true
			}
		}
		if !isDir {
			continue
		}
		entries = append(entries, wire.HubDirEntry{
			Name:   name,
			Path:   fullPath,
			Hidden: hidden,
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		li := strings.ToLower(entries[i].Name)
		lj := strings.ToLower(entries[j].Name)
		if li != lj {
			return li < lj
		}
		return entries[i].Name < entries[j].Name
	})

	parent := filepath.Dir(resolved)
	if parent == resolved {
		parent = ""
	}
	return wire.HubDirsResult{
		Path:    resolved,
		Parent:  parent,
		Home:    home,
		Entries: entries,
	}, nil
}

// handleHubDirs serves wire.MethodHubDirs on any authenticated connection
// without requiring an attached session.
func (h *Hub) handleHubDirs(request wire.Request) (any, string) {
	var params wire.HubDirsParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	result, err := ListLocalDirs(params)
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", request.Method, err)
	}
	return result, ""
}
