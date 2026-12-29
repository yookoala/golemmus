package modelcatalog

import (
	"sort"
	"strings"
)

func tagRank(key string) int {
	switch key {
	case "quant":
		return 0
	case "vendor":
		return 1
	case "uncensored":
		return 2
	default:
		return 3
	}
}

func isTruthyTagValue(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}

// SortTagKeys returns the keys of tags in canonical display order:
// quant (0) > vendor (1) > uncensored (2) > everything else (3, alphabetical).
func SortTagKeys(tags map[string]string) []string {
	if len(tags) == 0 {
		return nil
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		ri, rj := tagRank(keys[i]), tagRank(keys[j])
		if ri != rj {
			return ri < rj
		}
		return keys[i] < keys[j]
	})
	return keys
}

// FormatTagSummary renders tags in canonical order joined by " · ".
// quant and vendor render verbatim; uncensored renders the literal word
// "uncensored" when truthy (and is skipped otherwise); all other tags render
// as "key=value".
func FormatTagSummary(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	keys := SortTagKeys(tags)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := strings.TrimSpace(tags[k])
		switch k {
		case "quant", "vendor":
			if v != "" {
				parts = append(parts, v)
			}
		case "uncensored":
			if isTruthyTagValue(v) {
				parts = append(parts, "uncensored")
			}
		default:
			if v != "" {
				parts = append(parts, k+"="+v)
			}
		}
	}
	return strings.Join(parts, " · ")
}
