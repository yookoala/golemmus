package agent

// Tests for the queue_status tool (decision 012, phase 2 deliverable C):
// writes go through the injected QueueStatusWriter, the tool result text is
// minimal, and the tool is only ever built on-demand — the general tool
// registry stays unchanged (nothing here registers into agent.tools).

import (
	"context"
	"testing"
)

// fakeQueueStatusWriter records the writes the tool performed.
type fakeQueueStatusWriter struct {
	pendingUser []string
	done        []string
	failWith    error
}

func (w *fakeQueueStatusWriter) MarkPendingUser(itemID string) error {
	if w.failWith != nil {
		return w.failWith
	}
	w.pendingUser = append(w.pendingUser, itemID)
	return nil
}

func (w *fakeQueueStatusWriter) MarkDone(itemID string) error {
	if w.failWith != nil {
		return w.failWith
	}
	w.done = append(w.done, itemID)
	return nil
}

func TestQueueStatusToolWritesPendingUser(t *testing.T) {
	writer := &fakeQueueStatusWriter{}
	qt := NewQueueStatusTool("q-3", writer)
	result, err := qt.Use(context.Background(), `{"item_id":"q-3","result":"pending_user"}`)
	if err != nil {
		t.Fatalf("Use: %v", err)
	}
	if len(writer.pendingUser) != 1 || writer.pendingUser[0] != "q-3" {
		t.Fatalf("MarkPendingUser calls = %v", writer.pendingUser)
	}
	if len(writer.done) != 0 {
		t.Fatalf("MarkDone must not fire, got %v", writer.done)
	}
	if result != `{"status":"ok"}` {
		t.Fatalf("tool result = %q, want minimal ok marker", result)
	}
}

func TestQueueStatusToolWritesDone(t *testing.T) {
	writer := &fakeQueueStatusWriter{}
	qt := NewQueueStatusTool("q-1", writer)
	if _, err := qt.Use(context.Background(), `{"item_id":"q-1","result":"done"}`); err != nil {
		t.Fatalf("Use: %v", err)
	}
	if len(writer.done) != 1 || writer.done[0] != "q-1" {
		t.Fatalf("MarkDone calls = %v", writer.done)
	}
	if len(writer.pendingUser) != 0 {
		t.Fatalf("MarkPendingUser must not fire, got %v", writer.pendingUser)
	}
}

func TestQueueStatusToolDefaultsItemID(t *testing.T) {
	writer := &fakeQueueStatusWriter{}
	qt := NewQueueStatusTool("q-7", writer)
	if _, err := qt.Use(context.Background(), `{"result":"pending_user"}`); err != nil {
		t.Fatalf("Use with omitted item_id: %v", err)
	}
	if len(writer.pendingUser) != 1 || writer.pendingUser[0] != "q-7" {
		t.Fatalf("omitted item_id should default to the reviewed item, got %v", writer.pendingUser)
	}
}

func TestQueueStatusToolRejectsBadArguments(t *testing.T) {
	writer := &fakeQueueStatusWriter{}
	qt := NewQueueStatusTool("q-2", writer)
	for _, input := range []string{
		`{"item_id":"q-9","result":"pending_user"}`, // mismatched item
		`{"item_id":"q-2","result":"parked"}`,       // invalid result
		`{"item_id":"q-2","result":"done","extra":1}`,
		`not json`,
	} {
		if _, err := qt.Use(context.Background(), input); err == nil {
			t.Fatalf("Use(%q) should fail", input)
		}
	}
	if len(writer.pendingUser)+len(writer.done) != 0 {
		t.Fatal("rejected calls must not write")
	}
}

func TestQueueStatusToolSurfacesWriterError(t *testing.T) {
	writer := &fakeQueueStatusWriter{failWith: errAlreadyDone}
	qt := NewQueueStatusTool("q-4", writer)
	if _, err := qt.Use(context.Background(), `{"item_id":"q-4","result":"done"}`); err == nil {
		t.Fatal("writer error should surface as a tool error")
	}
}

func TestQueueStatusToolSchema(t *testing.T) {
	info := NewQueueStatusTool("q-5", &fakeQueueStatusWriter{}).Info()
	if info.Type != "function" || info.Function == nil || info.Function.Name != "queue_status" {
		t.Fatalf("schema = %+v", info)
	}
	parameters, ok := info.Function.Parameters.(map[string]any)
	if !ok {
		t.Fatalf("parameters type %T", info.Function.Parameters)
	}
	required, _ := parameters["required"].([]string)
	if len(required) != 2 || required[0] != "item_id" || required[1] != "result" {
		t.Fatalf("required = %v", required)
	}
	properties, _ := parameters["properties"].(map[string]any)
	result, _ := properties["result"].(map[string]any)
	enum, _ := result["enum"].([]string)
	if len(enum) != 2 || enum[0] != "pending_user" || enum[1] != "done" {
		t.Fatalf("result enum = %v", enum)
	}
}

var errAlreadyDone = &queueStatusTestError{"queue item q-4 is done and is not doing"}

type queueStatusTestError struct{ msg string }

func (e *queueStatusTestError) Error() string { return e.msg }
// TestQueueStatusToolNotInGeneralRegistry asserts the tool is only ever
// built on-demand for the branch-out: a freshly constructed agent (the path
// the hub uses) has no queue_status in its general tool registry, whether or
// not a queue writer exists.
func TestQueueStatusToolNotInGeneralRegistry(t *testing.T) {
	a := NewAgent()
	defer a.Exit()
	if a.HasTool("queue_status") {
		t.Fatal("queue_status must not be in the general tool registry")
	}
	// Even with a writer in hand, building the tool does not register it.
	_ = NewQueueStatusTool("q-1", &fakeQueueStatusWriter{})
	if a.HasTool("queue_status") {
		t.Fatal("constructing the tool must not register it anywhere")
	}
}
