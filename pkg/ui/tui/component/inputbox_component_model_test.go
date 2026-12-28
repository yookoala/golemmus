package component

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"github.com/yookoala/golemmus/pkg/agent"
)

func TestInputBoxViewHasAccentBackgroundAndFooter(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	previousBackground := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(termenv.TrueColor)
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(previousProfile)
		lipgloss.SetHasDarkBackground(previousBackground)
	})

	for _, size := range []struct{ width, height, viewport int }{{60, 3, 1}, {60, 10, 8}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewInputBoxModel()
			model.SetSize(size.width, size.height)
			view := model.View()
			rows := strings.Split(view, "\n")
			if len(rows) != size.height {
				t.Fatalf("rendered %d rows, want %d: %q", len(rows), size.height, view)
			}
			for index, row := range rows {
				if got := ansi.StringWidth(row); got != size.width {
					t.Fatalf("row %d width = %d, want %d: %q", index, got, size.width, row)
				}
			}
			plain := ansi.Strip(view)
			if strings.Contains(plain, "PROMPT") || strings.Contains(plain, "> ") || strings.ContainsAny(plain, "╭╮╰╯│─") {
				t.Fatalf("input retains a heading, editor prefix, or outline: %q", plain)
			}
			plainRows := strings.Split(plain, "\n")
			if plainRows[0] != strings.Repeat("▄", size.width) {
				t.Fatalf("top half-row padding mismatch: %q", plainRows[0])
			}
			if got := strings.Index(plainRows[1], "Type a prompt or command"); got != 4 {
				t.Fatalf("placeholder starts at column %d, want accent + two padding cells + caret: %q", got, plainRows[1])
			}
			cells := terminalCellColors(rows[1])
			inputBG := terminalCellColors(lipgloss.NewStyle().Background(lipgloss.Color(inputBackground)).Render(" "))[0].background
			inputFG := terminalCellColors(lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Render("x"))[0].foreground
			caret := cells[3]
			if !caret.reverse || caret.background != inputFG || caret.foreground != inputBG {
				t.Fatalf("placeholder caret cell = %+v, want reverse block with fg=%q/bg=%q", caret, inputBG, inputFG)
			}
			placeholderFG := terminalCellColors(lipgloss.NewStyle().Foreground(lipgloss.Color(inputPlaceholder)).Render("x"))[0].foreground
			if placeholderFG == inputFG {
				t.Fatalf("placeholder colour %q should differ from typed text %q", placeholderFG, inputFG)
			}
			for column := 4; column < 4+len("Type a prompt or command"); column++ {
				if cells[column].foreground != placeholderFG {
					t.Fatalf("placeholder cell %d foreground = %q, want rendered grey %q", column, cells[column].foreground, placeholderFG)
				}
			}
			bottom := size.height - 1
			if strings.Contains(plain, "- · -") {
				t.Fatalf("compact InputBox should not render duplicate internal model/provider footer: %q", plain)
			}
			if !strings.Contains(rows[bottom], "▀") {
				t.Fatalf("bottom row has no half-painted surface: %q", rows[bottom])
			}
			if model.TextArea.Height() != size.viewport {
				t.Fatalf("editable viewport height = %d, want %d", model.TextArea.Height(), size.viewport)
			}
		})
	}

	focused := NewInputBoxModel()
	focused.SetSize(60, 3)
	blurred := focused
	blurred.Blur()
	focusedAccent := lipgloss.NewStyle().Background(lipgloss.Color("#5EEAD4")).Render(" ")
	blurredAccent := lipgloss.NewStyle().Background(lipgloss.Color("#64748B")).Render(" ")
	if !strings.Contains(focused.View(), focusedAccent) {
		t.Fatal("focused input is missing the #5EEAD4 accent")
	}
	if !strings.Contains(blurred.View(), blurredAccent) {
		t.Fatal("blurred input is missing the #64748B accent")
	}

	multiline := NewInputBoxModel("first\nsecond\nthird\nfourth")
	multiline.SetSize(60, 3)
	if multiline.TextArea.Height() != 1 || multiline.TextArea.Line() != 3 {
		t.Fatalf("multiline viewport did not keep one visible row at the cursor: height=%d line=%d", multiline.TextArea.Height(), multiline.TextArea.Line())
	}
	if !strings.Contains(ansi.Strip(multiline.View()), "fourth") {
		t.Fatalf("multiline viewport lost its cursor line while scrolling: view=%q textarea=%q", ansi.Strip(multiline.View()), ansi.Strip(multiline.TextArea.View()))
	}
}

func TestInputBoxScrollableTypeAreaKeepsFixedFrameRows(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	previousBackground := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(termenv.TrueColor)
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(previousProfile)
		lipgloss.SetHasDarkBackground(previousBackground)
	})

	model := NewInputBoxModel("first\nsecond\nthird\nfourth\nfifth\nsixth\nseventh\neighth")
	model.Model, model.Provider = "model-name", "provider-name"
	model.SetSize(60, 12)
	model.SetSize(60, 8)
	for i := 0; i < 8; i++ {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	bottomCursor := strings.Split(ansi.Strip(model.View()), "\n")

	for i := 0; i < 8; i++ {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	}
	topCursor := strings.Split(ansi.Strip(model.View()), "\n")
	if len(bottomCursor) != 8 || len(topCursor) != 8 {
		t.Fatalf("capped input render lengths = %d and %d, want 8", len(bottomCursor), len(topCursor))
	}
	for state, rows := range map[string][]string{"bottom cursor": bottomCursor, "top cursor": topCursor} {
		if rows[0] != strings.Repeat("▄", 60) {
			t.Errorf("%s: first row is not top half-row padding: %q", state, rows[0])
		}
		if strings.Contains(strings.Join(rows, "\n"), "model-name · provider-name") {
			t.Errorf("%s: compact InputBox should not render duplicate model/provider footer: %q", state, rows)
		}
	}
	if !strings.Contains(model.View(), "▀") {
		t.Fatal("half-row is missing from final row")
	}
	if !strings.Contains(strings.Join(bottomCursor[1:7], "\n"), "eighth") {
		t.Fatalf("shrinking the viewport scrolled the cursor line out of view: %q", bottomCursor[1:7])
	}
	if bottomCursor[7] != topCursor[7] {
		t.Fatalf("bottom half-row moved or changed while scrolling: bottom=%q top=%q", bottomCursor[7], topCursor[7])
	}
	areaChanged := false
	for row := 1; row <= 6; row++ {
		areaChanged = areaChanged || bottomCursor[row] != topCursor[row]
	}
	if !areaChanged {
		t.Fatalf("scrolling cursor did not change any type-area row: %q", bottomCursor[1:7])
	}
	for _, row := range []int{0, 7} {
		if bottomCursor[row] != topCursor[row] {
			t.Fatalf("frame row %d changed while scrolling: bottom=%q top=%q", row, bottomCursor[row], topCursor[row])
		}
	}
}

