package executor

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ExpandLocalPath expands a leading ~ (~ or ~/) as well as $HOME / ${HOME}
// against the current user's home directory.
func ExpandLocalPath(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	sep := string(filepath.Separator)
	needsHome := raw == "~" ||
		strings.HasPrefix(raw, "~/") ||
		strings.HasPrefix(raw, "~"+sep) ||
		strings.Contains(raw, "$HOME") ||
		strings.Contains(raw, "${HOME}")
	if !needsHome {
		return raw, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if raw == "~" {
		return home, nil
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, "~"+sep) {
		expanded := filepath.Join(home, raw[2:])
		expanded = strings.ReplaceAll(expanded, "${HOME}", home)
		expanded = strings.ReplaceAll(expanded, "$HOME", home)
		return expanded, nil
	}
	expanded := strings.ReplaceAll(raw, "${HOME}", home)
	expanded = strings.ReplaceAll(expanded, "$HOME", home)
	return filepath.Clean(expanded), nil
}

// ListLocalPaths returns sorted local filesystem suggestions matching prefix,
// appending a trailing path separator to directory entries and preserving any
// leading ~, $HOME, ${HOME}, or ./ display prefix typed by the user.
func ListLocalPaths(prefix string, dirsOnly bool) (suggestions []string, exactExists bool, isDir bool, err error) {
	sep := string(filepath.Separator)
	listContents := prefix == "" ||
		prefix == "~" ||
		prefix == "$HOME" ||
		prefix == "${HOME}" ||
		strings.HasSuffix(prefix, sep) ||
		strings.HasSuffix(prefix, "/")

	lookup := prefix
	if lookup == "" {
		lookup = "."
	}
	expanded, err := ExpandLocalPath(lookup)
	if err != nil {
		return nil, false, false, err
	}
	if expanded == "" {
		expanded = "."
	}

	info, statErr := os.Stat(expanded)
	if statErr != nil && !os.IsNotExist(statErr) {
		return nil, false, false, statErr
	}
	if statErr == nil {
		isDir = info.IsDir()
		if dirsOnly {
			exactExists = isDir
		} else {
			exactExists = true
		}
	}

	dir, base := expanded, ""
	if !listContents {
		dir, base = filepath.Dir(expanded), filepath.Base(expanded)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		if os.IsNotExist(readErr) || (statErr == nil && !isDir) {
			return nil, exactExists, isDir, nil
		}
		return nil, exactExists, isDir, readErr
	}

	home, _ := os.UserHomeDir()
	homeDisplayPrefix := ""
	switch {
	case strings.HasPrefix(prefix, "${HOME}"):
		homeDisplayPrefix = "${HOME}"
	case strings.HasPrefix(prefix, "$HOME"):
		homeDisplayPrefix = "$HOME"
	case strings.HasPrefix(prefix, "~"):
		homeDisplayPrefix = "~"
	}
	keepDotSlash := strings.HasPrefix(prefix, "./") || strings.HasPrefix(prefix, "."+sep)

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), base) {
			continue
		}
		entryPath := filepath.Join(dir, entry.Name())
		entryIsDir := entry.IsDir()
		if !entryIsDir && entry.Type()&os.ModeSymlink != 0 {
			if targetInfo, err := os.Stat(entryPath); err == nil && targetInfo.IsDir() {
				entryIsDir = true
			}
		}
		if dirsOnly && !entryIsDir {
			continue
		}

		display := entryPath
		if homeDisplayPrefix != "" && home != "" {
			if rel, relErr := filepath.Rel(home, entryPath); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+sep) {
				if rel == "." {
					display = homeDisplayPrefix
				} else {
					display = homeDisplayPrefix + sep + rel
				}
			}
		} else if keepDotSlash && !filepath.IsAbs(display) && !strings.HasPrefix(display, "."+sep) && !strings.HasPrefix(display, "./") {
			display = "." + sep + display
		}
		if entryIsDir && !strings.HasSuffix(display, sep) {
			display += sep
		}
		suggestions = append(suggestions, display)
	}
	sort.Strings(suggestions)
	return suggestions, exactExists, isDir, nil
}

// CompleteLocalPath performs bash-style longest-common-prefix completion across
// suggestions, appending a trailing separator when a single directory matches.
func CompleteLocalPath(prefix string, suggestions []string) string {
	if len(suggestions) == 0 {
		return prefix
	}
	sep := string(filepath.Separator)
	if len(suggestions) == 1 {
		single := suggestions[0]
		if !strings.HasSuffix(single, sep) && !strings.HasSuffix(single, "/") {
			if expanded, err := ExpandLocalPath(single); err == nil {
				if info, statErr := os.Stat(expanded); statErr == nil && info.IsDir() {
					single += sep
				}
			}
		}
		if len(single) > len(prefix) && strings.HasPrefix(single, prefix) {
			return single
		}
		return prefix
	}
	common := suggestions[0]
	for _, candidate := range suggestions[1:] {
		common = longestCommonPrefix(common, candidate)
		if len(common) <= len(prefix) {
			return prefix
		}
	}
	if len(common) > len(prefix) && strings.HasPrefix(common, prefix) {
		return common
	}
	return prefix
}

func longestCommonPrefix(a, b string) string {
	ra, rb := []rune(a), []rune(b)
	limit := len(ra)
	if len(rb) < limit {
		limit = len(rb)
	}
	i := 0
	for i < limit && ra[i] == rb[i] {
		i++
	}
	return string(ra[:i])
}
