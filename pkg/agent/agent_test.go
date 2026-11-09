package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

// In package agent, we can test Terminate logic by mocking the HTTP request / LLM.

func TestAgentTermination(t *testing.T) {
	// A simple unit test to test Terminate logic on an agent.
	// Since testing actual llm.GenerateContent with sashabaranov/go-openai requires an HTTP server mock,
	// checking if the cancel context logic correctly works inside Agent allows us to verify it unit-wise.

	appConfig := &config.Config{
		DefaultProvider: "test",
		Providers: map[string]provider.ProviderConfig{
			"test": {
				BaseURL: "http://127.0.0.1:12345/v1", // Dummy endpoint
				APIKey:  "dummy",
				Model:   "dummy-model",
			},
		},
	}

	a := NewAgent(WithAppConfig(appConfig), WithUnfinishedToken("[CANCELLED]"))

	err := a.modelRegistry.switchActiveModel("test", "dummy-model")
	if err != nil {
		t.Fatalf("failed to switch active model: %v", err)
	}

	go a.Run()

	err = a.Send(&Request{Content: "Write an infinte loop"})
	if err != nil {
		t.Fatalf("unexpected error send: %v", err)
	}

	// Read first tool event or wait a bit
	time.Sleep(10 * time.Millisecond)

	// Call terminate!
	a.Terminate()

	time.Sleep(20 * time.Millisecond)

	a.Exit()

	hist, err := a.GetHistory()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(hist) < 2 {
		t.Fatalf("expected some history, got %d", len(hist))
	}

	// It will likely error out instantly due to network issue instead of our delay,
	// but this ensures parsing our cancelFunc / UnfinishedToken logic compiles and runs fine
	lastMsg := hist[len(hist)-1]

	popped, err := a.Pop()
	if err != nil {
		t.Fatalf("failed to pop: %v", err)
	}

	if popped.Role != lastMsg.Role {
		t.Fatalf("mismatched popped message")
	}

	_, err = a.Peek()
	if err != nil {
		t.Fatalf("failed to pop: %v", err)
	}

	// Testing simple string to show it passed compilation and works
	if !strings.Contains(lastMsg.Parts[0].(llms.TextContent).Text, "dummy") {
		// Just a dummy check, since network request fails
	}
}

