package component

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func TestSidebarViewHasBackgroundPaddingAndNoBorder(t *testing.T) {
	model := NewSidebarModel()
	model.AgentName = "planner"
	model.Status = "Streaming"
	model.MouseMode = true
	model.Provider = "example-provider"
	model.Model = "example-model"
	model.APIStatus = "connected"
	model.SubagentSummary = "1 running · 2 done"
	model.SetTokenPeek("latest-token")
	model.SetSize(32, 40)

	view := model.View()
	rows := strings.Split(ansi.Strip(view), "\n")
	assertSidebarRectangle(t, rows, 32, 40)
	if strings.ContainsAny(strings.Join(rows, "\n"), "┌┐└┘─│╭╮╰╯") {
		t.Fatalf("sidebar still contains an outline: %q", view)
	}
	if strings.TrimSpace(rows[0]) != "" || strings.TrimSpace(rows[len(rows)-1]) != "" {
		t.Fatalf("top and bottom rows must be blank internal padding: first=%q last=%q", rows[0], rows[len(rows)-1])
	}
	if got := strings.Index(rows[1], "STATUS / API"); got != 2 {
		t.Fatalf("title starts at column %d, want column 2: %q", got, rows[1])
	}
	for i, row := range rows {
		if ansi.StringWidth(row) < 5 {
			t.Fatalf("row %d is too short to preserve two-cell side padding: %q", i, row)
		}
		if strings.TrimSpace(ansi.Cut(row, 0, 2)) != "" || strings.TrimSpace(ansi.Cut(row, 30, 32)) != "" {
			t.Fatalf("row %d consumed horizontal padding: %q", i, row)
		}
	}

	plain := strings.Join(rows, "\n")
	ordered := []string{"STATUS / API", "AGENT", "planner", "EXECUTOR", "local", "STATUS", "Streaming", "MOUSE", "On · Ctrl+E", "LATEST TOKEN", "latest-token", "PROVIDER", "example-provider", "MODEL", "example-model", "API", "connected", "SUBAGENTS", "1 running · 2 done"}
	searchFrom := 0
	for _, value := range ordered {
		index := strings.Index(plain[searchFrom:], value)
		if index < 0 {
			t.Fatalf("sidebar value %q is missing or out of order in %q", value, plain)
		}
		searchFrom += index + len(value)
	}
}

func TestSidebarViewFitsAllocatedRectangle(t *testing.T) {
	dimensions := [][2]int{{22, 40}, {32, 40}, {32, 10}, {10, 6}}
	for width := 1; width <= 5; width++ {
		dimensions = append(dimensions, [2]int{width, 8})
	}
	for height := 1; height <= 3; height++ {
		dimensions = append(dimensions, [2]int{8, height})
	}
	for _, size := range dimensions {
		t.Run(strings.Join([]string{itoa(size[0]), itoa(size[1])}, "x"), func(t *testing.T) {
			model := NewSidebarModel()
			model.Provider = "very-long-unbroken-provider-name-0123456789"
			model.Model = "超長模型名稱與wide-text e\u0301 🧪😀\nsecond model line"
			model.SetSize(size[0], size[1])
			rows := strings.Split(ansi.Strip(model.View()), "\n")
			assertSidebarRectangle(t, rows, size[0], size[1])
			if size[0] >= 5 {
				for i, row := range rows {
					if strings.TrimSpace(ansi.Cut(row, 0, 2)) != "" || strings.TrimSpace(ansi.Cut(row, size[0]-2, size[0])) != "" {
						t.Fatalf("row %d consumed reserved horizontal padding at %dx%d: %q", i, size[0], size[1], row)
					}
				}
			}
			if size[1] >= 3 && (strings.TrimSpace(rows[0]) != "" || strings.TrimSpace(rows[len(rows)-1]) != "") {
				t.Fatalf("top/bottom padding missing at %dx%d: first=%q last=%q", size[0], size[1], rows[0], rows[len(rows)-1])
			}
		})
	}
}

func TestSidebarViewRetainsNaturalSizeContent(t *testing.T) {
	for _, size := range [][2]int{{0, 0}, {18, 0}, {0, 10}, {-1, -1}, {18, -1}, {-1, 10}} {
		t.Run(strings.Join([]string{itoa(size[0]), itoa(size[1])}, "x"), func(t *testing.T) {
			model := NewSidebarModel()
			model.AgentName = "subagent-researcher"
			model.Provider = "provider-with-natural-width"
			model.Model = "model-with-natural-width"
			model.SubagentSummary = "2 running · 1 done"
			model.SetSize(size[0], size[1])
			view := model.View()
			rows := strings.Split(ansi.Strip(view), "\n")
			width := size[0]
			if width <= 0 {
				width = ansi.StringWidth(rows[0])
			}
			height := size[1]
			if height <= 0 {
				height = len(rows)
			}
			assertSidebarRectangle(t, rows, width, height)
			content := strings.Join(strings.Fields(ansi.Strip(view)), "")
			if !strings.Contains(content, "subagent-researcher") || (size[0] <= 0 && size[1] <= 0 && !strings.Contains(content, "2running·1done")) || (size[1] <= 0 && !strings.Contains(content, "provider-with-natural-width")) {
				t.Fatalf("unset dimensions lost natural-size content: %q", view)
			}
		})
	}
}

