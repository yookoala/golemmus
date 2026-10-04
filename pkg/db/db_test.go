package db

import (
	"path/filepath"
	"testing"
)

func TestPromptHistoryRoundTripAndOrdering(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	prompts := []string{"first prompt", "second\nmultiline prompt", "second\nmultiline prompt"}
	for _, prompt := range prompts {
		if err := database.RecordPrompt(prompt); err != nil {
			t.Fatalf("record prompt: %v", err)
		}
	}

	got, err := database.ListPrompts()
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	if len(got) != len(prompts) {
		t.Fatalf("expected %d prompts, got %d", len(prompts), len(got))
	}
	for index, expected := range []string{prompts[2], prompts[1], prompts[0]} {
		if got[index].Content != expected {
			t.Errorf("prompt %d = %q, want %q", index, got[index].Content, expected)
		}
	}
}

func TestPromptHistoryOrdersEqualTimestampsByID(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	if err := database.Create(&PromptHistory{Content: "older id"}).Error; err != nil {
		t.Fatalf("create first prompt: %v", err)
	}
	if err := database.Create(&PromptHistory{Content: "newer id"}).Error; err != nil {
		t.Fatalf("create second prompt: %v", err)
	}
	if err := database.Model(&PromptHistory{}).Where("id > 0").Update("created_at", "2026-10-04 12:00:00").Error; err != nil {
		t.Fatalf("set equal timestamps: %v", err)
	}

	got, err := database.ListPrompts()
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	if len(got) != 2 || got[0].Content != "newer id" || got[1].Content != "older id" {
		t.Fatalf("equal timestamps should order by descending ID, got %#v", got)
	}
}
