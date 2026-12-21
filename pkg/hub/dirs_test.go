package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestHubDirsRPCWithoutAttachedSessionAndEdgeCases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		canonicalHome = home
	}

	// Build directory tree: Beta/, alpha/, .hidden/, plain.txt, link-to-dir -> alpha, link-to-file -> plain.txt
	for _, d := range []string{"Beta", "alpha", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	plainFile := filepath.Join(home, "plain.txt")
	if err := os.WriteFile(plainFile, []byte("hello"), 0644); err != nil {
		t.Fatalf("write plain file: %v", err)
	}
	if err := os.Symlink(filepath.Join(home, "alpha"), filepath.Join(home, "link-to-dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := os.Symlink(plainFile, filepath.Join(home, "link-to-file")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}

	server := streamingMockServer(t, "unused")
	defer server.Close()
	database := openTestDatabase(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, canonicalHome))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	// Unattached connection (no sessions_create / sessions_attach yet!) can call hub_dirs.
	client := dialRawHub(t, h)

	// 1. Empty path defaults to hub $HOME, excludes hidden by default, sorts case-insensitively,
	//    includes symlink-to-dir and excludes regular files and symlink-to-file.
	resp := mustRPC(t, client, "dirs-home", wire.MethodHubDirs, wire.HubDirsParams{})
	var res wire.HubDirsResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal hub_dirs: %v", err)
	}
	if res.Path != canonicalHome || res.Home != canonicalHome {
		t.Fatalf("Path=%q Home=%q, want %q", res.Path, res.Home, canonicalHome)
	}
	if res.Parent != filepath.Dir(canonicalHome) {
		t.Fatalf("Parent=%q, want %q", res.Parent, filepath.Dir(canonicalHome))
	}
	var names []string
	for _, e := range res.Entries {
		names = append(names, e.Name)
	}
	wantNames := []string{"alpha", "Beta", "link-to-dir"}
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("entries = %v, want %v", names, wantNames)
	}

	// 2. ShowHidden: true includes .hidden with Hidden=true.
	resp = mustRPC(t, client, "dirs-hidden", wire.MethodHubDirs, wire.HubDirsParams{Path: "~", ShowHidden: true})
	var hiddenRes wire.HubDirsResult
	if err := json.Unmarshal(resp.Result, &hiddenRes); err != nil {
		t.Fatalf("unmarshal hidden hub_dirs: %v", err)
	}
	foundHidden := false
	for _, e := range hiddenRes.Entries {
		if e.Name == ".hidden" && e.Hidden {
			foundHidden = true
		}
	}
	if !foundHidden {
		t.Fatalf("ShowHidden=true did not include .hidden: %+v", hiddenRes.Entries)
	}

	// 3. ~/Beta resolves cleanly.
	resp = mustRPC(t, client, "dirs-sub", wire.MethodHubDirs, wire.HubDirsParams{Path: "~/Beta"})
	var subRes wire.HubDirsResult
	if err := json.Unmarshal(resp.Result, &subRes); err != nil {
		t.Fatalf("unmarshal sub hub_dirs: %v", err)
	}
	if subRes.Path != filepath.Join(canonicalHome, "Beta") || subRes.Parent != canonicalHome {
		t.Fatalf("subRes = %+v", subRes)
	}

	// 4. Root "/" has empty Parent.
	resp = mustRPC(t, client, "dirs-root", wire.MethodHubDirs, wire.HubDirsParams{Path: "/"})
	var rootRes wire.HubDirsResult
	if err := json.Unmarshal(resp.Result, &rootRes); err != nil {
		t.Fatalf("unmarshal root hub_dirs: %v", err)
	}
	if rootRes.Path != "/" || rootRes.Parent != "" {
		t.Fatalf("rootRes = %+v, want Path='/' Parent=''", rootRes)
	}

	// 5. File path and non-existent path return clean errors.
	if err := client.send(wire.Request{ID: "dirs-file", Method: wire.MethodHubDirs, Params: mustJSON(wire.HubDirsParams{Path: plainFile})}); err != nil {
		t.Fatalf("send file req: %v", err)
	}
	frame := nextResponseFrame(t, client, "dirs-file")
	if frame.Error == "" || !strings.Contains(frame.Error, "not a directory") {
		t.Fatalf("file path error = %q, want not a directory", frame.Error)
	}

	if err := client.send(wire.Request{ID: "dirs-missing", Method: wire.MethodHubDirs, Params: mustJSON(wire.HubDirsParams{Path: filepath.Join(home, "does-not-exist")})}); err != nil {
		t.Fatalf("send missing req: %v", err)
	}
	frame = nextResponseFrame(t, client, "dirs-missing")
	if frame.Error == "" {
		t.Fatal("missing path returned empty error")
	}
}

