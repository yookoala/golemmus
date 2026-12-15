package web

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRenderTerminalQR(t *testing.T) {
	if _, err := RenderTerminalQR(""); err == nil {
		t.Fatal("expected error for empty content")
	}

	pairingURL := BuildPairingURL(
		"https://golemmus.github.io/app/",
		"wss://signal.example.com/ws",
		"550e8400-e29b-41d4-a716-446655440000",
		"AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99",
	)
	rendered, err := RenderTerminalQR(pairingURL)
	if err != nil {
		t.Fatalf("RenderTerminalQR: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")
	if len(lines) < 10 {
		t.Fatalf("expected compact multi-line QR output, got %d lines", len(lines))
	}
	width := utf8.RuneCountInString(lines[0])
	for i, line := range lines {
		if got := utf8.RuneCountInString(line); got != width {
			t.Fatalf("line %d rune width = %d, want uniform %d", i, got, width)
		}
		for _, r := range line {
			if r != '█' && r != '▀' && r != '▄' && r != ' ' {
				t.Fatalf("unexpected rune %q in QR output", r)
			}
		}
	}
}
