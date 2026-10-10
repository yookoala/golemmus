package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionCloneIsolatesMutableData(t *testing.T) {
	expiresAt := time.Now().Add(time.Hour)
	original := Session{
		ID: "session-1", Directory: "/tmp/one", Version: Version,
		History: []byte("history"), Transcript: []byte("transcript"), Preview: "preview",
		Lease: "capability", LeaseExpiresAt: &expiresAt,
	}
	clone := original.Clone()
	if clone.ID != original.ID || clone.Directory != original.Directory || clone.Version != original.Version || clone.Preview != original.Preview || clone.Lease != original.Lease {
		t.Fatalf("clone lost immutable fields: %+v", clone)
	}
	if string(clone.History) != "history" || string(clone.Transcript) != "transcript" {
		t.Fatalf("clone lost snapshot bytes: %+v", clone)
	}
	clone.History[0] = 'X'
	clone.Transcript = append(clone.Transcript, " more"...)
	*clone.LeaseExpiresAt = expiresAt.Add(-time.Hour)
	if string(original.History) != "history" || string(original.Transcript) != "transcript" {
		t.Fatalf("clone mutation leaked into the original: %+v", original)
	}
	if !original.LeaseExpiresAt.Equal(expiresAt) {
		t.Fatalf("clone mutated the shared lease expiry: %v", original.LeaseExpiresAt)
	}
}

func TestSessionCloneOfZeroValue(t *testing.T) {
	clone := Session{}.Clone()
	if clone.History != nil || clone.Transcript != nil {
		t.Fatalf("zero-value clone invented slices: %+v", clone)
	}
	if clone.LeaseExpiresAt != nil || clone.Lease != "" {
		t.Fatalf("zero-value clone invented a lease: %+v", clone)
	}
}

func TestCheckpointCloneIsolatesMutableData(t *testing.T) {
	original := Checkpoint{History: []byte("history"), Transcript: []byte("transcript"), Preview: "preview"}
	clone := original.Clone()
	if string(clone.History) != "history" || string(clone.Transcript) != "transcript" || clone.Preview != original.Preview {
		t.Fatalf("clone lost checkpoint data: %+v", clone)
	}
	clone.History[0] = 'X'
	clone.Transcript[0] = 'Y'
	if string(original.History) != "history" || string(original.Transcript) != "transcript" {
		t.Fatalf("clone mutation leaked into the original checkpoint: %+v", original)
	}
	empty := Checkpoint{}.Clone()
	if empty.History != nil || empty.Transcript != nil {
		t.Fatalf("empty checkpoint clone invented slices: %+v", empty)
	}
}

func TestCanonicalDirectory(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("create target: %v", err)
	}
	canonical, err := CanonicalDirectory(target)
	if err != nil {
		t.Fatalf("canonicalize target: %v", err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatalf("create alias: %v", err)
	}
	viaAlias, err := CanonicalDirectory(alias)
	if err != nil {
		t.Fatalf("canonicalize alias: %v", err)
	}
	if viaAlias != canonical {
		t.Fatalf("alias identity = %q, want the target identity %q", viaAlias, canonical)
	}
	if _, err := CanonicalDirectory(filepath.Join(root, "missing")); err == nil {
		t.Fatal("a nonexistent path was accepted as a directory")
	}
	file := filepath.Join(root, "regular-file")
	if err := os.WriteFile(file, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("create file: %v", err)
	}
	if _, err := CanonicalDirectory(file); err == nil {
		t.Fatal("a regular file was accepted as a directory")
	}
}
