package component

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func makeWideTallTestTable(rowCount int) MarkdownTable {
	rows := make([][]string, rowCount)
	for i := 0; i < rowCount; i++ {
		rows[i] = []string{
			fmt.Sprintf("service-%02d", i+1),
			"us-east-1-production",
			fmt.Sprintf("%dms", 10+i),
			fmt.Sprintf("%dms", 80+i*2),
			"healthy-active-endpoint",
			fmt.Sprintf("notes-row-%02d-tail", i+1),
		}
	}
	return MarkdownTable{
		Headers:    []string{"Service", "Region", "P50", "P99", "Status", "Notes"},
		Alignments: []TableAlignment{TableAlignLeft, TableAlignLeft, TableAlignRight, TableAlignRight, TableAlignCenter, TableAlignLeft},
		Rows:       rows,
	}
}

func TestTableModalModel2DNavigationStickyHeaderAndClamping(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	tbl := makeWideTallTestTable(25)
	modal := NewTableModalModel(TableModalData{
		ItemID:     "text-1",
		TableIndex: 0,
		Table:      tbl,
	}, 60, 18)

	view0 := ansi.Strip(modal.View())
	if !strings.Contains(view0, "Table Viewer") || !strings.Contains(view0, "Service") || !strings.Contains(view0, "service-01") {
		t.Fatalf("initial modal view missing expected content:\n%s", view0)
	}
	if !strings.Contains(view0, "Rows 1-") || !strings.Contains(view0, "/25") {
		t.Fatalf("initial modal footer missing row indicator:\n%s", view0)
	}

	// Scroll vertically to bottom with G: sticky header must still be visible while service-25 appears.
	modal, _ = modal.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'G'}})
	if modal.ScrollY == 0 {
		t.Fatal("expected ScrollY > 0 after pressing G")
	}
	viewBottom := ansi.Strip(modal.View())
	if !strings.Contains(viewBottom, "Service") {
		t.Fatalf("sticky header disappeared after scrolling down:\n%s", viewBottom)
	}
	if !strings.Contains(viewBottom, "service-25") {
		t.Fatalf("bottom row missing after pressing G:\n%s", viewBottom)
	}

	// Scroll back to top with g.
	modal, _ = modal.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'g'}})
	if modal.ScrollY != 0 {
		t.Fatalf("ScrollY = %d after g, want 0", modal.ScrollY)
	}

	// Pan right to the end with $: both sticky header ("Notes") and body ("notes-row-01-tail") must pan in lockstep.
	modal, _ = modal.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'$'}})
	if modal.ScrollX == 0 {
		t.Fatal("expected ScrollX > 0 after pressing $ on wide table")
	}
	viewRight := ansi.Strip(modal.View())
	if !strings.Contains(viewRight, "Notes") || !strings.Contains(viewRight, "notes-row-01-tail") {
		t.Fatalf("horizontal pan did not move sticky header and body in lockstep:\n%s", viewRight)
	}

	// Pan left back to edge with 0.
	modal, _ = modal.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'0'}})
	if modal.ScrollX != 0 {
		t.Fatalf("ScrollX = %d after 0, want 0", modal.ScrollX)
	}

	// Mouse wheel down/up scrolls vertically and clamps at 0.
	modal, _ = modal.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
	if modal.ScrollY != 3 {
		t.Fatalf("ScrollY after wheel down = %d, want 3", modal.ScrollY)
	}
	modal, _ = modal.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp})
	modal, _ = modal.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelUp})
	if modal.ScrollY != 0 {
		t.Fatalf("ScrollY should clamp at 0, got %d", modal.ScrollY)
	}
}

func TestTableModalModelResizeApplyUpdateAndClose(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	tbl := makeWideTallTestTable(10)
	modal := NewTableModalModel(TableModalData{
		ItemID:     "reason-1",
		TableIndex: 0,
		Reasoning:  true,
		Table:      tbl,
	}, 60, 16)

	if !strings.Contains(ansi.Strip(modal.View()), "[Thinking]") {
		t.Fatal("expected [Thinking] badge for reasoning table modal")
	}

	// Pan right and scroll down, then grow terminal so maxScrollX/Y shrink -> offsets must clamp cleanly.
	modal, _ = modal.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'$'}})
	modal, _ = modal.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'G'}})
	modal.SetSize(140, 40)
	if modal.ScrollX > modal.maxScrollX() || modal.ScrollY > modal.maxScrollY() {
		t.Fatalf("offsets not clamped after resize: X=%d (max %d), Y=%d (max %d)", modal.ScrollX, modal.maxScrollX(), modal.ScrollY, modal.maxScrollY())
	}

	// Live streaming update preserves current scroll offset and exposes new row.
	modal.SetSize(60, 16)
	modal, _ = modal.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	prevY := modal.ScrollY
	updated := makeWideTallTestTable(12)
	modal.ApplyUpdate(updated)
	if modal.ScrollY != prevY {
		t.Fatalf("ApplyUpdate changed ScrollY from %d to %d", prevY, modal.ScrollY)
	}
	if !strings.Contains(ansi.Strip(modal.View()), "12 rows") {
		t.Fatalf("ApplyUpdate did not refresh row count:\n%s", ansi.Strip(modal.View()))
	}

	// Esc and q both emit TableModalCloseMsg.
	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyEsc},
		{Type: tea.KeyRunes, Runes: []rune{'q'}},
	} {
		_, cmd := modal.Update(key)
		if cmd == nil {
			t.Fatalf("key %q did not emit close cmd", key.String())
		}
		if _, ok := cmd().(TableModalCloseMsg); !ok {
			t.Fatalf("key %q did not emit TableModalCloseMsg", key.String())
		}
	}
}

func TestTableModalModelSanitizesUntrustedControlSequences(t *testing.T) {
	setTranscriptTestColorProfile(t, termenv.TrueColor)
	raw := "| Col\x1b[2J | Value |\n|---|---|\n| \x1b]52;c;YWJj\x07safe\r\tcell | ok |\n"
	tbl, ok := ExtractMarkdownTable(raw, 0)
	if !ok {
		t.Fatal("expected ExtractMarkdownTable to parse sanitized table")
	}
	modal := NewTableModalModel(TableModalData{
		ItemID:     "text-1",
		TableIndex: 0,
		Table:      tbl,
	}, 60, 16)
	view := modal.View()
	for _, forbidden := range []string{"\x1b[2J", "\x1b]52;", "\x07", "\r", "\t"} {
		if strings.Contains(view, forbidden) {
			t.Fatalf("TableModalModel.View() leaked unsanitized sequence %q: %q", forbidden, view)
		}
	}
	visible := ansi.Strip(view)
	if !strings.Contains(visible, "Col") || !strings.Contains(visible, "safe") || !strings.Contains(visible, "cell") {
		t.Fatalf("TableModalModel.View() lost expected sanitized text:\n%s", visible)
	}
}
