package tool

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// ExtractSkillMentions scans prompt for @<skill-id> mentions matching loaded
// skills. It skips fenced code blocks and inline code spans, enforces token
// boundaries so emails and handles are ignored, and returns matched skill names
// deduplicated in first-appearance order.
func ExtractSkillMentions(prompt string, skills SkillInfos) []string {
	if prompt == "" || len(skills) == 0 {
		return nil
	}

	var matched []string
	seen := make(map[string]struct{})

	inFence := false
	var fenceChar byte
	fenceLen := 0

	n := len(prompt)
	i := 0
	atLineStart := true

	for i < n {
		// Check for fenced code block opener/closer at the start of a line.
		if atLineStart {
			j := i
			for j < n && (prompt[j] == ' ' || prompt[j] == '\t') {
				j++
			}
			if j < n && (prompt[j] == '`' || prompt[j] == '~') {
				ch := prompt[j]
				k := j
				for k < n && prompt[k] == ch {
					k++
				}
				runLen := k - j
				if !inFence && runLen >= 3 {
					// Backtick info strings cannot contain backticks in CommonMark.
					lineEnd := strings.IndexByte(prompt[k:], '\n')
					var infoStr string
					if lineEnd < 0 {
						infoStr = prompt[k:]
					} else {
						infoStr = prompt[k : k+lineEnd]
					}
					if ch != '`' || !strings.ContainsRune(infoStr, '`') {
						inFence = true
						fenceChar = ch
						fenceLen = runLen
						if lineEnd < 0 {
							break
						}
						i = k + lineEnd + 1
						atLineStart = true
						continue
					}
				} else if inFence && ch == fenceChar && runLen >= fenceLen {
					// Closing fence must only have optional spaces/tabs before EOL.
					m := k
					for m < n && (prompt[m] == ' ' || prompt[m] == '\t' || prompt[m] == '\r') {
						m++
					}
					if m == n || prompt[m] == '\n' {
						inFence = false
						if m < n {
							i = m + 1
						} else {
							i = n
						}
						atLineStart = true
						continue
					}
				}
			}
		}

		if inFence {
			if prompt[i] == '\n' {
				atLineStart = true
			} else {
				atLineStart = false
			}
			i++
			continue
		}

		// Skip inline code spans (`...`, ``...``, etc.).
		if prompt[i] == '`' {
			j := i
			for j < n && prompt[j] == '`' {
				j++
			}
			tickLen := j - i
			if closeEnd, ok := findClosingBackticks(prompt, j, tickLen); ok {
				atLineStart = closeEnd > 0 && prompt[closeEnd-1] == '\n'
				i = closeEnd
				continue
			}
			// No matching closing backticks; treat as literal text.
			atLineStart = false
			i = j
			continue
		}

		if prompt[i] == '@' && isMentionLeftBoundary(prompt, i) {
			start := i + 1
			end := start
			for end < n && isSkillMentionByte(prompt[end]) {
				end++
			}
			if end > start {
				// Avoid matching patterns like @foo@bar.com.
				if end < n && prompt[end] == '@' {
					atLineStart = false
					i = end
					continue
				}
				rawToken := prompt[start:end]
				if name, ok := matchSkillToken(rawToken, skills); ok {
					if _, exists := seen[name]; !exists {
						seen[name] = struct{}{}
						matched = append(matched, name)
					}
				}
				atLineStart = false
				i = end
				continue
			}
		}

		if prompt[i] == '\n' {
			atLineStart = true
		} else {
			atLineStart = false
		}
		i++
	}

	return matched
}

func findClosingBackticks(s string, from, tickLen int) (int, bool) {
	n := len(s)
	for i := from; i < n; {
		if s[i] == '`' {
			j := i
			for j < n && s[j] == '`' {
				j++
			}
			if j-i == tickLen {
				return j, true
			}
			i = j
			continue
		}
		i++
	}
	return 0, false
}

func isMentionLeftBoundary(s string, atIdx int) bool {
	if atIdx == 0 {
		return true
	}
	prev, _ := utf8.DecodeLastRuneInString(s[:atIdx])
	if unicode.IsSpace(prev) {
		return true
	}
	switch prev {
	case '(', '[', '{', '"', '\'':
		return true
	default:
		return false
	}
}

func isSkillMentionByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '-'
}

func matchSkillToken(token string, skills SkillInfos) (string, bool) {
	for token != "" {
		if _, ok := skills[token]; ok {
			return token, true
		}
		last := token[len(token)-1]
		if last == '.' || last == ',' || last == ';' || last == ':' || last == '!' || last == '?' || last == ')' || last == ']' || last == '}' || last == '"' || last == '\'' {
			token = token[:len(token)-1]
			continue
		}
		break
	}
	return "", false
}