func TestSidebarViewBackgroundCoversStyledAndBlankCells(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	previousBackground := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(termenv.TrueColor)
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(previousProfile)
		lipgloss.SetHasDarkBackground(previousBackground)
	})

	model := NewSidebarModel()
	model.Active = true
	model.Status = "Streaming after spinner reset"
	model.APIStatus = "Active · 1s"
	model.SetTokenPeek("colored-token")
	model.SetSize(32, 40)
	view := model.View()
	assertSidebarANSIBackground(t, view, 32, 40, "48;2;28;30;36")
	// termenv v0.16 converts hex through floating-point RGB and truncates two
	// channels by one; verify the emitted fixed colors without changing source hex.
	for _, color := range []string{"38;2;94;234;211", "38;2;147;163;184", "38;2;226;232;240"} {
		if !strings.Contains(view, color) {
			t.Errorf("sidebar did not emit fixed readable foreground %s", color)
		}
	}

	lipgloss.SetHasDarkBackground(false)
	lightView := model.View()
	if !strings.Contains(lightView, "38;2;147;163;184") || !strings.Contains(lightView, "38;2;226;232;240") {
		t.Fatal("sidebar readability changed when the terminal background setting became light")
	}
}

func TestSidebarViewBackgroundRestorationHonorsColorProfile(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	previousBackground := lipgloss.HasDarkBackground()
	t.Cleanup(func() {
		lipgloss.SetColorProfile(previousProfile)
		lipgloss.SetHasDarkBackground(previousBackground)
	})

	model := NewSidebarModel()
	model.Active = true
	model.Status = "Streaming after spinner reset"
	model.SetTokenPeek("colored-token")
	model.SetSize(32, 40)
	for _, profile := range []termenv.Profile{termenv.TrueColor, termenv.ANSI256, termenv.ANSI, termenv.Ascii} {
		t.Run(strconv.Itoa(int(profile)), func(t *testing.T) {
			lipgloss.SetColorProfile(profile)
			view := model.View()
			if profile == termenv.Ascii && strings.ContainsRune(view, '\x1b') {
				t.Fatalf("Ascii profile emitted color escape sequences: %q", view)
			}
			assertSidebarANSIBackground(t, view, 32, 40, sidebarExpectedBackgroundForProfile())
		})
	}
}

func assertSidebarRectangle(t *testing.T, rows []string, width, height int) {
	t.Helper()
	if len(rows) != height {
		t.Fatalf("sidebar height = %d rows, want %d: %q", len(rows), height, rows)
	}
	for i, row := range rows {
		if got := ansi.StringWidth(row); got != width {
			t.Fatalf("sidebar row %d width = %d cells, want %d: %q", i, got, width, row)
		}
	}
}

