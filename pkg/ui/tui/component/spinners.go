package component

import "github.com/charmbracelet/bubbles/spinner"

// ClockwiseDot is bubbles' spinner.Dot with its frames reversed so the empty
// cell travels clockwise instead of anti-clockwise.
//
// Note: the identifier is exported (ClockwiseDot) rather than lowercase because
// pkg/ui/tui (a different package) also references this shared spinner.
var ClockwiseDot = spinner.Spinner{
	Frames: []string{"⣷ ", "⣯ ", "⣟ ", "⡿ ", "⢿ ", "⣻ ", "⣽ ", "⣾ "},
	FPS:    spinner.Dot.FPS,
}

// StatusPulseBar is a horizontal 3-cell unidirectional pulse bar used on the
// session status bar above InputBox so it is visually distinct from per-widget
// ClockwiseDot spinners.
var StatusPulseBar = spinner.Spinner{
	Frames: []string{"▰▱▱", "▱▰▱", "▱▱▰"},
	FPS:    spinner.Dot.FPS,
}