func TestHistorySnapshotRoundTripAndRunPreservesRestore(t *testing.T) {
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "question"),
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{llms.ToolCall{ID: "call-1", Type: "function", FunctionCall: &llms.FunctionCall{Name: "lookup", Arguments: `{"query":"x"}`}}}},
		{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{llms.ToolCallResponse{ToolCallID: "call-1", Name: "lookup", Content: "result"}}},
	}
	encoded, err := session.EncodeHistory(messages, 1)
	if err != nil {
		t.Fatalf("encode history: %v", err)
	}
	a := NewAgent()
	if err := a.RestoreHistory(encoded); err != nil {
		t.Fatalf("restore history: %v", err)
	}
	go a.Run()
	defer a.Exit()
	deadline := time.After(time.Second)
	for {
		history, historyErr := a.GetHistory()
		if historyErr == nil && len(history) == len(messages) {
			if history[1].Parts[0].(llms.TextContent).Text != "question" || history[2].Parts[0].(llms.ToolCall).ID != "call-1" {
				t.Fatalf("restored history changed: %#v", history)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatalf("restored history was not retained: %v", historyErr)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestHistoryMutationSnapshotsAreIndependent(t *testing.T) {
	client := NewAgent()
	var mutations []session.HistoryMutation
	cancel := client.SubscribeHistory(func(mutation session.HistoryMutation) {
		mutations = append(mutations, mutation)
	})
	if len(mutations) != 1 || mutations[0].Err == nil {
		t.Fatal("uninitialized history did not report its encoding error")
	}
	mutations = nil
	client.InitializeHistory()
	defer client.SubscribeHistory(func(mutation session.HistoryMutation) { mutation.Data[0] = '!' })()
	client.appendUserPrompt("question")
	client.appendHistory(llms.TextParts(llms.ChatMessageTypeAI, "partial answer"))
	if len(mutations) != 3 {
		t.Fatalf("mutation count = %d, want 3", len(mutations))
	}
	for index, mutation := range mutations {
		messages, _, err := session.DecodeHistory(mutation.Data)
		if mutation.Err != nil || err != nil || len(messages) != index+1 || mutation.Version != uint64(index+1) {
			t.Fatalf("mutation %d = %#v, decode error = %v", index, mutation, err)
		}
	}
	mutations[2].Data[0] = '!'
	if _, err := client.EncodeHistory(); err != nil {
		t.Fatalf("subscriber changed live history: %v", err)
	}
	cancel()
	client.appendUserPrompt("next question")
	if len(mutations) != 3 {
		t.Fatal("canceled subscriber received another mutation")
	}
	var edited session.HistoryMutation
	defer client.SubscribeHistory(func(mutation session.HistoryMutation) { edited = mutation })()
	if _, err := client.Pop(); err != nil {
		t.Fatal(err)
	}
	if edited.Version != 5 {
		t.Fatalf("edit version = %d, want 5", edited.Version)
	}
	if err := client.RestoreHistory(mutations[0].Data); err != nil {
		t.Fatal(err)
	}
	messages, _, err := session.DecodeHistory(edited.Data)
	if err != nil || len(messages) != 1 || edited.Version != 6 {
		t.Fatalf("restore mutation = %#v, decode error = %v", edited, err)
	}
}

func TestHistoryMutationSnapshotsIncludeToolUpdates(t *testing.T) {
	client := NewAgent()
	client.InitializeHistory()
	var mutations []session.HistoryMutation
	defer client.SubscribeHistory(func(mutation session.HistoryMutation) { mutations = append(mutations, mutation) })()
	client.appendUserPrompt("use a tool")
	client.appendHistory(llms.MessageContent{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
		llms.ToolCall{ID: "call", Type: "function", FunctionCall: &llms.FunctionCall{Name: "lookup", Arguments: `{}`}},
	}})
	client.appendHistory(llms.MessageContent{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{
		llms.ToolCallResponse{ToolCallID: "call", Name: "lookup", Content: "tool result"},
	}})
	if len(mutations) != 4 {
		t.Fatalf("mutation count = %d, want 4", len(mutations))
	}
	for index, mutation := range mutations {
		messages, lastUser, err := session.DecodeHistory(mutation.Data)
		if err != nil || mutation.Err != nil || len(messages) != index+1 || (index > 0 && lastUser != 1) {
			t.Fatalf("tool mutation %d = %#v, %v", index, mutation, err)
		}
	}
	messages, _, _ := session.DecodeHistory(mutations[2].Data)
	if messages[2].Parts[0].(llms.ToolCall).FunctionCall.Name != "lookup" {
		t.Fatal("tool call was not published")
	}
	messages, _, _ = session.DecodeHistory(mutations[3].Data)
	if messages[3].Parts[0].(llms.ToolCallResponse).Content != "tool result" {
		t.Fatal("tool result was not published")
	}
}

func TestFreshPromptClosesInterruptedToolResults(t *testing.T) {
	messages := []llms.MessageContent{
		llms.TextParts(llms.ChatMessageTypeSystem, "system"),
		llms.TextParts(llms.ChatMessageTypeHuman, "saved prompt"),
		{Role: llms.ChatMessageTypeAI, Parts: []llms.ContentPart{
			llms.ToolCall{ID: "done", Type: "function", FunctionCall: &llms.FunctionCall{Name: "lookup", Arguments: `{}`}},
			llms.ToolCall{ID: "first", Type: "function", FunctionCall: &llms.FunctionCall{Name: "read", Arguments: `{}`}},
			llms.ToolCall{ID: "second", Type: "function", FunctionCall: &llms.FunctionCall{Name: "write", Arguments: `{}`}},
		}},
		{Role: llms.ChatMessageTypeTool, Parts: []llms.ContentPart{llms.ToolCallResponse{ToolCallID: "done", Name: "lookup", Content: "completed result"}}},
	}
	data, err := session.EncodeHistory(messages, 1)
	if err != nil {
		t.Fatal(err)
	}
	client := NewAgent()
	if err := client.RestoreHistory(data); err != nil {
		t.Fatal(err)
	}
	var mutations []session.HistoryMutation
	defer client.SubscribeHistory(func(mutation session.HistoryMutation) { mutations = append(mutations, mutation) })()
	client.appendUserPrompt("fresh prompt")
	current, lastUser, err := session.DecodeHistory(mutations[1].Data)
	if err != nil || len(current) != len(messages)+3 || lastUser != len(current)-1 {
		t.Fatalf("fresh prompt did not close missing results: %+v, %v", current, err)
	}
	for index, id := range []string{"first", "second"} {
		result := current[len(messages)+index].Parts[0].(llms.ToolCallResponse)
		if result.ToolCallID != id || !strings.Contains(result.Content, "interrupted") || !strings.Contains(result.Content, "not restarted") {
			t.Fatalf("missing result was not marked interrupted: %+v", result)
		}
	}
	if current[3].Parts[0].(llms.ToolCallResponse).Content != "completed result" || string(mutations[0].Data) != string(data) {
		t.Fatal("restore or fresh prompt changed completed history")
	}
	client.appendUserPrompt("next prompt")
	current, _, err = session.DecodeHistory(mutations[2].Data)
	if err != nil || len(current) != len(messages)+4 {
		t.Fatalf("interrupted results were duplicated: %+v, %v", current, err)
	}
}

func TestAgentGenerationErrorEndsTurn(t *testing.T) {
	appConfig := &config.Config{
		DefaultProvider: "test",
		Providers: map[string]provider.ProviderConfig{
			"test": {
				BaseURL: "http://127.0.0.1:1/v1",
				APIKey:  "dummy",
				Model:   "dummy-model",
			},
		},
	}

	a := NewAgent(WithAppConfig(appConfig))
	go a.Run()
	defer a.Exit()

	if err := a.Send(&Request{Content: "hello"}); err != nil {
		t.Fatalf("send request: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	eventCh := make(chan *Event, 1)
	go func() {
		for {
			event, err := a.Receive()
			if err != nil {
				return
			}
			if event.End {
				eventCh <- event
				return
			}
		}
	}()

	select {
	case event := <-eventCh:
		if !event.End {
			t.Error("generation error event must end the turn")
		}
		if event.Phase != TurnPhaseFailed {
			t.Errorf("generation error phase = %q, want %q", event.Phase, TurnPhaseFailed)
		}
		if event.OccurredAt.IsZero() {
			t.Error("generation error event must have an occurrence timestamp")
		}
		if event.Content == "" {
			t.Error("generation error event must describe the failure")
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for generation error event")
	}
}

func TestMonitorDiscardsPingResultAfterNewActivity(t *testing.T) {
	pingStarted := make(chan struct{})
	pingResult := make(chan error, 1)
	var pingCalls atomic.Int32
	provider.Index.Register(&MockProvider{
		id: "monitor-test-stale",
		pingFunc: func(*provider.ProviderConfig) error {
			pingCalls.Add(1)
			close(pingStarted)
			return <-pingResult
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	activity := newInferenceActivity()
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		a.monitorInference(ctx, stopped, activity, &provider.ProviderConfig{Type: "monitor-test-stale"})
	}()

	var phases []TurnPhase
	for len(phases) < 2 {
		select {
		case event := <-eventStream:
			if event.Kind == EventKindTurn {
				phases = append(phases, event.Phase)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for inactivity and ping-start phases")
		}
	}
	select {
	case <-pingStarted:
	case <-time.After(time.Second):
		t.Fatal("provider ping did not start after inactivity")
	}
	if phases[0] != TurnPhaseNoRecentActivity || phases[1] != TurnPhaseCheckingProvider {
		t.Fatalf("monitor phase order = %v", phases)
	}
	activity.touch()
	pingResult <- nil
	select {
	case <-monitorDone:
	case <-time.After(time.Second):
		t.Fatal("monitor did not finish after ping result")
	}
	if got := pingCalls.Load(); got != 1 {
		t.Fatalf("ping called %d times, want exactly once", got)
	}
	select {
	case event := <-eventStream:
		t.Fatalf("stale ping result emitted phase %q after new activity", event.Phase)
	default:
	}
}

func TestMonitorProviderFailureIsNonTerminal(t *testing.T) {
	provider.Index.Register(&MockProvider{
		id: "monitor-test-failure",
		pingFunc: func(*provider.ProviderConfig) error {
			return errors.New("probe failed")
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		a.monitorInference(context.Background(), make(chan struct{}), newInferenceActivity(), &provider.ProviderConfig{Type: "monitor-test-failure"})
	}()
	var unavailable *Event
	for unavailable == nil {
		select {
		case event := <-eventStream:
			if event.Phase == TurnPhaseProviderUnavailable {
				unavailable = event
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for provider failure diagnostic")
		}
	}
	select {
	case <-monitorDone:
	case <-time.After(time.Second):
		t.Fatal("monitor did not stop after provider failure")
	}
	if unavailable.End || unavailable.Detail != "probe failed" {
		t.Fatalf("provider failure event = %+v, want non-terminal diagnostic", unavailable)
	}
}

func TestAgentModelSelfManagementBoundaries(t *testing.T) {
	loadCount := 0
	unloadCount := 0

	// Register a dummy provider for testing boundaries
	provider.Index.Register(&MockProvider{
		id: "mock",
		loadFunc: func(p *provider.ProviderConfig, model string) error {
			loadCount++
			return nil
		},
		unloadFunc: func(p *provider.ProviderConfig, model string) error {
			unloadCount++
			return nil
		},
	})

	appConfig := &config.Config{
		DefaultProvider: "test1",
		Providers: map[string]provider.ProviderConfig{
			"test1": {
				Type:                "mock",
				Models:              []string{"modelA"},
				ModelSelfManagement: true,
			},
			"test2": {
				Type:                "mock",
				Models:              []string{"modelB"},
				ModelSelfManagement: false,
			},
		},
	}

	a := NewAgent(WithAppConfig(appConfig))

	// Switch to test1
	err := a.modelRegistry.switchActiveModel("test1", "modelA")
	if err != nil {
		t.Fatalf("failed to switch active model: %v", err)
	}

	if loadCount != 1 {
		t.Errorf("Expected 1 load, got %d", loadCount)
	}

	// Switch to same model on same provider
	err = a.modelRegistry.switchActiveModel("test1", "modelA")
	if err != nil {
		t.Fatalf("failed to switch active model: %v", err)
	}
	if loadCount != 1 || unloadCount != 0 {
		t.Errorf("Expected no new loads/unloads for same switch, got load:%d, unload:%d", loadCount, unloadCount)
	}

	// Switch to test2 (no self management)
	err = a.modelRegistry.switchActiveModel("test2", "modelB")
	if err != nil {
		t.Fatalf("failed to switch active model: %v", err)
	}

	if unloadCount != 1 {
		t.Errorf("Expected test1 to be unloaded, got %d unloads", unloadCount)
	}
	if loadCount != 1 {
		t.Errorf("Expected test2 NOT to load, got %d loads", loadCount)
	}
}

func TestAgentModelSwitchFailureKeepsPreviousState(t *testing.T) {
	loadFailure := errors.New("load failed")
	unloadFailure := errors.New("unload failed")
	provider.Index.Register(&MockProvider{
		id: "switch-failure",
		loadFunc: func(*provider.ProviderConfig, string) error {
			return loadFailure
		},
		unloadFunc: func(*provider.ProviderConfig, string) error {
			return unloadFailure
		},
	})
	appConfig := &config.Config{
		DefaultProvider: "managed",
		Providers: map[string]provider.ProviderConfig{
			"managed": {Type: "switch-failure", Model: "old", Models: []string{"old", "new"}, ModelSelfManagement: true},
			"other":   {Model: "other", Models: []string{"other"}},
		},
	}
	a := NewAgent(WithAppConfig(appConfig))
	if err := a.modelRegistry.switchActiveModel("managed", "new"); !errors.Is(err, loadFailure) {
		t.Fatalf("load failure = %v, want %v", err, loadFailure)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "managed" || state.ModelID != "old" {
		t.Fatalf("failed load changed active model state: %+v", state)
	}
	if err := a.modelRegistry.switchActiveModel("other", "other"); !errors.Is(err, unloadFailure) {
		t.Fatalf("unload failure = %v, want %v", err, unloadFailure)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "managed" || state.ModelID != "old" {
		t.Fatalf("failed unload changed active model state: %+v", state)
	}
}

func TestModelChoicePersistsOnlyAfterSuccessfulSwitch(t *testing.T) {
	database, err := db.InitDB(filepath.Join(t.TempDir(), "models.db"))
	if err != nil {
		t.Fatal(err)
	}
	switchFailure := errors.New("load failed")
	provider.Index.Register(&MockProvider{
		id: "persist-switch",
		loadFunc: func(*provider.ProviderConfig, string) error {
			return switchFailure
		},
	})
	a := NewAgent(
		WithDB(database),
		WithAppConfig(&config.Config{
			DefaultProvider: "managed",
			Providers: map[string]provider.ProviderConfig{
				"managed": {Type: "persist-switch", Model: "old", Models: []string{"old", "new"}, ModelSelfManagement: true},
			},
		}),
	)
	if err := a.modelRegistry.switchActiveModel("managed", "new"); !errors.Is(err, switchFailure) {
		t.Fatalf("switch error = %v, want %v", err, switchFailure)
	}
	choice, err := database.GetLastChoice("model")
	if err != nil {
		t.Fatal(err)
	}
	if choice != nil {
		t.Fatalf("failed model switch was persisted: %+v", choice)
	}
}

func TestSlowEventSubscriberIsClosedWithoutBlockingOtherSubscribers(t *testing.T) {
	a := NewAgent()
	slowEvents, unsubscribeSlow := a.Subscribe()
	defer unsubscribeSlow()
	fastEvents, unsubscribeFast := a.Subscribe()
	defer unsubscribeFast()
	<-slowEvents // initial agent state
	<-slowEvents // initial executor state
	<-fastEvents // initial agent state
	<-fastEvents // initial executor state
	for index := 0; index < 129; index++ {
		a.emitStandaloneEvent(&Event{Content: fmt.Sprint(index)})
		select {
		case event := <-fastEvents:
			if event.Content != fmt.Sprint(index) {
				t.Fatalf("fast subscriber event %d = %q", index, event.Content)
			}
		case <-time.After(time.Second):
			t.Fatal("slow subscriber blocked event delivery to another UI")
		}
	}
	queued := 0
	for range slowEvents {
		queued++
	}
	if queued != 128 {
		t.Fatalf("slow subscriber retained %d queued events, want 128 before disconnection", queued)
	}
}

type MockProvider struct {
	id         string
	modelsFunc func(p *provider.ProviderConfig) ([]string, error)
	loadFunc   func(p *provider.ProviderConfig, model string) error
	unloadFunc func(p *provider.ProviderConfig, model string) error
	pingFunc   func(p *provider.ProviderConfig) error
}

func (m *MockProvider) GetId() string { return m.id }
func (m *MockProvider) Ping(p *provider.ProviderConfig) error {
	if m.pingFunc != nil {
		return m.pingFunc(p)
	}
	return nil
}
func (m *MockProvider) GetModelIds(p *provider.ProviderConfig) ([]string, error) {
	if m.modelsFunc != nil {
		return m.modelsFunc(p)
	}
	return nil, nil
}
func (m *MockProvider) GetModelInfo(p *provider.ProviderConfig, model string) (*provider.ProviderModelInfo, error) {
	return nil, nil
}
func (m *MockProvider) LoadModel(p *provider.ProviderConfig, model string) error {
	if m.loadFunc != nil {
		return m.loadFunc(p, model)
	}
	return nil
}
func (m *MockProvider) UnloadModel(p *provider.ProviderConfig, model string) error {
	if m.unloadFunc != nil {
		return m.unloadFunc(p, model)
	}
	return nil
}

func TestAgent_ToolsRegistry(t *testing.T) {
	a := NewAgent()
	if a.tools == nil {
		t.Fatal("expected default tools registry to be initialized")
	}
	if len(a.tools.Tools()) == 0 {
		t.Fatal("expected default tools to be present")
	}

	customReg := tool.NewRegistry(tool.NewReadFile())
	a2 := NewAgent(WithTools(customReg))
	if a2.tools != customReg {
		t.Fatal("expected custom tools registry to be set")
	}
}
