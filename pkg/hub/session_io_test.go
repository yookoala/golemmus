package hub

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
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
