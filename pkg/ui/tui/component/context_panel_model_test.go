package component

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
)

func sampleContextUsage(contextSize, triggerTokens, totalTokens int) agent.ContextUsageSnapshot {
	return agent.ContextUsageSnapshot{
		ProviderName:     "openai",
		ModelID:          "gpt-5",
		ContextSize:      contextSize,
		TriggerTokens:    triggerTokens,
		TotalTokens:      totalTokens,
		SystemTokens:     totalTokens / 8,
		ToolSchemaTokens: totalTokens / 5,
		UserTokens:       totalTokens / 10,
		AssistantTokens:  totalTokens / 5,
		ReasoningTokens:  totalTokens / 10,
		ToolIOTokens:     totalTokens - (totalTokens/8 + totalTokens/5 + totalTokens/10 + totalTokens/5 + totalTokens/10),
		MessageCount:     20,
		UserCount:        6,
		AssistantCount:   8,
		ToolCallCount:    12,
		ToolSchemaCount:  15,
		Estimated:        true,
	}
}

func TestContextPanelAdaptiveScaleRowsAndRulers(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	// 0. Exact adaptive footprints on wide terminal (width=100, innerWidth=96).
	for _, tc := range []struct {
		name            string
		contextSize     int
		wantUnit        int
		wantTotalCells  int
		wantRows        int
		wantCellsPerRow int
	}{
		{name: "32k", contextSize: 32000, wantUnit: 8000, wantTotalCells: 4, wantRows: 1, wantCellsPerRow: 4},
		{name: "128k", contextSize: 128000, wantUnit: 8000, wantTotalCells: 16, wantRows: 2, wantCellsPerRow: 8},
		{name: "200k", contextSize: 200000, wantUnit: 8000, wantTotalCells: 25, wantRows: 2, wantCellsPerRow: 13},
		{name: "1M", contextSize: 1000000, wantUnit: 10000, wantTotalCells: 100, wantRows: 4, wantCellsPerRow: 25},
	} {
		unit, totalCells, rows, cellsPerRow := chooseContextGrid(tc.contextSize, 96, 4)
		if unit != tc.wantUnit || totalCells != tc.wantTotalCells || rows != tc.wantRows || cellsPerRow != tc.wantCellsPerRow {
			t.Fatalf("%s grid = (unit=%d cells=%d rows=%d perRow=%d), want (unit=%d cells=%d rows=%d perRow=%d)",
				tc.name, unit, totalCells, rows, cellsPerRow, tc.wantUnit, tc.wantTotalCells, tc.wantRows, tc.wantCellsPerRow)
		}
	}

	// 1. Small window (32k) -> 1 grid row with 32k ruler and spaced blocks.
	small := NewContextPanelModel(sampleContextUsage(32000, 25600, 12000))
	small.SetSize(100, 14)
	_, smallGrid := small.renderAdaptiveGrid(96, 4, false)
	if len(smallGrid) != 1 {
		t.Fatalf("32k grid rows = %d, want 1", len(smallGrid))
	}
	smallStripped := ansi.Strip(smallGrid[0])
	if !strings.HasSuffix(strings.TrimSpace(smallStripped), "32k") {
		t.Fatalf("32k grid ruler missing 32k: %q", smallStripped)
	}
	if !strings.Contains(smallStripped, "■ ") || !strings.Contains(smallStripped, "□ ") || strings.Contains(smallStripped, "■■") || strings.Contains(smallStripped, "□□") {
		t.Fatalf("32k grid should render spaced discrete blocks, got: %q", smallStripped)
	}

	// 2. Standard window (200k) -> 2 grid rows with right-side rulers and ◆ marker.
	med := NewContextPanelModel(sampleContextUsage(200000, 160000, 84600))
	med.SetSize(100, 14)
	scaleLine, medGrid := med.renderAdaptiveGrid(96, 4, false)
	if len(medGrid) != 2 {
		t.Fatalf("200k grid rows = %d, want 2", len(medGrid))
	}
	if !strings.Contains(ansi.Strip(scaleLine), "Scale: 1■ = 8k") || !strings.Contains(ansi.Strip(scaleLine), "◆ compact (160k)") {
		t.Fatalf("scale line missing expected metadata: %q", ansi.Strip(scaleLine))
	}
	joinedMed := ansi.Strip(strings.Join(medGrid, "\n"))
	if !strings.Contains(joinedMed, "◆") || !strings.Contains(joinedMed, "104k") || !strings.Contains(joinedMed, "200k") {
		t.Fatalf("200k grid missing ◆ marker or 104k/200k rulers:\n%s", joinedMed)
	}
	if strings.Contains(joinedMed, "■■") || strings.Contains(joinedMed, "□□") {
		t.Fatalf("200k grid must not pack contiguous squares:\n%s", joinedMed)
	}

	// 2b. Partial last row aligns right-side ruler to exact same column as full row.
	partial := NewContextPanelModel(sampleContextUsage(180000, 144000, 60000))
	_, partialGrid := partial.renderAdaptiveGrid(96, 4, false)
	if len(partialGrid) != 2 {
		t.Fatalf("180k grid rows = %d, want 2", len(partialGrid))
	}
	if w0, w1 := ansi.StringWidth(partialGrid[0]), ansi.StringWidth(partialGrid[1]); w0 != w1 {
		t.Fatalf("partial last row ruler misaligned: row0 width=%d row1 width=%d\n%s\n%s", w0, w1, ansi.Strip(partialGrid[0]), ansi.Strip(partialGrid[1]))
	}

	// 3. Large window (1M) -> 4 grid rows with 1M final ruler.
	large := NewContextPanelModel(sampleContextUsage(1000000, 800000, 350000))
	large.SetSize(100, 16)
	_, largeGrid := large.renderAdaptiveGrid(96, 4, false)
	if len(largeGrid) != 4 {
		t.Fatalf("1M grid rows = %d, want 4", len(largeGrid))
	}
	if !strings.HasSuffix(strings.TrimSpace(ansi.Strip(largeGrid[len(largeGrid)-1])), "1M") {
		t.Fatalf("1M grid final ruler missing 1M: %q", ansi.Strip(largeGrid[len(largeGrid)-1]))
	}

	// Full view includes header, breakdown categories, compaction line, and footer hints.
	view := ansi.Strip(med.View())
	for _, want := range []string{
		"Context Usage · openai/gpt-5",
		"System prompt",
		"Tool schemas",
		"User messages",
		"Assistant",
		"Reasoning",
		"Tool I/O",
		"Free space",
		"Auto-compact at 160k (80%)",
		"Esc / Enter close · c run /compact",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("panel view missing %q:\n%s", want, view)
		}
	}
}

