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
	if items[0].StartedAt == nil {
		t.Fatal("user message should carry a StartedAt timestamp for the prompt widget title")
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

func TestStartAndUpdateNoticeLifecycleAndNormalization(t *testing.T) {
	model := New()
	var published []Snapshot
	unsubscribe := model.Subscribe(func(s Snapshot) { published = append(published, s) })
	defer unsubscribe()

	if err := model.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	beforeStart := len(published)
	if err := model.StartNotice("notice-1", "turn-1", "Starting sandbox: Go Dev..."); err != nil {
		t.Fatalf("StartNotice: %v", err)
	}
	if len(published) <= beforeStart {
		t.Fatal("StartNotice did not publish snapshot")
	}
	snap := model.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("running notice snapshot failed Validate: %v", err)
	}
	if len(snap.Items) != 1 || snap.Items[0].Kind != KindNotice || snap.Items[0].State != StateRunning || !snap.Items[0].Stateful {
		t.Fatalf("running notice item = %+v", snap.Items)
	}

	beforeUpdate := len(published)
	if err := model.UpdateNotice("notice-1", "Pulling image golang:1.26...\nWARN: using cached layer", StateRunning); err != nil {
		t.Fatalf("UpdateNotice(running): %v", err)
	}
	if len(published) <= beforeUpdate {
		t.Fatal("UpdateNotice(running) did not publish snapshot")
	}
	snap = model.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("updated running notice snapshot failed Validate: %v", err)
	}
	if snap.Items[0].Text != "Pulling image golang:1.26...\nWARN: using cached layer" || snap.Items[0].State != StateRunning {
		t.Fatalf("updated running notice = %+v", snap.Items[0])
	}

	// Verify NormalizeInterrupted converts a running stateful notice to StateIncomplete cleanly.
	normalized, err := NormalizeInterrupted(snap)
	if err != nil {
		t.Fatalf("NormalizeInterrupted on running notice: %v", err)
	}
	if normalized.Items[0].State != StateIncomplete || !normalized.Items[0].Stateful {
		t.Fatalf("normalized notice item = %+v, want StateIncomplete and Stateful=true", normalized.Items[0])
	}
	if _, err := Restore(normalized); err != nil {
		t.Fatalf("Restore(normalized): %v", err)
	}

	// Verify settling to terminal states (StateSucceeded, StateFailed, StateCanceled) publishes valid snapshots cleanly.
	for _, terminal := range []State{StateSucceeded, StateFailed, StateCanceled} {
		id := ItemID("notice-" + string(terminal))
		if err := model.StartNotice(id, "turn-1", "init "+string(terminal)); err != nil {
			t.Fatalf("StartNotice(%s): %v", terminal, err)
		}
		count := len(published)
		if err := model.UpdateNotice(id, "done "+string(terminal), terminal); err != nil {
			t.Fatalf("UpdateNotice(%s): %v", terminal, err)
		}
		if len(published) <= count {
			t.Fatalf("UpdateNotice(%s) did not publish snapshot", terminal)
		}
		if err := model.Snapshot().Validate(); err != nil {
			t.Fatalf("snapshot invalid after UpdateNotice(%s): %v", terminal, err)
		}
	}
	if err := model.UpdateNotice("notice-1", "Sandbox ready", StateSucceeded); err != nil {
		t.Fatalf("UpdateNotice(notice-1 succeeded): %v", err)
	}
	if err := model.AddNotice("plain-notice", "turn-1", "plain one-shot notice"); err != nil {
		t.Fatalf("AddNotice: %v", err)
	}
	if err := model.FinishTurn("turn-1", StateSucceeded); err != nil {
		t.Fatalf("FinishTurn: %v", err)
	}

	final := model.Snapshot()
	data, err := json.Marshal(final)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip Snapshot
	if err := json.Unmarshal(data, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if !roundTrip.Items[0].Stateful || roundTrip.Items[len(roundTrip.Items)-1].Stateful {
		t.Fatalf("stateful JSON round-trip mismatch: first=%+v last=%+v", roundTrip.Items[0], roundTrip.Items[len(roundTrip.Items)-1])
	}
}

