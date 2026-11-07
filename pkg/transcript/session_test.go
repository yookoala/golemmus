package transcript

import "testing"

func TestNormalizeInterruptedMarksOpenWorkAndAddsOneNotice(t *testing.T) {
	model := New()
	if err := model.AddUserMessage("user-1", "turn-1", "hello", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("text-1", "turn-1", "generation-1", KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("text-1", "partial"); err != nil {
		t.Fatal(err)
	}
	normalized, err := NormalizeInterrupted(model.Snapshot())
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if normalized.Turns[0].State != StateIncomplete || normalized.Generations[0].State != StateIncomplete || normalized.Items[1].State != StateIncomplete {
		t.Fatalf("open state was not marked incomplete: %#v", normalized)
	}
	if len(normalized.Items) != 3 || normalized.Items[2].Text != "[Session interrupted]" || normalized.Items[2].State != StateIncomplete {
		t.Fatalf("interruption notice = %#v", normalized.Items)
	}
	restored, err := Restore(normalized)
	if err != nil || restored == nil {
		t.Fatalf("normalized snapshot should restore: %v", err)
	}
}
