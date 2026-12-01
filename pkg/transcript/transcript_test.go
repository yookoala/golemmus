package transcript

import (
	"encoding/json"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTranscriptPublishesIndependentMutationSnapshots(t *testing.T) {
	model := New()
	var snapshots []Snapshot
	cancel := model.Subscribe(func(snapshot Snapshot) { snapshots = append(snapshots, snapshot) })
	defer model.Subscribe(func(snapshot Snapshot) {
		for index := range snapshot.Items {
			snapshot.Items[index].Text = "changed by observer"
			if snapshot.Items[index].Tool != nil {
				snapshot.Items[index].Tool.Result = "changed by observer"
			}
		}
	})()
	for _, mutate := range []func() error{
		func() error { return model.AddUserMessage("user", "turn", "prompt", "", "") },
		func() error { return model.StartGeneration("turn", "generation") },
		func() error { return model.StartTextRun("text", "turn", "generation", KindAssistantText) },
		func() error { return model.AppendText("text", "partial text") },
		func() error { return model.StartTool("tool", "turn", "generation", "call", "lookup", `{}`) },
		func() error { return model.FinishTool("tool", "tool result", "", StateSucceeded) },
		func() error { return model.AddNotice("notice", "turn", "notice") },
		func() error { return model.FinishGeneration("turn", "generation", StateSucceeded) },
		func() error { return model.FinishTurn("turn", StateSucceeded) },
	} {
		before := len(snapshots)
		if err := mutate(); err != nil {
			t.Fatal(err)
		}
		if len(snapshots) <= before {
			t.Fatal("transcript mutation was not published")
		}
	}
	for index, snapshot := range snapshots {
		if err := snapshot.Validate(); err != nil {
			t.Fatalf("snapshot %d is invalid: %v", index, err)
		}
	}
	if len(snapshots[0].Items) != 0 || snapshots[5].Items[1].Text != "partial text" || snapshots[7].Items[2].Tool.Result != "tool result" {
		t.Fatalf("earlier snapshots changed: %+v", snapshots)
	}
	final := snapshots[len(snapshots)-1]
	if final.Items[0].Text != "prompt" || final.Items[1].Text != "partial text" || final.Items[2].Tool.Result != "tool result" || final.Turns[0].State != StateSucceeded {
		t.Fatalf("observer changed transcript data: %+v", final)
	}
	cancel()
	count := len(snapshots)
	if err := model.StartTurn("next"); err != nil || len(snapshots) != count {
		t.Fatalf("canceled observer was called: %v", err)
	}
}

// TestTranscriptSubscribeCancelRace pins the subscriber registry against
// concurrent publish/Subscribe/cancel churn: without the registry lock the
// fan-out iteration races the cancel-time delete (concurrent map read and
// write), and Snapshot races the mutating goroutine's record writes.
func TestTranscriptSubscribeCancelRace(t *testing.T) {
	tr := New()
	var wg sync.WaitGroup
	var delivered atomic.Uint64
	stop := make(chan struct{})

	// 250 publishes through the mutation path that fans out to subscribers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for index := 0; index < 250; index++ {
			if err := tr.AddUserMessage(ItemID("user-"+strconv.Itoa(index)), TurnID("turn-"+strconv.Itoa(index)), "prompt", "model", "provider"); err != nil {
				t.Errorf("publish %d: %v", index, err)
				return
			}
			// Keep the publish stream open long enough for the subscribe
			// churn to overlap it many times.
			time.Sleep(200 * time.Microsecond)
		}
		close(stop)
	}()

	// 20 goroutines churning Subscribe/cancel against the publish stream.
	// Listeners are invoked by whichever goroutine published, so the counter
	// must be shared atomically.
	for index := 0; index < 20; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				cancel := tr.Subscribe(func(Snapshot) { delivered.Add(1) })
				cancel()
				time.Sleep(500 * time.Microsecond)
			}
		}()
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("subscribe/cancel churn did not finish")
	}
	if delivered.Load() == 0 {
		t.Fatal("concurrent subscribers received no snapshots")
	}
	final := tr.Snapshot()
	if err := final.Validate(); err != nil {
		t.Fatalf("record corrupted by the churn: %v", err)
	}
	if len(final.Items) != 250 || len(final.Turns) != 250 {
		t.Fatalf("record after the churn = %d items/%d turns, want 250/250", len(final.Items), len(final.Turns))
	}
}

