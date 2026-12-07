package session

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func makeValidArchiveTestSession(t *testing.T, id, dir, prompt string, withCheckpoints bool) db.ConversationSession {
	t.Helper()
	history, err := EncodeHistory([]llms.MessageContent{
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: prompt}}},
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.TextContent{Text: "reply to " + prompt}}},
	}, 0)
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}

	turnID := transcript.TurnID("turn-1")
	genID := transcript.GenerationID("gen-1")
	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: turnID, State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: genID, TurnID: turnID, State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{ID: "item-1", TurnID: turnID, Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: prompt},
			{ID: "item-2", TurnID: turnID, GenerationID: genID, Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "reply to " + prompt},
		},
	}
	transcriptBytes, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("encode transcript: %v", err)
	}

	var checkpoints []byte
	if withCheckpoints {
		tl := NewTimeline()
		tl.RecordPrompt(string(turnID), prompt, history, transcriptBytes)
		checkpoints, err = tl.EncodePersisted()
		if err != nil {
			t.Fatalf("encode checkpoints: %v", err)
		}
	}

	created := time.Date(2026, 1, 10, 8, 0, 0, 0, time.UTC)
	updated := time.Date(2026, 1, 10, 9, 30, 0, 0, time.UTC)
	return db.ConversationSession{
		ID:          id,
		Directory:   dir,
		CreatedAt:   created,
		UpdatedAt:   updated,
		Version:     db.ConversationSessionVersion,
		History:     history,
		Transcript:  transcriptBytes,
		Checkpoints: checkpoints,
		Preview:     prompt,
		Title:       "Title: " + prompt,
	}
}

func TestWriteAndReadArchiveRoundTripAndLayout(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	s1 := makeValidArchiveTestSession(t, "550e8400-e29b-41d4-a716-446655440001", dirA, "hello world", true)
	s2 := makeValidArchiveTestSession(t, "550e8400-e29b-41d4-a716-446655440002", dirB, "second session", false)

	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	res, err := WriteArchive(&buf, []db.ConversationSession{s1, s2}, ExportOptions{
		IncludeCheckpoints: true,
		AppVersion:         "v1.2.3",
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	if res.Count != 2 || len(res.Warnings) != 0 {
		t.Fatalf("ExportResult = %+v, want count=2 no warnings", res)
	}

	// Verify manifest.json is the very first tar entry and files are pretty-printed.
	gz, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	tr := tar.NewReader(gz)
	var names []string
	rawEntries := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar entry %s: %v", hdr.Name, err)
		}
		names = append(names, hdr.Name)
		rawEntries[hdr.Name] = data
	}
	_ = gz.Close()

	if len(names) == 0 || names[0] != "manifest.json" {
		t.Fatalf("first tar entry = %v, want manifest.json", names)
	}
	for _, prettyFile := range []string{
		"sessions/" + s1.ID + "/history.json",
		"sessions/" + s1.ID + "/transcript.json",
		"sessions/" + s1.ID + "/checkpoints.json",
	} {
		if !bytes.Contains(rawEntries[prettyFile], []byte("\n  ")) {
			t.Errorf("expected %s to be pretty-printed JSON", prettyFile)
		}
	}
	if _, exists := rawEntries["sessions/"+s2.ID+"/checkpoints.json"]; exists {
		t.Errorf("did not expect checkpoints.json for session without checkpoints")
	}

	// ReadArchive round-trip.
	decoded, err := ReadArchive(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}
	if decoded.Manifest.FormatVersion != ArchiveFormatVersion || decoded.Manifest.AppVersion != "v1.2.3" {
		t.Fatalf("manifest = %+v", decoded.Manifest)
	}
	if len(decoded.Sessions) != 2 {
		t.Fatalf("decoded sessions = %d, want 2", len(decoded.Sessions))
	}
	if !decoded.Sessions[0].Meta.HasCheckpoints || decoded.Sessions[1].Meta.HasCheckpoints {
		t.Fatalf("has_checkpoints mismatch: s1=%v s2=%v", decoded.Sessions[0].Meta.HasCheckpoints, decoded.Sessions[1].Meta.HasCheckpoints)
	}

	// PrepareImportRow produces valid rows ready for DB import.
	row, err := PrepareImportRow(decoded.Sessions[0], "")
	if err != nil {
		t.Fatalf("PrepareImportRow: %v", err)
	}
	if row.ID != s1.ID || row.Title != s1.Title || len(row.Checkpoints) == 0 {
		t.Fatalf("prepared row = %+v", row)
	}
}

