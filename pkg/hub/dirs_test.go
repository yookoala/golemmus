package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