func TestInputBoxViewFitsSmallSizesAndMetadata(t *testing.T) {
	for height := 1; height <= 5; height++ {
		for width := 1; width <= 6; width++ {
			t.Run(fmt.Sprintf("%dx%d", width, height), func(t *testing.T) {
				model := NewInputBoxModel("模型e\u0301🙂\na\nb")
				model.Model, model.Provider = "模型e\u0301🙂", "提供者"
				model.SetSize(width, height)
				view := model.View()
				rows := strings.Split(view, "\n")
				if len(rows) != height {
					t.Fatalf("rendered %d rows, want %d: %q", len(rows), height, view)
				}
				for row, line := range rows {
					if got := ansi.StringWidth(line); got > width {
						t.Fatalf("row %d width %d exceeds allocation %d: %q", row, got, width, line)
					}
				}
				if model.TextArea.Width() < 1 || model.TextArea.Height() < 1 {
					t.Fatalf("positive allocation left no editable cell: %dx%d", model.TextArea.Width(), model.TextArea.Height())
				}
				if height >= 2 {
					lastRow := rows[len(rows)-1]
					if lipgloss.ColorProfile() != termenv.Ascii && !strings.Contains(lastRow, "▀") {
						t.Fatalf("height %d should retain the half-painted bottom row: %q", height, lastRow)
					}
					if lipgloss.ColorProfile() == termenv.Ascii && strings.Contains(lastRow, "▀") {
						t.Fatalf("Ascii height %d has a half-block artifact: %q", height, lastRow)
					}
				}
				if height == 1 && strings.Contains(view, "▀") {
					t.Fatalf("height 1 must omit bottom treatment: %q", view)
				}
			})
		}
	}

	footer := inputFooterText(strings.Repeat("m", 40), strings.Repeat("p", 40), 55)
	if !strings.Contains(footer, "…") || !strings.Contains(footer, " · ") {
		t.Fatalf("long names were not independently truncated around a separator: %q", footer)
	}
	parts := strings.Split(strings.TrimSpace(footer), " · ")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "m") || !strings.HasSuffix(parts[0], "…") || !strings.HasPrefix(parts[1], "p") || !strings.HasSuffix(parts[1], "…") {
		t.Fatalf("model and provider were not independently allocated/truncated: %q", footer)
	}
	if ansi.StringWidth(footer) > 55 {
		t.Fatalf("long-name footer width = %d, want <= 55: %q", ansi.StringWidth(footer), footer)
	}

	footer = inputFooterText("模型e\u0301🙂", "提供者", 55)
	if ansi.StringWidth(footer) > 55 || !strings.Contains(footer, "模型") || !strings.Contains(footer, "提供者") || !strings.Contains(footer, " · ") {
		t.Fatalf("wide/combining footer text overflowed or lost separator: %q", footer)
	}

	footer = inputFooterText("very-long-model-name", "very-long-provider-name", 6)
	if ansi.StringWidth(footer) > 6 {
		t.Fatalf("narrow fallback footer exceeds six cells: %q", footer)
	}

	unset := NewInputBoxModel()
	if view := unset.View(); view == "" || len(strings.Split(view, "\n")) < 5 {
		t.Fatalf("unset dimensions did not produce a natural-size view: %q", view)
	}
	unset.SetSize(0, 0)
	if view := unset.View(); view == "" || len(strings.Split(view, "\n")) < 5 {
		t.Fatalf("nonpositive SetSize did not preserve a natural-size view: %q", view)
	}
}

func TestInputBoxViewHonorsColorProfiles(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	previousBackground := lipgloss.HasDarkBackground()
	t.Cleanup(func() {
		lipgloss.SetColorProfile(previousProfile)
		lipgloss.SetHasDarkBackground(previousBackground)
	})

	for _, profile := range []termenv.Profile{termenv.TrueColor, termenv.ANSI256, termenv.ANSI} {
		lipgloss.SetColorProfile(profile)
		lipgloss.SetHasDarkBackground(false) // The lower half must remain the renderer's default parent background.
		model := NewInputBoxModel()
		model.SetSize(60, 5)
		view := model.View()
		backgroundSegment := lipgloss.NewStyle().Background(lipgloss.Color("#262626")).Render(" ")
		start := strings.Index(backgroundSegment, "\x1b[")
		if start < 0 {
			t.Fatalf("profile %v did not render an input background segment: %q", profile, backgroundSegment)
		}
		end := strings.IndexByte(backgroundSegment[start:], 'm')
		if end < 0 {
			t.Fatalf("profile %v did not terminate its input background segment: %q", profile, backgroundSegment)
		}
		prefix := backgroundSegment[start : start+end+1]
		if !strings.Contains(view, prefix) {
			t.Fatalf("profile %v output omitted its renderer-generated background %q: %q", profile, prefix, view)
		}
		allRows := strings.Split(view, "\n")
		inputBG := terminalCellColors(backgroundSegment)[0].background
		accentBG := terminalCellColors(lipgloss.NewStyle().Background(lipgloss.Color("#5EEAD4")).Render(" "))[0].background
		for rowIndex := 1; rowIndex <= 3; rowIndex++ {
			row := allRows[rowIndex]
			cells := terminalCellColors(row)
			if len(cells) != 60 {
				t.Fatalf("profile %v row %d has %d styled cells, want 60: %q", profile, rowIndex, len(cells), row)
			}
			if cells[0].background != accentBG {
				t.Fatalf("profile %v row %d accent background = %q, want %q", profile, rowIndex, cells[0].background, accentBG)
			}
			for column := 1; column < len(cells); column++ {
				if rowIndex == 1 && column == 3 {
					continue
				}
				if cells[column].background != inputBG {
					t.Fatalf("profile %v row %d cell %d background = %q, want input background %q", profile, rowIndex, column, cells[column].background, inputBG)
				}
			}
		}
		accentFG := terminalCellColors(lipgloss.NewStyle().Foreground(lipgloss.Color("#5EEAD4")).Render("▀"))[0].foreground
		inputFG := terminalCellColors(lipgloss.NewStyle().Foreground(lipgloss.Color("#262626")).Render("▀"))[0].foreground
		for _, half := range []struct {
			name  string
			row   string
			glyph string
		}{
			{name: "top", row: allRows[0], glyph: "▄"},
			{name: "bottom", row: allRows[4], glyph: "▀"},
		} {
			if strings.Contains(half.row, "48;") || !strings.Contains(half.row, half.glyph) {
				t.Fatalf("profile %v %s row must use an input-colored %s half and default parent half: %q", profile, half.name, half.glyph, half.row)
			}
			halfCells := terminalCellColors(half.row)
			for column, cell := range halfCells {
				wantFG := inputFG
				if column == 0 {
					wantFG = accentFG
				}
				if cell.foreground != wantFG || cell.background != "default" {
					t.Fatalf("profile %v %s half-row cell %d = fg %q/bg %q, want fg %q/default", profile, half.name, column, cell.foreground, cell.background, wantFG)
				}
			}
		}
		if strings.Contains(view, "#0B1014") {
			t.Fatalf("profile %v hard-coded the screenshot's parent background", profile)
		}
		if !strings.Contains(ansi.Strip(view), "Type a prompt or command") {
			t.Fatalf("profile %v did not exercise the placeholder cursor line: %q", profile, view)
		}
		resetSample := inputSurface("\x1b[38;5;1;48;5;4mselected\x1b[0mplain")
		if !strings.Contains(resetSample, prefix+"plain") {
			t.Fatalf("profile %v did not restore its rendered background after an ANSI reset: %q", profile, resetSample)
		}
		for cell, color := range terminalCellColors(resetSample) {
			if color.background != inputBG {
				t.Fatalf("profile %v styled selection cell %d background = %q, want input background %q", profile, cell, color.background, inputBG)
			}
		}
	}

	lipgloss.SetColorProfile(termenv.Ascii)
	model := NewInputBoxModel()
	model.SetSize(60, 5)
	view := model.View()
	if strings.Contains(view, "\x1b[") || strings.Contains(view, "▀") {
		t.Fatalf("Ascii output contains color escapes or half-block artifacts: %q", view)
	}
}

