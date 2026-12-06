package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

// TestSubagentInspectLiveChildTranscript pins subagent_inspect on a real
// background child: the runtime's record pump (the same path supervisor
// adoption starts) fans the stamped child events into the per-subagent
// projector, and the inspect RPC must answer with the child's streaming text
// under the child's own generation id — no synthetic turns, no duplicate
// generation errors. This is the hub-side twin of the phase-5 smoke leg (c).
func TestSubagentInspectLiveChildTranscript(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		latestUser := ""
		for _, message := range payload.Messages {
			if message.Role == "user" {
				latestUser = message.Content
			}
		}
		switch {
		case latestUser == "probe spawn":
			writeExecutorCompletion(writer, map[string]any{
				"tool_calls": []any{executorTestCall("probe-spawn", "spawn_subagent", `{"prompt":"PROBE_CHILD","background":true}`)},
			}, "tool_calls")
		case latestUser == "PROBE_CHILD":
			writer.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := writer.(http.Flusher)
			for _, word := range []string{"probe", "child", "answer"} {
				fmt.Fprintf(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"%s \"}}]}\n\n", word)
				if flusher != nil {
					flusher.Flush()
				}
				time.Sleep(40 * time.Millisecond)
			}
			fmt.Fprintf(writer, "data: %s\n\ndata: [DONE]\n\n", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
			if flusher != nil {
				flusher.Flush()
			}
		default:
			writeExecutorCompletion(writer, map[string]any{"content": "probe parent continues"}, "stop")
		}
	}))
	defer server.Close()

	a := agent.NewAgent(agent.WithAppConfig(mockAgentConfig(server.URL)))
	go a.Run()
	rt := NewRuntime(a)
	h, err := New(rt)
	if err != nil {
		t.Fatalf("hub new: %v", err)
	}
	defer func() {
		h.Close()
		if err := a.Exit(); err != nil {
			t.Errorf("agent exit: %v", err)
		}
	}()

	// hub.New adopted the runtime and started its record pump: stamped child
	// events reach the per-subagent projector through the production path.
	if err := a.Send(&agent.Request{Content: "probe spawn", TurnID: "probe-turn"}); err != nil {
		t.Fatalf("send: %v", err)
	}
	deadline := time.After(15 * time.Second)
	var childID string
	for childID == "" {
		snapshot := a.SubagentSnapshot()
		for _, entry := range snapshot {
			if entry.Background && entry.Status != agent.SubagentStatusRunning {
				childID = entry.ID
			}
		}
		if childID != "" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("the background child never finished: %+v", snapshot)
		case <-time.After(100 * time.Millisecond):
		}
	}

	client := dialRawHub(t, h)
	mustRPC(t, client, "live-attach", wire.MethodSessionsAttach, wire.SessionsAttachParams{SessionID: rt.SessionID()})
	result := decodeSubagentInspect(t, mustRPC(t, client, "live-insp", wire.MethodSubagentInspect, wire.SubagentInspectParams{SubagentID: childID}))
	if result.SubagentID != childID {
		t.Fatalf("inspect id = %q, want the live child %q", result.SubagentID, childID)
	}
	text := ""
	sawSetup := false
	for _, item := range result.Window.Items {
		text += item.Text + "\n"
		if strings.Contains(item.Text, "[Error") {
			t.Fatalf("live child transcript carries an error item: %+v", result.Window.Items)
		}
		if item.Kind == "subagent_setup" {
			sawSetup = true
			if item.SubagentSetup == nil || item.SubagentSetup.Prompt == "" {
				t.Fatalf("live child subagent_setup missing setup details: %+v", item)
			}
			continue
		}
		if item.Kind != "assistant_text" {
			t.Fatalf("live child transcript item kind = %v, want assistant_text or subagent_setup: %+v", item.Kind, item)
		}
		if item.GenerationID == "" {
			t.Fatalf("live child transcript item has no child generation id: %+v", item)
		}
	}
	if !sawSetup {
		t.Fatalf("live child transcript missing initial subagent_setup item: %+v", result.Window.Items)
	}
	if !strings.Contains(text, "probe child answer") {
		t.Fatalf("live child transcript = %q, want the child's streamed answer", text)
	}
}
