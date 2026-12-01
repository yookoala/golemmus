package hub

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/projector"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

// scriptedTailSnapshot builds a deterministic session of turns×6 items:
// user message, assistant text, three tool invocations, and a notice per
// turn. 200 turns (1200 items) put the 200-item page boundaries mid-turn so
// window context (turns whose items straddle the window edge) is exercised.
func scriptedTailSnapshot(t *testing.T, turns int) transcript.Snapshot {
	t.Helper()
	tr := transcript.New()
	for turn := 0; turn < turns; turn++ {
		turnID := transcript.TurnID(fmt.Sprintf("tail-turn-%04d", turn))
		if err := tr.AddUserMessage(transcript.ItemID(fmt.Sprintf("tail-item-%04d-0", turn)), turnID,
			fmt.Sprintf("tail prompt %d", turn), "test-model", "test"); err != nil {
			t.Fatalf("seed user message %d: %v", turn, err)
		}
		generationID := transcript.GenerationID(fmt.Sprintf("tail-gen-%04d", turn))
		if err := tr.StartGeneration(turnID, generationID); err != nil {
			t.Fatalf("seed generation %d: %v", turn, err)
		}
		textID := transcript.ItemID(fmt.Sprintf("tail-item-%04d-1", turn))
		if err := tr.StartTextRun(textID, turnID, generationID, transcript.KindAssistantText); err != nil {
			t.Fatalf("seed text run %d: %v", turn, err)
		}
		if err := tr.AppendText(textID, "tail answer"); err != nil {
			t.Fatalf("seed text %d: %v", turn, err)
		}
		for tool := 2; tool <= 4; tool++ {
			toolID := transcript.ItemID(fmt.Sprintf("tail-item-%04d-%d", turn, tool))
			if err := tr.StartTool(toolID, turnID, generationID,
				fmt.Sprintf("tail-call-%04d-%d", turn, tool), "tail-tool", "{}"); err != nil {
				t.Fatalf("seed tool %d/%d: %v", turn, tool, err)
			}
			if err := tr.FinishTool(toolID, "ok", "", transcript.StateSucceeded); err != nil {
				t.Fatalf("finish tool %d/%d: %v", turn, tool, err)
			}
		}
		if err := tr.FinishGeneration(turnID, generationID, transcript.StateSucceeded); err != nil {
			t.Fatalf("finish generation %d: %v", turn, err)
		}
		if err := tr.AddNoticeWithState(transcript.ItemID(fmt.Sprintf("tail-item-%04d-5", turn)), turnID,
			fmt.Sprintf("tail notice %d", turn), transcript.StateSucceeded); err != nil {
			t.Fatalf("seed notice %d: %v", turn, err)
		}
		if err := tr.FinishTurn(turnID, transcript.StateSucceeded); err != nil {
			t.Fatalf("finish turn %d: %v", turn, err)
		}
	}
	snapshot := tr.Snapshot()
	if len(snapshot.Items) != turns*6 {
		t.Fatalf("scripted snapshot = %d items, want %d", len(snapshot.Items), turns*6)
	}
	if err := snapshot.Validate(); err != nil {
		t.Fatalf("scripted snapshot invalid: %v", err)
	}
	return snapshot
}