func assertSidebarANSIBackground(t *testing.T, view string, width, height int, expectedBackground string) {
	t.Helper()
	background := ""
	row, column := 0, 0
	for i := 0; i < len(view); {
		if view[i] == '\x1b' && i+1 < len(view) && view[i+1] == '[' {
			end := i + 2
			for end < len(view) && (view[end] < '@' || view[end] > '~') {
				end++
			}
			if end >= len(view) {
				t.Fatalf("unterminated ANSI sequence in sidebar output %q", view)
			}
			if view[end] == 'm' {
				background = sidebarBackgroundState(view[i+2:end], background)
			}
			i = end + 1
			continue
		}
		if view[i] == '\n' {
			if column != width {
				t.Fatalf("ANSI-rendered row %d covers %d cells, want %d", row, column, width)
			}
			row++
			column = 0
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(view[i:])
		cellWidth := ansi.StringWidth(string(r))
		if cellWidth > 0 {
			if background != expectedBackground {
				t.Fatalf("cell (%d,%d) has background %q, want %q", row, column, background, expectedBackground)
			}
			column += cellWidth
		}
		i += size
	}
	if column != width || row != height-1 {
		t.Fatalf("ANSI-rendered rectangle ends at row %d column %d, want %dx%d", row, column, width, height)
	}
	if background != "" {
		t.Fatalf("sidebar leaked background styling after its closing reset: %q", background)
	}
}

func sidebarBackgroundState(sequence, current string) string {
	parameters := strings.Split(sequence, ";")
	for i := 0; i < len(parameters); i++ {
		if parameters[i] == "0" || parameters[i] == "" {
			current = ""
		}
		if parameters[i] == "49" {
			current = ""
		}
		if parameters[i] == "48" && i+2 < len(parameters) && parameters[i+1] == "5" {
			current = strings.Join(parameters[i:i+3], ";")
			i += 2
		} else if parameters[i] == "48" && i+4 < len(parameters) && parameters[i+1] == "2" {
			current = strings.Join(parameters[i:i+5], ";")
			i += 4
		} else if code, err := strconv.Atoi(parameters[i]); err == nil && ((code >= 40 && code <= 47) || (code >= 100 && code <= 107)) {
			current = parameters[i]
		}
	}
	return current
}

func sidebarExpectedBackgroundForProfile() string {
	styled := lipgloss.NewStyle().Background(lipgloss.Color(sidebarBackground)).Render(" ")
	start := strings.Index(styled, "\x1b[")
	if start < 0 {
		return ""
	}
	end := strings.IndexByte(styled[start:], 'm')
	if end < 0 {
		return ""
	}
	return sidebarBackgroundState(styled[start+2:start+end], "")
}

func itoa(value int) string {
	return strconv.Itoa(value)
}

func TestSidebarShowsMouseModeAndShortcut(t *testing.T) {
	model := NewSidebarModel()
	model.SetSize(24, 24)
	if view := model.View(); !strings.Contains(view, "MOUSE") || !strings.Contains(view, "Off · Ctrl+E") {
		t.Fatalf("mouse-off indicator missing: %q", view)
	}
	model.MouseMode = true
	if view := model.View(); !strings.Contains(view, "On · Ctrl+E") {
		t.Fatalf("mouse-on indicator missing: %q", view)
	}
}

func TestSidebarShowsActiveAgent(t *testing.T) {
	model := NewSidebarModel()
	model.AgentName = "planner"
	view := model.View()
	if !strings.Contains(view, "AGENT") || !strings.Contains(view, "planner") {
		t.Fatalf("active agent missing from sidebar: %q", view)
	}
}

func TestSidebarRendersSubagentSummary(t *testing.T) {
	model := NewSidebarModel()
	if model.SubagentSummary != "-" {
		t.Fatalf("default subagent summary = %q, want -", model.SubagentSummary)
	}
	model.SubagentSummary = "1 running · 2 done"
	view := model.View()
	if !strings.Contains(view, "SUBAGENTS") || !strings.Contains(view, "1 running · 2 done") {
		t.Fatalf("subagent summary missing from sidebar: %q", view)
	}
}

func TestSidebarSpinnerAdvancesOnlyWhileActive(t *testing.T) {
	model := NewSidebarModel()
	initialView := model.spinner.View()
	model.AdvanceSpinner()
	if got := model.spinner.View(); got != initialView {
		t.Fatalf("inactive spinner view = %q, want %q", got, initialView)
	}
	model.Active = true
	model.AdvanceSpinner()
	if got := model.spinner.View(); got == initialView {
		t.Fatalf("active spinner view = %q, want it to advance from %q", got, initialView)
	}
}

func TestSidebarTokenPeekCyclesColorsAndFormatsControlCharacters(t *testing.T) {
	model := NewSidebarModel()
	model.SetTokenPeek("first")
	firstColor := model.peekColor
	if model.peekToken != "first" {
		t.Fatalf("peek token = %q, want first", model.peekToken)
	}
	model.SetTokenPeek("\n")
	if model.peekToken != "\\n" {
		t.Fatalf("escaped peek token = %q, want \\n", model.peekToken)
	}
	if model.peekColor == firstColor {
		t.Fatal("new streamed token should use the next peek color")
	}
	model.SetTokenPeek("1234567890123456789")
	if model.peekToken != "123456789012345..." {
		t.Fatalf("long peek token = %q", model.peekToken)
	}
	model.SetSize(10, 20)
	if got := truncateTokenPeek(model.peekToken, model.Width-2); got != "12345..." {
		t.Fatalf("compact peek token = %q", got)
	}
}

func TestFormatTokenPeekStripsANSI(t *testing.T) {
	if got := FormatTokenPeek("\x1b[31mhello\x1b[0m\n\x1b[1mworld\x1b[0m"); got != "hello\\nworld" {
		t.Fatalf("FormatTokenPeek ANSI strip = %q, want %q", got, "hello\\nworld")
	}
	if got := FormatTokenPeek("\x1b[32m\x1b[0m"); got != "" {
		t.Fatalf("FormatTokenPeek ANSI-only = %q, want empty", got)
	}
	if got := FormatTokenPeek("\x1b[38;2;94;234;211m1234567890123456789\x1b[0m"); got != "123456789012345..." {
		t.Fatalf("FormatTokenPeek ANSI + truncation = %q, want %q", got, "123456789012345...")
	}
}
