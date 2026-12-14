package agent

import "time"

// StallClass groups TurnPhase values by how inactivity should be handled.
type StallClass string

const (
	StallClassPrefill      StallClass = "prefill"
	StallClassStreaming    StallClass = "streaming"
	StallClassTool         StallClass = "tool"
	StallClassWaitingChild StallClass = "waiting_child"
	StallClassTerminal     StallClass = "terminal"
)

// StallAction specifies what the runtime should do when a StallClass is idle.
type StallAction string

const (
	StallActionNone          StallAction = "none"
	StallActionWarnOnly      StallAction = "warn_only"
	StallActionCancelRequest StallAction = "cancel_request"
	StallActionCheckTool     StallAction = "check_tool"
	StallActionDelegateChild StallAction = "delegate_child"
)

// StallPolicy defines thresholds and action for one StallClass.
type StallPolicy struct {
	WarnAfter        time.Duration
	CheckAfter       time.Duration
	MaxCheckInterval time.Duration
	Action           StallAction
	NotifyParent     bool
}

// AllTurnPhases returns every defined TurnPhase constant for exhaustiveness testing.
func AllTurnPhases() []TurnPhase {
	return []TurnPhase{
		TurnPhaseConnecting,
		TurnPhaseSendingRequest,
		TurnPhaseEvaluatingContext,
		TurnPhaseStreamingText,
		TurnPhaseStreamingReasoning,
		TurnPhaseStreamingToolCall,
		TurnPhaseExecutingTool,
		TurnPhaseWaitingForModel,
		TurnPhaseWaitingForSubagent,
		TurnPhaseNoRecentActivity,
		TurnPhaseCheckingProvider,
		TurnPhaseProviderReachable,
		TurnPhaseProviderUnavailable,
		TurnPhaseCompacting,
		TurnPhaseCompacted,
		TurnPhaseCompleted,
		TurnPhaseCanceled,
		TurnPhaseFailed,
	}
}

// ClassifyTurnPhase maps every TurnPhase to its StallClass.
func ClassifyTurnPhase(phase TurnPhase) StallClass {
	switch phase {
	case "",
		TurnPhaseConnecting,
		TurnPhaseSendingRequest,
		TurnPhaseEvaluatingContext,
		TurnPhaseWaitingForModel,
		TurnPhaseCompacting,
		TurnPhaseNoRecentActivity,
		TurnPhaseCheckingProvider,
		TurnPhaseProviderReachable,
		TurnPhaseProviderUnavailable:
		return StallClassPrefill
	case TurnPhaseStreamingText,
		TurnPhaseStreamingReasoning,
		TurnPhaseStreamingToolCall:
		return StallClassStreaming
	case TurnPhaseExecutingTool:
		return StallClassTool
	case TurnPhaseWaitingForSubagent:
		return StallClassWaitingChild
	case TurnPhaseCompacted,
		TurnPhaseCompleted,
		TurnPhaseCanceled,
		TurnPhaseFailed:
		return StallClassTerminal
	default:
		return StallClassPrefill
	}
}

// DefaultStallPolicies returns the canonical phase-aware stall policy table.
func DefaultStallPolicies() map[StallClass]StallPolicy {
	return map[StallClass]StallPolicy{
		StallClassPrefill: {
			WarnAfter:    30 * time.Second,
			Action:       StallActionWarnOnly,
			NotifyParent: true,
		},
		StallClassStreaming: {
			WarnAfter:  30 * time.Second,
			CheckAfter: 120 * time.Second,
			Action:     StallActionCancelRequest,
		},
		StallClassTool: {
			WarnAfter:        30 * time.Second,
			CheckAfter:       90 * time.Second,
			MaxCheckInterval: 6 * time.Minute,
			Action:           StallActionCheckTool,
		},
		StallClassWaitingChild: {
			Action: StallActionDelegateChild,
		},
		StallClassTerminal: {
			Action: StallActionNone,
		},
	}
}

func mergeStallPolicies(overrides map[StallClass]StallPolicy) map[StallClass]StallPolicy {
	policies := DefaultStallPolicies()
	for class, policy := range overrides {
		policies[class] = policy
	}
	return policies
}

func stallPolicyFor(policies map[StallClass]StallPolicy, class StallClass) StallPolicy {
	if policies != nil {
		if p, ok := policies[class]; ok {
			return p
		}
	}
	return DefaultStallPolicies()[class]
}
