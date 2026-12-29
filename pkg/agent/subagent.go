package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

const defaultSubagentMaxDepth = 3

// SubagentStatus identifies the current lifecycle state of a child agent.
type SubagentStatus string

const (
	SubagentStatusRunning            SubagentStatus = "running"
	SubagentStatusWaitingForSubagent SubagentStatus = "waiting_for_subagent"
	// SubagentStatusWaiting is kept as a concise alias for hierarchical status checks.
	SubagentStatusWaiting   SubagentStatus = SubagentStatusWaitingForSubagent
	SubagentStatusSucceeded SubagentStatus = "succeeded"
	SubagentStatusFailed    SubagentStatus = "failed"
	SubagentStatusCanceled  SubagentStatus = "canceled"
)

// SubagentResult is the final, user-facing outcome returned to a parent agent.
type SubagentResult struct {
	SubagentID  string `json:"subagent_id"`
	Status      string `json:"status"`
	Output      string `json:"output,omitempty"`
	Error       string `json:"error,omitempty"`
	FailureCode string `json:"failure_code,omitempty"`
}

// SubagentHealth is a point-in-time view of a subagent and its active subtree.
type SubagentHealth struct {
	SubagentID              string          `json:"subagent_id"`
	ParentID                string          `json:"parent_id,omitempty"`
	ExecutorID              string          `json:"executor_id,omitempty"`
	Name                    string          `json:"name"`
	Model                   string          `json:"model"`
	Status                  SubagentStatus  `json:"status"`
	Phase                   TurnPhase       `json:"phase"`
	LastTokenAt             *time.Time      `json:"last_token_at,omitempty"`
	EffectiveLastActivityAt time.Time       `json:"effective_last_activity_at"`
	IdleDuration            string          `json:"idle_duration"`
	RecentMessages          []string        `json:"recent_messages,omitempty"`
	RecentThinking          string          `json:"recent_thinking,omitempty"`
	ActiveChildren          []string        `json:"active_children,omitempty"`
	HealthWarnings          []string        `json:"health_warnings,omitempty"`
	Result                  *SubagentResult `json:"result,omitempty"`
}

// SubagentSetup captures the initial configuration and prompt used to spawn a
// child agent.
type SubagentSetup struct {
	SessionID          string   `json:"session_id,omitempty"`
	ProfileName        string   `json:"profile_name,omitempty"`
	ProfileDescription string   `json:"profile_description,omitempty"`
	TaskDescription    string   `json:"task_description,omitempty"`
	Prompt             string   `json:"prompt,omitempty"`
	ProviderKey        string   `json:"provider_key,omitempty"`
	ProviderName       string   `json:"provider_name,omitempty"`
	ModelID            string   `json:"model_id,omitempty"`
	ContextSize        int      `json:"context_size,omitempty"`
	AllowedTools       []string `json:"allowed_tools,omitempty"`
	Permissions        []string `json:"permissions,omitempty"`
	Background         bool     `json:"background,omitempty"`
	ExecutorID         string   `json:"executor_id,omitempty"`
}

func cloneSubagentSetup(setup *SubagentSetup) *SubagentSetup {
	if setup == nil {
		return nil
	}
	copied := *setup
	if len(setup.AllowedTools) > 0 {
		copied.AllowedTools = append([]string(nil), setup.AllowedTools...)
	}
	if len(setup.Permissions) > 0 {
		copied.Permissions = append([]string(nil), setup.Permissions...)
	}
	return &copied
}

// SubagentEvent reports a child agent's lifecycle to its parent event stream.
type SubagentEvent struct {
	SubagentID   string          `json:"subagent_id"`
	ParentID     string          `json:"parent_id,omitempty"`
	ExecutorID   string          `json:"executor_id,omitempty"`
	Name         string          `json:"name"`
	ProviderName string          `json:"provider_name,omitempty"`
	ModelID      string          `json:"model_id,omitempty"`
	Status       SubagentStatus  `json:"status"`
	Background   bool            `json:"background,omitempty"`
	Setup        *SubagentSetup  `json:"setup,omitempty"`
	Result       *SubagentResult `json:"result,omitempty"`
}

// SpawnSubagentParams configures a child agent's task and inherited policy.
type SpawnSubagentParams struct {
	Prompt       string                `json:"prompt"`
	Description  string                `json:"description,omitempty"`
	Agent        string                `json:"agent,omitempty"`
	SystemPrompt string                `json:"system_prompt,omitempty"`
	Model        string                `json:"model,omitempty"`
	Permissions  []tool.PermissionRule `json:"permissions,omitempty"`
	Background   bool                  `json:"background,omitempty"`
}

// SpawnSubagentResponse confirms that a subagent was admitted for execution.
type SpawnSubagentResponse struct {
	SubagentID string `json:"subagent_id"`
	Status     string `json:"status"`
	Message    string `json:"message"`
	Background bool   `json:"background,omitempty"`
}

// SendSubagentParams configures a follow-up prompt sent to an existing idle subagent.
type SendSubagentParams struct {
	SubagentID  string `json:"subagent_id"`
	Prompt      string `json:"prompt"`
	Description string `json:"description,omitempty"`
	Background  bool   `json:"background,omitempty"`
}

// SendSubagentResponse confirms that a follow-up prompt was sent to a subagent
// in background mode.
type SendSubagentResponse struct {
	SubagentID string `json:"subagent_id"`
	Status     string `json:"status"`
	Message    string `json:"message"`
	Background bool   `json:"background,omitempty"`
}

type subagentRecord struct {
	id           string
	executorID   string
	name         string
	model        ModelState
	setup        *SubagentSetup
	status       SubagentStatus
	result       *SubagentResult
	agent        *Agent
	cancel       context.CancelFunc
	done         chan struct{}
	backgrounded chan struct{}
	background   bool // protected by SubagentManager.mu
	terminated   bool // protected by SubagentManager.mu
	manager      *SubagentManager

	spawnedAt time.Time

	activityMu     sync.RWMutex
	phase          TurnPhase
	lastActivityAt time.Time
	lastTokenAt    *time.Time
	recentThinking string
	thinkingTurnID string
	healthWarnings []string
	warningSent    bool
}

// SubagentManager owns a parent's child agents and their lifecycle.
type SubagentManager struct {
	parent   *Agent
	depth    int
	maxDepth int
	watchdog SubagentWatchdogOptions

	mu          sync.RWMutex
	records     map[string]*subagentRecord
	changed     chan struct{}
	cancelEpoch uint64
}

