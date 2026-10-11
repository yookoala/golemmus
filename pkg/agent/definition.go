package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

// Construction defaults. They are named so callers, tests, and later extractions
// can state the policy an agent falls back to.
const (
	DefaultSystemPrompt    = "You are a helpful assistant."
	DefaultUnfinishedToken = "[UNFINISHED]"
	DefaultProviderKey     = "default"
)

// ToolPolicy names the tool capabilities an agent may use. It describes
// capabilities only: the executable tools live in the tool.Registry dependency
// and the policy says which default set that registry is built from.
type ToolPolicy struct {
	// SkillTools reports whether the skill tools (list_skills and skill) belong
	// to the capability set because the definition configures skills. WithSkills
	// sets it together with AgentDefinition.Skills in one controlled update.
	SkillTools bool
	// CustomRegistry reports whether the caller supplied an instantiated tool
	// registry instead of letting the agent build the default set from this
	// policy.
	CustomRegistry bool
}

// AgentDefinition is the validated construction-time policy of an agent: the
// values that decide how it behaves, copied so later edits to the caller's own
// skills or configuration cannot change it.
//
// It is a value snapshot and holds no operational resource: no context,
// database, channels, locks, subscriptions, cancellation state, active model,
// provider secrets, or executable tools. Those are dependencies or mutable
// runtime state.
type AgentDefinition struct {
	// SystemPrompt guides the model. It is read when a fresh history is
	// initialized; an initialized or restored history keeps its own system
	// message.
	SystemPrompt string

	// Skills are the configured skill descriptors, defensively copied from the
	// caller's map.
	Skills tool.SkillInfos

	// ActorRole is the agent's role in a conversation. The actor identity stays
	// runtime-generated per agent and is never part of the definition.
	ActorRole ActorType

	// DefaultModel is the model identity configured at construction. Which model
	// is active now is separate mutable runtime state.
	DefaultModel model.Ref

	// UnfinishedToken is appended to text cut short by a canceled generation.
	UnfinishedToken string

	// ToolPolicy states which tool capabilities the agent may use.
	ToolPolicy ToolPolicy

	// Monitor is the turn-activity policy: when an idle turn reports inactivity,
	// how long to wait before probing the provider, and how often a probe is
	// allowed. The ping bookkeeping itself is mutable runtime state.
	Monitor TurnMonitorOptions
}

// clone returns a copy of the definition whose mutable members are independent
// of the receiver's.
func (d AgentDefinition) clone() AgentDefinition {
	d.Skills = copySkills(d.Skills)
	return d
}

// copySkills copies a caller's skill map, keeping an unset map unset so the
// distinction between "no skills configured" and "no skills found" survives.
func copySkills(skills tool.SkillInfos) tool.SkillInfos {
	if skills == nil {
		return nil
	}
	copied := make(tool.SkillInfos, len(skills))
	for name, info := range skills {
		copied[name] = info
	}
	return copied
}

// defaultAgentDefinition is the policy an agent uses when the caller supplies
// no options.
func defaultAgentDefinition() AgentDefinition {
	return AgentDefinition{
		SystemPrompt:    DefaultSystemPrompt,
		ActorRole:       ActorTypeUnknown,
		DefaultModel:    model.Ref{ProviderKey: DefaultProviderKey},
		UnfinishedToken: DefaultUnfinishedToken,
		ToolPolicy:      ToolPolicy{},
		Monitor:         DefaultTurnMonitorOptions(),
	}
}

// validate reports the problems in a composed definition. NewAgent reports them
// through its logger before any goroutine starts and keeps the safe default for
// every reported value.
func (d AgentDefinition) validate() []error {
	var problems []error
	if err := d.Monitor.validate(); err != nil {
		problems = append(problems, err)
	}
	// Invariant, not a reported problem: ToolPolicy.SkillTools and Skills are set
	// together in the single controlled update WithSkills performs, so a skill
	// capability with no descriptors cannot be composed through the public
	// options.
	if d.DefaultModel.ProviderKey == "" {
		problems = append(problems, errors.New("default model has no provider key"))
	}
	return problems
}

// agentDependencies are the operational resources an agent runs with. They are
// injected through options separately from the definition, so a definition stays
// a value that can be copied, compared, and reported.
type agentDependencies struct {
	// Logger is never nil: NewAgent seeds the process default before any option
	// runs, and WithLogger refuses to store nil.
	Logger *slog.Logger

	// Context is the root context every generation derives from.
	Context context.Context

	// AppConfig carries the provider configurations, including their secrets.
	// Secrets stay here and never enter the definition or an event.
	AppConfig *config.Config

	// Sessions persists conversation sessions and their leases.
	Sessions session.Store

	// ModelPreferences persists the user's model selections.
	ModelPreferences model.PreferenceStore

	// ModelDiscovery is the seam the model catalog uses to ask a provider what
	// models it offers. NewAgent defaults it to the existing provider registry,
	// and it may be shared by several agents.
	ModelDiscovery ModelDiscovery

	// ProviderLifecycle is the seam model installation and provider probing use
	// to reach a provider type. NewAgent defaults it to the existing provider
	// registry, and it may be shared by several agents. The model controller is
	// the code that installs models through it; no agent feature looks a provider
	// type up on its own.
	ProviderLifecycle ProviderLifecycle

	// Tools is the instantiated registry the agent may execute.
	Tools *tool.Registry

	// Compactor is the optional conversation compaction strategy.
	Compactor ConversationCompactor

	// SessionDirectory is the canonical directory the agent's sessions belong to.
	SessionDirectory string
}

// validate reports the problems in a composed dependency set that the agent can
// report but not repair: the affected feature stays unavailable, exactly as it
// was before the composition existed.
//
// The composed definition is part of the report so one root cause is diagnosed
// once: when the definition already reported a default model with no provider
// key, the dependency check does not repeat the same missing-provider problem.
func (deps agentDependencies) validate(definition AgentDefinition) []error {
	var problems []error
	if deps.AppConfig != nil && definition.DefaultModel.ProviderKey != "" {
		if _, ok := deps.AppConfig.Providers[deps.AppConfig.DefaultProvider]; !ok {
			problems = append(problems, fmt.Errorf("default provider %q is not configured", deps.AppConfig.DefaultProvider))
		}
	}
	if deps.Sessions != nil && deps.SessionDirectory == "" {
		problems = append(problems, errors.New("session store has no canonical directory"))
	}
	return problems
}