func TestContextPanelUnknownWindowAndZeroTokens(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	unknown := NewContextPanelModel(agent.ContextUsageSnapshot{
		ProviderName: "ollama",
		ModelID:      "llama3",
		ContextSize:  0,
		TotalTokens:  0,
		Estimated:    true,
	})
	unknown.SetSize(72, 12)
	view := ansi.Strip(unknown.View())
	if !strings.Contains(view, "0 tokens (window unknown)") {
		t.Fatalf("unknown window header mismatch:\n%s", view)
	}
	if !strings.Contains(view, "Auto-compact: disabled") {
		t.Fatalf("expected Auto-compact: disabled:\n%s", view)
	}
	if !strings.Contains(view, "Scale: 1■ = 1k") || !strings.Contains(view, "(window unknown)") || !strings.Contains(view, "□ □") || strings.Contains(view, "□□") {
		t.Fatalf("unknown zero-token window missing Scale line or spaced blocks:\n%s", view)
	}

	unknownUsed := NewContextPanelModel(sampleContextUsage(0, 0, 18000))
	unknownUsed.SetSize(80, 12)
	usedView := ansi.Strip(unknownUsed.View())
	if !strings.Contains(usedView, "Scale: 1■ = 8k · 3 cells shown (window unknown)") || !strings.Contains(usedView, "■ ■") || strings.Contains(usedView, "■■") {
		t.Fatalf("unknown non-zero window missing Scale line or spaced blocks:\n%s", usedView)
	}
}

