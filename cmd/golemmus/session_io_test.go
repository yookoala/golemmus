package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func seedCLISession(t *testing.T, database *db.DB, dir, prompt string, withCheckpoints bool) db.ConversationSession {
	t.Helper()
	history, err := session.EncodeHistory([]llms.MessageContent{
		{Role: llms.ChatMessageTypeHuman, Parts: []llms.ContentPart{llms.TextContent{Text: prompt}}},
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.TextContent{Text: "answer: " + prompt}}},
	}, 0)
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	snap := transcript.Snapshot{
		Version:     transcript.SnapshotVersion,
		Turns:       []transcript.Turn{{ID: "turn-1", State: transcript.StateSucceeded}},
		Generations: []transcript.Generation{{ID: "gen-1", TurnID: "turn-1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{
			{ID: "item-1", TurnID: "turn-1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: prompt},
			{ID: "item-2", TurnID: "turn-1", GenerationID: "gen-1", Kind: transcript.KindAssistantText, State: transcript.StateSucceeded, Text: "answer: " + prompt},
		},
	}
	trBytes, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("encode transcript: %v", err)
	}
	var cpBytes []byte
	if withCheckpoints {
		tl := session.NewTimeline()
		tl.RecordPrompt("turn-1", prompt, history, trBytes)
		cpBytes, err = tl.EncodePersisted()
		if err != nil {
			t.Fatalf("encode checkpoints: %v", err)
		}
	}
	row, err := database.CreateConversationSession(dir, db.SessionSnapshot{
		History:     history,
		Transcript:  trBytes,
		Checkpoints: cpBytes,
		Preview:     prompt,
		Title:       "Title: " + prompt,
	})
	if err != nil {
		t.Fatalf("create conversation session: %v", err)
	}
	return row
}