func TestRemoveNoticeDropsItemAndKeepsRestIndexed(t *testing.T) {
	model := New()
	if err := model.AddUserMessage("user", "turn-1", "prompt", "", ""); err != nil {
		t.Fatalf("AddUserMessage: %v", err)
	}
	for _, text := range []string{"first", "second", "third"} {
		if err := model.AddNotice(ItemID(text), "turn-1", text); err != nil {
			t.Fatalf("AddNotice(%s): %v", text, err)
		}
	}

	// Non-notice items and unknown IDs are rejected without mutating anything.
	if err := model.RemoveNotice("user"); err == nil {
		t.Fatal("RemoveNotice(user message) should fail")
	}
	if err := model.RemoveNotice("missing"); err == nil {
		t.Fatal("RemoveNotice(unknown ID) should fail")
	}

	var published []Snapshot
	unsubscribe := model.Subscribe(func(s Snapshot) { published = append(published, s) })
	defer unsubscribe()

	if err := model.RemoveNotice("second"); err != nil {
		t.Fatalf("RemoveNotice(second): %v", err)
	}
	if len(published) == 0 {
		t.Fatal("RemoveNotice did not publish a snapshot")
	}
	snap := model.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("snapshot after removal invalid: %v", err)
	}
	if len(snap.Items) != 3 || snap.Items[0].ID != "user" || snap.Items[1].ID != "first" || snap.Items[2].ID != "third" {
		t.Fatalf("items after removal = %+v, want user, first, third", snap.Items)
	}

	// Items that shifted after the removed one stay addressable.
	if err := model.UpdateNotice("third", "updated third", StateSucceeded); err != nil {
		t.Fatalf("UpdateNotice(third) after reindex: %v", err)
	}
	if err := model.AddNotice("fourth", "turn-1", "fourth"); err != nil {
		t.Fatalf("AddNotice(fourth): %v", err)
	}
	if err := model.RemoveNotice("third"); err != nil {
		t.Fatalf("RemoveNotice(third): %v", err)
	}
	final := model.Snapshot()
	if err := final.Validate(); err != nil {
		t.Fatalf("final snapshot invalid: %v", err)
	}
	if len(final.Items) != 3 || final.Items[0].ID != "user" || final.Items[1].ID != "first" || final.Items[2].ID != "fourth" {
		t.Fatalf("final items = %+v, want user, first, fourth", final.Items)
	}
}

func TestTranscriptSubagentSetup(t *testing.T) {
	model := New()
	setup := SubagentSetupInfo{
		ProfileName:        "researcher",
		ProfileDescription: "Read-only explorer",
		TaskDescription:    "Inspect hub",
		Prompt:             "Summarize pkg/hub",
		ProviderKey:        "openai",
		ProviderName:       "OpenAI",
		ModelID:            "gpt-5",
		ContextSize:        128000,
		AllowedTools:       []string{"glob", "grep", "read"},
		Permissions:        []string{"allow read(pkg/**)"},
		Background:         true,
		ExecutorID:         "local",
	}
	if err := model.AddSubagentSetup("subagent-setup", "subagent-setup", setup); err != nil {
		t.Fatalf("AddSubagentSetup: %v", err)
	}
	// Mutating original slices must not affect stored snapshot.
	setup.AllowedTools[0] = "mutated"
	setup.Permissions[0] = "mutated"

	snap := model.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Snapshot.Validate: %v", err)
	}
	if len(snap.Items) != 1 || snap.Items[0].Kind != KindSubagentSetup || snap.Items[0].SubagentSetup == nil {
		t.Fatalf("items = %+v, want single KindSubagentSetup", snap.Items)
	}
	if snap.Items[0].SubagentSetup.AllowedTools[0] != "glob" || snap.Items[0].SubagentSetup.Permissions[0] != "allow read(pkg/**)" {
		t.Fatalf("subagent setup slices not cloned: %+v", snap.Items[0].SubagentSetup)
	}

	// JSON round-trip and Restore.
	encoded, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded Snapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, err := Restore(decoded); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// Validation rejects nil SubagentSetup or non-succeeded state.
	invalid := cloneSnapshot(snap)
	invalid.Items[0].SubagentSetup = nil
	if err := invalid.Validate(); err == nil {
		t.Fatal("expected Validate error for nil SubagentSetup")
	}
	invalidState := cloneSnapshot(snap)
	invalidState.Items[0].State = StateFailed
	if err := invalidState.Validate(); err == nil {
		t.Fatal("expected Validate error for non-succeeded KindSubagentSetup")
	}
}

