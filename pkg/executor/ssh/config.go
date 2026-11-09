package ssh

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/yookoala/golemmus/pkg/db"
)

type HostEntry struct {
	Alias        string
	HostName     string
	User         string
	IdentityFile string
}

func (e HostEntry) EffectiveHost() string {
	if e.Alias != "" {
		return e.Alias
	}
	return e.HostName
}

func (e HostEntry) Label(nickname string) string {
	return db.FormatExecutorLabel(e.Alias, e.User, nickname)
}

type configBlock struct {
	patterns     []string
	hostName     string
	user         string
	identityFile string
}

func ParseConfig(r io.Reader) ([]HostEntry, error) {
	scanner := bufio.NewScanner(r)
	blocks := make([]configBlock, 0)
	var current *configBlock
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line := strings.TrimSpace(stripConfigComment(scanner.Text()))
		if line == "" {
			continue
		}
		key, value, ok := splitConfigDirective(line)
		if !ok {
			continue
		}
		key = strings.ToLower(key)
		values := configWords(value)
		if key == "host" {
			if len(values) == 0 {
				return nil, fmt.Errorf("parse SSH config line %d: Host requires at least one pattern", lineNumber)
			}
			block := configBlock{patterns: values}
			blocks = append(blocks, block)
			current = &blocks[len(blocks)-1]
			continue
		}
		if current == nil || len(values) == 0 {
			continue
		}
		switch key {
		case "hostname":
			if current.hostName == "" {
				current.hostName = values[0]
			}
		case "user":
			if current.user == "" {
				current.user = values[0]
			}
		case "identityfile":
			if current.identityFile == "" {
				current.identityFile = values[0]
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read SSH config: %w", err)
	}

	defaults := configBlock{}
	for _, block := range blocks {
		if len(block.patterns) == 1 && block.patterns[0] == "*" {
			if defaults.user == "" {
				defaults.user = block.user
			}
			if defaults.identityFile == "" {
				defaults.identityFile = block.identityFile
			}
		}
	}

	entries := make([]HostEntry, 0)
	indexes := make(map[string]int)
	for _, block := range blocks {
		for _, pattern := range block.patterns {
			if strings.ContainsAny(pattern, "*?!") {
				continue
			}
			index, exists := indexes[pattern]
			if !exists {
				index = len(entries)
				indexes[pattern] = index
				entries = append(entries, HostEntry{Alias: pattern})
			}
			entry := &entries[index]
			if entry.HostName == "" {
				entry.HostName = block.hostName
			}
			if entry.User == "" {
				entry.User = block.user
			}
			if entry.IdentityFile == "" {
				entry.IdentityFile = block.identityFile
			}
		}
	}
	for i := range entries {
		if entries[i].User == "" {
			entries[i].User = defaults.user
		}
		if entries[i].IdentityFile == "" {
			entries[i].IdentityFile = defaults.identityFile
		}
	}
	return entries, nil
}

func LoadUserConfig() ([]HostEntry, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find user home directory: %w", err)
	}
	path := filepath.Join(home, ".ssh", "config")
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open SSH config %q: %w", path, err)
	}
	defer file.Close()
	return ParseConfig(file)
}

func FilterHints(entries []HostEntry, query string) []HostEntry {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return append([]HostEntry(nil), entries...)
	}
	type rankedEntry struct {
		entry HostEntry
		rank  int
	}
	ranked := make([]rankedEntry, 0, len(entries))
	for _, entry := range entries {
		fields := []string{entry.Alias, entry.HostName, entry.User}
		rank := 2
		for _, field := range fields {
			field = strings.ToLower(field)
			if strings.HasPrefix(field, query) {
				rank = 0
				break
			}
			if strings.Contains(field, query) && rank > 1 {
				rank = 1
			}
		}
		if rank < 2 {
			ranked = append(ranked, rankedEntry{entry: entry, rank: rank})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].rank < ranked[j].rank })
	filtered := make([]HostEntry, len(ranked))
	for i := range ranked {
		filtered[i] = ranked[i].entry
	}
	return filtered
}

func stripConfigComment(line string) string {
	var quote rune
	escaped := false
	for i, character := range line {
		if escaped {
			escaped = false
			continue
		}
		if character == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if character == quote {
				quote = 0
			}
			continue
		}
		if character == '\'' || character == '"' {
			quote = character
		} else if character == '#' {
			return line[:i]
		}
	}
	return line
}

func splitConfigDirective(line string) (key, value string, ok bool) {
	index := strings.IndexFunc(line, func(r rune) bool { return r == '=' || r == ' ' || r == '\t' })
	if index < 0 {
		return strings.TrimSpace(line), "", true
	}
	key = strings.TrimSpace(line[:index])
	value = strings.TrimSpace(line[index:])
	if strings.HasPrefix(value, "=") {
		value = strings.TrimSpace(value[1:])
	} else {
		value = strings.TrimSpace(strings.TrimLeft(value, "= \t"))
	}
	return key, value, key != ""
}

func configWords(value string) []string {
	words := make([]string, 0)
	for index := 0; index < len(value); {
		for index < len(value) && (value[index] == ' ' || value[index] == '\t') {
			index++
		}
		if index == len(value) {
			break
		}
		quote := byte(0)
		if value[index] == '\'' || value[index] == '"' {
			quote = value[index]
			index++
		}
		var word strings.Builder
		for index < len(value) {
			char := value[index]
			if char == '\\' && quote != '\'' && index+1 < len(value) {
				index++
				word.WriteByte(value[index])
				index++
				continue
			}
			if quote != 0 {
				if char == quote {
					quote = 0
					index++
					break
				}
				word.WriteByte(char)
				index++
				continue
			}
			if char == ' ' || char == '\t' {
				break
			}
			word.WriteByte(char)
			index++
		}
		if quote != 0 {
			return nil
		}
		words = append(words, word.String())
	}
	return words
}