func newSubagentManager(parent *Agent, depth, maxDepth int, watchdog *SubagentWatchdogOptions) *SubagentManager {
	if maxDepth <= 0 {
		maxDepth = defaultSubagentMaxDepth
	}
	watchdogOptions := DefaultSubagentWatchdogOptions()
	if watchdog != nil {
		watchdogOptions = *watchdog
		if watchdogOptions.MaxDepth <= 0 {
			watchdogOptions.MaxDepth = defaultSubagentMaxDepth
		}
	}
	if watchdogOptions.MaxDepth != maxDepth {
		maxDepth = watchdogOptions.MaxDepth
	}
	return &SubagentManager{
		parent: parent, depth: depth, maxDepth: maxDepth, watchdog: watchdogOptions,
		records: make(map[string]*subagentRecord), changed: make(chan struct{}),
	}
}

// SubagentSnapshotLimit bounds one SubagentSnapshot read. A deeper tree
// reports its newest SubagentSnapshotLimit entries (truncation drops the
// oldest subtrees first).
const SubagentSnapshotLimit = 64

// SubagentSnapshotEntry is one observable child agent, flattened out of the
// manager tree. It mirrors the fields SubagentEvent reports on the parent bus
// so a hub viewer seeds the same view a live subscriber saw.
type SubagentSnapshotEntry struct {
	ID             string         `json:"subagent_id"`
	ParentID       string         `json:"parent_id,omitempty"`
	Name           string         `json:"name"`
	ProviderName   string         `json:"provider_name,omitempty"`
	ModelID        string         `json:"model_id,omitempty"`
	ExecutorID     string         `json:"executor_id,omitempty"`
	Status         SubagentStatus `json:"status"`
	Background     bool           `json:"background,omitempty"`
	Setup          *SubagentSetup `json:"setup,omitempty"`
	ElapsedSeconds float64        `json:"elapsed_seconds"`
}

// SubagentSnapshot reports the agent's subagent tree, including nested
// descendants, in depth-first order: each entry is immediately followed by its
// own children. The hub serves it to viewers that attach after the children
// started, and bounds it at SubagentSnapshotLimit entries.
func (a *Agent) SubagentSnapshot() []SubagentSnapshotEntry {
	if a == nil || a.subagents == nil {
		return nil
	}
	entries := make([]SubagentSnapshotEntry, 0, SubagentSnapshotLimit)
	a.subagents.collectSnapshot(&entries)
	if len(entries) > SubagentSnapshotLimit {
		entries = entries[len(entries)-SubagentSnapshotLimit:]
	}
	return entries
}

// collectSnapshot appends one manager level (each record followed by that
// child's own subtree) to entries. Sibling order is spawn order, so repeated
// snapshots report the same sequence.
func (m *SubagentManager) collectSnapshot(entries *[]SubagentSnapshotEntry) {
	if m == nil {
		return
	}
	m.mu.RLock()
	parentID := ""
	if m.parent != nil {
		parentID = m.parent.spec.ID().String()
	}
	records := make([]*subagentRecord, 0, len(m.records))
	for _, record := range m.records {
		records = append(records, record)
	}
	m.mu.RUnlock()
	sort.Slice(records, func(i, j int) bool {
		if !records[i].spawnedAt.Equal(records[j].spawnedAt) {
			return records[i].spawnedAt.Before(records[j].spawnedAt)
		}
		return records[i].id < records[j].id
	})
	for _, record := range records {
		owner := record.manager
		if owner == nil {
			owner = m
		}
		owner.mu.RLock()
		status, background, spawnedAt := record.status, record.background, record.spawnedAt
		name, model := record.name, record.model
		setup := cloneSubagentSetup(record.setup)
		owner.mu.RUnlock()
		*entries = append(*entries, SubagentSnapshotEntry{
			ID:             record.id,
			ParentID:       parentID,
			Name:           name,
			ProviderName:   model.ProviderName,
			ModelID:        model.ModelID,
			ExecutorID:     record.executorID,
			Status:         status,
			Background:     background,
			Setup:          setup,
			ElapsedSeconds: time.Since(spawnedAt).Seconds(),
		})
		if record.agent != nil {
			record.agent.subagents.collectSnapshot(entries)
		}
	}
}

