package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
	"github.com/yookoala/golemmus/pkg/wire"
)

func TestSetAppVersionFallbackAndRoundTrip(t *testing.T) {
	orig := AppVersion()
	t.Cleanup(func() { SetAppVersion(orig) })

	SetAppVersion("v0.9.0 (deadbeef)")
	if got := AppVersion(); got != "v0.9.0 (deadbeef)" {
		t.Fatalf("AppVersion() = %q, want v0.9.0 (deadbeef)", got)
	}
	SetAppVersion("   ")
	if got := AppVersion(); got != "dev" {
		t.Fatalf("AppVersion() after blank = %q, want dev", got)
	}
}

func TestRenderWelcomeBannerSideBySideAlignmentAndMascot(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory available")
	}
	dir := filepath.Join(home, "Workspace", "golemmus-project")

	rendered := renderWelcomeBanner("v1.2.3 (abc1234)", dir, 80)
	rows := strings.Split(rendered, "\n")
	if len(rows) != len(mascotLines) {
		t.Fatalf("side-by-side banner rows = %d, want %d", len(rows), len(mascotLines))
	}
	for i, wantMascot := range mascotLines {
		if !strings.HasPrefix(rows[i], wantMascot) {
			t.Fatalf("row %d does not preserve exact mascot bytes:\ngot:  %q\nwant prefix: %q", i, rows[i], wantMascot)
		}
		if w := ansi.StringWidth(rows[i]); w > 80 {
			t.Fatalf("row %d width = %d > 80", i, w)
		}
	}

	// Verify right-column alignment at column 17 (15-col mascot + 2 spaces) on rows 2, 3, 5.
	stripped := make([]string, len(rows))
	for i, r := range rows {
		stripped[i] = ansi.Strip(r)
	}
	if !strings.Contains(stripped[2], "Go Lemmus") {
		t.Fatalf("row 2 missing Go Lemmus: %q", stripped[2])
	}
	if !strings.Contains(stripped[3], "v1.2.3 (abc1234)") {
		t.Fatalf("row 3 missing version: %q", stripped[3])
	}
	if !strings.Contains(stripped[5], "~/Workspace/golemmus-project") {
		t.Fatalf("row 5 missing ~-shortened directory: %q", stripped[5])
	}
	for _, check := range []struct {
		row    int
		substr string
	}{
		{2, "Go Lemmus"},
		{3, "v1.2.3 (abc1234)"},
		{5, "~/Workspace/golemmus-project"},
	} {
		idx := strings.Index(stripped[check.row], check.substr)
		if idx < 0 {
			t.Fatalf("row %d missing %q", check.row, check.substr)
		}
		prefixWidth := ansi.StringWidth(stripped[check.row][:idx])
		if prefixWidth != mascotColumnWidth+2 {
			t.Fatalf("row %d text %q starts at visual column %d, want %d", check.row, check.substr, prefixWidth, mascotColumnWidth+2)
		}
	}

	// Long directory truncates cleanly to fit width.
	longDir := filepath.Join(home, strings.Repeat("nested-dir/", 10))
	tight := renderWelcomeBanner("v1.2.3", longDir, 36)
	for i, r := range strings.Split(tight, "\n") {
		if w := ansi.StringWidth(r); w > 36 {
			t.Fatalf("tight row %d width = %d > 36: %q", i, w, ansi.Strip(r))
		}
	}
}

func TestRenderWelcomeBannerNarrowStackedFallback(t *testing.T) {
	rendered := renderWelcomeBanner("v1.2.3", "/tmp/my-project-dir", 20)
	rows := strings.Split(rendered, "\n")
	if len(rows) != len(mascotLines)+3 {
		t.Fatalf("narrow stacked banner rows = %d, want %d", len(rows), len(mascotLines)+3)
	}
	for i, r := range rows {
		if w := ansi.StringWidth(r); w > 20 {
			t.Fatalf("narrow row %d width = %d > 20: %q", i, w, ansi.Strip(r))
		}
	}
	plain := ansi.Strip(rendered)
	if !strings.Contains(plain, "Go Lemmus") || !strings.Contains(plain, "v1.2.3") {
		t.Fatalf("narrow banner missing brand/version:\n%s", plain)
	}
}

