package modelcatalog

import "testing"

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern string
		id      string
		want    bool
	}{
		// Exact match (no wildcard)
		{"gpt-4o", "gpt-4o", true},
		{"gpt-4o", "GPT-4O", true},
		{"gpt-4o", "gpt-4o-mini", false},
		// Prefix / suffix
		{"gemma-4-12B*", "gemma-4-12b-it", true},
		{"gemma-4-12B*", "gemma-4-12B", true},
		{"*-uncensored-*", "foo-uncensored-bar", true},
		{"*-uncensored-*", "foo-UNCENSORED-bar", true},
		{"*-uncensored-*", "foo-bar", false},
		// '*' crosses '/' and ':'
		{"unsloth/Qwen4-35B-A3B-GGUF:*", "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS", true},
		{"*Qwen4*", "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS", true},
		{"unsloth/*:UD_*", "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS", true},
		// Multiple consecutive wildcards
		{"a**b", "a/x:y/b", true},
		{"*", "anything/at:all", true},
		// Other regex-like chars are literals
		{"model.v1+test", "model.v1+test", true},
		{"model.v1+test", "modelXv1+test", false},
		// Empty pattern
		{"", "", true},
		{"", "nonempty", false},
	}

	for _, tc := range cases {
		if got := MatchGlob(tc.pattern, tc.id); got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pattern, tc.id, got, tc.want)
		}
	}
}