// Spawn validates the requested child configuration and starts its execution.
// Foreground calls wait for and return the final result; background calls
// return as soon as the child has been admitted.
func (m *SubagentManager) Spawn(ctx context.Context, params SpawnSubagentParams) (any, error) {
	if m == nil || m.parent == nil {
		return SpawnSubagentResponse{}, fmt.Errorf("subagent manager is not configured")
	}
	if m.depth >= m.maxDepth {
		return SpawnSubagentResponse{}, fmt.Errorf("maximum subagent depth %d reached", m.maxDepth)
	}
	if strings.TrimSpace(params.Prompt) == "" {
		return SpawnSubagentResponse{}, fmt.Errorf("subagent prompt is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SpawnSubagentResponse{}, fmt.Errorf("spawn subagent: %w", err)
	}
	m.mu.RLock()
	spawnEpoch := m.cancelEpoch
	m.mu.RUnlock()

	var profile *AgentProfile
	if params.Agent != "" {
		var found bool
		for _, entry := range DiscoverAgentProfiles(m.parent.spec.AgentDirs()...) {
			if entry.Name != params.Agent {
				continue
			}
			found = true
			if entry.Err != nil {
				return SpawnSubagentResponse{}, fmt.Errorf("load agent profile %q: %w", params.Agent, entry.Err)
			}
			profile = entry.Profile
			break
		}
		if !found || profile == nil {
			return SpawnSubagentResponse{}, fmt.Errorf("agent profile %q not found", params.Agent)
		}
		if profile.Model != "" {
			profileProvider, profileModel, hasProvider := strings.Cut(profile.Model, "/")
			if !hasProvider || strings.TrimSpace(profileProvider) == "" || strings.TrimSpace(profileModel) == "" {
				return SpawnSubagentResponse{}, fmt.Errorf("agent profile %q model must be provider/model", params.Agent)
			}
		}
	}

	systemPrompt := m.parent.spec.SystemPrompt()
	if profile != nil {
		systemPrompt = profile.Prompt
		if params.SystemPrompt != "" {
			systemPrompt += "\n\n" + params.SystemPrompt
		}
	} else if params.SystemPrompt != "" {
		systemPrompt = params.SystemPrompt
	}

	model := params.Model
	if model == "" && profile != nil {
		model = profile.Model
	}
	if model == "" {
		active := m.parent.ActiveModelState()
		model = active.ProviderKey + "/" + active.ModelID
	}
	providerKey, modelID, ok := strings.Cut(model, "/")
	if !ok || strings.TrimSpace(providerKey) == "" || strings.TrimSpace(modelID) == "" {
		return SpawnSubagentResponse{}, fmt.Errorf("subagent model must be provider/model")
	}
	if err := m.parent.modelRegistry.validateModel(providerKey, modelID); err != nil {
		return SpawnSubagentResponse{}, fmt.Errorf("validate subagent model %q: %w", model, err)
	}

	security := tool.SecurityContextFrom(ctx)
	if security == nil {
		security = m.parent.spec.SecurityContext()
	} else if parentSC := m.parent.spec.SecurityContext(); parentSC != nil && len(parentSC.AllowedPaths) > 0 {
		security = tool.CloneSecurityContext(security)
		attachAllowedPaths(security, parentSC.AllowedPaths)
	}
	profileName, profileDescription := "default", ""
	if profile != nil {
		profileName, profileDescription = profile.Name, profile.Description
		security = tool.NarrowSecurityContext(security, profile.Name, m.parent.spec.WorkDir(), profile.Permissions)
	}
	if len(params.Permissions) > 0 {
		security = tool.NarrowSecurityContext(security, profileName, m.parent.spec.WorkDir(), params.Permissions)
	}

	parentContext := m.parent.spec.Context()
	if parentContext == nil {
		parentContext = context.Background()
	}
	childContext, cancel := context.WithCancel(parentContext)
	childContext = tool.WithSecurityContext(childContext, security)
	id := uuid.NewString()
	name := profileName
	if profile == nil {
		name = "subagent"
	}
	parentExec := m.parent.ActiveExecutor()
	parentExecState := m.parent.ActiveExecutorState()
	forwarder := &subagentEventPublisher{parent: m.parent.events, subagentID: id, parentActorID: m.parent.spec.ID()}
	childTools := cloneSubagentTools(m.parent.tools)
	childTools.SetExecutor(m.parent.tools.Executor())
	options := []AgentOption{
		WithContext(childContext),
		WithActorType(ActorTypeSubAgent),
		WithSystemPrompt(systemPrompt),
		WithTools(childTools),
		WithEventPublisher(forwarder),
		WithLogger(m.parent.spec.Logger()),
		withSubagentDepth(m.depth+1, m.maxDepth),
	}
	watchdogOptions := m.watchdog
	options = append(options, WithSubagentWatchdogOptions(watchdogOptions))
	if m.parent != nil && m.parent.stallPolicies != nil {
		options = append(options, WithStallPolicies(m.parent.stallPolicies))
	}
	if m.parent != nil && m.parent.toolStallChecker != nil {
		options = append(options, WithToolStallChecker(m.parent.toolStallChecker))
	}
	if appConfig := m.parent.modelRegistry.AppConfig(); appConfig != nil {
		options = append(options, WithAppConfig(appConfig))
	}
	child := NewAgent(options...)
	child.spec.profile.mu.Lock()
	child.spec.profile.localWorkDir = m.parent.spec.LocalWorkDir()
	child.spec.profile.mu.Unlock()
	child.spec.SetAgentDirs(m.parent.spec.AgentDirs())
	child.spec.setExecutor(parentExec)
	child.spec.SetAgentProfile(profileName, profileDescription, security)
	child.subagentParent = m
	if err := child.modelRegistry.switchActiveModelWithoutRecording(providerKey, modelID); err != nil {
		child.leavePauseScope()
		cancel()
		return SpawnSubagentResponse{}, fmt.Errorf("configure subagent model %q: %w", model, err)
	}
	state := child.ActiveModelState()
	registerGolemmusTools(child.tools, child)
	registerSubagentTool(child.tools, child.subagents)
	child.runner.SetTools(child.tools)

	contextSize := 0
	if child.modelRegistry != nil {
		contextSize = child.modelRegistry.ResolveContextSize(1)
	}
	var allowedTools []string
	if child.tools != nil {
		for _, registered := range child.tools.Tools() {
			if registered == nil {
				continue
			}
			info := registered.Info()
			if info.Function == nil {
				continue
			}
			if toolName := strings.TrimSpace(info.Function.Name); toolName != "" {
				allowedTools = append(allowedTools, toolName)
			}
		}
		sort.Strings(allowedTools)
	}
	var profilePermissions []tool.PermissionRule
	if profile != nil {
		profilePermissions = profile.Permissions
	}
	permissions := formatSubagentPermissions(profilePermissions, params.Permissions)
	setup := &SubagentSetup{
		SessionID:          id,
		ProfileName:        profileName,
		ProfileDescription: profileDescription,
		TaskDescription:    strings.TrimSpace(params.Description),
		Prompt:             params.Prompt,
		ProviderKey:        state.ProviderKey,
		ProviderName:       state.ProviderName,
		ModelID:            state.ModelID,
		ContextSize:        contextSize,
		AllowedTools:       allowedTools,
		Permissions:        permissions,
		Background:         params.Background,
		ExecutorID:         parentExecState.ID,
	}

	turnDone := make(chan struct{})
	var turnBG chan struct{}
	if !params.Background {
		turnBG = make(chan struct{})
	}
	record := &subagentRecord{
		id: id, name: name, model: state, setup: setup, status: SubagentStatusRunning,
		executorID: parentExecState.ID,
		agent:      child, cancel: cancel, done: turnDone,
		backgrounded: turnBG, background: params.Background,
		manager: m, spawnedAt: time.Now(), lastActivityAt: time.Now(),
	}
	child.subagentRecord = record
	forwarder.record = record
	m.mu.Lock()
	if spawnEpoch != m.cancelEpoch || ctx.Err() != nil || m.parent.gate.IsShuttingDown() {
		m.mu.Unlock()
		child.leavePauseScope()
		cancel()
		return SpawnSubagentResponse{}, fmt.Errorf("parent agent is terminating")
	}
	m.records[id] = record
	m.notifyChangedLocked()
	m.mu.Unlock()
	m.emitWithSetup(record, SubagentStatusRunning, nil, true)

	go child.Run()
	go m.watchSubagent(record, turnDone)
	if err := child.Send(&Request{Kind: RequestKindUser, Content: params.Prompt}); err != nil {
		m.terminateRecord(record, failedTurn(err.Error(), "generation_failed", TurnPhaseFailed))
		return SpawnSubagentResponse{}, fmt.Errorf("start subagent: %w", err)
	}
	if params.Background {
		return spawnedSubagentResponse(id), nil
	}
	if scope := tool.PauseScopeFrom(ctx); scope != nil {
		leaveWait := scope.EnterWait()
		defer leaveWait()
	}
	select {
	case <-turnDone:
		m.mu.RLock()
		background := record.background
		result := record.result
		m.mu.RUnlock()
		if err := ctx.Err(); err != nil {
			m.terminateRecord(record, failedTurn("context canceled", "canceled", TurnPhaseCanceled))
			return nil, err
		}
		if background {
			return spawnedSubagentResponse(id), nil
		}
		if result == nil {
			return nil, fmt.Errorf("subagent %s completed without a result", id)
		}
		return result, nil
	case <-turnBG:
		return spawnedSubagentResponse(id), nil
	case <-ctx.Done():
		m.terminateRecord(record, failedTurn("context canceled", "canceled", TurnPhaseCanceled))
		return nil, ctx.Err()
	}
}

func spawnedSubagentResponse(id string) SpawnSubagentResponse {
	return SpawnSubagentResponse{
		SubagentID: id, Status: "spawned", Background: true,
		Message: "Subagent spawned in background; you will be notified automatically when it completes.",
	}
}

func sentSubagentResponse(id string) SendSubagentResponse {
	return SendSubagentResponse{
		SubagentID: id, Status: "sent", Background: true,
		Message: "Follow-up sent to subagent in background; you will be notified automatically when it completes.",
	}
}

// Send delivers a follow-up prompt to an existing idle subagent, preserving its
// full conversation history. Foreground calls wait for and return the final
// result; background calls return immediately and notify the parent on
// completion.
func (m *SubagentManager) Send(ctx context.Context, params SendSubagentParams) (any, error) {
	if m == nil || m.parent == nil {
		return SendSubagentResponse{}, fmt.Errorf("subagent manager is not configured")
	}
	subagentID := strings.TrimSpace(params.SubagentID)
	if subagentID == "" {
		return SendSubagentResponse{}, fmt.Errorf("subagent_id is required")
	}
	if strings.TrimSpace(params.Prompt) == "" {
		return SendSubagentResponse{}, fmt.Errorf("subagent prompt is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SendSubagentResponse{}, fmt.Errorf("send to subagent: %w", err)
	}
	record := m.findSubagent(subagentID)
	if record == nil {
		return SendSubagentResponse{}, fmt.Errorf("subagent %q not found", subagentID)
	}
	currentExecID := m.rootExecutorID()
	if record.executorID != "" && currentExecID != "" && record.executorID != currentExecID {
		return SendSubagentResponse{}, fmt.Errorf("subagent %q is detached (bound to executor %q, active executor is %q)", subagentID, record.executorID, currentExecID)
	}

	owner := record.manager
	if owner == nil {
		owner = m
	}
	owner.mu.Lock()
	if record.terminated || record.status == SubagentStatusCanceled {
		owner.mu.Unlock()
		return SendSubagentResponse{}, fmt.Errorf("subagent %q was terminated and cannot be continued", subagentID)
	}
	if record.status == SubagentStatusRunning || record.status == SubagentStatusWaitingForSubagent {
		owner.mu.Unlock()
		return SendSubagentResponse{}, fmt.Errorf("subagent %q is currently running; wait for completion or terminate it first", subagentID)
	}
	if owner.parent == nil || owner.parent.gate.IsShuttingDown() || record.agent == nil || record.agent.gate.IsShuttingDown() {
		owner.mu.Unlock()
		return SendSubagentResponse{}, fmt.Errorf("subagent %q is no longer available", subagentID)
	}
	if err := ctx.Err(); err != nil {
		owner.mu.Unlock()
		return SendSubagentResponse{}, fmt.Errorf("send to subagent: %w", err)
	}

	turnDone := make(chan struct{})
	var turnBG chan struct{}
	if !params.Background {
		turnBG = make(chan struct{})
	}
	record.status = SubagentStatusRunning
	record.result = nil
	record.background = params.Background
	record.done = turnDone
	record.backgrounded = turnBG
	record.activityMu.Lock()
	record.lastActivityAt = time.Now()
	record.healthWarnings = removeWarning(record.healthWarnings, "no_recent_activity")
	record.warningSent = false
	record.activityMu.Unlock()
	owner.notifyChangedLocked()
	owner.mu.Unlock()

	owner.emit(record, SubagentStatusRunning, nil)
	go owner.watchSubagent(record, turnDone)
	if err := record.agent.Send(&Request{Kind: RequestKindUser, Content: params.Prompt}); err != nil {
		owner.complete(record, failedTurn(err.Error(), "generation_failed", TurnPhaseFailed))
		return SendSubagentResponse{}, fmt.Errorf("send to subagent %q: %w", subagentID, err)
	}
	if params.Background {
		return sentSubagentResponse(record.id), nil
	}
	if scope := tool.PauseScopeFrom(ctx); scope != nil {
		leaveWait := scope.EnterWait()
		defer leaveWait()
	}
	select {
	case <-turnDone:
		owner.mu.RLock()
		background := record.background
		result := record.result
		owner.mu.RUnlock()
		if err := ctx.Err(); err != nil {
			owner.terminateRecord(record, failedTurn("context canceled", "canceled", TurnPhaseCanceled))
			return nil, err
		}
		if background {
			return sentSubagentResponse(record.id), nil
		}
		if result == nil {
			return nil, fmt.Errorf("subagent %s completed without a result", record.id)
		}
		return result, nil
	case <-turnBG:
		return sentSubagentResponse(record.id), nil
	case <-ctx.Done():
		owner.terminateRecord(record, failedTurn("context canceled", "canceled", TurnPhaseCanceled))
		return nil, ctx.Err()
	}
}

// Inspect returns the current health and recent conversation for a subagent
// owned by this manager or any manager below it.
func (m *SubagentManager) Inspect(subagentID string, recentTurns int) (SubagentHealth, error) {
	if m == nil {
		return SubagentHealth{}, fmt.Errorf("subagent manager is not configured")
	}
	if recentTurns <= 0 {
		recentTurns = 4
	}
	record := m.findSubagent(subagentID)
	if record == nil {
		return SubagentHealth{}, fmt.Errorf("subagent %q not found", subagentID)
	}
	currentExecID := m.rootExecutorID()
	if record.executorID != "" && currentExecID != "" && record.executorID != currentExecID {
		return SubagentHealth{}, fmt.Errorf("subagent %q is detached (bound to executor %q, active executor is %q)", subagentID, record.executorID, currentExecID)
	}
	owner := record.manager
	owner.mu.RLock()
	status := record.status
	var result *SubagentResult
	if record.result != nil {
		resultCopy := *record.result
		result = &resultCopy
	}
	owner.mu.RUnlock()

	record.activityMu.RLock()
	phase := record.phase
	lastActivity := record.lastActivityAt
	var lastTokenAt *time.Time
	if record.lastTokenAt != nil {
		lastTokenCopy := *record.lastTokenAt
		lastTokenAt = &lastTokenCopy
	}
	thinking := record.recentThinking
	warnings := append([]string(nil), record.healthWarnings...)
	record.activityMu.RUnlock()

	effective := record.EffectiveLastActivityAt()
	idle := time.Duration(0)
	if !effective.IsZero() {
		idle = time.Since(effective)
		if idle < 0 {
			idle = 0
		}
	}
	if effective.IsZero() {
		effective = lastActivity
	}
	activeChildren := record.activeChildIDs()
	parentID := ""
	if owner != nil && owner.parent != nil {
		parentID = owner.parent.spec.ID().String()
	}
	model := strings.Trim(strings.TrimSpace(record.model.ProviderKey+"/"+record.model.ModelID), "/")
	var messages []string
	if record.agent != nil && record.agent.sess != nil {
		messages = formatRecentSubagentMessages(record.agent.sess.Messages(), recentTurns)
	}
	return SubagentHealth{
		SubagentID: record.id, ParentID: parentID, ExecutorID: record.executorID, Name: record.name, Model: model,
		Status: status, Phase: phase, LastTokenAt: lastTokenAt,
		EffectiveLastActivityAt: effective, IdleDuration: idle.String(),
		RecentMessages: messages, RecentThinking: thinking,
		ActiveChildren: activeChildren, HealthWarnings: warnings, Result: result,
	}, nil
}

// Terminate cancels a subagent and every active descendant it owns.
func (m *SubagentManager) Terminate(subagentID, reason string) (SubagentResult, error) {
	if m == nil {
		return SubagentResult{}, fmt.Errorf("subagent manager is not configured")
	}
	record := m.findSubagent(subagentID)
	if record == nil {
		return SubagentResult{}, fmt.Errorf("subagent %q not found", subagentID)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "terminated by parent"
	}
	m.terminateRecord(record, TurnOutcome{Status: "failure", FailureCode: "canceled", Error: reason, Phase: TurnPhaseCanceled})
	owner := record.manager
	owner.mu.RLock()
	defer owner.mu.RUnlock()
	if record.result == nil {
		return SubagentResult{}, fmt.Errorf("subagent %q terminated without a result", subagentID)
	}
	return *record.result, nil
}

func (m *SubagentManager) findSubagent(id string) *subagentRecord {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	record := m.records[id]
	children := make([]*subagentRecord, 0, len(m.records))
	if record == nil {
		for _, candidate := range m.records {
			if candidate.agent != nil && candidate.agent.subagents != nil {
				children = append(children, candidate)
			}
		}
	}
	m.mu.RUnlock()
	if record != nil {
		return record
	}
	for _, candidate := range children {
		if found := candidate.agent.subagents.findSubagent(id); found != nil {
			return found
		}
	}
	return nil
}

func (m *SubagentManager) rootExecutorID() string {
	if m == nil || m.parent == nil {
		return ""
	}
	root := m.parent
	for root.subagentParent != nil && root.subagentParent.parent != nil {
		root = root.subagentParent.parent
	}
	return root.ActiveExecutorState().ID
}

func (m *SubagentManager) terminateRecord(record *subagentRecord, outcome TurnOutcome) {
	if record == nil {
		return
	}
	owner := record.manager
	if owner == nil {
		owner = m
	}
	if owner != nil {
		owner.mu.Lock()
		record.terminated = true
		owner.mu.Unlock()
	}
	if record.agent != nil && record.agent.subagents != nil {
		record.agent.subagents.mu.RLock()
		children := make([]*subagentRecord, 0, len(record.agent.subagents.records))
		for _, child := range record.agent.subagents.records {
			if !child.terminated {
				children = append(children, child)
			}
		}
		record.agent.subagents.mu.RUnlock()
		for _, child := range children {
			record.agent.subagents.terminateRecord(child, TurnOutcome{Status: "failure", FailureCode: "canceled", Error: "ancestor subagent terminated", Phase: TurnPhaseCanceled})
		}
	}
	if record.cancel != nil {
		record.cancel()
	}
	if record.agent != nil {
		record.agent.Terminate()
		_ = record.agent.Exit()
	}
	if owner != nil {
		owner.complete(record, outcome)
	}
}

func formatRecentSubagentMessages(messages []session.Message, limit int) []string {
	filtered := make([]session.Message, 0, len(messages))
	for _, message := range messages {
		if message.Role != session.RoleSystem {
			filtered = append(filtered, message)
		}
	}
	if len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	formatted := make([]string, 0, len(filtered))
	for _, message := range filtered {
		role := string(message.Role)
		if role == "human" {
			role = "user"
		} else if role == "ai" {
			role = "assistant"
		}
		parts := make([]string, 0, len(message.Parts))
		for _, part := range message.Parts {
			switch value := part.(type) {
			case session.TextPart:
				if value.Text != "" {
					parts = append(parts, value.Text)
				}
			case session.ToolCallPart:
				if value.Name != "" {
					parts = append(parts, fmt.Sprintf("[tool call: %s(%s)]", value.Name, value.Arguments))
				}
			case session.ToolResultPart:
				parts = append(parts, fmt.Sprintf("[tool result: %s]", value.Content))
			}
		}
		formatted = append(formatted, fmt.Sprintf("%s: %s", role, strings.Join(parts, " ")))
	}
	return formatted
}

func (record *subagentRecord) activeChildIDs() []string {
	if record == nil || record.agent == nil || record.agent.subagents == nil {
		return nil
	}
	manager := record.agent.subagents
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	ids := make([]string, 0)
	for _, child := range manager.records {
		if child.status == SubagentStatusRunning || child.status == SubagentStatusWaitingForSubagent {
			ids = append(ids, child.id)
		}
	}
	return ids
}

// EffectiveLastActivityAt includes activity from every active descendant.
func (record *subagentRecord) EffectiveLastActivityAt() time.Time {
	if record == nil {
		return time.Time{}
	}
	record.activityMu.RLock()
	latest := record.lastActivityAt
	record.activityMu.RUnlock()
	if record.agent == nil || record.agent.subagents == nil {
		return latest
	}
	manager := record.agent.subagents
	manager.mu.RLock()
	children := make([]*subagentRecord, 0, len(manager.records))
	for _, child := range manager.records {
		if child.status == SubagentStatusRunning || child.status == SubagentStatusWaitingForSubagent {
			children = append(children, child)
		}
	}
	manager.mu.RUnlock()
	for _, child := range children {
		if activity := child.EffectiveLastActivityAt(); activity.After(latest) {
			latest = activity
		}
	}
	return latest
}

func (record *subagentRecord) touchActivity(event *Event) {
	if record == nil {
		return
	}
	now := time.Now()
	record.activityMu.Lock()
	record.lastActivityAt = now
	if event != nil {
		record.phase = event.Phase
		if event.Phase == TurnPhaseProviderUnavailable {
			record.healthWarnings = appendUnique(record.healthWarnings, "provider_unavailable")
		}
		streamingPhase := event.Phase == TurnPhaseStreamingText || event.Phase == TurnPhaseStreamingReasoning || event.Phase == TurnPhaseStreamingToolCall
		if event.Content != "" && (streamingPhase || event.Type == EventTypeReasoning || event.Type == EventTypeText) {
			lastToken := now
			record.lastTokenAt = &lastToken
		}
		if event.Type == EventTypeReasoning && event.Content != "" {
			if event.TurnID != "" && event.TurnID != record.thinkingTurnID {
				record.recentThinking = ""
				record.thinkingTurnID = event.TurnID
			}
			record.recentThinking = capRecentThinking(record.recentThinking+event.Content, 8192)
		}
	}
	record.healthWarnings = removeWarning(record.healthWarnings, "no_recent_activity")
	record.warningSent = false
	record.activityMu.Unlock()

	if record.manager != nil && record.manager.parent != nil && record.manager.parent.subagentRecord != nil {
		record.manager.parent.subagentRecord.touchActivity(nil)
	}
}

func capRecentThinking(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) > maxRunes {
		runes = runes[len(runes)-maxRunes:]
	}
	return string(runes)
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func removeWarning(values []string, warning string) []string {
	filtered := values[:0]
	for _, value := range values {
		if value != warning {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func (m *SubagentManager) stallPolicyFor(phase TurnPhase) StallPolicy {
	var policies map[StallClass]StallPolicy
	if m != nil && m.parent != nil {
		policies = m.parent.stallPolicies
	}
	return stallPolicyFor(policies, ClassifyTurnPhase(phase))
}

func (m *SubagentManager) watchSubagent(record *subagentRecord, turnDone <-chan struct{}) {
	if m == nil || record == nil || (m.watchdog.StallWarningAfter <= 0 && m.watchdog.StallTerminateAfter <= 0) {
		return
	}
	interval := 250 * time.Millisecond
	for _, threshold := range []time.Duration{m.watchdog.StallWarningAfter, m.watchdog.StallTerminateAfter} {
		if threshold > 0 && threshold/10 < interval {
			interval = threshold / 10
		}
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	if record.agent != nil {
		if scope := tool.PauseScopeFrom(record.agent.spec.Context()); scope != nil {
			unsub := scope.Subscribe(func(requested bool) {
				if !requested {
					record.activityMu.Lock()
					record.lastActivityAt = time.Now()
					record.activityMu.Unlock()
				}
			})
			defer unsub()
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-turnDone:
			return
		case <-ticker.C:
		}
		m.mu.RLock()
		active := record.status == SubagentStatusRunning || record.status == SubagentStatusWaitingForSubagent
		m.mu.RUnlock()
		if !active {
			return
		}
		if record.agent != nil && record.agent.IsPausedOrPausing() {
			record.activityMu.Lock()
			record.lastActivityAt = time.Now()
			record.activityMu.Unlock()
			continue
		}
		record.activityMu.Lock()
		phase := record.phase
		record.activityMu.Unlock()
		policy := m.stallPolicyFor(phase)
		if policy.Action == StallActionDelegateChild || policy.Action == StallActionNone {
			continue
		}

		lastActivity := record.EffectiveLastActivityAt()
		if lastActivity.IsZero() {
			continue
		}
		idle := time.Since(lastActivity)
		warnAfter := m.watchdog.StallWarningAfter
		if warnAfter <= 0 {
			warnAfter = policy.WarnAfter
		}
		if warnAfter > 0 && idle >= warnAfter {
			lastActivity = record.EffectiveLastActivityAt()
			idle = time.Since(lastActivity)
			if idle < warnAfter {
				continue
			}
			record.activityMu.Lock()
			record.healthWarnings = appendUnique(record.healthWarnings, "no_recent_activity")
			notifyAllowed := policy.NotifyParent || m.watchdog.StallTerminateAfter > 0
			shouldSend := notifyAllowed && !record.warningSent && m.parent != nil && !m.parent.gate.IsBusy()
			if shouldSend && m.parent.spec.ActorType() != ActorTypeSubAgent {
				record.warningSent = true
			} else {
				shouldSend = false
			}
			record.activityMu.Unlock()
			if shouldSend {
				content := fmt.Sprintf("[Subagent %s has had no recent activity for %s]", record.id, idle.Round(time.Second))
				go func() { _ = m.parent.Send(&Request{Kind: RequestKindSubagentEvent, Content: content}) }()
			}
		}
		// Only terminate when an explicit StallTerminateAfter > 0 was configured;
		// default is 0 so prefill, tool execution, and waiting_child are never auto-killed.
		if m.watchdog.StallTerminateAfter > 0 && idle >= m.watchdog.StallTerminateAfter {
			lastActivity = record.EffectiveLastActivityAt()
			if time.Since(lastActivity) < m.watchdog.StallTerminateAfter {
				continue
			}
			m.terminateRecord(record, TurnOutcome{Status: "failure", FailureCode: "stalled", Error: "subagent stalled with no activity", Phase: TurnPhaseFailed})
			return
		}
	}
}

func withSubagentDepth(depth, maxDepth int) AgentOption {
	return newAgentOption(fmt.Sprintf("set subagent depth %d/%d", depth, maxDepth), func(a *Agent) error {
		a.subagentDepth, a.subagentMaxDepth = depth, maxDepth
		return nil
	})
}

func (m *SubagentManager) HasActiveChildren() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, record := range m.records {
		if record.status == SubagentStatusRunning || record.status == SubagentStatusWaitingForSubagent {
			return true
		}
	}
	return false
}

// HasActiveSubagents reports whether this manager or any nested manager owns
// a running or waiting subagent.
func (m *SubagentManager) HasActiveSubagents() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	children := make([]*Agent, 0, len(m.records))
	for _, record := range m.records {
		if record.status == SubagentStatusRunning || record.status == SubagentStatusWaitingForSubagent {
			m.mu.RUnlock()
			return true
		}
		if record.agent != nil {
			children = append(children, record.agent)
		}
	}
	m.mu.RUnlock()
	for _, child := range children {
		if child.subagents != nil && child.subagents.HasActiveSubagents() {
			return true
		}
	}
	return false
}

// Background detaches a single active foreground subagent (owned by this
// manager or any nested manager) so its waiting subagent_spawn or subagent_send
// call returns immediately while the child continues running in the background.
func (m *SubagentManager) Background(subagentID string) bool {
	if m == nil || strings.TrimSpace(subagentID) == "" {
		return false
	}
	record := m.findSubagent(subagentID)
	if record == nil {
		return false
	}
	owner := record.manager
	if owner == nil {
		owner = m
	}
	owner.mu.Lock()
	if (record.status != SubagentStatusRunning && record.status != SubagentStatusWaitingForSubagent) || record.background {
		owner.mu.Unlock()
		return false
	}
	record.background = true
	status := record.status
	bg := record.backgrounded
	record.backgrounded = nil
	owner.notifyChangedLocked()
	owner.mu.Unlock()
	if bg != nil {
		close(bg)
	}
	owner.emit(record, status, nil)
	return true
}

// BackgroundActive detaches every active foreground child, including active
// descendants, so their waiting subagent_spawn or subagent_send calls can return immediately.
func (m *SubagentManager) BackgroundActive() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	children := make([]*Agent, 0, len(m.records))
	var toClose []chan struct{}
	backgrounded := false
	for _, record := range m.records {
		if record.status != SubagentStatusRunning && record.status != SubagentStatusWaitingForSubagent {
			continue
		}
		if !record.background {
			record.background = true
			backgrounded = true
			if record.backgrounded != nil {
				toClose = append(toClose, record.backgrounded)
				record.backgrounded = nil
			}
		}
		if record.agent != nil {
			children = append(children, record.agent)
		}
	}
	m.mu.Unlock()
	for _, bg := range toClose {
		close(bg)
	}

	for _, child := range children {
		if child.subagents != nil && child.subagents.BackgroundActive() {
			backgrounded = true
		}
	}
	return backgrounded
}

func (m *SubagentManager) waitForChildren() <-chan struct{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, record := range m.records {
		if record.status == SubagentStatusRunning || record.status == SubagentStatusWaitingForSubagent {
			return m.changed
		}
	}
	completed := make(chan struct{})
	close(completed)
	return completed
}

func (m *SubagentManager) notifyChangedLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

func (m *SubagentManager) TerminateAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cancelEpoch++
	children := make([]*subagentRecord, 0, len(m.records))
	for _, record := range m.records {
		if !record.terminated {
			record.terminated = true
			children = append(children, record)
		}
	}
	m.mu.Unlock()
	for _, record := range children {
		if record.cancel != nil {
			record.cancel()
		}
		if record.agent != nil {
			record.agent.Terminate()
			_ = record.agent.Exit()
		}
	}
}

func (m *SubagentManager) setWaiting(record *subagentRecord) {
	if m == nil || record == nil {
		return
	}
	m.mu.Lock()
	if record.status != SubagentStatusRunning {
		m.mu.Unlock()
		return
	}
	record.status = SubagentStatusWaitingForSubagent
	m.notifyChangedLocked()
	m.mu.Unlock()
	m.emit(record, SubagentStatusWaitingForSubagent, nil)
}

func (m *SubagentManager) complete(record *subagentRecord, outcome TurnOutcome) {
	if m == nil || record == nil {
		return
	}
	result := &SubagentResult{
		SubagentID: record.id, Status: outcome.Status, Output: outcome.FinalOutput,
		Error: outcome.Error, FailureCode: outcome.FailureCode,
	}
	status := SubagentStatusSucceeded
	if outcome.Status != "success" {
		status = SubagentStatusFailed
		if outcome.FailureCode == "canceled" || outcome.Phase == TurnPhaseCanceled {
			status = SubagentStatusCanceled
		}
	}
	m.mu.Lock()
	if record.status == SubagentStatusSucceeded || record.status == SubagentStatusFailed || record.status == SubagentStatusCanceled {
		done := record.done
		record.done = nil
		m.mu.Unlock()
		if done != nil {
			close(done)
		}
		return
	}
	record.status = status
	record.result = result
	background := record.background
	done := record.done
	record.done = nil
	record.backgrounded = nil
	m.notifyChangedLocked()
	m.mu.Unlock()
	m.emit(record, status, result)

	if background {
		content, _ := json.Marshal(result)
		notice := fmt.Sprintf("[Subagent %s completed (%s)]\nResult (JSON):\n%s", record.id, status, content)
		_ = m.parent.Send(&Request{Kind: RequestKindSubagentEvent, Content: notice})
	}
	if done != nil {
		close(done)
	}
}

func formatSubagentPermissions(ruleSets ...[]tool.PermissionRule) []string {
	var formatted []string
	for _, rules := range ruleSets {
		for _, rule := range rules {
			action := strings.TrimSpace(rule.Action)
			resource := strings.TrimSpace(rule.Resource)
			effect := strings.TrimSpace(string(rule.Effect))
			if effect == "" {
				effect = string(tool.EffectAllow)
			}
			if action == "" && resource == "" {
				continue
			}
			if resource != "" {
				formatted = append(formatted, fmt.Sprintf("%s %s(%s)", effect, action, resource))
			} else {
				formatted = append(formatted, fmt.Sprintf("%s %s", effect, action))
			}
		}
	}
	return formatted
}

func (m *SubagentManager) emit(record *subagentRecord, status SubagentStatus, result *SubagentResult) {
	m.emitWithSetup(record, status, result, false)
}

func (m *SubagentManager) emitWithSetup(record *subagentRecord, status SubagentStatus, result *SubagentResult, includeSetup bool) {
	if m == nil || record == nil || m.parent == nil || m.parent.events == nil {
		return
	}
	m.mu.RLock()
	background := record.background
	var setup *SubagentSetup
	if includeSetup {
		setup = cloneSubagentSetup(record.setup)
	}
	m.mu.RUnlock()
	event := &SubagentEvent{
		SubagentID: record.id, ParentID: m.parent.spec.ID().String(), ExecutorID: record.executorID, Name: record.name,
		ProviderName: record.model.ProviderName, ModelID: record.model.ModelID, Status: status,
		Background: background, Setup: setup, Result: result,
	}
	m.parent.events.EmitStandalone(&Event{Kind: EventKindSubagent, SubagentID: record.id, ParentActorID: m.parent.spec.ID(), Subagent: event})
}

func cloneSubagentTools(parent *tool.Registry) *tool.Registry {
	registry := tool.NewRegistry()
	metaSnap := parent.ToolMetaSnapshot()
	for _, registered := range parent.Tools() {
		switch registered.(type) {
		case *spawnSubagentTool, *sendSubagentTool, *inspectSubagentTool, *terminateSubagentTool,
			*golemmusModelsTool, *golemmusAgentsTool, *golemmusAgentsMDTool,
			*tool.ToolSearchTool:
			continue
		}
		info := registered.Info()
		if info.Function == nil || info.Function.Name == "" {
			continue
		}
		meta := metaSnap[info.Function.Name]
		registry.RegisterWithOptions(registered, tool.WithDeferred(meta.Deferred), tool.WithSource(meta.Source))
	}
	registry.SetExecutor(parent.Executor())
	registry.SetLazyLoading(parent.LazyLoading())
	return registry
}

func registerSubagentTool(registry *tool.Registry, manager *SubagentManager) {
	if registry == nil {
		return
	}
	if _, exists := registry.Get("subagent_spawn"); !exists {
		registry.Register(&spawnSubagentTool{manager: manager})
	}
	if _, exists := registry.Get("subagent_send"); !exists {
		registry.Register(&sendSubagentTool{manager: manager})
	}
	if _, exists := registry.Get("subagent_inspect"); !exists {
		registry.Register(&inspectSubagentTool{manager: manager})
	}
	if _, exists := registry.Get("subagent_terminate"); !exists {
		registry.Register(&terminateSubagentTool{manager: manager})
	}
}

type subagentWaitPublisher struct {
	parent  EventPublisher
	manager *SubagentManager
}

func (p *subagentWaitPublisher) SetContext(turnID, generationID string) {
	p.parent.SetContext(turnID, generationID)
}

func (p *subagentWaitPublisher) Emit(event *Event) {
	if event != nil && event.End && event.SubagentID == "" && event.Kind != EventKindSubagent &&
		p.manager.parent.spec.ActorType() == ActorTypeSubAgent && p.manager.HasActiveChildren() {
		event.End = false
		event.Phase = TurnPhaseWaitingForSubagent
	}
	p.parent.Emit(event)
}

func (p *subagentWaitPublisher) EmitStandalone(event *Event) {
	p.parent.EmitStandalone(event)
}

func (p *subagentWaitPublisher) EmitCommand(request *Request, status CommandStatus, code, message string) {
	p.parent.EmitCommand(request, status, code, message)
}

func (p *subagentWaitPublisher) Subscribe(state ModelState) (<-chan *Event, func()) {
	return p.parent.Subscribe(state)
}

func (p *subagentWaitPublisher) Receive() (*Event, error) { return p.parent.Receive() }

func (p *subagentWaitPublisher) Close() { p.parent.Close() }

type subagentEventPublisher struct {
	parent        EventPublisher
	subagentID    string
	parentActorID uuid.UUID
	record        *subagentRecord

	mu           sync.RWMutex
	turnID       string
	generationID string
}

func (p *subagentEventPublisher) SetContext(turnID, generationID string) {
	p.mu.Lock()
	p.turnID, p.generationID = turnID, generationID
	p.mu.Unlock()
}

func (p *subagentEventPublisher) stamp(event *Event) {
	if event == nil {
		return
	}
	p.mu.RLock()
	if event.TurnID == "" {
		event.TurnID = p.turnID
	}
	if event.GenerationID == "" {
		event.GenerationID = p.generationID
	}
	p.mu.RUnlock()
	if event.SubagentID == "" {
		event.SubagentID = p.subagentID
	}
	if event.ParentActorID == uuid.Nil {
		event.ParentActorID = p.parentActorID
	}
	if event.Kind == "" {
		event.Kind = EventKindTurn
	}
	if event.Kind == EventKindTurn {
		event.End = false
	}
}

func (p *subagentEventPublisher) Emit(event *Event) {
	if event == nil {
		return
	}
	copy := *event
	p.stamp(&copy)
	p.record.touchActivity(&copy)
	p.parent.EmitStandalone(&copy)
}

func (p *subagentEventPublisher) EmitStandalone(event *Event) {
	if event == nil {
		return
	}
	copy := *event
	p.stamp(&copy)
	p.record.touchActivity(&copy)
	p.parent.EmitStandalone(&copy)
}

func (p *subagentEventPublisher) EmitCommand(request *Request, status CommandStatus, code, message string) {
	if request == nil {
		request = &Request{}
	}
	name := CommandName("")
	if request.Command != nil {
		name = request.Command.Name
	}
	p.EmitStandalone(&Event{Kind: EventKindCommand, Type: EventTypeOperation, Command: &CommandEvent{
		RequestID: request.ID, Name: name, Status: status, Code: code, Message: message,
	}})
}

func (p *subagentEventPublisher) Subscribe(state ModelState) (<-chan *Event, func()) {
	return p.parent.Subscribe(state)
}

func (p *subagentEventPublisher) Receive() (*Event, error) { return p.parent.Receive() }

func (p *subagentEventPublisher) Close() {}
