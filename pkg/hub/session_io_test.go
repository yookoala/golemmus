package hub

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestSessionsExportImportRoundTripAndAttach(t *testing.T) {
	server := streamingMockServer(t, "export import reply")
	defer server.Close()

	srcDB := openTestDatabase(t)
	dstDB := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)

	row := createConversationRow(t, srcDB, dirA, "migrate me")
	// Add a checkpoint timeline to the row so we can verify checkpoints on/off.
	tl := session.NewTimeline()
	tl.RecordPrompt("turn-1", "migrate me", row.History, row.Transcript)
	cpBytes, err := tl.EncodePersisted()
	if err != nil {
		t.Fatalf("encode checkpoints: %v", err)
	}
	if err := srcDB.Model(&db.ConversationSession{}).Where("id = ?", row.ID).UpdateColumn("checkpoints", cpBytes).Error; err != nil {
		t.Fatalf("update checkpoints: %v", err)
	}

	srcHub, err := newSupervisedHub(supervisorConfigFor(server.URL, srcDB, dirA))
	if err != nil {
		t.Fatalf("src hub: %v", err)
	}
	defer srcHub.Close()

	dstHub, err := newSupervisedHub(supervisorConfigFor(server.URL, dstDB, dirB))
	if err != nil {
		t.Fatalf("dst hub: %v", err)
	}
	defer dstHub.Close()

	srcClient := connectHub(t, srcHub)
	defer srcClient.Close()
	dstClient := connectHub(t, dstHub)
	defer dstClient.Close()

	// Export with checkpoints.
	exported, err := srcClient.SessionsExport(wire.SessionsExportParams{
		SessionIDs:         []string{row.ID},
		IncludeCheckpoints: true,
	})
	if err != nil {
		t.Fatalf("SessionsExport: %v", err)
	}
	if exported.Count != 1 || len(exported.Archive) == 0 {
		t.Fatalf("unexpected export result: count=%d len=%d", exported.Count, len(exported.Archive))
	}

	// Export without checkpoints omits checkpoints.json.
	exportedNoCP, err := srcClient.SessionsExport(wire.SessionsExportParams{
		SessionIDs:         []string{row.ID},
		IncludeCheckpoints: false,
	})
	if err != nil {
		t.Fatalf("SessionsExport(no-checkpoints): %v", err)
	}
	decodedNoCP, err := session.ReadArchive(bytes.NewReader(exportedNoCP.Archive))
	if err != nil {
		t.Fatalf("ReadArchive(no-checkpoints): %v", err)
	}
	if decodedNoCP.Sessions[0].Meta.HasCheckpoints {
		t.Fatalf("expected HasCheckpoints=false when IncludeCheckpoints=false")
	}

	// Dry-run import into dstHub with hub-side directory remap to dirB.
	dryRes, err := dstClient.SessionsImport(wire.SessionsImportParams{
		Archive:        exported.Archive,
		Directory:      dirB,
		ConflictPolicy: string(db.ImportConflictNewID),
		DryRun:         true,
	})
	if err != nil {
		t.Fatalf("SessionsImport(dry-run): %v", err)
	}
	if !dryRes.DryRun || len(dryRes.Sessions) != 1 || dryRes.Sessions[0].Outcome != string(db.ImportOutcomeCreated) || dryRes.Sessions[0].Directory != dirB {
		t.Fatalf("dry-run result = %+v", dryRes)
	}
	if _, err := dstDB.GetConversationSession(row.ID, ""); err == nil {
		t.Fatalf("dry-run must not write to database")
	}

	// Actual import into dstHub with directory remap to dirB.
	impRes, err := dstClient.SessionsImport(wire.SessionsImportParams{
		Archive:        exported.Archive,
		Directory:      dirB,
		ConflictPolicy: string(db.ImportConflictNewID),
	})
	if err != nil {
		t.Fatalf("SessionsImport: %v", err)
	}
	if len(impRes.Sessions) != 1 || impRes.Sessions[0].FinalID != row.ID || impRes.Sessions[0].Directory != dirB || impRes.Sessions[0].Outcome != string(db.ImportOutcomeCreated) {
		t.Fatalf("import result = %+v", impRes)
	}

	// Verify checkpoints persisted and imported session can be attached cleanly through dstHub.
	stored, err := dstDB.GetConversationSession(row.ID, dirB)
	if err != nil {
		t.Fatalf("get imported row: %v", err)
	}
	if len(stored.Checkpoints) == 0 {
		t.Fatalf("expected checkpoints to be preserved on import")
	}
	attached, err := dstClient.AttachSession(row.ID)
	if err != nil {
		t.Fatalf("AttachSession(imported): %v", err)
	}
	if attached.SessionID != row.ID {
		t.Fatalf("attached SessionID = %q, want %q", attached.SessionID, row.ID)
	}
}