func TestWelcomeBannerEmittedOncePerSessionAndReEmittedOnRewrite(t *testing.T) {
	log := installScrollbackRecorder(t)
	origVer := AppVersion()
	SetAppVersion("v2.0.0")
	t.Cleanup(func() { SetAppVersion(origVer) })

	m := NewBasicStateModel()
	m.Agent = &browserFlowTestClient{}
	m.SessionDirectory = "/work/session-one"

	// 1. Initial WindowSizeMsg prints the welcome banner once.
	updated, cmd := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if !m.WelcomeBannerPrinted {
		t.Fatal("WelcomeBannerPrinted should be true after initial WindowSizeMsg")
	}
	if len(*log) != 1 || (*log)[0].kind != "print" || !strings.Contains(ansi.Strip((*log)[0].text), "Go Lemmus") || !strings.Contains(ansi.Strip((*log)[0].text), "/work/session-one") {
		t.Fatalf("expected single welcome banner print on startup, got %+v", *log)
	}

	// 2. Subsequent resize/flush does not duplicate the banner.
	updated, cmd = m.Update(tea.WindowSizeMsg{Width: 110, Height: 24})
	m = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if len(*log) != 1 {
		t.Fatalf("resize duplicated welcome banner: %+v", *log)
	}

	// 3. Empty fresh session with welcome banner printed shows 1 blank breathing-room line before InputBox.
	viewRows := strings.Split(ansi.Strip(m.View()), "\n")
	if len(viewRows) == 0 || strings.TrimSpace(viewRows[0]) != "" {
		t.Fatalf("expected 1 blank breathing-room row above InputBox after welcome banner, got row 0 = %q", viewRows[0])
	}
	if len(viewRows) > m.ViewHeight {
		t.Fatalf("fresh session view overflowed ViewHeight: %d > %d", len(viewRows), m.ViewHeight)
	}

	// 4. Banner is NOT emitted while in alt-screen overlay, and IS emitted upon exiting alt-screen.
	*log = nil
	m2 := NewBasicStateModel()
	m2.SessionDirectory = "/work/alt-session"
	m2.InAltScreenOverlay = true
	updated, cmd = m2.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m2 = updated.(BasicStateModel)
	runCmdRecording(cmd)
	if m2.WelcomeBannerPrinted || len(*log) != 0 {
		t.Fatalf("welcome banner must not emit while InAltScreenOverlay=true: printed=%t log=%+v", m2.WelcomeBannerPrinted, *log)
	}
	runCmdRecording(m2.exitAltScreenOverlayCmd())
	if !m2.WelcomeBannerPrinted || len(*log) != 1 || !strings.Contains(ansi.Strip((*log)[0].text), "/work/alt-session") {
		t.Fatalf("exiting alt-screen did not emit deferred welcome banner: printed=%t log=%+v", m2.WelcomeBannerPrinted, *log)
	}

	// 5. Session switch (completeBrowserAttach) clears main buffer, re-emits welcome banner with
	// the new session's directory FIRST, and then flushes target finalized blocks.
	*log = nil
	targetWindow := wire.Window{
		Turns: []transcript.Turn{{ID: "t1", State: transcript.StateSucceeded}},
		Items: []transcript.Item{{ID: "u1", TurnID: "t1", Kind: transcript.KindUserMessage, State: transcript.StateSucceeded, Text: "target prompt"}},
	}
	m, attachCmd := m.completeBrowserAttach(sessionBrowserAttachResultMsg{
		Row:    component.SessionBrowserRow{ID: "sess-two", Title: "Session Two", Directory: "/work/session-two"},
		Attach: wire.SessionsAttachResult{SessionID: "sess-two", Role: "controller"},
		Window: targetWindow,
	})
	runCmdRecording(attachCmd)
	if len(*log) != 3 {
		t.Fatalf("expected [clear, banner, target prompt], got %d records: %+v", len(*log), *log)
	}
	if (*log)[0].kind != "clear" {
		t.Fatalf("record 0 = %+v, want clear", (*log)[0])
	}
	if (*log)[1].kind != "print" || !strings.Contains(ansi.Strip((*log)[1].text), "Go Lemmus") || !strings.Contains(ansi.Strip((*log)[1].text), "/work/session-two") {
		t.Fatalf("record 1 = %+v, want welcome banner for /work/session-two", (*log)[1])
	}
	if (*log)[2].kind != "print" || !strings.Contains(ansi.Strip((*log)[2].text), "target prompt") {
		t.Fatalf("record 2 = %+v, want target prompt", (*log)[2])
	}
}

func TestWelcomeBannerRemoteHostSkipsLocalHomeShortening(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory available")
	}
	origHost := HubRemoteHost()
	t.Cleanup(func() { SetHubRemoteHost(origHost) })

	SetHubRemoteHost("devbox")
	// Even if the remote directory happens to match local $HOME prefix,
	// remote banner must render <host>:<dir> verbatim without local ~ shortening.
	remoteDir := filepath.Join(home, "Workspace", "remote-proj")
	rendered := ansi.Strip(renderWelcomeBanner("v1.2.3", remoteDir, 100))
	want := "devbox:" + remoteDir
	if !strings.Contains(rendered, want) {
		t.Fatalf("remote welcome banner missing %q:\n%s", want, rendered)
	}
	if strings.Contains(rendered, "devbox:~/") {
		t.Fatalf("remote welcome banner wrongly applied local $HOME shortening:\n%s", rendered)
	}
}

func TestRemoteHubDisconnectSurfacesClearNotice(t *testing.T) {
	m := NewBasicStateModel()
	m.Initialized = true
	m.HubExternal = true
	m.Receiving = true
	m.ViewWidth, m.ViewHeight = 100, 30

	updated, _ := m.Update(hubSessionStatusMsg{Error: "hub_disconnected"})
	m = updated.(BasicStateModel)
	if m.Receiving {
		t.Fatal("expected Receiving=false after hub_disconnected")
	}
	if !strings.Contains(m.SessionError, "remote hub dropped") || !strings.Contains(m.SessionError, "remain running") {
		t.Fatalf("SessionError = %q, want clear remote disconnect notice", m.SessionError)
	}
}