func TestInputBoxCursorContrastAcrossColorProfiles(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	previousBackground := lipgloss.HasDarkBackground()
	t.Cleanup(func() {
		lipgloss.SetColorProfile(previousProfile)
		lipgloss.SetHasDarkBackground(previousBackground)
	})

	for _, profile := range []termenv.Profile{termenv.TrueColor, termenv.ANSI256, termenv.ANSI} {
		lipgloss.SetColorProfile(profile)
		inputBG := terminalCellColors(lipgloss.NewStyle().Background(lipgloss.Color(inputBackground)).Render(" "))[0].background
		inputFG := terminalCellColors(lipgloss.NewStyle().Foreground(lipgloss.Color(inputForeground)).Render("x"))[0].foreground
		for _, tc := range []struct {
			name       string
			value      string
			atEnd      bool
			blink      bool
			cursorCell int
		}{
			{name: "text-start-on", value: "abc", cursorCell: 3},
			{name: "text-start-off", value: "abc", blink: true, cursorCell: 3},
			{name: "end-space-on", value: "abc", atEnd: true, cursorCell: 6},
			{name: "end-space-off", value: "abc", atEnd: true, blink: true, cursorCell: 6},
			{name: "placeholder-on", cursorCell: 3},
			{name: "placeholder-off", blink: true, cursorCell: 3},
		} {
			t.Run(fmt.Sprintf("%v/%s", profile, tc.name), func(t *testing.T) {
				model := NewInputBoxModel(tc.value)
				model.SetSize(30, 5)
				if tc.atEnd {
					model.TextArea.CursorEnd()
				} else {
					model.TextArea.CursorStart()
				}
				model.TextArea.Cursor.Blink = tc.blink
				rows := strings.Split(model.View(), "\n")
				cells := terminalCellColors(rows[1])
				if tc.cursorCell >= len(cells) {
					t.Fatalf("cursor cell %d outside %d styled cells", tc.cursorCell, len(cells))
				}
				cursor := cells[tc.cursorCell]
				wantBG := inputFG
				if tc.blink {
					wantBG = inputBG
				}
				if cursor.background != wantBG {
					t.Fatalf("cursor background under %v = %q, want %q", profile, cursor.background, wantBG)
				}
				if !tc.blink && cursor.foreground != inputBG {
					t.Fatalf("visible cursor foreground under %v = %q, want block glyph %q", profile, cursor.foreground, inputBG)
				}
				if cursor.reverse != !tc.blink {
					t.Fatalf("cursor phase under %v reverse=%t, want %t", profile, cursor.reverse, !tc.blink)
				}
				if tc.value != "" && !strings.Contains(ansi.Strip(rows[1]), tc.value) {
					t.Fatalf("cursor phase hid the underlying text: %q", ansi.Strip(rows[1]))
				}
			})
		}
	}
}

type terminalCellColor struct {
	foreground string
	background string
	reverse    bool
	underline  bool
}

func terminalCellColors(row string) []terminalCellColor {
	foreground, background := "default", "default"
	reverse, underline := false, false
	cells := make([]terminalCellColor, 0, ansi.StringWidth(row))
	for index := 0; index < len(row); {
		if row[index] == '\x1b' && index+1 < len(row) && row[index+1] == '[' {
			end := strings.IndexByte(row[index+2:], 'm')
			if end < 0 {
				break
			}
			end += index + 2
			parameters := strings.TrimSuffix(row[index+2:end+1], "m")
			parts := strings.Split(parameters, ";")
			values := make([]int, 0, len(parts))
			for _, part := range parts {
				value, _ := strconv.Atoi(part)
				values = append(values, value)
			}
			for partIndex := 0; partIndex < len(values); partIndex++ {
				value := values[partIndex]
				switch {
				case value == 0:
					foreground, background, reverse, underline = "default", "default", false, false
				case value == 7:
					reverse = true
				case value == 27:
					reverse = false
				case value == 4:
					underline = true
				case value == 24:
					underline = false
				case value == 39:
					foreground = "default"
				case value == 49:
					background = "default"
				case value == 38 || value == 48:
					color := &foreground
					if value == 48 {
						color = &background
					}
					if partIndex+1 < len(values) && values[partIndex+1] == 5 && partIndex+2 < len(values) {
						*color = fmt.Sprintf("ansi256:%d", values[partIndex+2])
						partIndex += 2
					} else if partIndex+1 < len(values) && values[partIndex+1] == 2 && partIndex+4 < len(values) {
						*color = fmt.Sprintf("#%02X%02X%02X", values[partIndex+2], values[partIndex+3], values[partIndex+4])
						partIndex += 4
					}
				case value >= 30 && value <= 37:
					foreground = fmt.Sprintf("ansi:%d", value-30)
				case value >= 40 && value <= 47:
					background = fmt.Sprintf("ansi:%d", value-40)
				case value >= 90 && value <= 97:
					foreground = fmt.Sprintf("ansi:%d", value-90+8)
				case value >= 100 && value <= 107:
					background = fmt.Sprintf("ansi:%d", value-100+8)
				}
			}
			index = end + 1
			continue
		}
		r, size := rune(row[index]), 1
		if r >= 0x80 {
			r, size = decodeRune(row[index:])
		}
		width := ansi.StringWidth(string(r))
		fg, bg := foreground, background
		if reverse {
			fg, bg = bg, fg
		}
		for cell := 0; cell < width; cell++ {
			cells = append(cells, terminalCellColor{foreground: fg, background: bg, reverse: reverse, underline: underline})
		}
		index += size
	}
	return cells
}

