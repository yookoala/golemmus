package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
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

// SubagentEvent reports a child agent's lifecycle to its parent event stream.
type SubagentEvent struct {
	SubagentID   string          `json:"subagent_id"`
	ParentID     string          `json:"parent_id,omitempty"`
	Name         string          `json:"name"`
	ProviderName string          `json:"provider_name,omitempty"`
	ModelID      string          `json:"model_id,omitempty"`
	Status       SubagentStatus  `json:"status"`
	Result       *SubagentResult `json:"result,omitempty"`
}

// SpawnSubagentParams configures a child agent's task and inherited policy.
type SpawnSubagentParams struct {
	Prompt       string                `json:"prompt"`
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

type subagentRecord struct {
	id           string
	name         string
	model        ModelState
	status       SubagentStatus
	result       *SubagentResult
	agent        *Agent
	cancel       context.CancelFunc
	done         chan struct{}
	backgrounded chan struct{}
	background   bool // protected by SubagentManager.mu
}

// SubagentManager owns a parent's child agents and their lifecycle.
type SubagentManager struct {
	parent   *Agent
	depth    int
	maxDepth int

	mu          sync.RWMutex
	records     map[string]*subagentRecord
	changed     chan struct{}
	cancelEpoch uint64
}

func newSubagentManager(parent *Agent, depth, maxDepth int) *SubagentManager {
	if maxDepth <= 0 {
		maxDepth = defaultSubagentMaxDepth
	}
	return &SubagentManager{
		parent: parent, depth: depth, maxDepth: maxDepth,
		records: make(map[string]*subagentRecord), changed: make(chan struct{}),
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
	forwarder := &subagentEventPublisher{parent: m.parent.events, subagentID: id, parentActorID: m.parent.spec.ID()}
	childTools := cloneSubagentTools(m.parent.tools)
	options := []AgentOption{
		WithContext(childContext),
		WithActorType(ActorTypeSubAgent),
		WithSystemPrompt(systemPrompt),
		WithTools(childTools),
		WithEventPublisher(forwarder),
		WithLogger(m.parent.spec.Logger()),
		withSubagentDepth(m.depth+1, m.maxDepth),
	}
	if appConfig := m.parent.modelRegistry.AppConfig(); appConfig != nil {
		options = append(options, WithAppConfig(appConfig))
	}
	child := NewAgent(options...)
	child.spec.SetAgentProfile(profileName, profileDescription, security)
	child.subagentParent = m
	if err := child.modelRegistry.switchActiveModelWithoutRecording(providerKey, modelID); err != nil {
		cancel()
		return SpawnSubagentResponse{}, fmt.Errorf("configure subagent model %q: %w", model, err)
	}
	state := child.ActiveModelState()
	registerSubagentTool(child.tools, child.subagents)
	child.runner.SetTools(child.tools)

	record := &subagentRecord{
		id: id, name: name, model: state, status: SubagentStatusRunning,
		agent: child, cancel: cancel, done: make(chan struct{}),
		backgrounded: make(chan struct{}), background: params.Background,
	}
	if params.Background {
		close(record.backgrounded)
	}
	child.subagentRecord = record
	m.mu.Lock()
	if spawnEpoch != m.cancelEpoch || ctx.Err() != nil || m.parent.gate.IsShuttingDown() {
		m.mu.Unlock()
		cancel()
		return SpawnSubagentResponse{}, fmt.Errorf("parent agent is terminating")
	}
	m.records[id] = record
	m.notifyChangedLocked()
	m.mu.Unlock()
	m.emit(record, SubagentStatusRunning, nil)

	go child.Run()
	if err := child.Send(&Request{Kind: RequestKindUser, Content: params.Prompt}); err != nil {
		child.Terminate()
		_ = child.Exit()
		return SpawnSubagentResponse{}, fmt.Errorf("start subagent: %w", err)
	}
	if params.Background {
		return spawnedSubagentResponse(id), nil
	}
	select {
	case <-record.done:
		m.mu.RLock()
		background := record.background
		result := record.result
		m.mu.RUnlock()
		if err := ctx.Err(); err != nil {
			cancel()
			child.Terminate()
			_ = child.Exit()
			return nil, err
		}
		if background {
			return spawnedSubagentResponse(id), nil
		}
		if result == nil {
			return nil, fmt.Errorf("subagent %s completed without a result", id)
		}
		return result, nil
	case <-record.backgrounded:
		return spawnedSubagentResponse(id), nil
	case <-ctx.Done():
		cancel()
		child.Terminate()
		_ = child.Exit()
		return nil, ctx.Err()
	}
}

func spawnedSubagentResponse(id string) SpawnSubagentResponse {
	return SpawnSubagentResponse{
		SubagentID: id, Status: "spawned", Background: true,
		Message: "Subagent spawned in background; you will be notified automatically when it completes.",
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

// BackgroundActive detaches every active foreground child, including active
// descendants, so their waiting spawn_subagent calls can return immediately.
func (m *SubagentManager) BackgroundActive() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	children := make([]*Agent, 0, len(m.records))
	backgrounded := false
	for _, record := range m.records {
		if record.status != SubagentStatusRunning && record.status != SubagentStatusWaitingForSubagent {
			continue
		}
		if !record.background {
			record.background = true
			backgrounded = true
			if record.backgrounded != nil {
				close(record.backgrounded)
			}
		}
		if record.agent != nil {
			children = append(children, record.agent)
		}
	}
	m.mu.Unlock()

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
		if record.status == SubagentStatusRunning || record.status == SubagentStatusWaitingForSubagent {
			children = append(children, record)
		}
	}
	m.mu.Unlock()
	for _, record := range children {
		record.cancel()
		record.agent.Terminate()
		_ = record.agent.Exit()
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
		m.mu.Unlock()
		return
	}
	record.status = status
	record.result = result
	background := record.background
	m.notifyChangedLocked()
	m.mu.Unlock()
	m.emit(record, status, result)

	if background {
		content, _ := json.Marshal(result)
		notice := fmt.Sprintf("[Subagent %s completed (%s)]\nResult (JSON):\n%s", record.id, status, content)
		_ = m.parent.Send(&Request{Kind: RequestKindSubagentEvent, Content: notice})
	}
	if record.done != nil {
		close(record.done)
	}
}

func (m *SubagentManager) emit(record *subagentRecord, status SubagentStatus, result *SubagentResult) {
	if m == nil || record == nil || m.parent == nil || m.parent.events == nil {
		return
	}
	event := &SubagentEvent{
		SubagentID: record.id, ParentID: m.parent.spec.ID().String(), Name: record.name,
		ProviderName: record.model.ProviderName, ModelID: record.model.ModelID, Status: status, Result: result,
	}
	m.parent.events.EmitStandalone(&Event{Kind: EventKindSubagent, SubagentID: record.id, ParentActorID: m.parent.spec.ID(), Subagent: event})
}

func cloneSubagentTools(parent *tool.Registry) *tool.Registry {
	tools := make([]tool.Tool, 0)
	for _, registered := range parent.Tools() {
		info := registered.Info()
		if info.Function != nil && info.Function.Name == "spawn_subagent" {
			if _, ok := registered.(*spawnSubagentTool); ok {
				continue
			}
		}
		tools = append(tools, registered)
	}
	return tool.NewRegistry(tools...)
}

func registerSubagentTool(registry *tool.Registry, manager *SubagentManager) {
	if registry == nil {
		return
	}
	if _, exists := registry.Get("spawn_subagent"); !exists {
		registry.Register(&spawnSubagentTool{manager: manager})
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
	p.parent.EmitStandalone(&copy)
}

func (p *subagentEventPublisher) EmitStandalone(event *Event) {
	if event == nil {
		return
	}
	copy := *event
	p.stamp(&copy)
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