func TestTranscriptReasoningTimestampsLifecycle(t *testing.T) {
	model := New()
	if err := model.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(7 * time.Second)
	t2 := t0.Add(12 * time.Second)

	if err := model.StartTextRunAt("reason-1", "turn-1", "gen-1", KindReasoning, t0); err != nil {
		t.Fatal(err)
	}
	if err := model.AppendText("reason-1", "considering options"); err != nil {
		t.Fatal(err)
	}
	// FinishReasoningAt stamps FinishedAt while keeping StateStreaming (valid for active generation).
	if err := model.FinishReasoningAt("reason-1", t1); err != nil {
		t.Fatal(err)
	}
	// Idempotent: second call does not overwrite FinishedAt.
	if err := model.FinishReasoningAt("reason-1", t2); err != nil {
		t.Fatal(err)
	}
	snap := model.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Validate while active generation: %v", err)
	}
	if snap.Items[0].StartedAt == nil || !snap.Items[0].StartedAt.Equal(t0) {
		t.Fatalf("StartedAt = %v, want %v", snap.Items[0].StartedAt, t0)
	}
	if snap.Items[0].FinishedAt == nil || !snap.Items[0].FinishedAt.Equal(t1) {
		t.Fatalf("FinishedAt = %v, want %v", snap.Items[0].FinishedAt, t1)
	}

	// Clone independence.
	mutated := t0.Add(time.Hour)
	*snap.Items[0].StartedAt = mutated
	if fresh := model.Snapshot(); !fresh.Items[0].StartedAt.Equal(t0) {
		t.Fatalf("StartedAt was not cloned: got %v, want %v", fresh.Items[0].StartedAt, t0)
	}

	// JSON round-trip preserves timestamps.
	encoded, err := json.Marshal(model.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var decoded Snapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Items[0].StartedAt == nil || !decoded.Items[0].StartedAt.Equal(t0) || decoded.Items[0].FinishedAt == nil || !decoded.Items[0].FinishedAt.Equal(t1) {
		t.Fatalf("JSON round-trip timestamps mismatch: %+v", decoded.Items[0])
	}

	// FinishGeneration stamps FinishedAt on any reasoning item still lacking it.
	if err := model.StartTextRunAt("reason-2", "turn-1", "gen-1", KindReasoning, t1); err != nil {
		t.Fatal(err)
	}
	if err := model.FinishGeneration("turn-1", "gen-1", StateSucceeded); err != nil {
		t.Fatal(err)
	}
	final := model.Snapshot()
	if final.Items[0].FinishedAt == nil || !final.Items[0].FinishedAt.Equal(t1) {
		t.Fatalf("FinishGeneration overwrote existing FinishedAt: %v", final.Items[0].FinishedAt)
	}
	if final.Items[1].FinishedAt == nil {
		t.Fatal("FinishGeneration did not stamp FinishedAt on unclosed reasoning item")
	}
}

func TestTranscriptAddNoticeWithTargetRoundTripsJSON(t *testing.T) {
	model := New()
	if err := model.StartTurn("turn-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.AddNoticeWithTarget("notice-1", "turn-1", "Background bash finished (succeeded): build", StateSucceeded, "tool-bash-1"); err != nil {
		t.Fatal(err)
	}
	snap := model.Snapshot()
	if len(snap.Items) != 1 || snap.Items[0].TargetItemID != "tool-bash-1" {
		t.Fatalf("snapshot notice TargetItemID = %q, want tool-bash-1", snap.Items[0].TargetItemID)
	}
	encoded, err := json.Marshal(snap)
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
	restoredSnap := restored.Snapshot()
	if len(restoredSnap.Items) != 1 || restoredSnap.Items[0].TargetItemID != "tool-bash-1" {
		t.Fatalf("restored notice TargetItemID = %q, want tool-bash-1", restoredSnap.Items[0].TargetItemID)
	}
}