func decodeRune(value string) (rune, int) {
	r, size := utf8.DecodeRuneInString(value)
	return r, size
}

func TestInputBoxEnterSubmitsWithoutInsertingNewline(t *testing.T) {
	model := NewInputBoxModel("hello")
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected Enter to emit a submit command")
	}
	if updated.Value() != "hello" {
		t.Fatalf("expected input to remain unchanged, got %q", updated.Value())
	}

	result := cmd()
	msg, ok := result.(InputSubmitMsg)
	if !ok {
		t.Fatalf("expected InputSubmitMsg, got %T", result)
	}
	if msg.Value != "hello" {
		t.Fatalf("expected submitted value %q, got %q", "hello", msg.Value)
	}
}

func TestInputBoxNewlineModeUsesEnterForNewlineAndCtrlSToSubmit(t *testing.T) {
	model := NewInputBoxModel("first line")
	model.SetEnterKeyMode(EnterKeyModeNewline)

	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		if _, ok := cmd().(InputSubmitMsg); ok {
			t.Fatal("Enter should not submit when EnterKeyModeNewline is active")
		}
	}
	if updated.Value() != "first line\n" {
		t.Fatalf("expected Enter to insert newline in EnterKeyModeNewline, got %q", updated.Value())
	}

	updated, submitCmd := updated.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if submitCmd == nil {
		t.Fatal("expected Ctrl+S to emit submit command in EnterKeyModeNewline")
	}
	msg, ok := submitCmd().(InputSubmitMsg)
	if !ok || msg.Value != "first line\n" {
		t.Fatalf("expected InputSubmitMsg with %q, got %#v", "first line\n", submitCmd())
	}
}

func TestInputBoxCtrlJInsertsNewline(t *testing.T) {
	model := NewInputBoxModel("hello")
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlJ})
	if updated.Value() != "hello\n" {
		t.Fatalf("expected Ctrl+J to insert newline, got %q", updated.Value())
	}
}

func TestInputBoxCtrlPIsNoLongerPreviousLine(t *testing.T) {
	model := NewInputBoxModel("first\nsecond")
	if model.TextArea.Line() != 1 {
		t.Fatalf("initial cursor line = %d, want 1", model.TextArea.Line())
	}
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyCtrlP})
	if updated.TextArea.Line() != 1 {
		t.Fatalf("Ctrl+P moved cursor to line %d; it should be reserved for token peeking", updated.TextArea.Line())
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if updated.TextArea.Line() != 0 {
		t.Fatalf("Up moved cursor to line %d, want 0", updated.TextArea.Line())
	}
}

