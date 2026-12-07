package tui

import (
	"fmt"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type bashTerminateResultMsg struct {
	jobID string
	err   error
}

func (g *GlobalState) canTerminateBash() bool {
	return g.SessionRole != "viewer"
}

func (g *GlobalState) terminateBashCmd(msg component.BashModalTerminateMsg) tea.Cmd {
	if !g.canTerminateBash() {
		return nil
	}
	client, ok := g.hubClient()
	if !ok {
		return func() tea.Msg {
			return bashTerminateResultMsg{jobID: msg.JobID, err: fmt.Errorf("hub client unavailable")}
		}
	}
	return func() tea.Msg {
		err := client.BashJobTerminate(msg.JobID, msg.CallID)
		return bashTerminateResultMsg{jobID: msg.JobID, err: err}
	}
}
