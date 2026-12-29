package modelcatalog

import "strings"

// MatchGlob reports whether id matches pattern using case-insensitive glob
// semantics where '*' matches any sequence of characters (including '/' and
// ':'). No other metacharacters are interpreted; a pattern without '*' is an
// exact case-insensitive match.
func MatchGlob(pattern, id string) bool {
	p := strings.ToLower(pattern)
	s := strings.ToLower(id)

	pi, si := 0, 0
	starIdx := -1
	matchIdx := 0

	for si < len(s) {
		if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if pi < len(p) && p[pi] == s[si] {
			pi++
			si++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}

	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}
