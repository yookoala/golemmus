package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestHubBashRPC_StreamInspectRoleGateTerminateAndBackground(t *testing.T) {
	var turnStage sync.Map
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
		for _, m := range payload.Messages {
			if m.Role == "user" {
				latestUser = m.Content
			}
		}
		switch latestUser {
		case "run bg bash":
			if _, seen := turnStage.LoadOrStore("bg", true); !seen {
				writeExecutorCompletion(writer, map[string]any{
					"tool_calls": []any{executorTestCall("call-bg-bash", "bash", `{"command":"printf 'bg-live\\n'; sleep 30","description":"Long background job","background":true}`)},
				}, "tool_calls")
				return
			}
			writeExecutorCompletion(writer, map[string]any{"content": "started bg bash"}, "stop")
		case "run fg bash":
			if _, seen := turnStage.LoadOrStore("fg", true); !seen {
				writeExecutorCompletion(writer, map[string]any{
					"tool_calls": []any{executorTestCall("call-fg-bash", "bash", `{"command":"printf 'fg-live\\n'; sleep 30","description":"Detachable foreground job"}`)},
				}, "tool_calls")
				return
			}
			writeExecutorCompletion(writer, map[string]any{"content": "detached fg bash"}, "stop")
		default:
			writeExecutorCompletion(writer, map[string]any{"content": "ok"}, "stop")
		}
	}))
	defer server.Close()

	database := openTestDatabase(t)
	directory := testSessionDirectory(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	controller := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, controller, "create", wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory}))
	mustRPC(t, controller, "sub-ctrl", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: created.SessionID})

	viewer := dialRawHub(t, h)
	mustRPC(t, viewer, "view", wire.MethodSessionsView, wire.SessionsAttachParams{SessionID: created.SessionID})
	mustRPC(t, viewer, "sub-view", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{SessionID: created.SessionID})

	// 1. Start a background bash job via controller send.
	mustRPC(t, controller, "send-bg", wire.MethodSend, wire.SendParams{Request: agent.Request{Content: "run bg bash", TurnID: "turn-bg"}})

	// Wait for live EventKindBash with chunk output on viewer stream.
	ev := waitForEventFrame(t, viewer, 5*time.Second, "viewer bash output chunk", func(f wire.EventFrame) bool {
		if f.Kind != agent.EventKindBash || f.Bash == nil || f.Bash.CallID != "call-bg-bash" {
			return false
		}
		for _, c := range f.Bash.Chunks {
			if strings.Contains(c.Data, "bg-live") {
				return true
			}
		}
		return false
	})
	bgJobID := ev.Bash.JobID

	// 2. Viewer can call bash_jobs_state and bash_job_inspect (read-only).
	stateFrame := mustRPC(t, viewer, "viewer-state", wire.MethodBashJobsState, wire.BashJobsStateParams{})
	var stateRes wire.BashJobsStateResult
	if err := json.Unmarshal(stateFrame.Result, &stateRes); err != nil {
		t.Fatalf("decode bash_jobs_state: %v", err)
	}
	if len(stateRes.Jobs) != 1 || stateRes.Jobs[0].JobID != bgJobID {
		t.Fatalf("viewer bash_jobs_state = %+v, want job %q", stateRes.Jobs, bgJobID)
	}

	inspectFrame := mustRPC(t, viewer, "viewer-inspect", wire.MethodBashJobInspect, wire.BashJobInspectParams{JobID: bgJobID})
	var inspectRes wire.BashJobInspectResult
	if err := json.Unmarshal(inspectFrame.Result, &inspectRes); err != nil {
		t.Fatalf("decode bash_job_inspect: %v", err)
	}
	if inspectRes.Job.JobID != bgJobID || inspectRes.Job.State != "running" {
		t.Fatalf("viewer bash_job_inspect = %+v, want running job %q", inspectRes.Job, bgJobID)
	}

	// 3. Viewer is rejected for mutating RPCs (bash_job_terminate and background_bash).
	if frame := rpcRoundTrip(t, viewer, "viewer-term", wire.MethodBashJobTerminate, wire.BashJobTerminateParams{JobID: bgJobID}); frame.Error == "" {
		t.Fatal("expected viewer bash_job_terminate to be rejected")
	}
	if frame := rpcRoundTrip(t, viewer, "viewer-bg", wire.MethodBackgroundBash, struct{}{}); frame.Error == "" {
		t.Fatal("expected viewer background_bash to be rejected")
	}

	// 4. Controller terminates the background bash job.
	mustRPC(t, controller, "ctrl-term", wire.MethodBashJobTerminate, wire.BashJobTerminateParams{JobID: bgJobID})
	waitForEventFrame(t, viewer, 5*time.Second, "terminated bash event", func(f wire.EventFrame) bool {
		return f.Kind == agent.EventKindBash && f.Bash != nil && f.Bash.JobID == bgJobID && f.Bash.State == "terminated"
	})

	// Wait for first turn to finish before starting second turn.
	waitForEventFrame(t, controller, 5*time.Second, "turn-bg end", func(f wire.EventFrame) bool {
		return f.TurnID == "turn-bg" && f.End
	})

	// 5. Foreground bash detached via controller background_bash RPC.
	mustRPC(t, controller, "send-fg", wire.MethodSend, wire.SendParams{Request: agent.Request{Content: "run fg bash", TurnID: "turn-fg"}})
	fgEv := waitForEventFrame(t, controller, 5*time.Second, "fg bash start", func(f wire.EventFrame) bool {
		return f.Kind == agent.EventKindBash && f.Bash != nil && f.Bash.CallID == "call-fg-bash" && f.Bash.State == "running"
	})
	fgJobID := fgEv.Bash.JobID

	bgFrame := mustRPC(t, controller, "ctrl-bg", wire.MethodBackgroundBash, struct{}{})
	var bgRes wire.BackgroundBashResult
	if err := json.Unmarshal(bgFrame.Result, &bgRes); err != nil {
		t.Fatalf("decode background_bash: %v", err)
	}
	if !bgRes.Backgrounded {
		t.Fatal("expected background_bash to report backgrounded=true")
	}

	// Turn should complete cleanly after foreground bash is detached.
	waitForEventFrame(t, controller, 5*time.Second, "turn-fg end", func(f wire.EventFrame) bool {
		return f.TurnID == "turn-fg" && f.End
	})

	// Cleanup detached job.
	mustRPC(t, controller, "ctrl-term-fg", wire.MethodBashJobTerminate, wire.BashJobTerminateParams{JobID: fgJobID})
}
