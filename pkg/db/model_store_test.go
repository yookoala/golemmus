package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/model"
)

func openModelStoreDB(t *testing.T) *DB {
	t.Helper()
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	return database
}

func seedChoices(t *testing.T, database *DB, rows ...UserChoice) {
	t.Helper()
	for _, row := range rows {
		if err := database.Create(&row).Error; err != nil {
			t.Fatalf("seed choice %+v: %v", row, err)
		}
	}
}

func TestModelStoreLastSelectionReturnsMostRecentModelChoice(t *testing.T) {
	database := openModelStoreDB(t)
	base := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	seedChoices(t, database,
		UserChoice{ChoiceKey: "model", ChoiceID: "oldest", Provider: "local", UsedAt: base},
		UserChoice{ChoiceKey: "model", ChoiceID: "newest", Provider: "cloud", UsedAt: base.Add(time.Minute)},
		UserChoice{ChoiceKey: "model", ChoiceID: "middle", Provider: "local", UsedAt: base.Add(time.Second)},
	)

	selection, found, err := NewModelStore(database).LastSelection(context.Background())
	if err != nil {
		t.Fatalf("last selection: %v", err)
	}
	if !found {
		t.Fatal("stored history was reported as missing")
	}
	if selection.Ref != (model.Ref{ProviderKey: "cloud", ID: "newest"}) {
		t.Fatalf("last selection = %+v, want cloud/newest", selection.Ref)
	}
	if !selection.UsedAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("selection time = %v, want %v", selection.UsedAt, base.Add(time.Minute))
	}
}

func TestModelStoreLastSelectionReportsMissingHistoryWithoutError(t *testing.T) {
	database := openModelStoreDB(t)

	selection, found, err := NewModelStore(database).LastSelection(context.Background())
	if err != nil {
		t.Fatalf("last selection on empty history: %v", err)
	}
	if found {
		t.Fatalf("empty history reported a selection: %+v", selection)
	}
	if selection != (model.Selection{}) {
		t.Fatalf("missing selection = %+v, want the zero selection", selection)
	}
}

func TestModelStoreOnlyReadsModelChoices(t *testing.T) {
	database := openModelStoreDB(t)
	base := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	seedChoices(t, database,
		UserChoice{ChoiceKey: "model", ChoiceID: "shared", Provider: "local", UsedAt: base},
		UserChoice{ChoiceKey: "other", ChoiceID: "unrelated", Provider: "newer", UsedAt: base.Add(time.Minute)},
	)

	store := NewModelStore(database)
	selection, found, err := store.LastSelection(context.Background())
	if err != nil {
		t.Fatalf("last selection: %v", err)
	}
	if !found || selection.Ref != (model.Ref{ProviderKey: "local", ID: "shared"}) {
		t.Fatalf("last selection = %+v found=%v, want local/shared", selection, found)
	}

	counts, err := store.UsageCounts(context.Background())
	if err != nil {
		t.Fatalf("usage counts: %v", err)
	}
	if len(counts) != 1 || counts[model.Ref{ProviderKey: "local", ID: "shared"}] != 1 {
		t.Fatalf("usage counts = %v, want only the model choice", counts)
	}
}

func TestModelStoreUsageCountsSeparateProvidersForOneModelID(t *testing.T) {
	database := openModelStoreDB(t)
	store := NewModelStore(database)
	ctx := context.Background()
	for _, ref := range []model.Ref{
		{ProviderKey: "local", ID: "same-model"},
		{ProviderKey: "local", ID: "same-model"},
		{ProviderKey: "cloud", ID: "same-model"},
	} {
		if err := store.Record(ctx, ref); err != nil {
			t.Fatalf("record %+v: %v", ref, err)
		}
	}

	counts, err := store.UsageCounts(ctx)
	if err != nil {
		t.Fatalf("usage counts: %v", err)
	}
	want := map[model.Ref]int{
		{ProviderKey: "local", ID: "same-model"}: 2,
		{ProviderKey: "cloud", ID: "same-model"}: 1,
	}
	if len(counts) != len(want) {
		t.Fatalf("usage counts = %v, want %v", counts, want)
	}
	for ref, count := range want {
		if counts[ref] != count {
			t.Fatalf("usage count for %+v = %d, want %d", ref, counts[ref], count)
		}
	}
}

func TestModelStoreRecordWritesAModelChoiceRow(t *testing.T) {
	database := openModelStoreDB(t)
	ref := model.Ref{ProviderKey: "cloud", ID: "gpt-test"}

	if err := NewModelStore(database).Record(context.Background(), ref); err != nil {
		t.Fatalf("record selection: %v", err)
	}

	var rows []UserChoice
	if err := database.Find(&rows).Error; err != nil {
		t.Fatalf("read choice rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("stored choices = %+v, want one row", rows)
	}
	row := rows[0]
	if row.ChoiceKey != "model" || row.ChoiceID != ref.ID || row.Provider != ref.ProviderKey {
		t.Fatalf("stored choice = %+v, want a model choice for %v", row, ref)
	}
	if row.UsedAt.IsZero() {
		t.Fatalf("stored choice has no usage time: %+v", row)
	}
}

func TestModelStoreHonorsContextCancellation(t *testing.T) {
	database := openModelStoreDB(t)
	store := NewModelStore(database)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, _, err := store.LastSelection(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("last selection with canceled context = %v, want a context.Canceled error", err)
	}
	if _, err := store.UsageCounts(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("usage counts with canceled context = %v, want a context.Canceled error", err)
	}
	if err := store.Record(ctx, model.Ref{ProviderKey: "local", ID: "canceled"}); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("record with canceled context = %v, want a context.Canceled error", err)
	}
}
