package modelcatalog

import (
	"reflect"
	"testing"
)

func TestAutoTags(t *testing.T) {
	cases := []struct {
		id   string
		want map[string]string
	}{
		{
			id:   "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
			want: map[string]string{"quant": "UD_IQ3_XXS", "vendor": "unsloth"},
		},
		{
			id:   "llama3.2:3b",
			want: nil,
		},
		{
			id:   "my-model-x",
			want: nil,
		},
		{
			id:   "lmstudio-community/gemma-4-12B:Q8_0",
			want: map[string]string{"quant": "Q8_0", "vendor": "lmstudio-community"},
		},
		{
			id:   "Qwen4-35B-A3B-GGUF",
			want: map[string]string{"quant": "GGUF"},
		},
		{
			id:   "bartowski/Llama-3.3-70B-abliterated-Q4_K_M",
			want: map[string]string{"quant": "Q4_K_M", "vendor": "bartowski", "uncensored": "true"},
		},
		{
			id:   "local-uncensored-model:BF16",
			want: map[string]string{"quant": "BF16", "uncensored": "true"},
		},
		{
			id:   "model-TQ1.0",
			want: map[string]string{"quant": "TQ1.0"},
		},
		{
			id:   "",
			want: nil,
		},
	}

	for _, tc := range cases {
		got := AutoTags(tc.id)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("AutoTags(%q) = %#v, want %#v", tc.id, got, tc.want)
		}
	}
}
