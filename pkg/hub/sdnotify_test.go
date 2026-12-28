package hub

import (
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestSDNotifyNoOpWhenUnset(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	if err := NotifyReady("listening on 127.0.0.1:8080"); err != nil {
		t.Fatalf("NotifyReady with unset NOTIFY_SOCKET: %v", err)
	}
	if err := NotifyStopping(); err != nil {
		t.Fatalf("NotifyStopping with unset NOTIFY_SOCKET: %v", err)
	}
}

func TestSDNotifyReadyAndStoppingOverUnixgram(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "notify.sock")
	pc, err := net.ListenPacket("unixgram", sockPath)
	if err != nil {
		t.Fatalf("listen unixgram: %v", err)
	}
	defer pc.Close()

	t.Setenv("NOTIFY_SOCKET", sockPath)

	readMsg := func() string {
		t.Helper()
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 512)
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			t.Fatalf("read unixgram: %v", err)
		}
		return string(buf[:n])
	}

	if err := NotifyReady("listening on 127.0.0.1:8080\nignored-newline"); err != nil {
		t.Fatalf("NotifyReady: %v", err)
	}
	gotReady := readMsg()
	wantReady := "READY=1\nSTATUS=listening on 127.0.0.1:8080 ignored-newline"
	if gotReady != wantReady {
		t.Fatalf("NotifyReady payload = %q, want %q", gotReady, wantReady)
	}

	if err := NotifyReady(""); err != nil {
		t.Fatalf("NotifyReady empty status: %v", err)
	}
	if got := readMsg(); got != "READY=1" {
		t.Fatalf("NotifyReady('') payload = %q, want READY=1", got)
	}

	if err := NotifyStopping(); err != nil {
		t.Fatalf("NotifyStopping: %v", err)
	}
	if got := readMsg(); got != "STOPPING=1" {
		t.Fatalf("NotifyStopping payload = %q, want STOPPING=1", got)
	}
}

func TestSDNotifyInvalidSocketReturnsErrorWithoutPanic(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", filepath.Join(t.TempDir(), "does-not-exist.sock"))
	if err := NotifyReady("ready"); err == nil {
		t.Fatal("expected error when NOTIFY_SOCKET does not exist")
	}
	if err := NotifyStopping(); err == nil {
		t.Fatal("expected error when NOTIFY_SOCKET does not exist")
	}
}