func TestInputBoxRegistersNewlineShortcuts(t *testing.T) {
	model := NewInputBoxModel()
	keys := model.TextArea.KeyMap.InsertNewline.Keys()
	for _, expected := range []string{"shift+enter", "ctrl+j"} {
		found := false
		for _, actual := range keys {
			if actual == expected {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected newline binding %q, got %v", expected, keys)
		}
	}
}

func TestInputBoxCommandPaletteFiltersDraft(t *testing.T) {
	model := NewInputBoxModel()
	model.SetCommands(testPaletteCommands())
	for _, test := range []struct {
		draft string
		want  int
	}{
		{draft: "/", want: 5},
		{draft: "/mod", want: 1},
		{draft: "/MOD", want: 1},
		{draft: "/compact", want: 2},
		{draft: "/z", want: 0},
		{draft: "//x", want: 0},
		{draft: "/models x", want: 0},
		{draft: "/models\nx", want: 0},
		{draft: "", want: 0},
	} {
		t.Run(test.draft, func(t *testing.T) {
			model.SetValue(test.draft)
			if got := model.PaletteMatchCount(); got != test.want {
				t.Fatalf("PaletteMatchCount() for %q = %d, want %d", test.draft, got, test.want)
			}
		})
	}
	model.SetValue("/models")
	if got := model.PaletteMatchCount(); got != 1 {
		t.Fatalf("programmatic draft match count = %d, want 1", got)
	}
}

func TestInputBoxCommandPaletteNavigationSubmitAndDismiss(t *testing.T) {
	model := NewInputBoxModel("/")
	model.SetCommands(testPaletteCommands())
	model.SetPaletteRows(5)
	line, column := model.TextArea.Line(), model.TextArea.LineInfo().ColumnOffset
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	if model.Value() != "/" || model.TextArea.Line() != line || model.TextArea.LineInfo().ColumnOffset != column {
		t.Fatalf("palette navigation changed draft/cursor: value=%q line=%d column=%d", model.Value(), model.TextArea.Line(), model.TextArea.LineInfo().ColumnOffset)
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("palette submit returned no command")
	}
	if got := cmd().(InputSubmitMsg).Value; got != "/models" {
		t.Fatalf("submitted command = %q, want /models", got)
	}

	model.SetValue("/")
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if got := model.PaletteMatchCount(); got != 0 {
		t.Fatalf("dismissed palette match count = %d, want 0", got)
	}
	model.SetValue("/m")
	if got := model.PaletteMatchCount(); got != 1 {
		t.Fatalf("palette did not reopen after draft change: matches=%d", got)
	}
}

func TestInputBoxCommandPaletteNewlineModeUsesSubmitBinding(t *testing.T) {
	model := NewInputBoxModel("/")
	model.SetCommands(testPaletteCommands())
	model.SetPaletteRows(5)
	model.SetEnterKeyMode(EnterKeyModeNewline)
	model, enterCmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if model.Value() != "/\n" {
		t.Fatalf("newline Enter result = %q; want inserted newline", model.Value())
	}
	if enterCmd != nil {
		if _, submitted := enterCmd().(InputSubmitMsg); submitted {
			t.Fatal("newline Enter submitted the palette command")
		}
	}
	model.SetValue("/")
	_, submitCmd := model.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	if submitCmd == nil {
		t.Fatal("Ctrl+S did not submit palette selection")
	}
	if got := submitCmd().(InputSubmitMsg).Value; got != "/models" {
		t.Fatalf("submitted command = %q, want /models", got)
	}
}

func TestInputBoxCommandPaletteWindowAndRendering(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	previousBackground := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(termenv.TrueColor)
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(previousProfile)
		lipgloss.SetHasDarkBackground(previousBackground)
	})

	longDescription := strings.Repeat("description", 10)
	commands := append(testPaletteCommands(), agent.CommandInfo{Name: "external", Description: longDescription})
	model := NewInputBoxModel("/")
	model.SetCommands(commands)
	model.SetSize(50, 8)
	model.SetPaletteRows(5)
	for range len(commands) - 1 {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	rows := strings.Split(model.View(), "\n")
	if len(rows) != 8 {
		t.Fatalf("palette view has %d rows, want 8", len(rows))
	}
	plainRows := strings.Split(ansi.Strip(model.View()), "\n")
	// Rows 0..2 are the 3-row InputBox (top half-row, text row, bottom half-row);
	// rows 3..7 are the 5 '/' autosuggestion rows directly below InputBox.
	if plainRows[0] != strings.Repeat("▄", 50) || !strings.Contains(plainRows[1], "/") || plainRows[2] != strings.Repeat("▀", 50) {
		t.Fatalf("input box rows should precede palette rows, got %v", plainRows[:3])
	}
	palettePlain := plainRows[3:]
	for index, expected := range []string{"/sessions", "/compact", "/compact:flush", "/agents"} {
		if !strings.Contains(palettePlain[index], expected) {
			t.Errorf("palette row %d = %q, want %q", index, palettePlain[index], expected)
		}
	}
	if !strings.Contains(palettePlain[0], "/sessions") || strings.Contains(palettePlain[0], "/models") {
		t.Fatalf("palette window did not follow highlight: %v", palettePlain)
	}
	if ansi.StringWidth(rows[3]) != 50 {
		t.Fatalf("palette row width = %d, want 50", ansi.StringWidth(rows[3]))
	}
	if ansi.StringWidth(rows[7]) != 50 || strings.Contains(palettePlain[4], longDescription) {
		t.Fatalf("long palette description was not truncated to the row: %q", palettePlain[4])
	}
	blockSample := terminalCellColors(lipgloss.NewStyle().
		Foreground(lipgloss.Color(inputBackground)).
		Background(lipgloss.Color(inputForeground)).Render("x"))[0]
	inputBG := terminalCellColors(lipgloss.NewStyle().Background(lipgloss.Color(inputBackground)).Render(" "))[0].background
	accentBG := terminalCellColors(lipgloss.NewStyle().Background(lipgloss.Color(inputAccentFocused)).Render(" "))[0].background
	placeholderFG := terminalCellColors(lipgloss.NewStyle().Foreground(lipgloss.Color(inputPlaceholder)).Render("x"))[0].foreground
	nameStart := 3
	nameColumnWidth := min(ansi.StringWidth("compact:flush")+3, 24)
	assertHighlightedRow := func(row string, name, description string) {
		t.Helper()
		if strings.Contains(row, "\x1b[7m") {
			t.Fatalf("highlighted row contains reverse-video SGR: %q", row)
		}
		if !strings.Contains(row, "\x1b[1;") {
			t.Fatalf("highlighted row lacks bold name styling: %q", row)
		}
		cells := terminalCellColors(row)
		for column, cell := range cells {
			if cell.reverse {
				t.Errorf("highlighted row cell %d remains reverse-video: %+v", column, cell)
			}
		}
		contentEnd := len(cells) - 2
		for column := nameStart; column < contentEnd; column++ {
			if cells[column].background != blockSample.background {
				t.Errorf("highlighted content cell %d background = %q, want block colour %q", column, cells[column].background, blockSample.background)
			}
		}
		for column := nameStart; column < nameStart+ansi.StringWidth(name); column++ {
			if cells[column].foreground != blockSample.foreground {
				t.Errorf("highlighted name cell %d foreground = %q, want block glyph colour %q", column, cells[column].foreground, blockSample.foreground)
			}
		}
		descriptionStart := nameStart + nameColumnWidth
		descriptionWidth := min(ansi.StringWidth(description), len(cells)-2-descriptionStart)
		for column := descriptionStart; column < descriptionStart+descriptionWidth; column++ {
			if cells[column].foreground != placeholderFG {
				t.Errorf("highlighted description cell %d foreground = %q, want grey %q: %q", column, cells[column].foreground, placeholderFG, row)
			}
		}
	}
	assertHighlightedRow(rows[7], "/external", longDescription)

	agents := NewInputBoxModel("/")
	agents.SetCommands(commands)
	agents.SetSize(50, 8)
	agents.SetPaletteRows(5)
	for range 4 {
		agents, _ = agents.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	agentsRow := strings.Split(agents.View(), "\n")[7]
	assertHighlightedRow(agentsRow, "/agents", "Switch the active agent")
	agentsCells := terminalCellColors(agentsRow)
	if agentsCells[0].background != inputBG {
		t.Fatalf("highlighted row edge background = %q, want input background %q", agentsCells[0].background, inputBG)
	}
	for _, column := range []int{1, 2, len(agentsCells) - 2, len(agentsCells) - 1} {
		if agentsCells[column].background != inputBG {
			t.Fatalf("highlighted row side padding cell %d background = %q, want input background %q", column, agentsCells[column].background, inputBG)
		}
	}

	firstPaletteCells := terminalCellColors(rows[3])
	if firstPaletteCells[0].background != inputBG {
		t.Fatalf("unhighlighted palette row edge background = %q, want input background %q", firstPaletteCells[0].background, inputBG)
	}
	if firstPaletteCells[19].foreground != placeholderFG {
		t.Fatalf("unhighlighted description foreground = %q, want %q", firstPaletteCells[19].foreground, placeholderFG)
	}
	inputBoxFirstRowCells := terminalCellColors(rows[0])
	accentFG := terminalCellColors(lipgloss.NewStyle().Foreground(lipgloss.Color(inputAccentFocused)).Render("▄"))[0].foreground
	if inputBoxFirstRowCells[0].foreground != accentFG || !strings.Contains(rows[0], "▄") {
		t.Fatalf("first input-box half-row edge foreground = %q, want focus accent %q with ▄", inputBoxFirstRowCells[0].foreground, accentFG)
	}
	inputBoxTextRowCells := terminalCellColors(rows[1])
	if inputBoxTextRowCells[0].background != accentBG {
		t.Fatalf("input-box text row edge background = %q, want focus accent %q", inputBoxTextRowCells[0].background, accentBG)
	}

	closed := NewInputBoxModel("/z")
	closed.SetCommands(commands)
	closed.SetSize(50, 3)
	baseline := NewInputBoxModel("/z")
	baseline.SetSize(50, 3)
	if closed.View() != baseline.View() {
		t.Fatal("closed command palette changed the input-box rendering")
	}
	if rows[2] != strings.Split(baseline.View(), "\n")[2] {
		t.Fatal("palette changed the input-box bottom half-row")
	}
}

func TestInputBoxCommandPaletteHighlightPersistsAndClamps(t *testing.T) {
	model := NewInputBoxModel("/")
	model.SetCommands(testPaletteCommands())
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'c'}})
	_, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil || cmd().(InputSubmitMsg).Value != "/compact:flush" {
		t.Fatalf("persisted highlight submitted wrong command: %v", cmd)
	}

	model = NewInputBoxModel("/")
	model.SetCommands(testPaletteCommands())
	for range 3 {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'m'}})
	if model.Value() != "/m" {
		t.Fatalf("typed draft = %q, want /m", model.Value())
	}
	_, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil || cmd().(InputSubmitMsg).Value != "/models" {
		t.Fatalf("clamped highlight submitted wrong command: %v", cmd)
	}
}