func nextResponseFrame(t *testing.T, client *rawWireClient, id string) rawWireFrame {
	t.Helper()
	for {
		frame := nextFrame(t, client, 5_000_000_000)
		if frame.ID == id {
			return frame
		}
	}
}

func TestHubMkdirRPCValidationAndCreation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		canonicalHome = home
	}

	parentDir := filepath.Join(canonicalHome, "workspace")
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	plainFile := filepath.Join(canonicalHome, "file.txt")
	if err := os.WriteFile(plainFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	server := streamingMockServer(t, "unused")
	defer server.Close()
	database := openTestDatabase(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, canonicalHome))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	// Unattached connection (no session attached) can call hub_mkdir.
	client := dialRawHub(t, h)

	// 1. Success inside explicit parent.
	resp := mustRPC(t, client, "mkdir-ok", wire.MethodHubMkdir, wire.HubMkdirParams{
		Parent: parentDir,
		Name:   "new-project",
	})
	var res wire.HubMkdirResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal hub_mkdir: %v", err)
	}
	wantPath := filepath.Join(parentDir, "new-project")
	if res.Path != wantPath {
		t.Fatalf("Path = %q, want %q", res.Path, wantPath)
	}
	if st, statErr := os.Stat(wantPath); statErr != nil || !st.IsDir() {
		t.Fatalf("created dir missing or not dir: %v", statErr)
	}

	// 2. Empty parent defaults to $HOME.
	resp = mustRPC(t, client, "mkdir-home", wire.MethodHubMkdir, wire.HubMkdirParams{
		Name: "in-home",
	})
	var homeRes wire.HubMkdirResult
	if err := json.Unmarshal(resp.Result, &homeRes); err != nil {
		t.Fatalf("unmarshal home mkdir: %v", err)
	}
	if homeRes.Path != filepath.Join(canonicalHome, "in-home") {
		t.Fatalf("homeRes.Path = %q, want %q", homeRes.Path, filepath.Join(canonicalHome, "in-home"))
	}

	// 3. Existing directory returns an error.
	if err := client.send(wire.Request{
		ID:     "mkdir-dup",
		Method: wire.MethodHubMkdir,
		Params: mustJSON(wire.HubMkdirParams{Parent: parentDir, Name: "new-project"}),
	}); err != nil {
		t.Fatalf("send dup: %v", err)
	}
	frame := nextResponseFrame(t, client, "mkdir-dup")
	if frame.Error == "" {
		t.Fatal("duplicate directory creation succeeded, want error")
	}

	// 4. Invalid names (empty, whitespace, ., .., /, \, NUL) are rejected.
	invalidNames := []string{"", "   ", ".", "..", "a/b", "a\\b", "bad\x00name", "/abs"}
	for i, name := range invalidNames {
		id := "mkdir-bad-" + string(rune('a'+i))
		if err := client.send(wire.Request{
			ID:     id,
			Method: wire.MethodHubMkdir,
			Params: mustJSON(wire.HubMkdirParams{Parent: parentDir, Name: name}),
		}); err != nil {
			t.Fatalf("send invalid %q: %v", name, err)
		}
		f := nextResponseFrame(t, client, id)
		if f.Error == "" {
			t.Fatalf("invalid name %q succeeded, want error", name)
		}
	}

	// 5. Non-existent parent and file-as-parent return errors.
	for _, tc := range []struct {
		id     string
		parent string
	}{
		{id: "mkdir-noparent", parent: filepath.Join(canonicalHome, "does-not-exist")},
		{id: "mkdir-fileparent", parent: plainFile},
	} {
		if err := client.send(wire.Request{
			ID:     tc.id,
			Method: wire.MethodHubMkdir,
			Params: mustJSON(wire.HubMkdirParams{Parent: tc.parent, Name: "child"}),
		}); err != nil {
			t.Fatalf("send %s: %v", tc.id, err)
		}
		f := nextResponseFrame(t, client, tc.id)
		if f.Error == "" {
			t.Fatalf("%s succeeded, want error", tc.id)
		}
	}
}