func TestWriteArchiveNoCheckpointsOption(t *testing.T) {
	dir := t.TempDir()
	s := makeValidArchiveTestSession(t, "550e8400-e29b-41d4-a716-446655440010", dir, "with cp", true)

	var buf bytes.Buffer
	if _, err := WriteArchive(&buf, []db.ConversationSession{s}, ExportOptions{IncludeCheckpoints: false}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	decoded, err := ReadArchive(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}
	if decoded.Sessions[0].Meta.HasCheckpoints || len(decoded.Sessions[0].Checkpoints) != 0 {
		t.Fatalf("expected checkpoints to be omitted, got has=%v len=%d", decoded.Sessions[0].Meta.HasCheckpoints, len(decoded.Sessions[0].Checkpoints))
	}
}

func TestWriteArchiveRawCorruptSession(t *testing.T) {
	dir := t.TempDir()
	corrupt := db.ConversationSession{
		ID:          "550e8400-e29b-41d4-a716-446655440020",
		Directory:   dir,
		Version:     db.ConversationSessionVersion,
		History:     []byte("{corrupt history"),
		Transcript:  []byte("not json at all"),
		Checkpoints: []byte("{bad cp"),
		Preview:     "corrupt",
	}

	var buf bytes.Buffer
	if _, err := WriteArchive(&buf, []db.ConversationSession{corrupt}, ExportOptions{IncludeCheckpoints: true, Raw: false}); err == nil {
		t.Fatalf("expected non-raw export of corrupt session to fail")
	}

	buf.Reset()
	res, err := WriteArchive(&buf, []db.ConversationSession{corrupt}, ExportOptions{IncludeCheckpoints: true, Raw: true})
	if err != nil {
		t.Fatalf("raw export failed: %v", err)
	}
	if len(res.Warnings) < 3 {
		t.Fatalf("expected warnings for corrupt fields, got %v", res.Warnings)
	}

	decoded, err := ReadArchive(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadArchive raw: %v", err)
	}
	got := decoded.Sessions[0]
	if !got.Meta.Raw {
		t.Fatalf("expected meta.raw=true")
	}
	if string(got.History) != "{corrupt history" || string(got.Transcript) != "not json at all" || string(got.Checkpoints) != "{bad cp" {
		t.Fatalf("raw bytes not preserved: history=%q transcript=%q checkpoints=%q", got.History, got.Transcript, got.Checkpoints)
	}
	if _, err := PrepareImportRow(got, ""); err == nil {
		t.Fatalf("expected PrepareImportRow on corrupt raw session to fail")
	}
}

func TestWriteArchiveLeasedWarningAndInterruptedNormalization(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	expires := now.Add(time.Minute)

	// Build a transcript with an in-flight streaming generation.
	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateRunning}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateRunning}},
		Items: []transcript.Item{
			{ID: "item-1", TurnID: "turn-1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "mid-turn prompt"},
			{ID: "item-2", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindAssistantText, State: transcript.StateStreaming, Text: "partial answer"},
		},
	}
	transcriptBytes, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal transcript: %v", err)
	}
	history, err := EncodeHistory([]llms.MessageContent{
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: "mid-turn prompt"}}},
	}, 0)
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}

	s := db.ConversationSession{
		ID:             "550e8400-e29b-41d4-a716-446655440030",
		Directory:      dir,
		Version:        db.ConversationSessionVersion,
		History:        history,
		Transcript:     transcriptBytes,
		Preview:        "", // verify recomputation
		LeaseToken:     "active-token",
		LeaseExpiresAt: &expires,
	}

	var buf bytes.Buffer
	res, err := WriteArchive(&buf, []db.ConversationSession{s}, ExportOptions{
		IncludeCheckpoints: true,
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "active lease") {
		t.Fatalf("expected active lease warning, got %v", res.Warnings)
	}

	decoded, err := ReadArchive(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}
	row, err := PrepareImportRow(decoded.Sessions[0], "")
	if err != nil {
		t.Fatalf("PrepareImportRow: %v", err)
	}
	if row.Preview != "mid-turn prompt" {
		t.Fatalf("recomputed preview = %q, want %q", row.Preview, "mid-turn prompt")
	}
	if row.LeaseToken != "" || row.LeaseExpiresAt != nil {
		t.Fatalf("expected lease fields cleared on prepared row")
	}

	var normalized transcript.Snapshot
	if err := json.Unmarshal(row.Transcript, &normalized); err != nil {
		t.Fatalf("unmarshal normalized transcript: %v", err)
	}
	if len(normalized.Turns) != 1 || normalized.Turns[0].State == transcript.StateRunning || normalized.Turns[0].State == transcript.StateStreaming {
		t.Fatalf("expected interrupted turn to be normalized, got %+v", normalized.Turns)
	}
}