func testPaletteCommands() []agent.CommandInfo {
	return []agent.CommandInfo{
		{Name: agent.CommandModel, Description: "Show or switch the active model"},
		{Name: agent.CommandName("sessions"), Description: "List, resume, or delete conversation sessions"},
		{Name: agent.CommandCompact, Description: "Compact the conversation to free context"},
		{Name: agent.CommandCompactFlush, Description: "Flush the cached model context size"},
		{Name: agent.CommandAgents, Description: "Switch the active agent"},
	}
}

func TestInputBoxVisualLineCountMatchesSoftWrapping(t *testing.T) {
	const outerWidth = 25 // contentWidth = 25 - 1 - 4 = 20
	for _, tc := range []struct {
		name string
		text string
		want int
	}{
		{"empty", "", 1},
		{"short", "hello world", 1},
		{"just_under_width", strings.Repeat("a", 19), 1},
		{"exact_width_wraps_cursor", strings.Repeat("a", 20), 2},
		{"soft_wrapped_words", "one two three four five six seven", 2},
		{"long_unbreakable_token", strings.Repeat("x", 45), 3},
		{"wide_cjk_runes", strings.Repeat("界", 11), 2},
		{"explicit_and_soft_wrap", "first line\n" + strings.Repeat("b", 25), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewInputBoxModel(tc.text)
			model.SetSize(outerWidth, 10)
			got := model.VisualLineCount(outerWidth)
			if got != tc.want {
				t.Fatalf("VisualLineCount(%q) = %d, want %d", tc.text, got, tc.want)
			}
			// For single-paragraph drafts, VisualLineCount must match textarea's own wrapped height.
			if !strings.Contains(tc.text, "\n") {
				if taHeight := model.TextArea.LineInfo().Height; got != taHeight {
					t.Fatalf("VisualLineCount(%q) = %d, textarea LineInfo().Height = %d", tc.text, got, taHeight)
				}
			}
		})
	}
}

func TestInputBoxSetSizeGrowthKeepsFirstWrappedLineVisibleAndCursorPosition(t *testing.T) {
	const outerWidth = 25 // contentWidth = 20
	model := NewInputBoxModel("")
	model.SetSize(outerWidth, 5) // viewportHeight = 1

	// Type past the first line's width (2 wrapped rows) while viewportHeight is still 1 (this scrolls textarea's viewport down).
	typed := "FIRSTWORD second THIRD"
	for _, r := range typed {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	// Expand InputBox to fit both wrapped lines (viewportHeight = 2).
	model.SetSize(outerWidth, 6)

	view := ansi.Strip(model.View())
	if !strings.Contains(view, "FIRSTWORD") || !strings.Contains(view, "THIRD") {
		t.Fatalf("expanded input box did not keep both first and second wrapped lines visible:\n%s", view)
	}

	// Verify cursor position in the middle of a multiline draft is preserved across SetSize growth.
	multi := NewInputBoxModel("first line\nsecond line")
	multi.SetSize(outerWidth, 5)
	multi.CursorToInputStart()
	for range 3 {
		multi, _ = multi.Update(tea.KeyMsg{Type: tea.KeyRight})
	}
	beforeLine := multi.TextArea.Line()
	beforeInfo := multi.TextArea.LineInfo()
	beforeCol := beforeInfo.StartColumn + beforeInfo.ColumnOffset

	multi.SetSize(outerWidth, 6)
	afterInfo := multi.TextArea.LineInfo()
	afterCol := afterInfo.StartColumn + afterInfo.ColumnOffset
	if multi.TextArea.Line() != beforeLine || afterCol != beforeCol {
		t.Fatalf("cursor moved across SetSize: got (line=%d, col=%d), want (line=%d, col=%d)", multi.TextArea.Line(), afterCol, beforeLine, beforeCol)
	}
}

func TestInputBoxSymmetricHalfRowPadding(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	lipgloss.SetColorProfile(termenv.TrueColor)
	model := NewInputBoxModel("hello")
	model.SetSize(40, 3)

	rows := strings.Split(model.View(), "\n")
	if len(rows) != 3 {
		t.Fatalf("1-line InputBox height = %d, want 3", len(rows))
	}
	if ansi.Strip(rows[0]) != strings.Repeat("▄", 40) {
		t.Fatalf("top row = %q, want 40x ▄", ansi.Strip(rows[0]))
	}
	if ansi.Strip(rows[2]) != strings.Repeat("▀", 40) {
		t.Fatalf("bottom row = %q, want 40x ▀", ansi.Strip(rows[2]))
	}
	wantAccentTop := lipgloss.NewStyle().Foreground(lipgloss.Color(inputAccentFocused)).Render("▄")
	wantAccentBottom := lipgloss.NewStyle().Foreground(lipgloss.Color(inputAccentFocused)).Render("▀")
	if !strings.HasPrefix(rows[0], wantAccentTop) || !strings.HasPrefix(rows[2], wantAccentBottom) {
		t.Fatalf("focused half-row accents mismatch:\ntop=%q\nbottom=%q", rows[0], rows[2])
	}

	model.Blur()
	blurredRows := strings.Split(model.View(), "\n")
	wantBlurredTop := lipgloss.NewStyle().Foreground(lipgloss.Color(inputAccentBlurred)).Render("▄")
	wantBlurredBottom := lipgloss.NewStyle().Foreground(lipgloss.Color(inputAccentBlurred)).Render("▀")
	if !strings.HasPrefix(blurredRows[0], wantBlurredTop) || !strings.HasPrefix(blurredRows[2], wantBlurredBottom) {
		t.Fatalf("blurred half-row accents mismatch:\ntop=%q\nbottom=%q", blurredRows[0], blurredRows[2])
	}

	// ASCII fallback renders plain spaces with no ▄ or ▀ glyphs.
	lipgloss.SetColorProfile(termenv.Ascii)
	asciiRows := strings.Split(model.View(), "\n")
	if len(asciiRows) != 3 || asciiRows[0] != strings.Repeat(" ", 40) || asciiRows[2] != strings.Repeat(" ", 40) {
		t.Fatalf("ASCII half-rows should fall back to spaces, got top=%q bottom=%q", asciiRows[0], asciiRows[2])
	}
	if strings.ContainsAny(strings.Join(asciiRows, "\n"), "▄▀") {
		t.Fatalf("ASCII InputBox leaked half-block glyphs: %q", asciiRows)
	}
}

func TestInputBoxWordNavigationSingleAndMultiline(t *testing.T) {
	model := NewInputBoxModel("hello world\n  foo bar\n\n你好 世界")
	model.SetSize(40, 8)

	// Start at end of last line ("你好 世界"): line 3, col 5.
	line, col := model.CursorPos()
	if line != 3 || col != 5 {
		t.Fatalf("initial cursor = (%d,%d), want (3,5)", line, col)
	}

	// Ctrl+Left moves to start of "世界" (col 3).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlLeft})
	line, col = model.CursorPos()
	if line != 3 || col != 3 {
		t.Fatalf("after 1st ctrl+left = (%d,%d), want (3,3)", line, col)
	}

	// Ctrl+Left moves to start of "你好" (col 0).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlLeft})
	line, col = model.CursorPos()
	if line != 3 || col != 0 {
		t.Fatalf("after 2nd ctrl+left = (%d,%d), want (3,0)", line, col)
	}

	// Ctrl+Left at col 0 of line 3 jumps across empty line 2 -> (2,0).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlLeft})
	line, col = model.CursorPos()
	if line != 2 || col != 0 {
		t.Fatalf("after 3rd ctrl+left (into empty line) = (%d,%d), want (2,0)", line, col)
	}

	// Ctrl+Left at (2,0) jumps to last word of line 1 ("bar", col 6).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlLeft})
	line, col = model.CursorPos()
	if line != 1 || col != 6 {
		t.Fatalf("after 4th ctrl+left (to prev line last word) = (%d,%d), want (1,6)", line, col)
	}

	// Move to end of line 0 ("hello world") and press Ctrl+Right -> jumps to first word of line 1 ("foo", col 2).
	model.SetCursorPos(0, 11)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlRight})
	line, col = model.CursorPos()
	if line != 1 || col != 2 {
		t.Fatalf("ctrl+right at end of line 0 = (%d,%d), want (1,2)", line, col)
	}

	// Move to end of line 1 and press Ctrl+Right -> empty line 2 at (2,0).
	model.SetCursorPos(1, 9)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlRight})
	line, col = model.CursorPos()
	if line != 2 || col != 0 {
		t.Fatalf("ctrl+right into empty line = (%d,%d), want (2,0)", line, col)
	}

	// Ctrl+Right from empty line 2 -> first word of line 3 at (3,0).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlRight})
	line, col = model.CursorPos()
	if line != 3 || col != 0 {
		t.Fatalf("ctrl+right from empty line = (%d,%d), want (3,0)", line, col)
	}
}

