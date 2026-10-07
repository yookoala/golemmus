package tui

import (
	"errors"
	"sort"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

type sessionRuntime struct {
	events                   <-chan *agent.Event
	cancelSubscription       func()
	subscriptionStarted      bool
	historyLoadStarted       bool
	initialMessageDispatched bool
	activityTickScheduled    bool
}

type SessionUpdate struct {
	Handled             bool
	Command             tea.Cmd
	RefreshConversation bool
	ActivityTick        bool
	WindowSize          bool
	InitialPrompt       string
	HasInitialPrompt    bool
	Selection           *agent.SelectionRequest
	TokenPeek           string
}

func (g *GlobalState) ensureRuntime() *sessionRuntime {
	if g.runtime == nil {
		g.runtime = &sessionRuntime{}
	}
	return g.runtime
}

func (g *GlobalState) ensureConversation() {
	if g.Conversation == nil {
		g.Conversation = component.NewConversationModel()
	}
}

func (g *GlobalState) InitCommands() []tea.Cmd {
	runtime := g.ensureRuntime()
	var commands []tea.Cmd
	if g.Database != nil && !runtime.historyLoadStarted {
		runtime.historyLoadStarted = true
		commands = append(commands, loadPromptHistory(g.Database, g.PromptHistoryVersion))
	}
	if g.Agent != nil && !runtime.subscriptionStarted {
		runtime.events, runtime.cancelSubscription = g.Agent.Subscribe()
		runtime.subscriptionStarted = true
		commands = append(commands, waitForAgentEventStream(runtime.events))
	}
	if !runtime.initialMessageDispatched {
		runtime.initialMessageDispatched = true
		if g.InitialMessage != "" {
			content := g.InitialMessage
			commands = append(commands, func() tea.Msg { return initialPromptMsg{content: content} })
		}
	}
	return commands
}

func (g *GlobalState) Close() {
	if g.runtime != nil && g.runtime.cancelSubscription != nil {
		g.runtime.cancelSubscription()
		g.runtime.cancelSubscription = nil
	}
}

func (g *GlobalState) Update(msg tea.Msg) SessionUpdate {
	effect := SessionUpdate{}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		g.ViewWidth, g.ViewHeight = msg.Width, msg.Height
		g.Initialized = true
		effect.Handled = true
		effect.WindowSize = true
	case activityTickMsg:
		runtime := g.ensureRuntime()
		runtime.activityTickScheduled = false
		effect.Handled = true
		if g.Receiving {
			effect.ActivityTick = true
			effect.Command = g.ensureActivityTick()
		}
	case initialPromptMsg:
		effect.Handled = true
		effect.InitialPrompt = msg.content
		effect.HasInitialPrompt = true
	case promptHistoryLoadMsg:
		effect.Handled = true
		if msg.err != nil {
			if msg.version == g.PromptHistoryVersion {
				g.PromptHistory = nil
			}
			g.ensureConversation()
			g.Conversation.AppendError(msg.err)
			effect.RefreshConversation = true
			return effect
		}
		if msg.version == g.PromptHistoryVersion {
			g.PromptHistory = msg.prompts
		} else {
			g.mergePromptHistory(msg.prompts)
		}
	case promptHistoryRecordMsg:
		effect.Handled = true
		if msg.err != nil {
			g.ensureConversation()
			g.Conversation.AppendError(msg.err)
			effect.RefreshConversation = true
			return effect
		}
		g.PromptHistoryVersion++
		g.mergePromptHistory([]db.PromptHistory{msg.prompt})
	case agentSendResultMsg:
		effect.Handled = true
		if msg.err != nil {
			g.ensureConversation()
			if msg.command {
				g.Conversation.AppendError(msg.err)
			} else {
				g.Receiving = false
				g.TurnPhase = agent.TurnPhaseFailed
				g.SessionError = "Request could not be sent"
				g.Conversation.AppendErrorForTurn(msg.turnID, msg.err)
			}
			effect.RefreshConversation = true
			return effect
		}
		effect.Command = g.ensureActivityTick()
	case agentEventMsg:
		effect.Handled = true
		if msg.err != nil {
			g.Receiving = false
			g.TurnPhase = agent.TurnPhaseFailed
			g.SessionError = "Agent event channel failed"
			g.ensureConversation()
			g.Conversation.AppendErrorForTurn(g.ActiveTurnID, msg.err)
			effect.RefreshConversation = true
			return effect
		}
		if msg.event == nil {
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind == agent.EventKindCommand {
			g.handleCommandEvent(msg.event.Command)
			effect.RefreshConversation = true
			effect.Command = tea.Batch(g.waitForNextEvent(msg.events), g.ensureActivityTick())
			return effect
		}
		if msg.event.Kind == agent.EventKindSelection && msg.event.Selection != nil {
			selection := *msg.event.Selection
			effect.Selection = &selection
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind == agent.EventKindModelState && msg.event.ModelState != nil {
			g.ProviderName = msg.event.ModelState.ProviderName
			g.ModelID = msg.event.ModelState.ModelID
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		if msg.event.Kind != "" && msg.event.Kind != agent.EventKindTurn {
			effect.Command = g.waitForNextEvent(msg.events)
			return effect
		}
		g.ensureConversation()
		g.TurnPhase = msg.event.Phase
		g.TurnDetail = msg.event.Detail
		if (msg.event.Phase == agent.TurnPhaseStreamingText || msg.event.Phase == agent.TurnPhaseStreamingReasoning || msg.event.Phase == agent.TurnPhaseStreamingToolCall) && msg.event.Content != "" {
			effect.TokenPeek = msg.event.Content
		}
		if !msg.event.OccurredAt.IsZero() && msg.event.Phase != agent.TurnPhaseNoRecentActivity && msg.event.Phase != agent.TurnPhaseCheckingProvider && msg.event.Phase != agent.TurnPhaseProviderReachable && msg.event.Phase != agent.TurnPhaseProviderUnavailable {
			g.LastActivity = msg.event.OccurredAt
		}
		if msg.event.End {
			g.Receiving = false
			g.SessionError = ""
		}
		if err := g.Conversation.AppendEvent(msg.event); err != nil {
			g.Conversation.AppendErrorForTurn(msg.event.TurnID, err)
		}
		if msg.event.End && g.ActiveTurnID == msg.event.TurnID {
			g.ActiveTurnID = ""
		}
		effect.RefreshConversation = true
		effect.Command = tea.Batch(g.waitForNextEvent(msg.events), g.ensureActivityTick())
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlP {
			g.MouseMode = !g.MouseMode
			effect.Handled = true
			if g.MouseMode {
				effect.Command = tea.EnableMouseCellMotion
			} else {
				effect.Command = tea.DisableMouse
			}
		}
	}
	return effect
}

func (g *GlobalState) waitForNextEvent(events <-chan *agent.Event) tea.Cmd {
	if events == nil && g.runtime != nil {
		events = g.runtime.events
	}
	return waitForAgentEventStream(events)
}

func (g *GlobalState) ensureActivityTick() tea.Cmd {
	if !g.Receiving {
		return nil
	}
	runtime := g.ensureRuntime()
	if runtime.activityTickScheduled {
		return nil
	}
	runtime.activityTickScheduled = true
	return activityTick()
}

func (g *GlobalState) handleCommandEvent(command *agent.CommandEvent) {
	if command == nil {
		return
	}
	if command.Name == agent.CommandModel && command.Status == agent.CommandStatusAccepted && command.Code == "selection_required" {
		return
	}
	if command.Name == agent.CommandCompact && command.Status == agent.CommandStatusAccepted {
		g.ensureConversation()
		if err := g.Conversation.BeginTurn(command.RequestID); err != nil {
			g.Conversation.AppendError(err)
			return
		}
		g.ActiveTurnID = command.RequestID
		g.Receiving = true
		g.TurnPhase = agent.TurnPhaseCompacting
		g.TurnDetail = string(agent.CompactionStagePriorContext)
	}
	switch command.Status {
	case agent.CommandStatusRejected, agent.CommandStatusFailed:
		g.ensureConversation()
		g.Conversation.AppendError(errors.New(command.Message))
	case agent.CommandStatusAccepted, agent.CommandStatusPending, agent.CommandStatusSucceeded, agent.CommandStatusCanceled, agent.CommandStatusSuperseded:
		if command.Message != "" {
			g.ensureConversation()
			if err := g.Conversation.AppendEvent(&agent.Event{Type: agent.EventTypeOperation, Content: command.Message}); err != nil {
				g.Conversation.AppendError(err)
			}
		}
	}
}

func (g *GlobalState) mergePromptHistory(prompts []db.PromptHistory) {
	byID := make(map[uint]db.PromptHistory, len(prompts)+len(g.PromptHistory))
	for _, prompt := range prompts {
		byID[prompt.ID] = prompt
	}
	for _, prompt := range g.PromptHistory {
		byID[prompt.ID] = prompt
	}
	g.PromptHistory = make([]db.PromptHistory, 0, len(byID))
	for _, prompt := range byID {
		g.PromptHistory = append(g.PromptHistory, prompt)
	}
	sort.Slice(g.PromptHistory, func(i, j int) bool {
		if g.PromptHistory[i].CreatedAt.Equal(g.PromptHistory[j].CreatedAt) {
			return g.PromptHistory[i].ID > g.PromptHistory[j].ID
		}
		return g.PromptHistory[i].CreatedAt.After(g.PromptHistory[j].CreatedAt)
	})
}
