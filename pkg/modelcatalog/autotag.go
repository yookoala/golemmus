package modelcatalog

import (
	"regexp"
	"strings"
)

// trailingQuantRe matches a trailing quantization or format segment separated
// by ':', '-', '_', or '.'. Original casing is preserved in capture group 1.
var trailingQuantRe = regexp.MustCompile(`(?i)[\-:_.](Q\d+(?:_K(?:_[SMLX]+)?|_\d+)?|IQ\d+_[A-Z0-9]+|UD_[A-Z0-9_]+|F\d+|BF\d+|FP\d+|GGUF|MLX|IMAT|TQ\d+\.\d+)$`)

// AutoTags derives heuristic tags (quant, vendor, uncensored) from a served
// model ID. Returns nil when nothing matches.
func AutoTags(modelID string) map[string]string {
	id := strings.TrimSpace(modelID)
	if id == "" {
		return nil
	}

	var tags map[string]string
	set := func(k, v string) {
		if tags == nil {
			tags = make(map[string]string, 3)
		}
		tags[k] = v
	}

	if m := trailingQuantRe.FindStringSubmatch(id); len(m) == 2 {
		set("quant", m[1])
	}

	if idx := strings.IndexByte(id, '/'); idx > 0 {
		set("vendor", id[:idx])
	}

	lower := strings.ToLower(id)
	if strings.Contains(lower, "uncensored") || strings.Contains(lower, "abliterated") {
		set("uncensored", "true")
	}

	return tags
}