func TestSessionsImportOverwriteEvictsIdleAndRejectsActive(t *testing.T) {
	server := streamingMockServer(t, "overwrite test reply")
	defer server.Close()
	database := openTestDatabase(t)
	dir := testSessionDirectory(t)

	cfg := supervisorConfigFor(server.URL, database, dir)
	cfg.DetachGrace = time.Minute
	h, err := newSupervisedHub(cfg)
	if err != nil {
		t.Fatalf("hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	defer client.Close()

	seeded := createConversationRow(t, database, dir, "session with prompt")
	first, err := client.AttachSession(seeded.ID)
	if err != nil {
		t.Fatalf("AttachSession(first): %v", err)
	}
	// Export first while live.
	exported, err := client.SessionsExport(wire.SessionsExportParams{
		SessionIDs:         []string{first.SessionID},
		IncludeCheckpoints: true,
	})
	if err != nil {
		t.Fatalf("SessionsExport(live): %v", err)
	}

	// Overwrite while first is actively attached must fail with session_busy.
	if _, err := client.SessionsImport(wire.SessionsImportParams{
		Archive:        exported.Archive,
		ConflictPolicy: string(db.ImportConflictOverwrite),
	}); err == nil || !strings.Contains(err.Error(), sessionBusyReason) {
		t.Fatalf("overwrite active session err = %v, want %s", err, sessionBusyReason)
	}

	// Switching to a second session leaves first warm in cooldown.
	if _, err := client.CreateSession(dir); err != nil {
		t.Fatalf("CreateSession(second): %v", err)
	}
	if h.sup.runtimeFor(first.SessionID) == nil {
		t.Fatal("expected first runtime to remain warm in cooldown")
	}

	// Overwrite during cooldown must evict idle runtime and succeed.
	res, err := client.SessionsImport(wire.SessionsImportParams{
		Archive:        exported.Archive,
		ConflictPolicy: string(db.ImportConflictOverwrite),
	})
	if err != nil {
		t.Fatalf("overwrite cooldown session: %v", err)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].Outcome != string(db.ImportOutcomeOverwritten) {
		t.Fatalf("overwrite result = %+v", res)
	}
	if h.sup.runtimeFor(first.SessionID) != nil {
		t.Fatal("expected overwritten cooldown runtime to be evicted")
	}
}

func TestSessionsExportRawAndSelectionModes(t *testing.T) {
	server := streamingMockServer(t, "raw test reply")
	defer server.Close()
	database := openTestDatabase(t)
	dirA := testSessionDirectory(t)
	dirB := testSessionDirectory(t)

	validRow := createConversationRow(t, database, dirA, "valid session")
	corruptRow, err := database.CreateConversationSession(dirB, db.SessionSnapshot{
		History:    []byte("{corrupt"),
		Transcript: []byte("not-json"),
		Preview:    "corrupt row",
	})
	if err != nil {
		t.Fatalf("create corrupt row: %v", err)
	}

	h, err := newSupervisedHub(supervisorConfigFor(server.URL, database, dirA))
	if err != nil {
		t.Fatalf("hub: %v", err)
	}
	defer h.Close()

	client := connectHub(t, h)
	defer client.Close()

	// Non-raw export of corrupt row fails.
	if _, err := client.SessionsExport(wire.SessionsExportParams{
		SessionIDs: []string{corruptRow.ID},
	}); err == nil {
		t.Fatal("expected non-raw export of corrupt row to fail")
	}

	// Raw export of corrupt row succeeds with warnings.
	rawRes, err := client.SessionsExport(wire.SessionsExportParams{
		SessionIDs: []string{corruptRow.ID},
		Raw:        true,
	})
	if err != nil {
		t.Fatalf("raw export: %v", err)
	}
	if rawRes.Count != 1 || len(rawRes.Warnings) == 0 {
		t.Fatalf("raw export result = count:%d warnings:%v", rawRes.Count, rawRes.Warnings)
	}

	// Latest defaults to hub WorkDir (dirA).
	latestRes, err := client.SessionsExport(wire.SessionsExportParams{
		Latest: true,
	})
	if err != nil {
		t.Fatalf("latest export: %v", err)
	}
	decodedLatest, err := session.ReadArchive(bytes.NewReader(latestRes.Archive))
	if err != nil {
		t.Fatalf("read latest archive: %v", err)
	}
	if len(decodedLatest.Sessions) != 1 || decodedLatest.Sessions[0].Meta.ID != validRow.ID {
		t.Fatalf("latest exported %+v, want %s", decodedLatest.Sessions, validRow.ID)
	}

	// All with raw exports both rows.
	allRes, err := client.SessionsExport(wire.SessionsExportParams{
		All: true,
		Raw: true,
	})
	if err != nil {
		t.Fatalf("all export: %v", err)
	}
	if allRes.Count != 2 {
		t.Fatalf("all export count = %d, want 2", allRes.Count)
	}

	// Mutually exclusive flags rejected.
	if _, err := client.SessionsExport(wire.SessionsExportParams{
		All:    true,
		Latest: true,
	}); err == nil {
		t.Fatal("expected error for all + latest")
	}
}

func TestHubSessionsExportImportWithSubagentsAndPolicies(t *testing.T) {
	server := streamingMockServer(t, "ok")
	defer server.Close()

	dir := testSessionDirectory(t)
	dbSrc := openTestDatabase(t)
	sess := createConversationRow(t, dbSrc, dir, "parent with subagent")
	subSnap, _ := json.Marshal(transcript.New().Snapshot())
	if err := dbSrc.UpsertSubagentSession(db.SubagentSession{
		SessionID:  sess.ID,
		SubagentID: "sub-exp-1",
		Name:       "researcher",
		Status:     "succeeded",
		Setup:      []byte(`{"profile_name":"researcher","prompt":"audit"}`),
		Transcript: subSnap,
	}); err != nil {
		t.Fatalf("UpsertSubagentSession: %v", err)
	}

	hSrc, err := newSupervisedHub(supervisorConfigFor(server.URL, dbSrc, dir))
	if err != nil {
		t.Fatalf("hub src: %v", err)
	}
	defer hSrc.Close()
	cSrc := connectHub(t, hSrc)
	defer cSrc.Close()
	expRes, err := cSrc.SessionsExport(wire.SessionsExportParams{SessionIDs: []string{sess.ID}})
	if err != nil {
		t.Fatalf("SessionsExport: %v", err)
	}

	// Target hub & DB.
	dbDst := openTestDatabase(t)
	hDst, err := newSupervisedHub(supervisorConfigFor(server.URL, dbDst, dir))
	if err != nil {
		t.Fatalf("hub dst: %v", err)
	}
	defer hDst.Close()
	cDst := connectHub(t, hDst)
	defer cDst.Close()

	// 1. Dry-run does not mutate DB.
	dryRes, err := cDst.SessionsImport(wire.SessionsImportParams{Archive: expRes.Archive, DryRun: true})
	if err != nil || !dryRes.DryRun || len(dryRes.Sessions) != 1 || dryRes.Sessions[0].Outcome != string(db.ImportOutcomeCreated) {
		t.Fatalf("dry-run import = %+v, err=%v", dryRes, err)
	}
	if subs, _ := dbDst.ListSubagentSessions(sess.ID); len(subs) != 0 {
		t.Fatalf("dry-run mutated subagents: %+v", subs)
	}

	// 2. Created import persists subagent under original session ID.
	imp1, err := cDst.SessionsImport(wire.SessionsImportParams{Archive: expRes.Archive})
	if err != nil || len(imp1.Sessions) != 1 || imp1.Sessions[0].FinalID != sess.ID {
		t.Fatalf("initial import = %+v, err=%v", imp1, err)
	}
	subs1, err := dbDst.ListSubagentSessions(sess.ID)
	if err != nil || len(subs1) != 1 || subs1[0].SubagentID != "sub-exp-1" {
		t.Fatalf("imported subagents = %+v, err=%v", subs1, err)
	}

	// 3. Conflict policy new-id re-keys subagent to the newly allocated SessionID.
	impNew, err := cDst.SessionsImport(wire.SessionsImportParams{Archive: expRes.Archive, ConflictPolicy: string(db.ImportConflictNewID)})
	if err != nil || impNew.Sessions[0].Outcome != string(db.ImportOutcomeCreatedNew) {
		t.Fatalf("new-id import = %+v, err=%v", impNew, err)
	}
	newID := impNew.Sessions[0].FinalID
	subsNew, err := dbDst.ListSubagentSessions(newID)
	if err != nil || len(subsNew) != 1 || subsNew[0].SessionID != newID || subsNew[0].SubagentID != "sub-exp-1" {
		t.Fatalf("new-id subagents = %+v, err=%v", subsNew, err)
	}

	// 4. Conflict policy skip leaves modified existing subagents untouched.
	if err := dbDst.UpsertSubagentSession(db.SubagentSession{
		SessionID:  sess.ID,
		SubagentID: "sub-local-only",
		Name:       "local",
		Status:     "succeeded",
		Transcript: subSnap,
	}); err != nil {
		t.Fatal(err)
	}
	impSkip, err := cDst.SessionsImport(wire.SessionsImportParams{Archive: expRes.Archive, ConflictPolicy: string(db.ImportConflictSkip)})
	if err != nil || impSkip.Sessions[0].Outcome != string(db.ImportOutcomeSkipped) {
		t.Fatalf("skip import = %+v, err=%v", impSkip, err)
	}
	if subsSkip, _ := dbDst.ListSubagentSessions(sess.ID); len(subsSkip) != 2 {
		t.Fatalf("skip should leave existing 2 subagents intact, got %+v", subsSkip)
	}

	// 5. Conflict policy overwrite replaces existing subagents with the archive's subagents.
	impOver, err := cDst.SessionsImport(wire.SessionsImportParams{Archive: expRes.Archive, ConflictPolicy: string(db.ImportConflictOverwrite)})
	if err != nil || impOver.Sessions[0].Outcome != string(db.ImportOutcomeOverwritten) {
		t.Fatalf("overwrite import = %+v, err=%v", impOver, err)
	}
	if subsOver, _ := dbDst.ListSubagentSessions(sess.ID); len(subsOver) != 1 || subsOver[0].SubagentID != "sub-exp-1" {
		t.Fatalf("overwrite should replace subagents with archive's 1 subagent, got %+v", subsOver)
	}
}
