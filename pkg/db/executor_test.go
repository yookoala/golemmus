package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestFormatExecutorLabel(t *testing.T) {
	tests := []struct {
		host, user, nickname, want string
	}{
		{host: "host", want: "host"},
		{host: "host", user: "koala", want: "koala@host"},
		{host: "host", user: "koala", nickname: "dev", want: "dev (koala@host)"},
		{host: "host", nickname: "dev", want: "dev (host)"},
	}
	for _, test := range tests {
		if got := FormatExecutorLabel(test.host, test.user, test.nickname); got != test.want {
			t.Errorf("FormatExecutorLabel(%q, %q, %q) = %q, want %q", test.host, test.user, test.nickname, got, test.want)
		}
	}
}

func TestRemoteExecutorProfileUpsertOrderAndDeleteCascade(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	first, err := database.SaveRemoteExecutorProfile(RemoteExecutorProfile{Host: "host-a", User: "koala", KeyFile: "key-a", Nickname: "first", LastWorkDir: "/one"})
	if err != nil {
		t.Fatalf("save first profile: %v", err)
	}
	if err := database.SaveExecutorSessionCredential(ExecutorSessionCredential{LocalSessionKey: "session", ExecutorProfileID: first.ID, RemoteSessionID: "remote", AgentID: "agent", Password: "password", WorkDir: "/one"}); err != nil {
		t.Fatalf("save credential: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	second, err := database.SaveRemoteExecutorProfile(RemoteExecutorProfile{Host: "host-b", User: "koala", KeyFile: "key-b", Nickname: "second", LastWorkDir: "/two"})
	if err != nil {
		t.Fatalf("save second profile: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	updated, err := database.SaveRemoteExecutorProfile(RemoteExecutorProfile{Host: "host-a", User: "koala", KeyFile: "key-a", Nickname: "updated", LastWorkDir: "/three"})
	if err != nil {
		t.Fatalf("upsert first profile: %v", err)
	}
	if updated.ID != first.ID {
		t.Fatalf("upsert ID = %q, want existing ID %q", updated.ID, first.ID)
	}
	if updated.Nickname != "updated" || updated.LastWorkDir != "/three" || !updated.UsedAt.After(first.UsedAt) {
		t.Fatalf("upsert did not update profile fields and UsedAt: first=%+v updated=%+v", first, updated)
	}

	profiles, err := database.ListRemoteExecutorProfiles()
	if err != nil {
		t.Fatalf("list profiles: %v", err)
	}
	if len(profiles) != 2 || profiles[0].ID != first.ID || profiles[1].ID != second.ID {
		t.Fatalf("profiles are not deduplicated and ordered by recent use: %+v", profiles)
	}
	got, err := database.GetRemoteExecutorProfile(first.ID)
	if err != nil || got.ID != first.ID {
		t.Fatalf("get profile = %+v, %v", got, err)
	}
	if err := database.DeleteRemoteExecutorProfile(first.ID); err != nil {
		t.Fatalf("delete profile: %v", err)
	}
	gotCredential, err := database.GetExecutorSessionCredential("session", first.ID)
	if err != nil || gotCredential != nil {
		t.Fatalf("credential after profile delete = %+v, %v; want nil, nil", gotCredential, err)
	}
}

func TestExecutorSessionCredentialCRUD(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	credential := ExecutorSessionCredential{LocalSessionKey: "local", ExecutorProfileID: "profile", RemoteSessionID: "remote", AgentID: "agent", Password: "secret", WorkDir: "/work"}
	if err := database.SaveExecutorSessionCredential(credential); err != nil {
		t.Fatalf("save credential: %v", err)
	}
	got, err := database.GetExecutorSessionCredential("local", "profile")
	if err != nil || got == nil || got.RemoteSessionID != "remote" || got.Password != "secret" {
		t.Fatalf("get credential = %+v, %v", got, err)
	}
	credential.RemoteSessionID = "remote-updated"
	if err := database.SaveExecutorSessionCredential(credential); err != nil {
		t.Fatalf("upsert credential: %v", err)
	}
	got, err = database.GetExecutorSessionCredential("local", "profile")
	if err != nil || got == nil || got.RemoteSessionID != "remote-updated" {
		t.Fatalf("get updated credential = %+v, %v", got, err)
	}
	if err := database.DeleteExecutorSessionCredential("local", "profile"); err != nil {
		t.Fatalf("delete credential: %v", err)
	}
	got, err = database.GetExecutorSessionCredential("local", "profile")
	if err != nil || got != nil {
		t.Fatalf("get deleted credential = %+v, %v; want nil, nil", got, err)
	}
}

func TestConversationSessionDeleteAndPruneCascadeCredentials(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	directory := t.TempDir()
	snapshot := SessionSnapshot{History: []byte("{}"), Transcript: []byte("[]")}
	deleted, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		t.Fatalf("create session for delete: %v", err)
	}
	pruned, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		t.Fatalf("create session for prune: %v", err)
	}
	for _, session := range []ConversationSession{deleted, pruned} {
		if err := database.SaveExecutorSessionCredential(ExecutorSessionCredential{LocalSessionKey: session.ID, ExecutorProfileID: "profile", RemoteSessionID: "remote-" + session.ID, AgentID: "agent", Password: "password", WorkDir: directory}); err != nil {
			t.Fatalf("save credential for %s: %v", session.ID, err)
		}
	}
	if err := database.DeleteConversationSession(deleted.ID, directory); err != nil {
		t.Fatalf("delete conversation session: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id = ?", pruned.ID).Update("updated_at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatalf("age session for prune: %v", err)
	}
	count, err := database.PruneConversationSessions(24*time.Hour, directory)
	if err != nil || count != 1 {
		t.Fatalf("prune sessions = %d, %v; want 1, nil", count, err)
	}
	for _, session := range []ConversationSession{deleted, pruned} {
		got, err := database.GetExecutorSessionCredential(session.ID, "profile")
		if err != nil || got != nil {
			t.Errorf("credential after session cleanup for %s = %+v, %v; want nil, nil", session.ID, got, err)
		}
	}
}

func TestLightSandboxProfileCRUDAndSessionStateCascade(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}

	imgProfile, err := database.SaveLightSandboxProfile(LightSandboxProfile{
		Name:       "Go Development",
		SourceType: SandboxSourceImage,
		ImageRef:   "ghcr.io/org/go-dev:latest",
	})
	if err != nil {
		t.Fatalf("save image profile: %v", err)
	}
	if got := imgProfile.Label(); got != "Go Development (Light Sandbox)" {
		t.Fatalf("Label() = %q, want %q", got, "Go Development (Light Sandbox)")
	}
	if got := imgProfile.SourceSummary(); got != "ghcr.io/org/go-dev:latest" {
		t.Fatalf("SourceSummary() = %q, want image ref", got)
	}

	time.Sleep(2 * time.Millisecond)
	cfProfile, err := database.SaveLightSandboxProfile(LightSandboxProfile{
		Name:              "Custom Dev",
		SourceType:        SandboxSourceContainerfile,
		ContainerfilePath: "/work/Containerfile",
	})
	if err != nil {
		t.Fatalf("save containerfile profile: %v", err)
	}
	if got := cfProfile.SourceSummary(); got != "/work/Containerfile" {
		t.Fatalf("SourceSummary() = %q, want containerfile path", got)
	}

	profiles, err := database.ListLightSandboxProfiles()
	if err != nil {
		t.Fatalf("list profiles: %v", err)
	}
	if len(profiles) != 2 || profiles[0].ID != cfProfile.ID || profiles[1].ID != imgProfile.ID {
		t.Fatalf("profiles not ordered by used_at desc: %+v", profiles)
	}

	time.Sleep(2 * time.Millisecond)
	imgProfile.ImageRef = "ghcr.io/org/go-dev:1.26"
	updatedImg, err := database.SaveLightSandboxProfile(imgProfile)
	if err != nil {
		t.Fatalf("update image profile: %v", err)
	}
	if updatedImg.ID != imgProfile.ID || updatedImg.ImageRef != "ghcr.io/org/go-dev:1.26" {
		t.Fatalf("updated profile = %+v", updatedImg)
	}
	gotProfile, err := database.GetLightSandboxProfile(imgProfile.ID)
	if err != nil || gotProfile.ImageRef != "ghcr.io/org/go-dev:1.26" {
		t.Fatalf("GetLightSandboxProfile = %+v, %v", gotProfile, err)
	}
	profiles, err = database.ListLightSandboxProfiles()
	if err != nil || len(profiles) != 2 || profiles[0].ID != imgProfile.ID {
		t.Fatalf("profiles after touch = %+v, %v", profiles, err)
	}

	mounts := []SandboxMount{
		{Path: "/work/proj", ReadOnly: false},
		{Path: "/home/u/.config/app/config.json", ReadOnly: true},
	}
	if err := database.SaveLightSandboxSessionState("sess-profile-del", imgProfile.ID, "/work/proj", mounts); err != nil {
		t.Fatalf("save session state: %v", err)
	}
	state, err := database.GetLightSandboxSessionState("sess-profile-del")
	if err != nil || state == nil {
		t.Fatalf("get session state = %+v, %v", state, err)
	}
	gotMounts := state.Mounts()
	if len(gotMounts) != 2 || gotMounts[0] != mounts[0] || gotMounts[1] != mounts[1] {
		t.Fatalf("Mounts() = %+v, want %+v", gotMounts, mounts)
	}

	// Verify DeleteLightSandboxSessionState directly
	if err := database.SaveLightSandboxSessionState("sess-manual-del", cfProfile.ID, "/work/proj", mounts); err != nil {
		t.Fatalf("save manual del session state: %v", err)
	}
	if err := database.DeleteLightSandboxSessionState("sess-manual-del"); err != nil {
		t.Fatalf("delete session state: %v", err)
	}
	if got, err := database.GetLightSandboxSessionState("sess-manual-del"); err != nil || got != nil {
		t.Fatalf("state after manual delete = %+v, %v; want nil, nil", got, err)
	}

	// Verify DeleteLightSandboxProfile cascades to LightSandboxSessionState
	if err := database.DeleteLightSandboxProfile(imgProfile.ID); err != nil {
		t.Fatalf("delete profile: %v", err)
	}
	if got, err := database.GetLightSandboxSessionState("sess-profile-del"); err != nil || got != nil {
		t.Fatalf("state after profile delete = %+v, %v; want nil, nil", got, err)
	}

	// Verify DeleteConversationSession and PruneConversationSessions cascade to LightSandboxSessionState
	directory := t.TempDir()
	snapshot := SessionSnapshot{History: []byte("{}"), Transcript: []byte("[]")}
	deletedSess, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		t.Fatalf("create deleted conversation session: %v", err)
	}
	prunedSess, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		t.Fatalf("create pruned conversation session: %v", err)
	}
	keptSess, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		t.Fatalf("create kept conversation session: %v", err)
	}
	for _, s := range []ConversationSession{deletedSess, prunedSess, keptSess} {
		if err := database.SaveLightSandboxSessionState(s.ID, cfProfile.ID, directory, mounts); err != nil {
			t.Fatalf("save session state for %s: %v", s.ID, err)
		}
	}
	if err := database.DeleteConversationSession(deletedSess.ID, directory); err != nil {
		t.Fatalf("delete conversation session: %v", err)
	}
	if err := database.Model(&ConversationSession{}).Where("id = ?", prunedSess.ID).Update("updated_at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatalf("age conversation session: %v", err)
	}
	prunedCount, err := database.PruneConversationSessions(24*time.Hour, directory)
	if err != nil || prunedCount != 1 {
		t.Fatalf("prune sessions = %d, %v; want 1, nil", prunedCount, err)
	}
	for _, s := range []ConversationSession{deletedSess, prunedSess} {
		if got, err := database.GetLightSandboxSessionState(s.ID); err != nil || got != nil {
			t.Fatalf("sandbox session state for %s after cleanup = %+v, %v; want nil, nil", s.ID, got, err)
		}
	}
	if got, err := database.GetLightSandboxSessionState(keptSess.ID); err != nil || got == nil {
		t.Fatalf("sandbox session state for kept session = %+v, %v; want non-nil", got, err)
	}
}

