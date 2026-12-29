package agent

import "testing"

func TestModelOptionLabel(t *testing.T) {
	cases := []struct {
		name string
		info ModelInfo
		want string
	}{
		{
			name: "display name with quant suffix",
			info: ModelInfo{
				ID:          "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
				DisplayName: "Qwen4 35B A3B",
				Tags:        map[string]string{"quant": "UD_IQ3_XXS", "vendor": "unsloth"},
			},
			want: "Qwen4 35B A3B [UD_IQ3_XXS]",
		},
		{
			name: "empty display name falls back to ID",
			info: ModelInfo{
				ID:   "org/model:Q8_0",
				Tags: map[string]string{"quant": "Q8_0"},
			},
			want: "org/model:Q8_0 [Q8_0]",
		},
		{
			name: "no quant tag omits suffix",
			info: ModelInfo{
				ID:          "gpt-4o",
				DisplayName: "GPT-4o",
			},
			want: "GPT-4o",
		},
		{
			name: "unenriched raw ID",
			info: ModelInfo{ID: "llama3.2:3b"},
			want: "llama3.2:3b",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelOptionLabel(tc.info); got != tc.want {
				t.Fatalf("modelOptionLabel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestModelOptionDescription(t *testing.T) {
	cases := []struct {
		name string
		info ModelInfo
		want string
	}{
		{
			name: "provider and ordered tags",
			info: ModelInfo{
				ProviderKey:  "local",
				ProviderName: "local",
				Tags: map[string]string{
					"uncensored": "true",
					"vendor":     "unsloth",
					"quant":      "UD_IQ3_XXS",
				},
			},
			want: "local · UD_IQ3_XXS · unsloth · uncensored",
		},
		{
			name: "no tags omits separator",
			info: ModelInfo{
				ProviderKey:  "openai",
				ProviderName: "OpenAI",
			},
			want: "OpenAI",
		},
		{
			name: "empty provider omits leading separator",
			info: ModelInfo{
				Tags: map[string]string{"quant": "Q4_K_M"},
			},
			want: "Q4_K_M",
		},
		{
			name: "both empty",
			info: ModelInfo{},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := modelOptionDescription(tc.info); got != tc.want {
				t.Fatalf("modelOptionDescription() = %q, want %q", got, tc.want)
			}
		})
	}
}