func itemIDs(items []transcript.Item) []transcript.ItemID {
	ids := make([]transcript.ItemID, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func newTailHub(t *testing.T, snapshot transcript.Snapshot) (*agent.Agent, *Hub, *tui.RemoteAgentClient) {
	t.Helper()
	server := streamingMockServer(t, "tail answer")
	t.Cleanup(server.Close)
	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	restored, err := projector.Restore(snapshot)
	if err != nil {
		t.Fatalf("seed projector: %v", err)
	}
	rt.Projector = restored
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	t.Cleanup(func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	})
	client := connectHub(t, h)
	t.Cleanup(func() { client.Close() })
	return a, h, client
}

// TestTranscriptTailWindowsAndCursors pins the transcript_tail windowing:
// a tail fetch returns exactly limit items with total/has_more bookkeeping,
// before_item_id walks exact disjoint consecutive pages, carried windows
// include the turns their items reference (even when those turns have items
// outside the window), and the malformed cases (over-limit, unknown cursor)
// come back as hub errors.
func TestTranscriptTailWindowsAndCursors(t *testing.T) {
	full := scriptedTailSnapshot(t, 200)
	allIDs := itemIDs(full.Items)
	_, _, client := newTailHub(t, full)

	first, err := client.TranscriptTail(200, "")
	if err != nil {
		t.Fatalf("transcript_tail tail: %v", err)
	}
	if first.TotalItems != 1200 {
		t.Fatalf("total_items = %d, want 1200", first.TotalItems)
	}
	if !first.HasMore {
		t.Fatal("has_more = false on the first tail page, want true")
	}
	if len(first.Window.Items) != 200 {
		t.Fatalf("first window = %d items, want 200", len(first.Window.Items))
	}
	if got, want := itemIDs(first.Window.Items), allIDs[1000:1200]; !equalIDs(got, want) {
		t.Fatalf("first window items = %v..%v, want items 1000..1199", got[0], got[len(got)-1])
	}
	if first.OldestItemID != string(allIDs[1000]) {
		t.Fatalf("oldest_item_id = %q, want %q", first.OldestItemID, allIDs[1000])
	}
	assertWindowContext(t, first.Window, full)

	// Page walk: each before_item_id fetch ends exactly at the cursor, and
	// walking from the tail to the head yields disjoint consecutive pages
	// covering the whole transcript once.
	walked := [][]transcript.Item{first.Window.Items}
	cursor := first.OldestItemID
	for page := 1; cursor != ""; page++ {
		next, err := client.TranscriptTail(200, cursor)
		if err != nil {
			t.Fatalf("transcript_tail walk page %d: %v", page, err)
		}
		walked = append(walked, next.Window.Items)
		if next.HasMore {
			cursor = next.OldestItemID
		} else {
			cursor = ""
		}
	}
	if walked[len(walked)-1] != nil && len(walked[len(walked)-1]) == 0 {
		t.Fatal("page walk ended with an empty page, want the head page to carry items")
	}
	var walkedIDs []transcript.ItemID
	for index := len(walked) - 1; index >= 0; index-- {
		walkedIDs = append(walkedIDs, itemIDs(walked[index])...)
	}
	if !equalIDs(walkedIDs, allIDs) {
		t.Fatalf("page walk covered %d ids, want all 1200 in canonical order", len(walkedIDs))
	}

	// An overlapping request (cursor inside an already-fetched window) still
	// returns an exact page ending right before the cursor.
	overlap, err := client.TranscriptTail(200, string(allIDs[1150]))
	if err != nil {
		t.Fatalf("transcript_tail overlap: %v", err)
	}
	if got, want := itemIDs(overlap.Window.Items), allIDs[950:1150]; !equalIDs(got, want) {
		t.Fatalf("overlap page = %v..%v, want items 950..1149", got[0], got[len(got)-1])
	}
	assertWindowContext(t, overlap.Window, full)

	// limit 0 falls back to the default page; over-limit and unknown cursors
	// are rejected; the head-of-transcript cursor yields an empty window.
	def, err := client.TranscriptTail(0, "")
	if err != nil {
		t.Fatalf("transcript_tail default limit: %v", err)
	}
	if len(def.Window.Items) != DefaultTailLimit {
		t.Fatalf("default page = %d items, want DefaultTailLimit %d", len(def.Window.Items), DefaultTailLimit)
	}
	if _, err := client.TranscriptTail(501, ""); err == nil {
		t.Fatal("limit 501 accepted, want rejection (page limit is 500)")
	}
	if _, err := client.TranscriptTail(200, "no-such-item"); err == nil {
		t.Fatal("unknown cursor accepted, want rejection")
	}
	empty, err := client.TranscriptTail(200, string(allIDs[0]))
	if err != nil {
		t.Fatalf("transcript_tail head cursor: %v", err)
	}
	if len(empty.Window.Items) != 0 || empty.HasMore || empty.OldestItemID != "" {
		t.Fatalf("head cursor window = %d items has_more=%v oldest=%q, want an empty window",
			len(empty.Window.Items), empty.HasMore, empty.OldestItemID)
	}
}

// assertWindowContext checks that the window carries exactly the turns and
// generations its items reference — nothing dangling, nothing missing — and
// that it validates as a standalone transcript record.
func assertWindowContext(t *testing.T, window wire.Window, full transcript.Snapshot) {
	t.Helper()
	referencedTurns := make(map[transcript.TurnID]struct{})
	referencedGenerations := make(map[transcript.GenerationID]struct{})
	for _, item := range window.Items {
		referencedTurns[item.TurnID] = struct{}{}
		if item.GenerationID != "" {
			referencedGenerations[item.GenerationID] = struct{}{}
		}
	}
	windowTurns := make(map[transcript.TurnID]struct{}, len(window.Turns))
	for _, turn := range window.Turns {
		if _, ok := referencedTurns[turn.ID]; !ok {
			t.Fatalf("window carries unreferenced turn %q", turn.ID)
		}
		windowTurns[turn.ID] = struct{}{}
	}
	for turnID := range referencedTurns {
		if _, ok := windowTurns[turnID]; !ok {
			t.Fatalf("window misses turn %q referenced by a carried item", turnID)
		}
	}
	// A straddling turn (items on both sides of the window edge) must be
	// carried with its full metadata.
	for _, turn := range window.Turns {
		for _, fullTurn := range full.Turns {
			if fullTurn.ID == turn.ID && fullTurn != turn {
				t.Fatalf("window turn %q = %+v, want the canonical turn metadata %+v", turn.ID, turn, fullTurn)
			}
		}
	}
	windowGenerations := make(map[transcript.GenerationID]struct{}, len(window.Generations))
	for _, generation := range window.Generations {
		if _, ok := referencedGenerations[generation.ID]; !ok {
			t.Fatalf("window carries unreferenced generation %q", generation.ID)
		}
		windowGenerations[generation.ID] = struct{}{}
	}
	for generationID := range referencedGenerations {
		if _, ok := windowGenerations[generationID]; !ok {
			t.Fatalf("window misses generation %q referenced by a carried item", generationID)
		}
	}
	if _, err := transcript.Restore(wire.SnapshotFromWindow(window)); err != nil {
		t.Fatalf("window+context fails transcript.Restore validation: %v", err)
	}
}

func equalIDs(got, want []transcript.ItemID) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}

