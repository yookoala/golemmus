package tui

import (
	"os"
	"strings"
	"sync"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

const (
	mascotColumnWidth   = 15
	mascotSideMinWidth  = 28
	welcomeBrandTitle   = "Go Lemmus"
	defaultAppVersion   = "dev"
)

var (
	appVersionMu   sync.RWMutex
	appVersion     = defaultAppVersion
	hubRemoteMu    sync.RWMutex
	hubRemoteHost  string
)

// SetHubRemoteHost sets the remote hub host label displayed in the session
// welcome banner (e.g. "<host>:<remoteDir>"). Empty clears the remote label.
func SetHubRemoteHost(host string) {
	hubRemoteMu.Lock()
	hubRemoteHost = strings.TrimSpace(host)
	hubRemoteMu.Unlock()
}

// HubRemoteHost returns the configured remote hub host label, or empty for
// local hubs.
func HubRemoteHost() string {
	hubRemoteMu.RLock()
	defer hubRemoteMu.RUnlock()
	return hubRemoteHost
}

// SetAppVersion configures the application version string displayed in the
// session welcome banner. Empty values fall back to "dev".
func SetAppVersion(version string) {
	v := strings.TrimSpace(version)
	if v == "" {
		v = defaultAppVersion
	}
	appVersionMu.Lock()
	appVersion = v
	appVersionMu.Unlock()
}

// AppVersion returns the configured application version string.
func AppVersion() string {
	appVersionMu.RLock()
	defer appVersionMu.RUnlock()
	return appVersion
}

var mascotLines = []string{
	"  \x1b[38;5;234m▄\x1b[48;5;220m▀▀\x1b[48;5;228m▀▀\x1b[48;5;220m▀▀\x1b[49m▄\x1b[0m",
	"\x1b[38;5;234m▄\x1b[48;5;220m▀\x1b[38;5;220;49m████\x1b[38;5;228;48;5;220m▀▀\x1b[38;5;220;49m██\x1b[38;5;234;48;5;220m▀\x1b[49m▄\x1b[0m",
	" \x1b[38;5;234m█\x1b[48;5;239m▀\x1b[38;5;172;48;5;137m▀▀\x1b[48;5;239m▀▀▀▀\x1b[38;5;220;48;5;234m▀▀\x1b[38;5;234;48;5;254m▀▀\x1b[49m▄\x1b[0m",
	" \x1b[38;5;234m█\x1b[38;5;137m██\x1b[48;5;187m▀\x1b[38;5;234m▀\x1b[38;5;137m▀▀\x1b[38;5;234m▀\x1b[38;5;187;49m█\x1b[38;5;234;48;5;211m▀\x1b[38;5;103;48;5;234m▀\x1b[38;5;254;48;5;94m▀\x1b[49m█\x1b[38;5;234;48;5;254m▀\x1b[0m",
	" \x1b[38;5;234m█\x1b[38;5;137;48;5;202m▀▀\x1b[38;5;187;49m████\x1b[48;5;202m▀\x1b[38;5;255m▀\x1b[38;5;234;49m█\x1b[48;5;94m▀\x1b[38;5;137;48;5;234m▀\x1b[38;5;234;49m▀\x1b[38;5;103;48;5;234m▀\x1b[0m",
	"\x1b[38;5;234m█\x1b[38;5;137;48;5;211m▀\x1b[38;5;202;49m█\x1b[38;5;255;48;5;202m▀\x1b[38;5;187;49m████\x1b[38;5;255;48;5;202m▀\x1b[38;5;202;49m█\x1b[38;5;211m█\x1b[38;5;137;48;5;234m▀\x1b[38;5;234;49m▀\x1b[0m",
	"\x1b[38;5;234m▀\x1b[38;5;239;48;5;234m▀\x1b[38;5;202m▀\x1b[48;5;239m▀\x1b[38;5;187;48;5;137m▀\x1b[48;5;239m▀▀▀\x1b[38;5;202m▀\x1b[48;5;234m▀\x1b[38;5;234;49m█\x1b[0m",
	"  \x1b[38;5;234m▀\x1b[38;5;211;48;5;234m▀▀\x1b[38;5;234;49m▀ ▀\x1b[38;5;211;48;5;234m▀▀\x1b[38;5;234;49m▀\x1b[0m",
}

var (
	welcomeBrandStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#5EEAD4"))
	welcomeVersionStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8"))
	welcomeDirStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("#64748B"))
)

func formatWelcomeDirectory(dir, remoteHost string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		trimmed = "."
	}
	if host := strings.TrimSpace(remoteHost); host != "" {
		return host + ":" + trimmed
	}
	return shortenWelcomeDirectory(trimmed)
}

func shortenWelcomeDirectory(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "."
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if trimmed == home {
			return "~"
		}
		prefix := home + string(os.PathSeparator)
		if strings.HasPrefix(trimmed, prefix) {
			return "~" + trimmed[len(home):]
		}
	}
	return trimmed
}

func (g GlobalState) welcomeDirectory() string {
	if dir := strings.TrimSpace(g.SessionDirectory); dir != "" {
		return dir
	}
	if cwd, err := os.Getwd(); err == nil && strings.TrimSpace(cwd) != "" {
		return cwd
	}
	return "."
}

func renderWelcomeBanner(version, directory string, width int) string {
	ver := strings.TrimSpace(version)
	if ver == "" {
		ver = defaultAppVersion
	}
	dir := formatWelcomeDirectory(directory, HubRemoteHost())
	if width <= 0 {
		width = 80
	}

	if width < mascotSideMinWidth {
		lines := make([]string, 0, len(mascotLines)+3)
		for _, line := range mascotLines {
			if ansi.StringWidth(line) > width {
				lines = append(lines, ansi.Truncate(line, width, ""))
			} else {
				lines = append(lines, line)
			}
		}
		lines = append(lines,
			welcomeBrandStyle.Render(ansi.Truncate(welcomeBrandTitle, width, "…")),
			welcomeVersionStyle.Render(ansi.Truncate(ver, width, "…")),
			welcomeDirStyle.Render(ansi.Truncate(dir, width, "…")),
		)
		return strings.Join(lines, "\n")
	}

	const gap = "  "
	rightWidth := max(1, width-mascotColumnWidth-len(gap))
	lines := make([]string, len(mascotLines))
	for i, line := range mascotLines {
		var right string
		switch i {
		case 2:
			right = welcomeBrandStyle.Render(ansi.Truncate(welcomeBrandTitle, rightWidth, "…"))
		case 3:
			right = welcomeVersionStyle.Render(ansi.Truncate(ver, rightWidth, "…"))
		case 5:
			right = welcomeDirStyle.Render(ansi.Truncate(dir, rightWidth, "…"))
		}
		if right == "" {
			lines[i] = line
			continue
		}
		pad := strings.Repeat(" ", max(0, mascotColumnWidth-ansi.StringWidth(line)))
		lines[i] = line + pad + gap + right
	}
	return strings.Join(lines, "\n")
}
