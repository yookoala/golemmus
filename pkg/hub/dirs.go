package hub

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

// resolveHubHome returns the canonical home directory of the hub host user,
// falling back to cwd and then "/".
func resolveHubHome() string {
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
	return home
}

// resolveHubDirPath expands home/"~", resolves symlinks, and verifies that the
// resulting path exists and is a directory. Empty rawPath defaults to home.
func resolveHubDirPath(rawPath, home string) (string, error) {
	target := strings.TrimSpace(rawPath)
	if target == "" {
		target = home
	} else {
		expanded, expErr := expandHomeDir(target)
		if expErr != nil {
			return "", expErr
		}
		target = expanded
	}
	absPath, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve directory %q: %w", rawPath, err)
	}
	resolved := filepath.Clean(absPath)
	if evalPath, evalErr := filepath.EvalSymlinks(resolved); evalErr == nil && evalPath != "" {
		resolved = evalPath
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("cannot access %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", resolved)
	}
	return resolved, nil
}

// ListLocalDirs lists subdirectories of params.Path on the local (hub) host.
// Empty Path defaults to the user's $HOME (falling back to cwd, then "/").
// Symlinks that resolve to directories are included; dotfiles are hidden unless
// params.ShowHidden is true.
func ListLocalDirs(params wire.HubDirsParams) (wire.HubDirsResult, error) {
	home := resolveHubHome()
	resolved, err := resolveHubDirPath(params.Path, home)
	if err != nil {
		return wire.HubDirsResult{}, err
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

// CreateLocalDir creates a single child directory named params.Name inside
// params.Parent on the local (hub) host. Empty Parent defaults to $HOME.
// Only a single directory name is allowed (rejecting empty, ".", "..", path
// separators, and NUL bytes).
func CreateLocalDir(params wire.HubMkdirParams) (wire.HubMkdirResult, error) {
	home := resolveHubHome()
	parent, err := resolveHubDirPath(params.Parent, home)
	if err != nil {
		return wire.HubMkdirResult{}, err
	}

	name := strings.TrimSpace(params.Name)
	if name == "" {
		return wire.HubMkdirResult{}, fmt.Errorf("directory name cannot be empty")
	}
	if name == "." || name == ".." {
		return wire.HubMkdirResult{}, fmt.Errorf("invalid directory name %q", name)
	}
	if strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, '\x00') {
		return wire.HubMkdirResult{}, fmt.Errorf("directory name %q must be a single folder name", name)
	}

	target := filepath.Join(parent, name)
	if err := os.Mkdir(target, 0o755); err != nil {
		return wire.HubMkdirResult{}, fmt.Errorf("create directory %q: %w", name, err)
	}

	created := filepath.Clean(target)
	if evalPath, evalErr := filepath.EvalSymlinks(created); evalErr == nil && evalPath != "" {
		created = evalPath
	}
	return wire.HubMkdirResult{Path: created}, nil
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

// handleHubMkdir serves wire.MethodHubMkdir on any authenticated connection
// without requiring an attached session.
func (h *Hub) handleHubMkdir(request wire.Request) (any, string) {
	var params wire.HubMkdirParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}
	result, err := CreateLocalDir(params)
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", request.Method, err)
	}
	return result, ""
}

// handleHubRecentDirs serves wire.MethodHubRecentDirs on any authenticated
// connection without requiring an attached session. It aggregates non-empty
// conversation sessions by canonical directory, skips directories that no
// longer exist on disk, and sorts running -> active -> newest -> path.
func (h *Hub) handleHubRecentDirs(request wire.Request) (any, string) {
	home := resolveHubHome()
	database := h.sup.database()
	if database == nil {
		return wire.HubRecentDirsResult{
			Home:        home,
			Directories: []wire.HubRecentDir{},
		}, ""
	}
	listed, err := database.ListConversationSessions("")
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", request.Method, err)
	}

	visible := make([]db.ConversationSession, 0, len(listed))
	for _, row := range listed {
		if !sessionHasContent(row.History, row.Transcript, row.Queue) {
			continue
		}
		visible = append(visible, row)
	}
	infos := h.sup.listSessions(visible)

	byDir := make(map[string]*wire.HubRecentDir)
	statOK := make(map[string]bool)
	for _, info := range infos {
		rawDir := strings.TrimSpace(info.Directory)
		if rawDir == "" {
			continue
		}
		dir := filepath.Clean(rawDir)
		if evalPath, evalErr := filepath.EvalSymlinks(dir); evalErr == nil && evalPath != "" {
			dir = evalPath
		}
		exists, checked := statOK[dir]
		if !checked {
			st, statErr := os.Stat(dir)
			exists = statErr == nil && st.IsDir()
			statOK[dir] = exists
		}
		if !exists {
			continue
		}

		title := strings.TrimSpace(info.Title)
		if title == "" {
			title = strings.TrimSpace(info.Preview)
		}

		entry, ok := byDir[dir]
		if !ok {
			entry = &wire.HubRecentDir{
				Path:        dir,
				LastUsedAt:  info.UpdatedAt,
				LatestTitle: title,
			}
			byDir[dir] = entry
		} else if info.UpdatedAt.After(entry.LastUsedAt) {
			entry.LastUsedAt = info.UpdatedAt
			if title != "" {
				entry.LatestTitle = title
			}
		} else if entry.LatestTitle == "" && title != "" {
			entry.LatestTitle = title
		}

		entry.SessionCount++
		switch info.State {
		case wire.SessionStateRunning:
			entry.RunningCount++
			entry.ActiveCount++
		case wire.SessionStateAttached:
			entry.ActiveCount++
		}
	}

	result := make([]wire.HubRecentDir, 0, len(byDir))
	for _, entry := range byDir {
		result = append(result, *entry)
	}
	sort.Slice(result, func(i, j int) bool {
		iRunning := result[i].RunningCount > 0
		jRunning := result[j].RunningCount > 0
		if iRunning != jRunning {
			return iRunning
		}
		iActive := result[i].ActiveCount > 0
		jActive := result[j].ActiveCount > 0
		if iActive != jActive {
			return iActive
		}
		if !result[i].LastUsedAt.Equal(result[j].LastUsedAt) {
			return result[i].LastUsedAt.After(result[j].LastUsedAt)
		}
		return result[i].Path < result[j].Path
	})

	return wire.HubRecentDirsResult{
		Home:        home,
		Directories: result,
	}, ""
}
