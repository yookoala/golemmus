package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/hub/remote"
)

func TestFormatByteCountAndRate(t *testing.T) {
	countCases := []struct {
		in   int64
		want string
	}{
		{-5, "0 B"},
		{0, "0 B"},
		{512, "512 B"},
		{2048, "2.0 KiB"},
		{10 * 1024 * 1024, "10.0 MiB"},
		{2 * 1024 * 1024 * 1024, "2.00 GiB"},
	}
	for _, tc := range countCases {
		if got := formatByteCount(tc.in); got != tc.want {
			t.Errorf("formatByteCount(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if got := formatByteRate(0, time.Second); got != "" {
		t.Errorf("formatByteRate(0, 1s) = %q, want empty", got)
	}
	if got := formatByteRate(1024, 0); got != "" {
		t.Errorf("formatByteRate(1024, 0) = %q, want empty", got)
	}
	if got := formatByteRate(5*1024*1024, time.Second); got != "5.0 MiB/s" {
		t.Errorf("formatByteRate(5MiB, 1s) = %q, want 5.0 MiB/s", got)
	}
}

func TestCLIUploadProgressRendererTTY(t *testing.T) {
	var buf bytes.Buffer
	r := newCLIUploadProgressRendererWithTTY(&buf, true)
	total := int64(20 * 1024 * 1024)

	// In-flight update uses \r\x1b[K and leaves line open (no trailing \n).
	r.Handle(remote.UploadProgress{
		Binary:  "golemmus-hub",
		Sent:    total / 2,
		Total:   total,
		Elapsed: 2 * time.Second,
	})
	got := buf.String()
	if !strings.HasPrefix(got, "\r\x1b[K") {
		t.Fatalf("TTY output should start with \\r\\x1b[K: %q", got)
	}
	if strings.HasSuffix(got, "\n") {
		t.Fatalf("in-flight TTY output must not end with newline: %q", got)
	}
	for _, want := range []string{"golemmus-hub", "50.0%", "10.0 / 20.0 MiB", "5.0 MiB/s", "█", "░"} {
		if !strings.Contains(got, want) {
			t.Fatalf("in-flight TTY output missing %q: %q", want, got)
		}
	}

	// Verifying state shows verifying... and stays on the same line.
	buf.Reset()
	r.Handle(remote.UploadProgress{
		Binary:    "golemmus-hub",
		Sent:      total,
		Total:     total,
		Elapsed:   4 * time.Second,
		Verifying: true,
	})
	got = buf.String()
	if !strings.Contains(got, "100.0%") || !strings.Contains(got, "verifying...") || strings.HasSuffix(got, "\n") {
		t.Fatalf("unexpected verifying TTY output: %q", got)
	}

	// Done state ends with done\n and closes the line.
	buf.Reset()
	r.Handle(remote.UploadProgress{
		Binary:  "golemmus-hub",
		Sent:    total,
		Total:   total,
		Elapsed: 4 * time.Second,
		Done:    true,
	})
	got = buf.String()
	if !strings.Contains(got, "100.0%") || !strings.Contains(got, "5.0 MiB/s") || !strings.HasSuffix(got, "done\n") {
		t.Fatalf("unexpected done TTY output: %q", got)
	}

	// Finish() after Done is a no-op (no extra blank line).
	buf.Reset()
	r.Finish()
	if buf.Len() != 0 {
		t.Fatalf("Finish() after Done should not emit extra newline, got %q", buf.String())
	}

	// Finish() after an interrupted in-flight upload emits a single newline.
	r.Handle(remote.UploadProgress{
		Binary:  "golemmus-executor",
		Sent:    total / 4,
		Total:   total,
		Elapsed: time.Second,
	})
	buf.Reset()
	r.Finish()
	if buf.String() != "\n" {
		t.Fatalf("Finish() after open line = %q, want single newline", buf.String())
	}
	// Second Finish() is idempotent.
	buf.Reset()
	r.Finish()
	if buf.Len() != 0 {
		t.Fatalf("second Finish() should be no-op, got %q", buf.String())
	}
}

func TestCLIUploadProgressRendererNonTTY(t *testing.T) {
	var buf bytes.Buffer
	r := newCLIUploadProgressRendererWithTTY(&buf, false)
	total := int64(10 * 1024 * 1024)

	// Send progress updates across 0%, 10%, 25%, 30%, 50%, 75%, verifying, done.
	for _, sent := range []int64{0, total / 10, total / 4, total * 3 / 10, total / 2, total * 3 / 4} {
		r.Handle(remote.UploadProgress{
			Binary:  "golemmus-hub",
			Sent:    sent,
			Total:   total,
			Elapsed: 2 * time.Second,
		})
	}
	r.Handle(remote.UploadProgress{
		Binary:    "golemmus-hub",
		Sent:      total,
		Total:     total,
		Elapsed:   2 * time.Second,
		Verifying: true,
	})
	r.Handle(remote.UploadProgress{
		Binary:  "golemmus-hub",
		Sent:    total,
		Total:   total,
		Elapsed: 2 * time.Second,
		Done:    true,
	})
	r.Finish()

	got := buf.String()
	if strings.Contains(got, "\r") || strings.Contains(got, "\x1b[") {
		t.Fatalf("non-TTY output must not contain carriage return or ANSI escapes: %q", got)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 milestone lines (25%%, 50%%, 75%%, done), got %d:\n%s", len(lines), got)
	}
	for i, want := range []string{"25%", "50%", "75%", "100%"} {
		if !strings.Contains(lines[i], want) {
			t.Errorf("line %d = %q, want %q", i, lines[i], want)
		}
	}
	if !strings.Contains(lines[3], "done") {
		t.Errorf("final line = %q, want done", lines[3])
	}
}

func TestCLIUploadProgressRendererZeroTotal(t *testing.T) {
	var buf bytes.Buffer
	r := newCLIUploadProgressRendererWithTTY(&buf, true)
	r.Handle(remote.UploadProgress{Binary: "empty", Sent: 0, Total: 0})
	r.Handle(remote.UploadProgress{Binary: "empty", Sent: 0, Total: 0, Verifying: true})
	r.Handle(remote.UploadProgress{Binary: "empty", Sent: 0, Total: 0, Done: true})
	if !strings.Contains(buf.String(), "100.0%") || !strings.HasSuffix(buf.String(), "done\n") {
		t.Fatalf("unexpected zero-total output: %q", buf.String())
	}
}
