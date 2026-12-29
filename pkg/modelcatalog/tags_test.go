package modelcatalog

import (
	"reflect"
	"testing"
)

func TestSortTagKeysOrder(t *testing.T) {
	tags := map[string]string{
		"zeta":       "1",
		"uncensored": "true",
		"alpha":      "2",
		"vendor":     "unsloth",
		"quant":      "UD_IQ3_XXS",
	}
	want := []string{"quant", "vendor", "uncensored", "alpha", "zeta"}
	if got := SortTagKeys(tags); !reflect.DeepEqual(got, want) {
		t.Fatalf("SortTagKeys = %v, want %v", got, want)
	}
	if got := SortTagKeys(nil); got != nil {
		t.Fatalf("SortTagKeys(nil) = %v, want nil", got)
	}
}

func TestFormatTagSummary(t *testing.T) {
	if got := FormatTagSummary(nil); got != "" {
		t.Fatalf("FormatTagSummary(nil) = %q, want empty", got)
	}

	full := map[string]string{
		"tier":       "fast",
		"uncensored": "true",
		"vendor":     "unsloth",
		"quant":      "UD_IQ3_XXS",
		"arch":       "moe",
	}
	wantFull := "UD_IQ3_XXS · unsloth · uncensored · arch=moe · tier=fast"
	if got := FormatTagSummary(full); got != wantFull {
		t.Fatalf("FormatTagSummary(full) = %q, want %q", got, wantFull)
	}

	falsy := map[string]string{
		"quant":      "Q8_0",
		"uncensored": "false",
	}
	if got := FormatTagSummary(falsy); got != "Q8_0" {
		t.Fatalf("FormatTagSummary(falsy uncensored) = %q, want %q", got, "Q8_0")
	}

	onlyFalsy := map[string]string{"uncensored": "no"}
	if got := FormatTagSummary(onlyFalsy); got != "" {
		t.Fatalf("FormatTagSummary(only falsy) = %q, want empty", got)
	}
}
