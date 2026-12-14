package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestHubTildeExpansionInCreateListAndNewestAvailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	projectDir := filepath.Join(home, "Workspace", "myproj")
	if err := os.MkdirAll(projectDir, 0755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	canonicalProject, err := db.CanonicalDirectory(projectDir)
	if err != nil {
		t.Fatalf("canonical project: %v", err)
	}

	server := streamingMockServer(t, "tilde reply")
	defer server.Close()
	database := openTestDatabase(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, canonicalProject))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	client := dialRawHub(t, h)
	created := decodeAttachResult(t, mustRPC(t, client, "create-tilde", wire.MethodSessionsCreate, wire.SessionsCreateParams{
		Directory: "~/Workspace/myproj",
	}))
	if created.Session == nil || created.Session.Directory != canonicalProject {
		t.Fatalf("created session directory = %+v, want %q", created.Session, canonicalProject)
	}

	// Send one prompt so the session is non-empty and visible in sessions_list / newest_available.
	mustRPC(t, client, "sub-tilde", wire.MethodEventsSubscribe, wire.EventsSubscribeParams{FromSeq: 0})
	mustRPC(t, client, "send-tilde", wire.MethodSend, wire.SendParams{
		Request: agent.Request{Kind: agent.RequestKindUser, TurnID: "t-tilde", Content: "hello tilde"},
	})
	waitFor(t, "session row to persist prompt", func() bool {
		row, getErr := database.GetConversationSession(created.SessionID, canonicalProject)
		return getErr == nil && sessionHasPrompt(row.History, row.Transcript)
	})

	// sessions_list with "~/Workspace/myproj" must find the created session.
	listResp := mustRPC(t, client, "list-tilde", wire.MethodSessionsList, wire.SessionsListParams{
		Directory: "~/Workspace/myproj",
	})
	var listed []wire.SessionRuntimeInfo
	if err := json.Unmarshal(listResp.Result, &listed); err != nil {
		t.Fatalf("unmarshal sessions_list: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.SessionID {
		t.Fatalf("sessions_list(~/Workspace/myproj) = %+v, want [%s]", listed, created.SessionID)
	}

	// Detach & release lease so newest_available can find it using "~/Workspace/myproj".
	h.sup.closeRuntimeNow(h.sup.runtimeFor(created.SessionID))
	newestResp := mustRPC(t, client, "newest-tilde", wire.MethodSessionsNewestAvailable, wire.NewestAvailableParams{
		Directory: "~/Workspace/myproj",
	})
	var newest wire.NewestAvailableResult
	if err := json.Unmarshal(newestResp.Result, &newest); err != nil {
		t.Fatalf("unmarshal newest_available: %v", err)
	}
	if !newest.Available || newest.Session.ID != created.SessionID {
		t.Fatalf("sessions_newest_available(~/Workspace/myproj) = %+v, want available %s", newest, created.SessionID)
	}
}

func TestExpandHomeDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	got, err := expandHomeDir("~")
	if err != nil || got != home {
		t.Fatalf("expandHomeDir(~) = %q, %v; want %q", got, err, home)
	}
	got, err = expandHomeDir("~/a/b")
	if err != nil || got != filepath.Join(home, "a", "b") {
		t.Fatalf("expandHomeDir(~/a/b) = %q, %v; want %q", got, err, filepath.Join(home, "a", "b"))
	}
	got, err = expandHomeDir("/abs/path")
	if err != nil || got != "/abs/path" {
		t.Fatalf("expandHomeDir(/abs/path) = %q, %v; want /abs/path", got, err)
	}
}
