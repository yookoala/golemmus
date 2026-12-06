package component

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/transcript"
)

func TestBashModal_MonitorFilterScrollTerminateAndTransition(t *testing.T) {
	exitCode := 0
	data := BashModalData{
		JobID:       "bash-1",
		CallID:      "call-1",
		Command:     "echo hello\necho warn >&2",
		Description: "Check stdout and stderr",
		State:       "running",
		Background:  true,
		StartedAt:   time.Now().Add(-2 * time.Second),
		Chunks: []BashModalChunk{
			{Stream: "stdout", Data: "line-out-1\n"},
			{Stream: "stderr", Data: "line-err-1\n"},
			{Stream: "stdout", Data: "line-out-2\n"},
		},
		CanTerminate: true,
	}

	m := NewBashModalModel(data, 100, 30)
	if m.Mode != BashModalModeMonitor {
		t.Fatalf("Mode = %q, want %q", m.Mode, BashModalModeMonitor)
	}
	if m.Filter != BashStreamFilterMixed {
		t.Fatalf("Filter = %q, want %q", m.Filter, BashStreamFilterMixed)
	}

	view := ansi.Strip(m.View())
	for _, want := range []string{"Bash Monitor", "Script", "echo hello", "line-out-1", "line-err-1", "1: Mixed", "x terminate"} {
		if !strings.Contains(view, want) {
			t.Errorf("Monitor view missing %q:\n%s", want, view)
		}
	}

	// Switch to STDOUT only ('2')
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	if m.Filter != BashStreamFilterStdout {
		t.Fatalf("Filter after '2' = %q, want stdout", m.Filter)
	}
	outView := ansi.Strip(m.View())
	if !strings.Contains(outView, "line-out-1") || strings.Contains(outView, "line-err-1") {
		t.Errorf("STDOUT filter view unexpected:\n%s", outView)
	}

	// Switch to STDERR only ('3')
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
	if m.Filter != BashStreamFilterStderr {
		t.Fatalf("Filter after '3' = %q, want stderr", m.Filter)
	}
	errView := ansi.Strip(m.View())
	if !strings.Contains(errView, "line-err-1") || strings.Contains(errView, "line-out-1") {
		t.Errorf("STDERR filter view unexpected:\n%s", errView)
	}

	// Tab cycles STDERR -> Mixed
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if m.Filter != BashStreamFilterMixed {
		t.Fatalf("Filter after Tab = %q, want mixed", m.Filter)
	}

	// Terminate confirmation: x -> n cancels, x -> y emits BashModalTerminateMsg
	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	if cmd != nil || !m.ConfirmTerminate {
		t.Fatalf("expected ConfirmTerminate=true after 'x'")
	}
	if !strings.Contains(ansi.Strip(m.View()), "Terminate running bash? [y/N]") {
		t.Errorf("expected confirmation prompt in footer")
	}
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	if cmd != nil || m.ConfirmTerminate {
		t.Fatalf("expected ConfirmTerminate=false after 'n'")
	}
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	if cmd == nil {
		t.Fatal("expected terminate command after 'y'")
	}
	termMsg, ok := cmd().(BashModalTerminateMsg)
	if !ok || termMsg.JobID != "bash-1" || termMsg.CallID != "call-1" {
		t.Fatalf("unexpected terminate msg: %#v", termMsg)
	}

	// In-place transition from Monitor -> Review when job completes.
	finished := time.Now()
	data.State = "succeeded"
	data.ExitCode = &exitCode
	data.FinishedAt = &finished
	data.Chunks = append(data.Chunks, BashModalChunk{Stream: "stdout", Data: "done!\n"})
	m.ApplyUpdate(data)
	if m.Mode != BashModalModeReview {
		t.Fatalf("Mode after terminal update = %q, want review", m.Mode)
	}
	reviewView := ansi.Strip(m.View())
	if !strings.Contains(reviewView, "Bash Review") || !strings.Contains(reviewView, "Succeeded") || !strings.Contains(reviewView, "done!") {
		t.Errorf("Review view after transition unexpected:\n%s", reviewView)
	}

	// Esc closes modal.
	_, closeCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if closeCmd == nil {
		t.Fatal("expected close cmd on Esc")
	}
	if _, ok := closeCmd().(BashModalCloseMsg); !ok {
		t.Fatalf("expected BashModalCloseMsg on Esc")
	}
}

func TestBashModal_ViewerCannotTerminate(t *testing.T) {
	m := NewBashModalModel(BashModalData{
		JobID:        "bash-v",
		Command:      "sleep 10",
		State:        "running",
		CanTerminate: false,
	}, 80, 24)

	m, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	if m.ConfirmTerminate || cmd != nil {
		t.Fatalf("viewer should not be able to trigger terminate confirmation")
	}
	if !strings.Contains(ansi.Strip(m.View()), "read-only viewer") {
		t.Errorf("expected read-only viewer hint in footer")
	}
}

