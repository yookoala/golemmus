package component

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// SessionLoadingSpec describes the hub session operation currently in flight
// while the TUI displays the full-viewport loading screen.
type SessionLoadingSpec struct {
	Action       string
	SessionTitle string
	SessionID    string
	Directory    string
	State        string
	Unread       bool
	Subtitle     string
}

// SessionLoadingModel renders a centered card with a spinner, brief session
// description, workspace directory, and an animated indeterminate progress bar
// while switching to, attaching to, or creating a hub session.
type SessionLoadingModel struct {
	Spec    SessionLoadingSpec
	Width   int
	Height  int
	frame   int
	spinner spinner.Model
}

// NewSessionLoadingModel builds a SessionLoadingModel sized to width x height.
func NewSessionLoadingModel(spec SessionLoadingSpec, width, height int) SessionLoadingModel {
	return SessionLoadingModel{
		Spec:    spec,
		Width:   width,
		Height:  height,
		spinner: spinner.New(spinner.WithSpinner(ClockwiseDot)),
	}
}

// SetSize updates the viewport dimensions used to center and clamp the card.
func (m *SessionLoadingModel) SetSize(width, height int) {
	m.Width = width
	m.Height = height
}

// Advance steps the spinner and indeterminate progress bar by one frame.
func (m *SessionLoadingModel) Advance() {
	m.frame++
	if len(m.spinner.Spinner.Frames) == 0 {
		m.spinner = spinner.New(spinner.WithSpinner(ClockwiseDot))
	}
	m.spinner, _ = m.spinner.Update(m.spinner.Tick())
}

// Frame reports the current animation frame counter.
func (m SessionLoadingModel) Frame() int {
	return m.frame
}

func (m SessionLoadingModel) spinnerGlyph() string {
	if len(m.spinner.Spinner.Frames) == 0 {
		return ClockwiseDot.Frames[0]
	}
	glyph := ansi.Strip(m.spinner.View())
	if glyph == "" {
		return ClockwiseDot.Frames[0]
	}
	return glyph
}

var (
	sessionLoadingCardStyle = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("#334155")).
				Padding(1, 2)
	sessionLoadingSpinnerStyle = lipgloss.NewStyle().
					Foreground(lipgloss.Color("#5EEAD4")).
					Bold(true)
	sessionLoadingActionStyle = lipgloss.NewStyle().
					Foreground(lipgloss.Color("#E2E8F0")).
					Bold(true)
	sessionLoadingTitleStyle = lipgloss.NewStyle().
					Foreground(lipgloss.Color("#CBD5E1"))
	sessionLoadingRunningBadgeStyle = lipgloss.NewStyle().
					Foreground(lipgloss.Color("#5EEAD4")).
					Bold(true)
	sessionLoadingUnreadBadgeStyle = lipgloss.NewStyle().
					Foreground(lipgloss.Color("#FBBF24")).
					Bold(true)
	sessionLoadingDirStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#94A3B8"))
	sessionLoadingTrackStyle = lipgloss.NewStyle().
					Foreground(lipgloss.Color("#334155"))
	sessionLoadingBarStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#5EEAD4")).
				Bold(true)
	sessionLoadingSubtitleStyle = lipgloss.NewStyle().
					Foreground(lipgloss.Color("#64748B"))
)

// renderProgressBar draws a bouncing indeterminate progress bar of trackWidth
// cells.
func (m SessionLoadingModel) renderProgressBar(trackWidth int) string {
	if trackWidth <= 0 {
		return ""
	}
	blockWidth := min(6, max(2, trackWidth/4))
	if blockWidth >= trackWidth {
		return sessionLoadingBarStyle.Render(strings.Repeat("━", trackWidth))
	}
	travel := trackWidth - blockWidth
	period := travel * 2
	pos := m.frame % period
	if pos > travel {
		pos = period - pos
	}
	left := strings.Repeat("─", pos)
	block := strings.Repeat("━", blockWidth)
	right := strings.Repeat("─", trackWidth-pos-blockWidth)
	return sessionLoadingTrackStyle.Render(left) +
		sessionLoadingBarStyle.Render(block) +
		sessionLoadingTrackStyle.Render(right)
}