func TestMigrateConversationSessionsRewritesLightSandboxState(t *testing.T) {
	database, err := InitDB(filepath.Join(t.TempDir(), "golemmus.db"))
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	fromDir, err := CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical fromDir: %v", err)
	}
	toDir, err := CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical toDir: %v", err)
	}
	otherDir, err := CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatalf("canonical otherDir: %v", err)
	}
	roPath := filepath.Join(otherDir, "config.json")

	profile, err := database.SaveLightSandboxProfile(LightSandboxProfile{
		Name:       "Go Development",
		SourceType: SandboxSourceImage,
		ImageRef:   "ghcr.io/org/go-dev:latest",
	})
	if err != nil {
		t.Fatalf("save profile: %v", err)
	}

	snapshot := SessionSnapshot{History: []byte("{}"), Transcript: []byte("[]")}
	// Session 1: standard workspace mount + extra read-only mount.
	sess1, err := database.CreateConversationSession(fromDir, snapshot)
	if err != nil {
		t.Fatalf("create sess1: %v", err)
	}
	if err := database.SaveLightSandboxSessionState(sess1.ID, profile.ID, fromDir, []SandboxMount{
		{Path: fromDir, ReadOnly: false},
		{Path: roPath, ReadOnly: true},
	}); err != nil {
		t.Fatalf("save sess1 sandbox state: %v", err)
	}

	// Session 2: already has toDir mounted read-only alongside fromDir read-write;
	// migration should deduplicate toDir and preserve read-write semantics.
	sess2, err := database.CreateConversationSession(fromDir, snapshot)
	if err != nil {
		t.Fatalf("create sess2: %v", err)
	}
	if err := database.SaveLightSandboxSessionState(sess2.ID, profile.ID, fromDir, []SandboxMount{
		{Path: toDir, ReadOnly: true},
		{Path: fromDir, ReadOnly: false},
		{Path: roPath, ReadOnly: true},
	}); err != nil {
		t.Fatalf("save sess2 sandbox state: %v", err)
	}

	// Session 3: unrelated directory should remain untouched.
	sess3, err := database.CreateConversationSession(otherDir, snapshot)
	if err != nil {
		t.Fatalf("create sess3: %v", err)
	}
	if err := database.SaveLightSandboxSessionState(sess3.ID, profile.ID, otherDir, []SandboxMount{
		{Path: otherDir, ReadOnly: false},
		{Path: fromDir, ReadOnly: true},
	}); err != nil {
		t.Fatalf("save sess3 sandbox state: %v", err)
	}

	moved, err := database.MigrateConversationSessions(fromDir, toDir)
	if err != nil || moved != 2 {
		t.Fatalf("MigrateConversationSessions() = %d, %v; want 2, nil", moved, err)
	}

	got1, err := database.GetLightSandboxSessionState(sess1.ID)
	if err != nil || got1 == nil {
		t.Fatalf("GetLightSandboxSessionState(sess1) = %+v, %v", got1, err)
	}
	if got1.WorkDir != toDir {
		t.Fatalf("sess1.WorkDir = %q, want %q", got1.WorkDir, toDir)
	}
	wantMounts1 := []SandboxMount{
		{Path: toDir, ReadOnly: false},
		{Path: roPath, ReadOnly: true},
	}
	gotMounts1 := got1.Mounts()
	if len(gotMounts1) != len(wantMounts1) || gotMounts1[0] != wantMounts1[0] || gotMounts1[1] != wantMounts1[1] {
		t.Fatalf("sess1.Mounts() = %+v, want %+v", gotMounts1, wantMounts1)
	}

	got2, err := database.GetLightSandboxSessionState(sess2.ID)
	if err != nil || got2 == nil {
		t.Fatalf("GetLightSandboxSessionState(sess2) = %+v, %v", got2, err)
	}
	if got2.WorkDir != toDir {
		t.Fatalf("sess2.WorkDir = %q, want %q", got2.WorkDir, toDir)
	}
	wantMounts2 := []SandboxMount{
		{Path: toDir, ReadOnly: false},
		{Path: roPath, ReadOnly: true},
	}
	gotMounts2 := got2.Mounts()
	if len(gotMounts2) != len(wantMounts2) || gotMounts2[0] != wantMounts2[0] || gotMounts2[1] != wantMounts2[1] {
		t.Fatalf("sess2.Mounts() = %+v, want %+v", gotMounts2, wantMounts2)
	}

	got3, err := database.GetLightSandboxSessionState(sess3.ID)
	if err != nil || got3 == nil {
		t.Fatalf("GetLightSandboxSessionState(sess3) = %+v, %v", got3, err)
	}
	if got3.WorkDir != otherDir {
		t.Fatalf("unrelated sess3.WorkDir = %q, want %q", got3.WorkDir, otherDir)
	}
	gotMounts3 := got3.Mounts()
	if len(gotMounts3) != 2 || gotMounts3[0].Path != otherDir || gotMounts3[1].Path != fromDir || !gotMounts3[1].ReadOnly {
		t.Fatalf("unrelated sess3.Mounts() unexpectedly modified: %+v", gotMounts3)
	}
}
