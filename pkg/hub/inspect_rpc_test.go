package hub

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/yookoala/golemmus/pkg/wire"
)

func TestHubSessionSkillsAndToolsRPC(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	server := streamingMockServer(t, "mock reply")
	defer server.Close()
	database := openTestDatabase(t)
	directory := testSessionDirectory(t)

	// Place one project-local skill and one global skill.
	projSkillDir := filepath.Join(directory, ".golemmus", "skills", "proj-alpha")
	if err := os.MkdirAll(projSkillDir, 0o755); err != nil {
		t.Fatalf("mkdir proj skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projSkillDir, "SKILL.md"),
		[]byte("---\nname: proj-alpha\ndescription: Project local alpha\n---\nBody\n"), 0o644); err != nil {
		t.Fatalf("write proj skill: %v", err)
	}

	globalSkillDir := filepath.Join(home, ".agents", "skills", "global-beta")
	if err := os.MkdirAll(globalSkillDir, 0o755); err != nil {
		t.Fatalf("mkdir global skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(globalSkillDir, "SKILL.md"),
		[]byte("---\nname: global-beta\ndescription: Global beta skill\n---\nBody\n"), 0o644); err != nil {
		t.Fatalf("write global skill: %v", err)
	}

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, directory))
	if err != nil {
		t.Fatalf("newSupervisedHub: %v", err)
	}
	defer h.Close()

	ctrl := dialRawHub(t, h)
	defer ctrl.conn.Close()

	// Unattached connection receives a clean error for both RPCs.
	if resp := rawCall(t, ctrl, wire.MethodSessionSkills, wire.SessionSkillsParams{}); resp.Error == "" {
		t.Fatal("expected unattached session_skills to return an error")
	}
	if resp := rawCall(t, ctrl, wire.MethodSessionTools, wire.SessionToolsParams{}); resp.Error == "" {
		t.Fatal("expected unattached session_tools to return an error")
	}

	// Create session as controller.
	createResp := rawCall(t, ctrl, wire.MethodSessionsCreate, wire.SessionsCreateParams{Directory: directory})
	if createResp.Error != "" {
		t.Fatalf("sessions_create: %s", createResp.Error)
	}
	var created wire.SessionsAttachResult
	if err := json.Unmarshal(createResp.Result, &created); err != nil {
		t.Fatalf("unmarshal sessions_create: %v", err)
	}

	// Controller gets loaded skills snapshot bound to runtime.Directory.
	skillsResp := rawCall(t, ctrl, wire.MethodSessionSkills, wire.SessionSkillsParams{})
	if skillsResp.Error != "" {
		t.Fatalf("controller session_skills error: %s", skillsResp.Error)
	}
	var skillsRes wire.SessionSkillsResult
	if err := json.Unmarshal(skillsResp.Result, &skillsRes); err != nil {
		t.Fatalf("unmarshal session_skills: %v", err)
	}
	if skillsRes.Snapshot.Directory != directory {
		t.Fatalf("Snapshot.Directory = %q, want %q", skillsRes.Snapshot.Directory, directory)
	}
	if len(skillsRes.Snapshot.Skills) != 2 {
		t.Fatalf("len(Skills) = %d, want 2: %+v", len(skillsRes.Snapshot.Skills), skillsRes.Snapshot.Skills)
	}
	if skillsRes.Snapshot.Skills[0].Name != "global-beta" || skillsRes.Snapshot.Skills[0].Scope != "global" {
		t.Errorf("Skills[0] = %+v, want global-beta (global)", skillsRes.Snapshot.Skills[0])
	}
	if skillsRes.Snapshot.Skills[1].Name != "proj-alpha" || skillsRes.Snapshot.Skills[1].Scope != "project" {
		t.Errorf("Skills[1] = %+v, want proj-alpha (project)", skillsRes.Snapshot.Skills[1])
	}

	// Controller gets loaded tools snapshot.
	toolsResp := rawCall(t, ctrl, wire.MethodSessionTools, wire.SessionToolsParams{})
	if toolsResp.Error != "" {
		t.Fatalf("controller session_tools error: %s", toolsResp.Error)
	}
	var toolsRes wire.SessionToolsResult
	if err := json.Unmarshal(toolsResp.Result, &toolsRes); err != nil {
		t.Fatalf("unmarshal session_tools: %v", err)
	}
	if len(toolsRes.Snapshot.Tools) == 0 {
		t.Fatal("expected non-empty tools snapshot")
	}
	if toolsRes.Snapshot.AgentProfile != "default" {
		t.Errorf("AgentProfile = %q, want %q", toolsRes.Snapshot.AgentProfile, "default")
	}
	if toolsRes.Snapshot.Executor == "" {
		t.Error("Executor label is empty")
	}

	// Read-only viewer is also allowed to call both RPCs.
	viewer := dialRawHub(t, h)
	defer viewer.conn.Close()
	if vAttach := rawCall(t, viewer, wire.MethodSessionsView, wire.SessionsSessionParams{SessionID: created.SessionID}); vAttach.Error != "" {
		t.Fatalf("viewer attach: %s", vAttach.Error)
	}
	vSkillsResp := rawCall(t, viewer, wire.MethodSessionSkills, nil)
	if vSkillsResp.Error != "" {
		t.Fatalf("viewer session_skills error: %s", vSkillsResp.Error)
	}
	var vSkillsRes wire.SessionSkillsResult
	if err := json.Unmarshal(vSkillsResp.Result, &vSkillsRes); err != nil {
		t.Fatalf("unmarshal viewer session_skills: %v", err)
	}
	if len(vSkillsRes.Snapshot.Skills) != len(skillsRes.Snapshot.Skills) {
		t.Fatalf("viewer skills count = %d, want %d", len(vSkillsRes.Snapshot.Skills), len(skillsRes.Snapshot.Skills))
	}

	vToolsResp := rawCall(t, viewer, wire.MethodSessionTools, nil)
	if vToolsResp.Error != "" {
		t.Fatalf("viewer session_tools error: %s", vToolsResp.Error)
	}
	var vToolsRes wire.SessionToolsResult
	if err := json.Unmarshal(vToolsResp.Result, &vToolsRes); err != nil {
		t.Fatalf("unmarshal viewer session_tools: %v", err)
	}
	if len(vToolsRes.Snapshot.Tools) != len(toolsRes.Snapshot.Tools) {
		t.Fatalf("viewer tools count = %d, want %d", len(vToolsRes.Snapshot.Tools), len(toolsRes.Snapshot.Tools))
	}
}
