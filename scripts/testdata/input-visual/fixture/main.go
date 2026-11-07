// Command fixture runs the production BasicStateModel in a real Bubble Tea PTY
// for deterministic input-surface capture. It is test-only and has no provider
// credentials or application test flags.
package main

import (
	"log"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/ui/tui"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

func main() {
	mode := "ordinary"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	model := tui.NewBasicStateModel("Visual input fixture")
	model.Agent = tui.NewSimAgentClient(tui.SimAgentConfig{
		Seed: 42, Interval: 12 * time.Millisecond, MinParagraphs: 1, MaxParagraphs: 1,
	})
	model.InitialMessage = "fixture rendering stream"
	model.OutputBox.AppendUserMessage("The production output panel remains unchanged beside the input and gutter.", "", "")
	model.InputBox.TextArea.Cursor.SetMode(cursor.CursorStatic)

	switch mode {
	case "ordinary":
		model.ModelID = "fixture-model"
		model.ProviderName = "fixture-provider"
		model.SetInput("ordinary prompt with deterministic caret")
	case "unicode":
		model.ModelID = "模型🌱-e\u0301-model-long-name-identity"
		model.ProviderName = "提供方🔬-provider-long-name-identity"
		model.SetInput("Unicode footer: 模型🌱 and e\u0301; wide glyphs stay within cells")
	case "multiline":
		model.ModelID = "scroll-model"
		model.ProviderName = "fixture-provider"
		model.SetInput(strings.Join([]string{
			"first row of a deterministic multiline draft",
			"second row makes the input viewport scroll",
			"third row preserves cursor and display width",
			"fourth row remains part of the same draft",
			"fifth row puts the cursor below the viewport",
			"sixth row confirms multiline scroll behavior",
			"seventh row is visible after cursor following",
		}, "\n"))
	case "model-overlay":
		model.ModelID = "overlay-model"
		model.ProviderName = "fixture-provider"
		model.ModelSelector = component.NewModelSelectorModel([]agent.SelectionOption{
			{ID: "fixture-one", Label: "Fixture model one", Description: "Deterministic test option", Selected: true},
			{ID: "fixture-two", Label: "Fixture model two", Description: "Second option"},
		})
		model.ModelSelector.Title = "Choose a fixture model"
		model.ModelSelector.Description = "Production model selector overlay"
		model.ModelSelectorVisible = true
		model.Focus = tui.FocusModelSelector
	default:
		log.Fatalf("unknown visual fixture mode %q", mode)
	}

	program := tea.NewProgram(model, tea.WithAltScreen())
	if _, err := program.Run(); err != nil {
		log.Fatal(err)
	}
}