func TestInputBoxWordDeletionParity(t *testing.T) {
	model := NewInputBoxModel("alpha beta gamma")
	model.SetSize(40, 4)

	// Ctrl+Backspace deletes "gamma".
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlH}) // verify ctrl+backspace keybinding
	_ = model
	model = NewInputBoxModel("alpha beta gamma")
	model.SetSize(40, 4)
	if !keyMatchesBinding(model.TextArea.KeyMap.DeleteWordBackward, "ctrl+backspace") {
		t.Fatalf("DeleteWordBackward missing ctrl+backspace binding")
	}
	if !keyMatchesBinding(model.TextArea.KeyMap.DeleteWordForward, "ctrl+delete") {
		t.Fatalf("DeleteWordForward missing ctrl+delete binding")
	}

	// Simulate ctrl+w / alt+backspace and ctrl+delete behavior.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlW})
	if got := model.Value(); got != "alpha beta " {
		t.Fatalf("after ctrl+w = %q, want %q", got, "alpha beta ")
	}
	model.SetCursorPos(0, 0)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDelete, Alt: true})
	if got := model.Value(); got != " beta " {
		t.Fatalf("after alt+delete = %q, want %q", got, " beta ")
	}
}

func keyMatchesBinding(b interface{ Keys() []string }, want string) bool {
	for _, k := range b.Keys() {
		if k == want {
			return true
		}
	}
	return false
}

func TestInputBoxAltEnterInsertsNewlineInBothModes(t *testing.T) {
	for _, mode := range []EnterKeyMode{EnterKeyModeSubmit, EnterKeyModeNewline} {
		model := NewInputBoxModel("line1")
		model.SetEnterKeyMode(mode)
		model.SetSize(40, 5)
		var cmd tea.Cmd
		model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter, Alt: true})
		if cmd != nil {
			if msg := cmd(); msg != nil {
				if _, isSubmit := msg.(InputSubmitMsg); isSubmit {
					t.Fatalf("mode %s: alt+enter should insert newline, not submit", mode)
				}
			}
		}
		if got := model.Value(); got != "line1\n" {
			t.Fatalf("mode %s: value after alt+enter = %q, want %q", mode, got, "line1\n")
		}
	}
}