func TestReadArchivePlainTarAndForwardCompat(t *testing.T) {
	dir := t.TempDir()
	s := makeValidArchiveTestSession(t, "550e8400-e29b-41d4-a716-446655440040", dir, "plain tar", false)

	// Export gzip, then decompress and repack as plain tar with extra future files and dir entries.
	var gzBuf bytes.Buffer
	if _, err := WriteArchive(&gzBuf, []db.ConversationSession{s}, ExportOptions{}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	gzr, err := gzip.NewReader(&gzBuf)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gzr.Close()

	var plainTar bytes.Buffer
	tw := tar.NewWriter(&plainTar)
	// Add directory entries.
	for _, d := range []string{"./", "sessions/", "blobs/"} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755}); err != nil {
			t.Fatalf("write dir header: %v", err)
		}
	}
	// Copy original files.
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read entry: %v", err)
		}
		if err := writeTarFile(tw, hdr.Name, data, time.Now()); err != nil {
			t.Fatalf("copy entry: %v", err)
		}
	}
	// Add future-version unknown files.
	if err := writeTarFile(tw, "sessions/"+s.ID+"/files.json", []byte(`{"files":[]}`), time.Now()); err != nil {
		t.Fatalf("write files.json: %v", err)
	}
	if err := writeTarFile(tw, "blobs/sha256/deadbeef", []byte("blob bytes"), time.Now()); err != nil {
		t.Fatalf("write blob: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close plain tar: %v", err)
	}

	decoded, err := ReadArchive(bytes.NewReader(plainTar.Bytes()))
	if err != nil {
		t.Fatalf("ReadArchive plain tar: %v", err)
	}
	if len(decoded.Sessions) != 1 || decoded.Sessions[0].Meta.ID != s.ID {
		t.Fatalf("unexpected decoded sessions: %+v", decoded.Sessions)
	}
}

func TestReadArchiveSecurityAndFormatErrors(t *testing.T) {
	buildTar := func(fn func(*tar.Writer)) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		fn(tw)
		_ = tw.Close()
		return buf.Bytes()
	}

	t.Run("path traversal rejected", func(t *testing.T) {
		data := buildTar(func(tw *tar.Writer) {
			_ = writeTarFile(tw, "sessions/../evil.json", []byte("{}"), time.Now())
		})
		if _, err := ReadArchive(bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "traversal") {
			t.Fatalf("expected traversal error, got %v", err)
		}
	})

	t.Run("absolute path rejected", func(t *testing.T) {
		data := buildTar(func(tw *tar.Writer) {
			_ = writeTarFile(tw, "/etc/passwd", []byte("x"), time.Now())
		})
		if _, err := ReadArchive(bytes.NewReader(data)); err == nil {
			t.Fatalf("expected absolute path error")
		}
	})

	t.Run("symlink rejected", func(t *testing.T) {
		data := buildTar(func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     "sessions/link",
				Linkname: "/etc/passwd",
				Mode:     0o777,
			})
		})
		if _, err := ReadArchive(bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "unsupported file type") {
			t.Fatalf("expected symlink rejection, got %v", err)
		}
	})

	t.Run("entry size limit rejected", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     "manifest.json",
			Size:     maxArchiveEntryBytes + 1,
			Mode:     0o644,
		})
		// Don't even need to write 64 MiB; ReadArchive checks hdr.Size first.
		if _, err := ReadArchive(bytes.NewReader(buf.Bytes())); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("expected size limit error, got %v", err)
		}
	})

	t.Run("unknown format_version rejected", func(t *testing.T) {
		data := buildTar(func(tw *tar.Writer) {
			_ = writeTarFile(tw, "manifest.json", []byte(`{"format_version":99,"sessions":[]}`), time.Now())
		})
		if _, err := ReadArchive(bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "format_version") {
			t.Fatalf("expected format_version error, got %v", err)
		}
	})

	t.Run("unknown required_features rejected", func(t *testing.T) {
		data := buildTar(func(tw *tar.Writer) {
			_ = writeTarFile(tw, "manifest.json", []byte(`{"format_version":1,"required_features":["file_blobs_v2"],"sessions":[]}`), time.Now())
		})
		if _, err := ReadArchive(bytes.NewReader(data)); err == nil || !strings.Contains(err.Error(), "unsupported feature") {
			t.Fatalf("expected unsupported feature error, got %v", err)
		}
	})
}