func sessionLoadingDescription(spec SessionLoadingSpec) string {
	desc := strings.TrimSpace(spec.SessionTitle)
	if desc == "" {
		id := strings.TrimSpace(spec.SessionID)
		if len(id) > 12 {
			id = id[:12]
		}
		desc = id
	}
	desc = strings.ReplaceAll(desc, "\r\n", " ")
	desc = strings.ReplaceAll(desc, "\n", " ")
	desc = strings.ReplaceAll(desc, "\t", " ")
	return strings.TrimSpace(desc)
}

// View renders the loading screen centered inside Width x Height.
func (m SessionLoadingModel) View() string {
	width := m.Width
	if width <= 0 {
		width = 68
	}
	height := m.Height
	if height <= 0 {
		height = 12
	}

	action := strings.TrimSpace(m.Spec.Action)
	if action == "" {
		action = "Loading session"
	}
	if !strings.HasSuffix(action, "…") && !strings.HasSuffix(action, "...") {
		action += "…"
	}

	// Ultra-compact fallback for very small viewports where a bordered card
	// cannot fit cleanly.
	if width < 20 || height < 5 {
		line := sessionLoadingSpinnerStyle.Render(m.spinnerGlyph()) + " " + sessionLoadingActionStyle.Render(action)
		line = ansi.Truncate(line, width, "…")
		return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, line)
	}

	// Card frame takes 2 border cols + 4 padding cols = 6 horizontal cells.
	const cardFrameW = 6
	maxCardW := min(60, max(20, width-4))
	if maxCardW > width {
		maxCardW = width
	}
	innerW := max(1, maxCardW-cardFrameW)

	actionLine := sessionLoadingSpinnerStyle.Render(m.spinnerGlyph()) + " " +
		sessionLoadingActionStyle.Render(ansi.Truncate(action, max(1, innerW-2), "…"))

	lines := []string{actionLine}

	if desc := sessionLoadingDescription(m.Spec); desc != "" {
		badge := ""
		badgeW := 0
		switch {
		case m.Spec.State == "running":
			badge = " " + sessionLoadingRunningBadgeStyle.Render("[running]")
			badgeW = len(" [running]")
		case m.Spec.Unread:
			badge = " " + sessionLoadingUnreadBadgeStyle.Render("[unread]")
			badgeW = len(" [unread]")
		}
		descBudget := max(1, innerW-badgeW)
		descText := ansi.Truncate(desc, descBudget, "…")
		lines = append(lines, sessionLoadingTitleStyle.Render(descText)+badge)
	}

	if dir := strings.TrimSpace(m.Spec.Directory); dir != "" {
		lines = append(lines, sessionLoadingDirStyle.Render(ansi.Truncate(dir, innerW, "…")))
	}

	trackWidth := min(28, max(8, innerW))
	lines = append(lines, m.renderProgressBar(trackWidth))

	subtitle := strings.TrimSpace(m.Spec.Subtitle)
	hint := "Ctrl+C to quit"
	footerText := hint
	if subtitle != "" {
		footerText = fmt.Sprintf("%s · %s", subtitle, hint)
	}
	lines = append(lines, sessionLoadingSubtitleStyle.Render(ansi.Truncate(footerText, innerW, "…")))

	// Trim optional lines if viewport height is tight (border + padding = 4 rows).
	maxContentLines := max(1, height-4)
	if len(lines) > maxContentLines {
		// Always keep action line (first) and progress bar when possible.
		if maxContentLines >= 2 {
			lines = []string{lines[0], m.renderProgressBar(trackWidth)}
		} else {
			lines = lines[:1]
		}
	}

	card := sessionLoadingCardStyle.Width(innerW + 4).Render(strings.Join(lines, "\n"))
	placed := lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, card)
	// Clamp every output row to width and total rows to height.
	rows := strings.Split(placed, "\n")
	if len(rows) > height {
		rows = rows[:height]
	}
	for i := range rows {
		if ansi.StringWidth(rows[i]) > width {
			rows[i] = ansi.Truncate(rows[i], width, "")
		}
	}
	return strings.Join(rows, "\n")
}