// TestTranscriptTailCursorAcrossRestore pins cursor stability across the
// durable round trip: a page fetched before save→lease-release→re-restore
// must return item-identical pages afterwards.
func TestTranscriptTailCursorAcrossRestore(t *testing.T) {
	server := streamingMockServer(t, "cursor answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	seedAgent := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go seedAgent.Run()
	runtimeA, err := NewRuntimeWithPersistence(seedAgent, database, directory)
	if err != nil {
		t.Fatalf("runtime A: %v", err)
	}
	hubA, err := New(runtimeA)
	if err != nil {
		t.Fatalf("hub A: %v", err)
	}
	clientA := connectHub(t, hubA)
	eventsA, cancelA := clientA.Subscribe()
	defer cancelA()
	for turn := 0; turn < 3; turn++ {
		if err := clientA.Send(&agent.Request{Content: fmt.Sprintf("cursor seed %d", turn), TurnID: fmt.Sprintf("turn-cursor-%d", turn)}); err != nil {
			t.Fatalf("cursor seed %d: %v", turn, err)
		}
		if err := waitForTurnEnd(t, eventsA); err != nil {
			t.Fatalf("cursor seed turn %d: %v", turn, err)
		}
	}
	seedID := hubA.SessionID()
	if seedID == "" {
		t.Fatal("hub A did not create a conversation session")
	}
	beforeTail, err := clientA.TranscriptTail(2, "")
	if err != nil {
		t.Fatalf("pre-save tail: %v", err)
	}
	beforePage, err := clientA.TranscriptTail(2, beforeTail.OldestItemID)
	if err != nil {
		t.Fatalf("pre-save page: %v", err)
	}
	clientA.Close()
	hubA.Close()
	if err := seedAgent.Exit(); err != nil {
		t.Fatalf("seed agent exit: %v", err)
	}

	restoredAgent := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithDB(database),
		agent.WithSessionDirectory(directory),
	)
	go restoredAgent.Run()
	runtimeB, err := NewRuntimeWithPersistence(restoredAgent, database, directory)
	if err != nil {
		t.Fatalf("runtime B: %v", err)
	}
	hubB, err := New(runtimeB)
	if err != nil {
		t.Fatalf("hub B: %v", err)
	}
	defer hubB.Close()
	clientB := connectHub(t, hubB)
	defer clientB.Close()

	prepared, err := clientB.PrepareRestore(seedID)
	if err != nil {
		t.Fatalf("prepare_restore: %v", err)
	}
	if _, err := clientB.RestoreCommit(prepared.AttachID); err != nil {
		t.Fatalf("restore_commit: %v", err)
	}
	afterTail, err := clientB.TranscriptTail(2, "")
	if err != nil {
		t.Fatalf("post-restore tail: %v", err)
	}
	if got, want := itemIDs(afterTail.Window.Items), itemIDs(beforeTail.Window.Items); !equalIDs(got, want) {
		t.Fatalf("post-restore tail ids = %v, want the pre-save ids %v", got, want)
	}
	if afterTail.TotalItems != beforeTail.TotalItems || afterTail.HasMore != beforeTail.HasMore {
		t.Fatalf("post-restore bookkeeping = %d items has_more=%v, want %d has_more=%v",
			afterTail.TotalItems, afterTail.HasMore, beforeTail.TotalItems, beforeTail.HasMore)
	}
	afterPage, err := clientB.TranscriptTail(2, afterTail.OldestItemID)
	if err != nil {
		t.Fatalf("post-restore page: %v", err)
	}
	if got, want := itemIDs(afterPage.Window.Items), itemIDs(beforePage.Window.Items); !equalIDs(got, want) {
		t.Fatalf("post-restore page ids = %v, want the pre-save page ids %v", got, want)
	}
	if _, err := transcript.Restore(wire.SnapshotFromWindow(afterTail.Window)); err != nil {
		t.Fatalf("restored window fails transcript.Restore validation: %v", err)
	}
	if err := restoredAgent.Exit(); err != nil {
		t.Fatalf("restored agent exit: %v", err)
	}
}

