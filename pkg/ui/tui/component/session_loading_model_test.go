package component

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestSessionLoadingModelRenderAndAnimation(t *testing.T) {
	spec := SessionLoadingSpec{
		Action:       "Connecting to session",
		SessionTitle: "Refactor auth middleware",
		SessionID:    "sess-abcdef123456",
		Directory:    "devbox:/srv/app",
		State:        "running",
		Subtitle:     "Fetching transcript from hub…",
	}
	m := NewSessionLoadingModel(spec, 80, 24)

	view0 := ansi.Strip(m.View())
	for _, want := range []string{
		"Connecting to session…",
		"Refactor auth middleware",
		"[running]",
		"devbox:/srv/app",
		"Fetching transcript from hub…",
		"Ctrl+C to quit",
		"━",
		"─",
	} {
		if !strings.Contains(view0, want) {
			t.Fatalf("View() missing %q:\n%s", want, view0)
		}
	}

	// Advancing frames updates both the animation counter and rendered progress bar.
	m.Advance()
	m.Advance()
	if m.Frame() != 2 {
		t.Fatalf("Frame() = %d, want 2", m.Frame())
	}
	view2 := ansi.Strip(m.View())
	if view2 == view0 {
		t.Fatalf("expected View() to animate across Advance() calls:\n%s", view2)
	}
}

func TestSessionLoadingModelBadgesAndFallbackID(t *testing.T) {
	// Unread badge + short ID fallback when SessionTitle is empty.
	m := NewSessionLoadingModel(SessionLoadingSpec{
		Action:    "Joining session (viewer)",
		SessionID: "0123456789abcdef9999",
		Directory: "~/proj",
		Unread:    true,
	}, 80, 24)
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Joining session (viewer)…") {
		t.Fatalf("missing action in view:\n%s", view)
	}
	if !strings.Contains(view, "0123456789ab") || strings.Contains(view, "0123456789abcdef9999") {
		t.Fatalf("expected truncated 12-char session ID fallback:\n%s", view)
	}
	if !strings.Contains(view, "[unread]") {
		t.Fatalf("missing [unread] badge:\n%s", view)
	}
}

func TestSessionLoadingModelNarrowAndShortTerminalClamping(t *testing.T) {
	spec := SessionLoadingSpec{
		Action:       "Opening new session",
		SessionTitle: "A very long session title that should never overflow narrow terminals",
		Directory:    "devbox:/very/deep/nested/workspace/directory/path",
		State:        "running",
		Subtitle:     "Creating session on hub…",
	}

	for _, dims := range [][2]int{
		{30, 12},
		{20, 6},
		{16, 4},
		{12, 2},
	} {
		w, h := dims[0], dims[1]
		m := NewSessionLoadingModel(spec, w, h)
		view := m.View()
		rows := strings.Split(view, "\n")
		if len(rows) > h {
			t.Fatalf("dims %dx%d: rendered %d rows > %d:\n%s", w, h, len(rows), h, ansi.Strip(view))
		}
		for i, row := range rows {
			if rw := ansi.StringWidth(row); rw > w {
				t.Fatalf("dims %dx%d: row %d width %d > %d: %q", w, h, i, rw, w, ansi.Strip(row))
			}
		}
	}
}