func TestParseBashModalDataFromItem_HistoricalFallback(t *testing.T) {
	item := transcript.Item{
		ID:    "tool-1",
		Kind:  transcript.KindToolInvocation,
		State: transcript.StateSucceeded,
		Tool: &transcript.ToolInvocation{
			CallID:    "call-old",
			Name:      "bash",
			Arguments: `{"command":"ls -la","description":"List files"}`,
			Intent:    "Run bash command: List files",
			Result:    `{"status":"success","stdout":"file1\n","stderr":"warn1\n"}`,
		},
	}
	data := ParseBashModalDataFromItem(item, nil, true)
	if data.Command != "ls -la" || data.Description != "List files" || data.State != "succeeded" {
		t.Fatalf("unexpected parsed metadata: %+v", data)
	}
	if len(data.Chunks) != 2 || data.Chunks[0].Stream != "stdout" || data.Chunks[0].Data != "file1\n" || data.Chunks[1].Stream != "stderr" || data.Chunks[1].Data != "warn1\n" {
		t.Fatalf("unexpected fallback chunks: %+v", data.Chunks)
	}
}

// assertEveryCellHasBackground parses SGR sequences across a rendered line and
// fails if any visible character (including spaces) is emitted while no ANSI
// background color is active.
func assertBashModalRowHasBackground(t *testing.T, rowIdx int, line string) {
	t.Helper()
	hasBg := false
	for i := 0; i < len(line); {
		if line[i] == '\x1b' && i+1 < len(line) && line[i+1] == '[' {
			end := strings.IndexByte(line[i+2:], 'm')
			if end >= 0 {
				params := line[i+2 : i+2+end]
				if params == "" || params == "0" {
					hasBg = false
				} else {
					parts := strings.Split(params, ";")
					for p := 0; p < len(parts); p++ {
						switch parts[p] {
						case "0", "49":
							hasBg = false
						case "48":
							hasBg = true
							if p+1 < len(parts) && parts[p+1] == "2" {
								p += 4
							} else if p+1 < len(parts) && parts[p+1] == "5" {
								p += 2
							}
						default:
							if len(parts[p]) == 2 && (parts[p][0] == '4' || parts[p][0] == '1') {
								if parts[p] >= "40" && parts[p] <= "47" {
									hasBg = true
								}
							} else if len(parts[p]) == 3 && parts[p] >= "100" && parts[p] <= "107" {
								hasBg = true
							}
						}
					}
				}
				i += 2 + end + 1
				continue
			}
		}
		if !hasBg {
			t.Fatalf("row %d has unstyled/transparent cell %q at byte %d in line: %q", rowIdx, line[i], i, line)
		}
		i++
	}
}

func TestBashModal_BorderlessSolidBackgroundCoverage(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	m := NewBashModalModel(BashModalData{
		JobID:        "bash-bg",
		CallID:       "call-bg",
		Command:      "echo hello world",
		Description:  "Solid background test",
		State:        "running",
		Background:   true,
		StartedAt:    time.Now().Add(-3 * time.Second),
		Truncated:    true,
		CanTerminate: true,
		Chunks: []BashModalChunk{
			{Stream: "stdout", Data: "short line\n"},
			{Stream: "stderr", Data: "warn line\n"},
		},
	}, 90, 26)

	rendered := m.View()
	plain := ansi.Strip(rendered)
	for _, borderGlyph := range []string{"╭", "╮", "╰", "╯", "│"} {
		if strings.Contains(plain, borderGlyph) {
			t.Fatalf("borderless BashModal should not contain box-drawing glyph %q:\n%s", borderGlyph, plain)
		}
	}

	lines := strings.Split(rendered, "\n")
	if len(lines) != m.Height {
		t.Fatalf("rendered row count = %d, want m.Height = %d", len(lines), m.Height)
	}
	for idx, line := range lines {
		if w := ansi.StringWidth(line); w != m.Width {
			t.Fatalf("row %d visible width = %d, want m.Width = %d: %q", idx, w, m.Width, ansi.Strip(line))
		}
		assertBashModalRowHasBackground(t, idx, line)
	}

	// Also verify confirm-terminate footer state keeps full solid background.
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	for idx, line := range strings.Split(m.View(), "\n") {
		if w := ansi.StringWidth(line); w != m.Width {
			t.Fatalf("confirm row %d visible width = %d, want %d", idx, w, m.Width)
		}
		assertBashModalRowHasBackground(t, idx, line)
	}
}