func TestInputBoxUndoRedoTypingKillsClearAndReplace(t *testing.T) {
	model := NewInputBoxModel("")
	model.SetSize(40, 5)

	// Type "hello" (coalesced as a single undo group), then space, then "world".
	for _, r := range "hello" {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
	for _, r := range "world" {
		model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	if model.Value() != "hello world" {
		t.Fatalf("typed value = %q, want %q", model.Value(), "hello world")
	}

	// Word kill ("world").
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlW})
	if model.Value() != "hello " {
		t.Fatalf("after ctrl+w = %q, want %q", model.Value(), "hello ")
	}

	// Undo via Ctrl+Z restores "hello world" and cursor (0,11).
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlZ})
	if model.Value() != "hello world" {
		t.Fatalf("after ctrl+z = %q, want %q", model.Value(), "hello world")
	}
	if line, col := model.CursorPos(); line != 0 || col != 11 {
		t.Fatalf("cursor after undo = (%d,%d), want (0,11)", line, col)
	}

	// Redo via Ctrl+Y re-applies the word kill.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlY})
	if model.Value() != "hello " {
		t.Fatalf("after ctrl+y = %q, want %q", model.Value(), "hello ")
	}

	// Undo via Ctrl+_ restores "hello world", then Alt+Z redoes it.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlUnderscore})
	if model.Value() != "hello world" {
		t.Fatalf("after ctrl+_ = %q, want %q", model.Value(), "hello world")
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'z'}, Alt: true})
	if model.Value() != "hello " {
		t.Fatalf("after alt+z = %q, want %q", model.Value(), "hello ")
	}

	// ClearWithUndo and undo recovery.
	model.ClearWithUndo()
	if model.Value() != "" {
		t.Fatalf("after ClearWithUndo = %q, want empty", model.Value())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlZ})
	if model.Value() != "hello " {
		t.Fatalf("after undo of ClearWithUndo = %q, want %q", model.Value(), "hello ")
	}

	// ReplaceValueWithUndo and undo/redo recovery.
	model.ReplaceValueWithUndo("edited in external editor")
	if model.Value() != "edited in external editor" {
		t.Fatalf("after ReplaceValueWithUndo = %q", model.Value())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlZ})
	if model.Value() != "hello " {
		t.Fatalf("after undo of ReplaceValueWithUndo = %q, want %q", model.Value(), "hello ")
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyCtrlY})
	if model.Value() != "edited in external editor" {
		t.Fatalf("after redo of ReplaceValueWithUndo = %q", model.Value())
	}

	// ResetUndoHistory clears undo/redo stacks.
	model.ResetUndoHistory()
	if model.Undo() || model.Redo() {
		t.Fatalf("expected Undo/Redo to return false after ResetUndoHistory")
	}
}

func testPaletteSkills() []agent.SkillInspectionEntry {
	return []agent.SkillInspectionEntry{
		{Name: "code-review", Description: "Review pull requests", Scope: "project"},
		{Name: "deploy", Description: "Deploy service", Scope: "global"},
		{Name: "go-review", Description: "Go style review", Scope: "project"},
	}
}

func TestInputBoxSkillAutocomplete_MidSentenceMultilineAndUndo(t *testing.T) {
	model := NewInputBoxModel("")
	model.SetCommands(testPaletteCommands())
	model.SetSkills(testPaletteSkills())
	model.SetPaletteRows(5)
	model.SetSize(60, 10)

	// 1. Mid-sentence @ trigger with substring ranking: "rev" matches "code-review" and "go-review",
	// while "go" matches "go-review" first.
	model.SetValue("Please run @rev")
	if model.PaletteMatchCount() != 2 {
		t.Fatalf("PaletteMatchCount for '@rev' = %d, want 2", model.PaletteMatchCount())
	}
	view := ansi.Strip(model.View())
	if !strings.Contains(view, "@code-review") || !strings.Contains(view, "[project] Review pull requests") {
		t.Fatalf("skill palette view missing expected row:\n%s", view)
	}

	// Down moves to second match (@go-review), Enter inserts "@go-review " without submitting.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyDown})
	var cmd tea.Cmd
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatalf("Enter on @ skill palette should not submit, got cmd=%v", cmd)
	}
	if model.Value() != "Please run @go-review " {
		t.Fatalf("Value after completion = %q, want %q", model.Value(), "Please run @go-review ")
	}
	if model.PaletteMatchCount() != 0 {
		t.Fatalf("palette should close after completion, got %d", model.PaletteMatchCount())
	}

	// Undo restores pre-completion text.
	if !model.Undo() {
		t.Fatal("Undo() returned false after skill completion")
	}
	if model.Value() != "Please run @rev" {
		t.Fatalf("Value after Undo = %q, want %q", model.Value(), "Please run @rev")
	}

	// 2. Esc dismisses palette at current draft; typing another char reopens it.
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if model.PaletteMatchCount() != 0 {
		t.Fatalf("PaletteMatchCount after Esc = %d, want 0", model.PaletteMatchCount())
	}
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'i'}})
	if model.PaletteMatchCount() != 2 {
		t.Fatalf("PaletteMatchCount after typing 'i' = %d, want 2", model.PaletteMatchCount())
	}

	// 3. Multiline mid-line insertion preserves trailing text and places cursor right after trailing space.
	model.SetValue("line one\ncheck @dep now\nline three")
	model.SetCursorPos(1, len("check @dep"))
	if model.PaletteMatchCount() != 1 {
		t.Fatalf("PaletteMatchCount for multiline '@dep' = %d, want 1", model.PaletteMatchCount())
	}
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	if cmd != nil {
		t.Fatalf("Tab on @ skill palette should not submit")
	}
	if model.Value() != "line one\ncheck @deploy  now\nline three" {
		t.Fatalf("multiline Value after Tab = %q", model.Value())
	}
	line, col := model.CursorPos()
	if line != 1 || col != len("check @deploy ") {
		t.Fatalf("cursor after multiline completion = (%d,%d), want (1,%d)", line, col, len("check @deploy "))
	}

	// 4. Email address does NOT trigger @ palette.
	model.SetValue("email user@dep")
	if model.PaletteMatchCount() != 0 {
		t.Fatalf("email should not open @ palette, got %d", model.PaletteMatchCount())
	}

	// 5. EnterKeyModeNewline: Enter accepts completion instead of inserting newline.
	model.SetEnterKeyMode(EnterKeyModeNewline)
	model.SetValue("use @dep")
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatalf("Enter in newline mode with @ palette open should not submit")
	}
	if model.Value() != "use @deploy " {
		t.Fatalf("Value after Enter in newline mode = %q, want %q", model.Value(), "use @deploy ")
	}

	// 6. CJK/Unicode prefix before @ preserves rune-indexed cursor replacement.
	model.SetEnterKeyMode(EnterKeyModeSubmit)
	model.SetValue("請用 @dep 幫我部署")
	model.SetCursorPos(0, len([]rune("請用 @dep")))
	if !model.SkillPaletteOpen() || model.PaletteMatchCount() != 1 {
		t.Fatalf("expected skill palette open for CJK prefix, open=%v count=%d", model.SkillPaletteOpen(), model.PaletteMatchCount())
	}
	model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	if cmd != nil {
		t.Fatalf("Tab on CJK @ skill palette should not submit")
	}
	if model.Value() != "請用 @deploy  幫我部署" {
		t.Fatalf("CJK Value after Tab = %q, want %q", model.Value(), "請用 @deploy  幫我部署")
	}
	cjkLine, cjkCol := model.CursorPos()
	if cjkLine != 0 || cjkCol != len([]rune("請用 @deploy ")) {
		t.Fatalf("CJK cursor after Tab = (%d,%d), want (0,%d)", cjkLine, cjkCol, len([]rune("請用 @deploy ")))
	}
}