func TestContextPanelWidthHeightSafetyAndASCIIFallback(t *testing.T) {
	prev := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	usage := sampleContextUsage(200000, 160000, 84600)

	// Narrow width and tight MaxHeight clamps.
	lipgloss.SetColorProfile(termenv.TrueColor)
	for _, width := range []int{20, 30, 52, 62, 80, 100} {
		for _, maxH := range []int{1, 2, 4, 6, 8, 12} {
			m := NewContextPanelModel(usage)
			m.SetSize(width, maxH)
			view := m.View()
			rows := strings.Split(view, "\n")
			if len(rows) > maxH {
				t.Fatalf("width=%d maxH=%d rendered %d rows (exceeds cap)", width, maxH, len(rows))
			}
			for i, r := range rows {
				if w := ansi.StringWidth(r); w > width {
					t.Fatalf("width=%d maxH=%d row %d width=%d exceeds %d: %q", width, maxH, i, w, width, r)
				}
			}
		}
	}

	// ASCII fallback emits zero ANSI sequences and uses #/./*.
	lipgloss.SetColorProfile(termenv.Ascii)
	m := NewContextPanelModel(usage)
	m.SetSize(72, 12)
	asciiView := m.View()
	if strings.Contains(asciiView, "\x1b[") {
		t.Fatalf("ASCII fallback emitted ANSI escapes: %q", asciiView)
	}
	if strings.ContainsAny(asciiView, "■□◆") {
		t.Fatalf("ASCII fallback emitted Unicode glyphs: %q", asciiView)
	}
	if !strings.Contains(asciiView, "# ") || !strings.Contains(asciiView, ". ") || !strings.Contains(asciiView, "*") {
		t.Fatalf("ASCII fallback missing spaced #/./* glyphs:\n%s", asciiView)
	}
	if strings.Contains(asciiView, "##") || strings.Contains(asciiView, "..") {
		t.Fatalf("ASCII fallback must not render contiguous ## or ..:\n%s", asciiView)
	}
}

func TestContextPanelKeyHandling(t *testing.T) {
	m := NewContextPanelModel(sampleContextUsage(200000, 160000, 84600))
	m.CanCompact = true

	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyEsc},
		{Type: tea.KeyEnter},
		{Type: tea.KeyRunes, Runes: []rune{'q'}},
	} {
		_, cmd := m.Update(key)
		if cmd == nil {
			t.Fatalf("key %q returned nil cmd, want ContextPanelCloseMsg", key.String())
		}
		if _, ok := cmd().(ContextPanelCloseMsg); !ok {
			t.Fatalf("key %q returned %T, want ContextPanelCloseMsg", key.String(), cmd())
		}
	}

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	if cmd == nil {
		t.Fatal("key 'c' with CanCompact=true returned nil cmd")
	}
	if _, ok := cmd().(ContextPanelCompactMsg); !ok {
		t.Fatalf("key 'c' returned %T, want ContextPanelCompactMsg", cmd())
	}

	m.CanCompact = false
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	if cmd != nil {
		t.Fatalf("key 'c' with CanCompact=false should be no-op, got %T", cmd())
	}
}

func TestContextPanelSpeedTelemetryRowAndCaps(t *testing.T) {
	prev := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })

	lipgloss.SetColorProfile(termenv.TrueColor)
	m := NewContextPanelModel(sampleContextUsage(200000, 160000, 84600))
	m.SpeedStats = ContextSpeedStats{
		LastTPS:          52.1,
		AvgTPS:           46.8,
		Generations:      3,
		StreamingSeconds: 12.4,
	}
	m.SetSize(80, 12)
	view := ansi.Strip(m.View())
	if !strings.Contains(view, "Speed: 52.1 tok/s last · 46.8 tok/s avg (3 generations · 12.4s streaming)") {
		t.Fatalf("context panel missing Speed telemetry row:\n%s", view)
	}
	if rows := strings.Split(view, "\n"); len(rows) > 12 {
		t.Fatalf("context panel with SpeedStats exceeded MaxHeight 12: got %d rows", len(rows))
	}

	// Short terminal MaxHeight clamps cleanly without overflow.
	for _, maxH := range []int{2, 4, 6, 8} {
		m.SetSize(40, maxH)
		v := m.View()
		rows := strings.Split(v, "\n")
		if len(rows) > maxH {
			t.Fatalf("maxH=%d rendered %d rows", maxH, len(rows))
		}
		for i, r := range rows {
			if w := ansi.StringWidth(r); w > 40 {
				t.Fatalf("maxH=%d row %d width=%d > 40: %q", maxH, i, w, r)
			}
		}
	}

	// ASCII fallback emits zero ANSI sequences.
	lipgloss.SetColorProfile(termenv.Ascii)
	m.SetSize(80, 12)
	asciiView := m.View()
	if strings.Contains(asciiView, "\x1b[") {
		t.Fatalf("ASCII speed telemetry leaked ANSI: %q", asciiView)
	}
	if !strings.Contains(asciiView, "Speed: 52.1 tok/s last") {
		t.Fatalf("ASCII speed telemetry missing Speed line:\n%s", asciiView)
	}
}