func TestHubRecentDirsRPCAggregationOrderingAndFiltering(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		canonicalHome = home
	}

	dirOld := filepath.Join(canonicalHome, "old-proj")
	dirNew := filepath.Join(canonicalHome, "new-proj")
	dirActive := filepath.Join(canonicalHome, "active-proj")
	dirDeleted := filepath.Join(canonicalHome, "deleted-proj")
	for _, d := range []string{dirOld, dirNew, dirActive, dirDeleted} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	server := streamingMockServer(t, "unused")
	defer server.Close()
	database := openTestDatabase(t)
	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, canonicalHome))
	if err != nil {
		t.Fatalf("supervised hub: %v", err)
	}
	defer h.Close()

	// Unattached connection can call hub_recent_dirs even when hub has 0 sessions.
	client := dialRawHub(t, h)
	resp := mustRPC(t, client, "recent-empty", wire.MethodHubRecentDirs, struct{}{})
	var emptyRes wire.HubRecentDirsResult
	if err := json.Unmarshal(resp.Result, &emptyRes); err != nil {
		t.Fatalf("unmarshal empty recent: %v", err)
	}
	if emptyRes.Home != canonicalHome {
		t.Fatalf("Home = %q, want %q", emptyRes.Home, canonicalHome)
	}
	if len(emptyRes.Directories) != 0 {
		t.Fatalf("expected 0 recent dirs on empty hub, got %+v", emptyRes.Directories)
	}

	// Seed sessions across directories:
	// - dirActive: oldest on disk, but we'll attach a live controller so ActiveCount=1 (ranks first).
	// - dirOld: 2 sessions, older than dirNew.
	// - dirNew: 1 session, newest idle.
	// - dirDeleted: 1 session, then remove directory from disk (must be filtered out).
	// - empty session in dirOld: must not be counted.
	activeRow := seedValidRow(t, database, dirActive, "active prompt")
	time.Sleep(5 * time.Millisecond)
	oldRow1 := seedValidRow(t, database, dirOld, "old first")
	time.Sleep(5 * time.Millisecond)
	if _, err := database.CreateConversationSession(dirOld, db.SessionSnapshot{
		History:    oldRow1.History,
		Transcript: oldRow1.Transcript,
		Title:      "Old Custom Title",
		Preview:    "old second",
	}); err != nil {
		t.Fatalf("create oldRow2: %v", err)
	}
	// Empty session row (no user messages/transcript items/queue) in dirOld should be ignored.
	if _, err := database.CreateConversationSession(dirOld, db.SessionSnapshot{
		History:    []byte("[]"),
		Transcript: []byte("{}"),
	}); err != nil {
		t.Fatalf("create empty row: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	seedValidRow(t, database, dirNew, "new prompt")
	seedValidRow(t, database, dirDeleted, "gone prompt")
	if err := os.RemoveAll(dirDeleted); err != nil {
		t.Fatalf("remove dirDeleted: %v", err)
	}

	// Attach a controller to activeRow so dirActive has ActiveCount == 1.
	activeClient := dialRawHub(t, h)
	attachResp := mustRPC(t, activeClient, "attach-active", wire.MethodSessionsAttach, wire.SessionsAttachParams{
		SessionID: activeRow.ID,
	})
	var attachRes wire.SessionsAttachResult
	if err := json.Unmarshal(attachResp.Result, &attachRes); err != nil {
		t.Fatalf("unmarshal attach: %v", err)
	}
	if attachRes.AttachID != "" {
		mustRPC(t, activeClient, "commit-active", wire.MethodRestoreCommit, wire.RestoreCommitParams{
			AttachID: attachRes.AttachID,
		})
	}

	// Query hub_recent_dirs from the unattached client.
	resp = mustRPC(t, client, "recent-populated", wire.MethodHubRecentDirs, struct{}{})
	var res wire.HubRecentDirsResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatalf("unmarshal recent: %v", err)
	}
	if len(res.Directories) != 3 {
		t.Fatalf("got %d directories (%+v), want 3 (deleted dir filtered out)", len(res.Directories), res.Directories)
	}

	// Expected order: dirActive (active) -> dirNew (newest idle) -> dirOld (older idle).
	if res.Directories[0].Path != dirActive || res.Directories[0].ActiveCount != 1 || res.Directories[0].SessionCount != 1 {
		t.Fatalf("dir[0] = %+v, want %q active=1 count=1", res.Directories[0], dirActive)
	}
	if res.Directories[1].Path != dirNew || res.Directories[1].SessionCount != 1 || res.Directories[1].LatestTitle != "new prompt" {
		t.Fatalf("dir[1] = %+v, want %q count=1 title='new prompt'", res.Directories[1], dirNew)
	}
	if res.Directories[2].Path != dirOld || res.Directories[2].SessionCount != 2 || res.Directories[2].LatestTitle != "Old Custom Title" {
		t.Fatalf("dir[2] = %+v, want %q count=2 title='Old Custom Title'", res.Directories[2], dirOld)
	}
}