func TestTranscriptTurnFinishedAtStampedAndDeepCopied(t *testing.T) {
	model := New()
	if err := model.AddUserMessage("u1", "turn-1", "hello", "gpt-5", "openai"); err != nil {
		t.Fatal(err)
	}
	runningSnap := model.Snapshot()
	if len(runningSnap.Turns) != 1 || runningSnap.Turns[0].FinishedAt != nil {
		t.Fatalf("running turn should not have FinishedAt, got %+v", runningSnap.Turns)
	}

	before := time.Now()
	if err := model.FinishTurn("turn-1", StateSucceeded); err != nil {
		t.Fatal(err)
	}
	after := time.Now()

	snap := model.Snapshot()
	if len(snap.Turns) != 1 || snap.Turns[0].FinishedAt == nil {
		t.Fatalf("finished turn missing FinishedAt: %+v", snap.Turns)
	}
	origFinished := *snap.Turns[0].FinishedAt
	if origFinished.Before(before) || origFinished.After(after) {
		t.Fatalf("Turn.FinishedAt = %v, want between %v and %v", origFinished, before, after)
	}

	// Mutating the snapshot's FinishedAt pointer must not alias the transcript's copy.
	mutated := origFinished.Add(-24 * time.Hour)
	*snap.Turns[0].FinishedAt = mutated
	freshSnap := model.Snapshot()
	if !freshSnap.Turns[0].FinishedAt.Equal(origFinished) {
		t.Fatalf("Snapshot did not deep-copy Turn.FinishedAt: got %v, want %v", *freshSnap.Turns[0].FinishedAt, origFinished)
	}

	// JSON round-trip and Restore deep-copy Turn.FinishedAt.
	encoded, err := json.Marshal(freshSnap)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Snapshot
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Turns[0].FinishedAt == nil || !decoded.Turns[0].FinishedAt.Equal(origFinished) {
		t.Fatalf("JSON round-trip Turn.FinishedAt = %v, want %v", decoded.Turns[0].FinishedAt, origFinished)
	}
	restored, err := Restore(decoded)
	if err != nil {
		t.Fatal(err)
	}
	*decoded.Turns[0].FinishedAt = mutated
	restoredSnap := restored.Snapshot()
	if restoredSnap.Turns[0].FinishedAt == nil || !restoredSnap.Turns[0].FinishedAt.Equal(origFinished) {
		t.Fatalf("Restore did not deep-copy Turn.FinishedAt: got %v, want %v", restoredSnap.Turns[0].FinishedAt, origFinished)
	}
}

func TestTranscriptSubscribeNotifyFiresWithoutSnapshotCloning(t *testing.T) {
	model := New()
	var count atomic.Int64
	cancel := model.SubscribeNotify(func() {
		count.Add(1)
	})
	if count.Load() != 0 {
		t.Fatalf("SubscribeNotify should not fire on registration, got %d", count.Load())
	}
	if err := model.AddUserMessage("u1", "turn-1", "hello", "", ""); err != nil {
		t.Fatal(err)
	}
	// AddUserMessage publishes startTurn and appendItem separately.
	if got := count.Load(); got != 2 {
		t.Fatalf("notify count after AddUserMessage = %d, want 2", got)
	}
	if err := model.StartGeneration("turn-1", "gen-1"); err != nil {
		t.Fatal(err)
	}
	if err := model.StartTextRun("text-1", "turn-1", "gen-1", KindReasoning); err != nil {
		t.Fatal(err)
	}
	beforeAppend := count.Load()
	for i := 0; i < 100; i++ {
		if err := model.AppendText("text-1", "tok"); err != nil {
			t.Fatal(err)
		}
	}
	if got := count.Load() - beforeAppend; got != 100 {
		t.Fatalf("notify count for 100 AppendText calls = %d, want 100", got)
	}

	// Verify publishMutation performs zero allocations when only SubscribeNotify
	// listeners are registered (proving snapshotLocked/cloneSnapshot are skipped).
	allocs := testing.AllocsPerRun(50, func() {
		model.publishMutation()
	})
	if allocs != 0 {
		t.Fatalf("publishMutation with only notify listener allocated %.1f times, want 0", allocs)
	}

	cancel()
	// Canceling twice must be idempotent.
	cancel()
	afterCancel := count.Load()
	if err := model.AppendText("text-1", "after-cancel"); err != nil {
		t.Fatal(err)
	}
	if count.Load() != afterCancel {
		t.Fatalf("canceled notify listener still fired: got %d, want %d", count.Load(), afterCancel)
	}
}