// TestRestoreCommitBaselineIsWindowed restores a session longer than the
// attach tail limit over the wire: prepare_restore/restore_commit reply with
// a DefaultTailLimit-sized window plus total bookkeeping (never a full blob),
// and the TUI-side rebuild from that window renders the tail with the
// [Session interrupted] semantics intact for the crashed rows.
func TestRestoreCommitBaselineIsWindowed(t *testing.T) {
	server := streamingMockServer(t, "windowed answer")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// Seed a crash row directly: 200 completed turns plus a running turn
	// (generation + streaming text) left as the hub would have saved it.
	seedAgent := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithDB(database),
		agent.WithSessionDirectory(directory),
	)
	seedAgent.InitializeHistory()
	historyBytes, err := seedAgent.EncodeHistory()
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	crashed := scriptedTailSnapshot(t, 200)
	crashTranscript, err := transcript.Restore(crashed)
	if err != nil {
		t.Fatalf("restore scripted snapshot: %v", err)
	}
	if err := crashTranscript.StartTurn("tail-turn-crash"); err != nil {
		t.Fatalf("start crash turn: %v", err)
	}
	if err := crashTranscript.StartGeneration("tail-turn-crash", "tail-gen-crash"); err != nil {
		t.Fatalf("start crash generation: %v", err)
	}
	if err := crashTranscript.StartTextRun("tail-item-crash", "tail-turn-crash", "tail-gen-crash", transcript.KindAssistantText); err != nil {
		t.Fatalf("start crash text run: %v", err)
	}
	if err := crashTranscript.AppendText("tail-item-crash", "half an answer"); err != nil {
		t.Fatalf("append crash text: %v", err)
	}
	crashSnapshot := crashTranscript.Snapshot()
	crashData, err := json.Marshal(crashSnapshot)
	if err != nil {
		t.Fatalf("encode crash transcript: %v", err)
	}
	crashRow, err := database.CreateConversationSession(directory, db.SessionSnapshot{
		History:    historyBytes,
		Transcript: crashData,
		Preview:    "windowed crash session",
	})
	if err != nil {
		t.Fatalf("create crash row: %v", err)
	}

	liveAgent := agent.NewAgent(
		agent.WithAppConfig(mockAgentConfig(server.URL)),
		agent.WithDB(database),
		agent.WithSessionDirectory(directory),
	)
	go liveAgent.Run()
	runtimeB, err := NewRuntimeWithPersistence(liveAgent, database, directory)
	if err != nil {
		t.Fatalf("runtime B: %v", err)
	}
	hubB, err := New(runtimeB)
	if err != nil {
		t.Fatalf("hub B: %v", err)
	}
	defer hubB.Close()
	clientB := connectHub(t, hubB)
	defer clientB.Close()

	prepared, err := clientB.PrepareRestore(crashRow.ID)
	if err != nil {
		t.Fatalf("prepare_restore crash row: %v", err)
	}
	if len(prepared.Window.Items) != DefaultTailLimit {
		t.Fatalf("prepare baseline = %d items, want the DefaultTailLimit window (%d)", len(prepared.Window.Items), DefaultTailLimit)
	}
	// Normalized record: 1200 scripted items + 1 crash streaming item + the
	// appended [Session interrupted] notice.
	if prepared.TotalItems != len(crashSnapshot.Items)+1 {
		t.Fatalf("prepare total_items = %d, want the full normalized record (%d items)",
			prepared.TotalItems, len(crashSnapshot.Items)+1)
	}
	if prepared.TotalItems <= len(prepared.Window.Items) {
		t.Fatalf("prepare total_items = %d with a %d-item window, want older items behind the window",
			prepared.TotalItems, len(prepared.Window.Items))
	}

	committed, err := clientB.RestoreCommit(prepared.AttachID)
	if err != nil {
		t.Fatalf("restore_commit: %v", err)
	}
	if len(committed.Window.Items) != DefaultTailLimit || committed.TotalItems != prepared.TotalItems {
		t.Fatalf("commit baseline = %d items total %d, want a %d-item window with total %d",
			len(committed.Window.Items), committed.TotalItems, DefaultTailLimit, prepared.TotalItems)
	}

	// The normalization landed in the carried window: the interrupted notice
	// is the newest item and the crash rows are terminal.
	last := committed.Window.Items[len(committed.Window.Items)-1]
	if last.Text != "[Session interrupted]" || last.Kind != transcript.KindNotice {
		t.Fatalf("window tail item = %q/%q, want the [Session interrupted] notice", last.Kind, last.Text)
	}
	var sawIncompleteTurn, sawIncompleteItem bool
	for _, turn := range committed.Window.Turns {
		if turn.State == transcript.StateIncomplete {
			sawIncompleteTurn = true
		}
	}
	for _, item := range committed.Window.Items {
		if item.TurnID == "tail-turn-crash" {
			sawIncompleteItem = item.State == transcript.StateIncomplete
		}
	}
	if !sawIncompleteTurn || !sawIncompleteItem {
		t.Fatalf("window crash rows: incomplete turn=%v incomplete item=%v, want both normalized to incomplete",
			sawIncompleteTurn, sawIncompleteItem)
	}

	// TUI-side rebuild: the window+context alone seeds a valid conversation
	// model rendering the tail.
	conversation, err := component.RestoreConversationModel(wire.SnapshotFromWindow(committed.Window))
	if err != nil {
		t.Fatalf("component rebuild from window: %v", err)
	}
	rebuilt := conversation.Projector.Snapshot()
	if len(rebuilt.Items) != DefaultTailLimit {
		t.Fatalf("rebuilt conversation = %d items, want the window size %d", len(rebuilt.Items), DefaultTailLimit)
	}
	var rebuiltSawInterrupted bool
	for _, item := range rebuilt.Items {
		if item.Text == "[Session interrupted]" {
			rebuiltSawInterrupted = true
		}
	}
	if !rebuiltSawInterrupted {
		t.Fatal("rebuilt conversation lost the [Session interrupted] semantics")
	}
	if err := liveAgent.Exit(); err != nil {
		t.Fatalf("live agent exit: %v", err)
	}
}