func runSessionCmd(t *testing.T, stdin io.Reader, args ...string) (string, string, error) {
	t.Helper()
	cmd := newSessionCommand()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	if stdin != nil {
		cmd.SetIn(stdin)
	}
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestCLISessionExportImportOfflineAndFlags(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dirA := t.TempDir()
	dirB := t.TempDir()
	canonicalB, err := db.CanonicalDirectory(dirB)
	if err != nil {
		t.Fatalf("canonical dirB: %v", err)
	}

	database, err := setupDb(slog.Default())
	if err != nil {
		t.Fatalf("setupDb: %v", err)
	}
	s1 := seedCLISession(t, database, dirA, "first prompt", true)
	s2 := seedCLISession(t, database, dirA, "second prompt", false)
	corrupt, err := database.CreateConversationSession(dirA, db.SessionSnapshot{
		History:    []byte("{broken"),
		Transcript: []byte("broken"),
		Preview:    "broken row",
	})
	if err != nil {
		t.Fatalf("seed corrupt: %v", err)
	}
	// Make s2 strictly newer than s1 and corrupt for --latest.
	if err := database.Model(&db.ConversationSession{}).Where("id = ?", s1.ID).UpdateColumn("updated_at", time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Model(&db.ConversationSession{}).Where("id = ?", corrupt.ID).UpdateColumn("updated_at", time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.Model(&db.ConversationSession{}).Where("id = ?", s2.ID).UpdateColumn("updated_at", time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)).Error; err != nil {
		t.Fatal(err)
	}
	closeSQLDB(database)

	// 1. Export single session to file atomically (--offline).
	archivePath := filepath.Join(t.TempDir(), "s1.tar.gz")
	out, _, err := runSessionCmd(t, nil, "export", "--offline", s1.ID, "-o", archivePath)
	if err != nil {
		t.Fatalf("export s1: %v", err)
	}
	if !strings.Contains(out, "Exported 1 session(s)") {
		t.Fatalf("unexpected export output: %q", out)
	}

	// 2. Dry-run import with --directory remap and --on-conflict skip.
	dryOut, _, err := runSessionCmd(t, nil, "import", "--offline", archivePath, "--directory", dirB, "--on-conflict", "skip", "--dry-run")
	if err != nil {
		t.Fatalf("import dry-run: %v", err)
	}
	if !strings.Contains(dryOut, "skipped\t"+s1.ID) {
		t.Fatalf("unexpected dry-run output: %q", dryOut)
	}

	// 3. Real import with --on-conflict new-id and --directory dirB.
	impOut, _, err := runSessionCmd(t, nil, "import", "--offline", archivePath, "--directory", dirB, "--on-conflict", "new-id")
	if err != nil {
		t.Fatalf("import new-id: %v", err)
	}
	if !strings.Contains(impOut, "created_new_id\t") || !strings.Contains(impOut, canonicalB) {
		t.Fatalf("unexpected new-id output: %q", impOut)
	}

	// 4. Overwrite existing session with --directory dirB.
	overOut, _, err := runSessionCmd(t, nil, "import", "--offline", archivePath, "--directory", dirB, "--on-conflict", "overwrite")
	if err != nil {
		t.Fatalf("import overwrite: %v", err)
	}
	if !strings.Contains(overOut, "overwritten\t"+s1.ID+"\t"+canonicalB) {
		t.Fatalf("unexpected overwrite output: %q", overOut)
	}

	// 5. Pipe export (-o -) -> import (-), plus --latest and --no-checkpoints.
	var pipeBuf bytes.Buffer
	var pipeErr bytes.Buffer
	exportCmd := newSessionCommand()
	exportCmd.SetOut(&pipeBuf)
	exportCmd.SetErr(&pipeErr)
	exportCmd.SetArgs([]string{"export", "--offline", "--latest", "--directory", dirA, "--no-checkpoints", "-o", "-"})
	if err := exportCmd.Execute(); err != nil {
		t.Fatalf("export pipe: %v", err)
	}
	if !strings.Contains(pipeErr.String(), "Exported 1 session(s)") {
		t.Fatalf("expected summary on stderr when writing to stdout, got %q", pipeErr.String())
	}
	decodedPipe, err := session.ReadArchive(bytes.NewReader(pipeBuf.Bytes()))
	if err != nil {
		t.Fatalf("ReadArchive pipe: %v", err)
	}
	if len(decodedPipe.Sessions) != 1 || decodedPipe.Sessions[0].Meta.ID != s2.ID || decodedPipe.Sessions[0].Meta.HasCheckpoints {
		t.Fatalf("unexpected pipe archive: %+v", decodedPipe.Sessions)
	}

	pipeImpOut, _, err := runSessionCmd(t, bytes.NewReader(pipeBuf.Bytes()), "import", "--offline", "-", "--on-conflict", "new-id")
	if err != nil {
		t.Fatalf("import from stdin: %v", err)
	}
	if !strings.Contains(pipeImpOut, "created_new_id\t") {
		t.Fatalf("unexpected stdin import output: %q", pipeImpOut)
	}

	// 6. --raw + --all exports corrupt row with warnings.
	rawPath := filepath.Join(t.TempDir(), "all-raw.tar.gz")
	rawOut, _, err := runSessionCmd(t, nil, "export", "--offline", "--all", "--raw", "-o", rawPath)
	if err != nil {
		t.Fatalf("export --all --raw: %v", err)
	}
	if !strings.Contains(rawOut, "warning:") {
		t.Fatalf("expected warning in raw export output, got %q", rawOut)
	}

	// 7. TTY guard refuses binary output to terminal when -o is omitted.
	prevTTY := isTerminalWriter
	isTerminalWriter = func(io.Writer) bool { return true }
	t.Cleanup(func() { isTerminalWriter = prevTTY })
	if _, _, err := runSessionCmd(t, nil, "export", "--offline", s1.ID); err == nil || !strings.Contains(err.Error(), "-o") {
		t.Fatalf("expected TTY guard error mentioning -o, got %v", err)
	}

	// 8. Mutually exclusive flag validation.
	if _, _, err := runSessionCmd(t, nil, "export", "--offline", "--hub", "/tmp/fake.sock", s1.ID, "-o", archivePath); err == nil {
		t.Fatal("expected error for --hub + --offline on export")
	}
	if _, _, err := runSessionCmd(t, nil, "import", "--offline", "--hub", "/tmp/fake.sock", archivePath); err == nil {
		t.Fatal("expected error for --hub + --offline on import")
	}
	if _, _, err := runSessionCmd(t, nil, "export", "--offline", "--all", "--latest", "-o", archivePath); err == nil {
		t.Fatal("expected error for --all + --latest")
	}
}

func TestCLISessionExportImportHubAndPrivateHub(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GOLEMMUS_HUB_DEFAULT_LOCAL_EXECUTOR", "1")
	hubBin := buildHubBinary(t)
	useHubBinary(t, hubBin)

	dirA := t.TempDir()
	dirB := t.TempDir()
	canonicalB, err := db.CanonicalDirectory(dirB)
	if err != nil {
		t.Fatalf("canonical dirB: %v", err)
	}

	database, err := setupDb(slog.Default())
	if err != nil {
		t.Fatalf("setupDb: %v", err)
	}
	s1 := seedCLISession(t, database, dirA, "hub roundtrip", true)
	closeSQLDB(database)

	// 1. Default mode: autostart private hub child for export and import.
	archivePath := filepath.Join(t.TempDir(), "private-hub.tar.gz")
	if _, _, err := runSessionCmd(t, nil, "export", s1.ID, "-o", archivePath); err != nil {
		t.Fatalf("private hub export: %v", err)
	}
	impOut, _, err := runSessionCmd(t, nil, "import", archivePath, "--directory", dirB, "--on-conflict", "new-id")
	if err != nil {
		t.Fatalf("private hub import: %v", err)
	}
	if !strings.Contains(impOut, "created_new_id\t") || !strings.Contains(impOut, canonicalB) {
		t.Fatalf("unexpected private hub import output: %q", impOut)
	}

	// 2. Explicit --hub <socket> daemon mode (shares default token file under HOME).
	socketPath := filepath.Join(t.TempDir(), "hub.sock")
	daemon := exec.Command(hubBin, "--socket", socketPath, "--work-dir", dirA)
	daemon.Env = append(os.Environ(), "HOME="+home)
	if err := daemon.Start(); err != nil {
		t.Fatalf("start hub daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Kill()
		_, _ = daemon.Process.Wait()
	})

	hubArchive := filepath.Join(t.TempDir(), "explicit-hub.tar.gz")
	if _, _, err := runSessionCmd(t, nil, "export", "--hub", socketPath, "--latest", "--directory", dirA, "-o", hubArchive); err != nil {
		t.Fatalf("explicit --hub export: %v", err)
	}
	hubImpOut, _, err := runSessionCmd(t, nil, "import", "--hub", socketPath, hubArchive, "--directory", dirB, "--on-conflict", "skip")
	if err != nil {
		t.Fatalf("explicit --hub import: %v", err)
	}
	if !strings.Contains(hubImpOut, "skipped\t"+s1.ID) {
		t.Fatalf("unexpected explicit --hub import output: %q", hubImpOut)
	}
}