func TestWriteAndReadArchiveWithSubagents(t *testing.T) {
	dir := t.TempDir()
	s := makeValidArchiveTestSession(t, "550e8400-e29b-41d4-a716-446655440050", dir, "with subagents", false)

	subSnap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "sub-t1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "sub-g1", TurnID: "sub-t1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{ID: "sub-text-1", TurnID: "sub-t1", GenerationID: "sub-g1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "subagent answer"},
		},
	}
	subSnapBytes, err := json.Marshal(subSnap)
	if err != nil {
		t.Fatal(err)
	}

	subRow := db.SubagentSession{
		SessionID:      s.ID,
		SubagentID:     "sub-arch-1",
		Name:           "researcher",
		ProviderName:   "openai",
		ModelID:        "gpt-5",
		Status:         "succeeded",
		ExecutorID:     "local",
		Background:     true,
		ElapsedSeconds: 3.2,
		Setup:          []byte(`{"profile_name":"researcher","prompt":"check archive"}`),
		Transcript:     subSnapBytes,
		CreatedAt:      time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC),
		UpdatedAt:      time.Date(2026, 12, 7, 10, 0, 3, 0, time.UTC),
	}

	var buf bytes.Buffer
	res, err := WriteArchive(&buf, []db.ConversationSession{s}, ExportOptions{
		SubagentsBySession: map[string][]db.SubagentSession{s.ID: {subRow}},
	})
	if err != nil {
		t.Fatalf("WriteArchive with subagents: %v", err)
	}
	if res.Count != 1 {
		t.Fatalf("export count = %d, want 1", res.Count)
	}

	decoded, err := ReadArchive(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadArchive with subagents: %v", err)
	}
	hasSubFeature := false
	for _, f := range decoded.Manifest.OptionalFeatures {
		if f == "subagents" {
			hasSubFeature = true
		}
	}
	if !hasSubFeature {
		t.Fatalf("manifest optional_features missing 'subagents': %v", decoded.Manifest.OptionalFeatures)
	}
	if !decoded.Sessions[0].Meta.HasSubagents || len(decoded.Sessions[0].Subagents) != 1 {
		t.Fatalf("decoded session subagents mismatch: meta=%+v subs=%+v", decoded.Sessions[0].Meta, decoded.Sessions[0].Subagents)
	}
	preparedSubs, err := PrepareImportSubagentRows(decoded.Sessions[0], "rekeyed-session-id")
	if err != nil {
		t.Fatalf("PrepareImportSubagentRows: %v", err)
	}
	if len(preparedSubs) != 1 || preparedSubs[0].SessionID != "rekeyed-session-id" || preparedSubs[0].SubagentID != "sub-arch-1" {
		t.Fatalf("unexpected prepared subagent rows: %+v", preparedSubs)
	}

	// Invalid subagent transcript rejected when !Raw, allowed with warning when Raw.
	badSub := subRow
	badSub.Transcript = []byte(`{"version":999}`)
	var badBuf bytes.Buffer
	if _, err := WriteArchive(&badBuf, []db.ConversationSession{s}, ExportOptions{
		SubagentsBySession: map[string][]db.SubagentSession{s.ID: {badSub}},
	}); err == nil {
		t.Fatal("expected invalid subagent transcript error when Raw=false")
	}
	badBuf.Reset()
	rawRes, err := WriteArchive(&badBuf, []db.ConversationSession{s}, ExportOptions{
		Raw:                true,
		SubagentsBySession: map[string][]db.SubagentSession{s.ID: {badSub}},
	})
	if err != nil {
		t.Fatalf("expected Raw=true export to succeed with warning, got %v", err)
	}
	if len(rawRes.Warnings) == 0 {
		t.Fatalf("expected warning on Raw=true export of invalid subagent transcript")
	}
}