func TestTranscriptPreservesTextChunksAndRunOrdering(t *testing.T) {
	transcript := New()
	if err := transcript.AddUserMessage("prompt", "turn-1", "  prompt\n世界  ", "qwen3-coder", "llama-remote"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartTextRun("thinking", "turn-1", "generation-1", KindReasoning); err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []string{" think", "", "ing\n"} {
		if err := transcript.AppendText("thinking", chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := transcript.StartTextRun("answer", "turn-1", "generation-1", KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := transcript.AppendText("answer", "\nanswer 世界 "); err != nil {
		t.Fatal(err)
	}
	if err := transcript.FinishGeneration("turn-1", "generation-1", StateSucceeded); err != nil {
		t.Fatal(err)
	}

	items := transcript.Snapshot().Items
	if len(items) != 3 {
		t.Fatalf("item count = %d, want 3: %+v", len(items), items)
	}
	if items[0].Kind != KindUserMessage || items[0].Text != "  prompt\n世界  " {
		t.Fatalf("prompt was changed: %+v", items[0])
	}
	if items[0].Model != "qwen3-coder" || items[0].Provider != "llama-remote" {
		t.Fatalf("user message model/provider = %q/%q", items[0].Model, items[0].Provider)
	}
	if items[1].Kind != KindReasoning || items[1].Text != " thinking\n" || items[1].State != StateSucceeded {
		t.Fatalf("reasoning item = %+v", items[1])
	}
	if items[2].Kind != KindAssistantText || items[2].Text != "\nanswer 世界 " || items[2].State != StateSucceeded {
		t.Fatalf("answer item = %+v", items[2])
	}
}

func TestUserMessageModelProviderJSONIsOptional(t *testing.T) {
	var oldItem Item
	if err := json.Unmarshal([]byte(`{"id":"user","turn_id":"turn","kind":"user_message","state":"succeeded","text":"prompt"}`), &oldItem); err != nil {
		t.Fatal(err)
	}
	if oldItem.Model != "" || oldItem.Provider != "" {
		t.Fatalf("old item model/provider = %q/%q, want empty", oldItem.Model, oldItem.Provider)
	}

	encoded, err := json.Marshal(Item{ID: "user", TurnID: "turn", Kind: KindUserMessage, State: StateSucceeded, Text: "prompt"})
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `{"id":"user","turn_id":"turn","kind":"user_message","state":"succeeded","text":"prompt"}` {
		t.Fatalf("empty model/provider JSON = %s", encoded)
	}

	encoded, err = json.Marshal(Item{ID: "user", TurnID: "turn", Kind: KindUserMessage, State: StateSucceeded, Text: "prompt", Model: "qwen3-coder", Provider: "llama-remote"})
	if err != nil {
		t.Fatal(err)
	}
	var stored Item
	if err := json.Unmarshal(encoded, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Model != "qwen3-coder" || stored.Provider != "llama-remote" {
		t.Fatalf("stored model/provider = %q/%q", stored.Model, stored.Provider)
	}
}

func TestTranscriptScopesGenerationsAndToolCallsToTurn(t *testing.T) {
	transcript := New()
	if err := transcript.AddUserMessage("prompt-turn-1", "turn-1", "turn-1", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, generationID := range []GenerationID{"generation-1", "generation-2"} {
		if err := transcript.StartGeneration("turn-1", generationID); err != nil {
			t.Fatal(err)
		}
		itemID := ItemID("tool-" + string(generationID))
		if err := transcript.StartTool(itemID, "turn-1", generationID, "call-1", "read_file", `{"path":"a.txt"}`, `Read file "a.txt"`); err != nil {
			t.Fatal(err)
		}
		if err := transcript.FinishTool(itemID, "contents", "", StateSucceeded); err != nil {
			t.Fatal(err)
		}
		if err := transcript.FinishGeneration("turn-1", generationID, StateSucceeded); err != nil {
			t.Fatal(err)
		}
	}
	if err := transcript.AddUserMessage("prompt-turn-2", "turn-2", "turn-2", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartGeneration("turn-2", "generation-1"); err == nil {
		t.Fatal("expected duplicate generation ID to be rejected across turns")
	}

	items := transcript.Snapshot().Items
	if len(items) != 4 {
		t.Fatalf("item count = %d, want 4: %+v", len(items), items)
	}
	for index, item := range items[1:3] {
		if item.Tool == nil || item.Tool.CallID != "call-1" || item.Tool.Result != "contents" || item.State != StateSucceeded {
			t.Fatalf("tool item %d = %+v", index, item)
		}
		wantGeneration := []GenerationID{"generation-1", "generation-2"}[index]
		if item.GenerationID != wantGeneration {
			t.Errorf("tool item %d generation = %q, want %q", index, item.GenerationID, wantGeneration)
		}
	}
}

func TestStartToolAllowsOmittedIntentForCompatibility(t *testing.T) {
	transcript := New()
	if err := transcript.AddUserMessage("prompt", "turn-1", "request", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{}`); err != nil {
		t.Fatal(err)
	}
	if intent := transcript.Snapshot().Items[1].Tool.Intent; intent != "" {
		t.Fatalf("omitted intent = %q, want empty", intent)
	}
}

func TestTranscriptRejectsOverlappingGenerationsWithoutMutation(t *testing.T) {
	transcript := New()
	if err := transcript.AddUserMessage("prompt", "turn-1", "request", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	before := transcript.Snapshot()
	if err := transcript.StartGeneration("turn-1", "generation-2"); err == nil {
		t.Fatal("expected overlapping generation to be rejected")
	}
	if after := transcript.Snapshot(); !reflect.DeepEqual(after, before) {
		t.Fatalf("rejected overlapping generation mutated transcript:\nbefore: %+v\nafter:  %+v", before, after)
	}
}

func TestSnapshotAllowsIDsContainingSeparators(t *testing.T) {
	transcript := New()
	for _, item := range []struct {
		turnID       TurnID
		generationID GenerationID
		itemID       ItemID
	}{
		{turnID: "a\x00b", generationID: "c", itemID: "tool-1"},
		{turnID: "a", generationID: "b\x00c", itemID: "tool-2"},
	} {
		if err := transcript.AddUserMessage(ItemID("prompt-"+string(item.turnID)), item.turnID, "request", "", ""); err != nil {
			t.Fatal(err)
		}
		if err := transcript.StartGeneration(item.turnID, item.generationID); err != nil {
			t.Fatal(err)
		}
		if err := transcript.StartTool(item.itemID, item.turnID, item.generationID, "same-call", "read_file", `{}`, "Read file"); err != nil {
			t.Fatal(err)
		}
		if err := transcript.FinishTool(item.itemID, "", "", StateSucceeded); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Restore(transcript.Snapshot()); err != nil {
		t.Fatalf("valid scoped tool-call IDs were rejected: %v", err)
	}
}

func TestFinishTurnSettlesOpenItemsWithoutInventingSuccess(t *testing.T) {
	for _, outcome := range []State{StateFailed, StateCanceled, StateIncomplete} {
		t.Run(string(outcome), func(t *testing.T) {
			transcript := New()
			if err := transcript.AddUserMessage("prompt", "turn-1", "request", "", ""); err != nil {
				t.Fatal(err)
			}
			if err := transcript.StartGeneration("turn-1", "generation-1"); err != nil {
				t.Fatal(err)
			}
			if err := transcript.StartTextRun("answer", "turn-1", "generation-1", KindAssistantText); err != nil {
				t.Fatal(err)
			}
			if err := transcript.AppendText("answer", "partial"); err != nil {
				t.Fatal(err)
			}
			if err := transcript.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{}`, "Read file"); err != nil {
				t.Fatal(err)
			}
			if err := transcript.FinishTurn("turn-1", outcome); err != nil {
				t.Fatal(err)
			}

			items := transcript.Snapshot().Items
			if items[1].State != outcome || items[2].State != outcome {
				t.Fatalf("open items not settled as %q: %+v", outcome, items)
			}
			if items[1].Text != "partial" || items[2].Tool.Result != "" {
				t.Fatalf("settling changed item data: %+v", items)
			}
		})
	}
}

func TestSuccessfulTurnMarksOpenToolsIncomplete(t *testing.T) {
	transcript := New()
	if err := transcript.AddUserMessage("prompt", "turn-1", "request", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartTextRun("answer", "turn-1", "generation-1", KindAssistantText); err != nil {
		t.Fatal(err)
	}
	if err := transcript.AppendText("answer", "answer"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{}`, "Read file"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.FinishTurn("turn-1", StateSucceeded); err != nil {
		t.Fatal(err)
	}

	snapshot := transcript.Snapshot()
	if snapshot.Turns[0].State != StateSucceeded || snapshot.Generations[0].State != StateSucceeded {
		t.Fatalf("successful turn/generation state = %+v / %+v", snapshot.Turns, snapshot.Generations)
	}
	if snapshot.Items[1].State != StateSucceeded || snapshot.Items[2].State != StateIncomplete {
		t.Fatalf("successful turn settled open items incorrectly: %+v", snapshot.Items)
	}
}

func TestReducerRejectsInvalidOperationsWithoutMutation(t *testing.T) {
	transcript := New()
	if err := transcript.AddUserMessage("prompt", "turn-1", "request", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	before := transcript.Snapshot()

	invalidOperations := []struct {
		name  string
		apply func() error
	}{
		{"unknown text item", func() error { return transcript.AppendText("missing", "chunk") }},
		{"duplicate item ID", func() error { return transcript.AddNotice("prompt", "turn-1", "notice") }},
		{"unknown generation", func() error { return transcript.StartTextRun("answer", "turn-1", "missing", KindAssistantText) }},
		{"unsupported text kind", func() error { return transcript.StartTextRun("notice", "turn-1", "generation-1", KindNotice) }},
		{"invalid terminal outcome", func() error { return transcript.FinishGeneration("turn-1", "generation-1", StateRunning) }},
	}
	for _, operation := range invalidOperations {
		t.Run(operation.name, func(t *testing.T) {
			if err := operation.apply(); err == nil {
				t.Fatal("expected invalid operation to fail")
			}
			if after := transcript.Snapshot(); !reflect.DeepEqual(after, before) {
				t.Fatalf("failed operation mutated transcript:\nbefore: %+v\nafter:  %+v", before, after)
			}
		})
	}
}

func TestSnapshotIsDefensiveAndRoundTripsThroughJSON(t *testing.T) {
	transcript := New()
	if err := transcript.AddUserMessage("prompt", "turn-1", "request", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartGeneration("turn-1", "generation-1"); err != nil {
		t.Fatal(err)
	}
	if err := transcript.StartTool("tool", "turn-1", "generation-1", "call-1", "read_file", `{"path":"a.txt"}`, `Read file "a.txt"`); err != nil {
		t.Fatal(err)
	}
	if err := transcript.FinishTool("tool", "contents", "", StateSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := transcript.FinishGeneration("turn-1", "generation-1", StateSucceeded); err != nil {
		t.Fatal(err)
	}

	snapshot := transcript.Snapshot()
	snapshot.Items[0].Text = "changed"
	snapshot.Items[1].Tool.Arguments = `{}`
	snapshot.Items[1].Tool.Intent = "changed"
	if got := transcript.Snapshot().Items; got[0].Text != "request" || got[1].Tool.Arguments != `{"path":"a.txt"}` || got[1].Tool.Intent != `Read file "a.txt"` {
		t.Fatalf("snapshot aliases internal transcript: %+v", got)
	}

	original := transcript.Snapshot()
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Snapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	restored, err := Restore(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if got := restored.Snapshot(); !reflect.DeepEqual(got, original) {
		t.Fatalf("round trip mismatch:\n got: %+v\nwant: %+v", got, original)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("valid snapshot rejected: %v", err)
	}

	legacy := original
	legacy.Items[1].Tool.Intent = ""
	legacyData, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var legacyDecoded Snapshot
	if err := json.Unmarshal(legacyData, &legacyDecoded); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(legacyDecoded); err != nil {
		t.Fatalf("legacy snapshot without tool intent rejected: %v", err)
	}
}

func TestRestoreRejectsInvalidSnapshot(t *testing.T) {
	invalid := Snapshot{
		Version: SnapshotVersion,
		Turns:   []Turn{{ID: "turn-1", State: StateRunning}},
		Items: []Item{{
			ID: "item-1", TurnID: "turn-1", Kind: KindToolInvocation, State: StateRunning,
		}},
	}
	if _, err := Restore(invalid); err == nil {
		t.Fatal("expected malformed tool item without payload to be rejected")
	}
}

func TestRestoreRejectsTerminalTextInActiveGeneration(t *testing.T) {
	invalid := Snapshot{
		Version: SnapshotVersion,
		Turns:   []Turn{{ID: "turn-1", State: StateRunning}},
		Generations: []Generation{{
			ID: "generation-1", TurnID: "turn-1", State: StateRunning,
		}},
		Items: []Item{{
			ID: "answer", TurnID: "turn-1", GenerationID: "generation-1",
			Kind: KindAssistantText, State: StateSucceeded, Text: "answer",
		}},
	}
	if _, err := Restore(invalid); err == nil {
		t.Fatal("expected terminal text attached to an active generation to be rejected")
	}
}
