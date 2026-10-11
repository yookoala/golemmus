package agent

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/model"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

// captureDefaultLogger replaces the process default logger so a test can see
// what an agent reported before any caller-supplied logger existed.
func captureDefaultLogger(t *testing.T) *bytes.Buffer {
	t.Helper()
	buffer := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buffer, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buffer
}

func systemPromptText(t *testing.T, history []llms.MessageContent) string {
	t.Helper()
	if len(history) == 0 || history[0].Role != llms.ChatMessageTypeSystem {
		t.Fatalf("history does not start with a system message: %#v", history)
	}
	text, ok := history[0].Parts[0].(llms.TextContent)
	if !ok {
		t.Fatalf("system message is not text: %#v", history[0].Parts[0])
	}
	return text.Text
}

func TestNewAgentDefinitionDefaults(t *testing.T) {
	a := NewAgent()
	definition := a.Definition()
	if definition.SystemPrompt != DefaultSystemPrompt {
		t.Errorf("system prompt = %q, want %q", definition.SystemPrompt, DefaultSystemPrompt)
	}
	if definition.UnfinishedToken != DefaultUnfinishedToken {
		t.Errorf("unfinished token = %q, want %q", definition.UnfinishedToken, DefaultUnfinishedToken)
	}
	if definition.ActorRole != ActorTypeUnknown {
		t.Errorf("actor role = %s, want unknown", definition.ActorRole)
	}
	if definition.DefaultModel != (model.Ref{ProviderKey: DefaultProviderKey}) {
		t.Errorf("default model = %+v, want the default provider with no model", definition.DefaultModel)
	}
	if definition.Skills != nil {
		t.Errorf("skills = %+v, want none", definition.Skills)
	}
	if definition.ToolPolicy != (ToolPolicy{}) {
		t.Errorf("tool policy = %+v, want the plain built-in default", definition.ToolPolicy)
	}
	if definition.Monitor != DefaultTurnMonitorOptions() {
		t.Errorf("monitor policy = %+v, want %+v", definition.Monitor, DefaultTurnMonitorOptions())
	}
	// Operational resources stay in the dependencies, never in the definition.
	if a.dependencies.Logger == nil {
		t.Error("dependencies did not provide a logger")
	}
	if a.dependencies.Context == nil {
		t.Error("dependencies did not provide a context")
	}
	if a.dependencies.Tools == nil || len(a.dependencies.Tools.Tools()) == 0 {
		t.Error("dependencies did not provide the default tool registry")
	}
}

// TestNewAgentReportsInvalidOptionsWithoutACallerLogger covers the intentional
// behavior fix: an invalid option used to be reported through a logger that did
// not exist yet, panicking inside NewAgent.
func TestNewAgentReportsInvalidOptionsWithoutACallerLogger(t *testing.T) {
	logs := captureDefaultLogger(t)
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    0,
		MinimumPingInterval: time.Second,
	}))
	if !strings.Contains(logs.String(), "Failed to apply agent config") {
		t.Fatalf("invalid option was not reported through the default logger: %q", logs.String())
	}
	if monitor := a.Definition().Monitor; monitor != DefaultTurnMonitorOptions() {
		t.Fatalf("invalid monitor options replaced the safe defaults: %+v", monitor)
	}
	if a.dependencies.Logger == nil {
		t.Fatal("agent has no logger after a rejected option")
	}
}

// TestNewAgentUsesALaterLoggerForLaterOptionErrors keeps the existing ordering:
// an option error is reported through the logger that exists when the option is
// applied.
func TestNewAgentUsesALaterLoggerForLaterOptionErrors(t *testing.T) {
	logs := captureDefaultLogger(t)
	agentLogs := &bytes.Buffer{}
	a := NewAgent(
		WithTurnMonitorOptions(TurnMonitorOptions{IdleWarningAfter: -1, MinimumPingInterval: time.Second}),
		WithLogger(slog.New(slog.NewTextHandler(agentLogs, nil))),
		WithConversationCompactor(nil),
	)
	if strings.Contains(agentLogs.String(), "turn monitor") {
		t.Errorf("the earlier option error moved to the later logger: %q", agentLogs.String())
	}
	if !strings.Contains(logs.String(), "turn monitor") {
		t.Errorf("the earlier option error did not use the default logger: %q", logs.String())
	}
	if !strings.Contains(agentLogs.String(), "Failed to apply agent config") {
		t.Errorf("the later option error did not use the provided logger: %q", agentLogs.String())
	}
	if a.dependencies.Compactor != nil {
		t.Error("a rejected compactor option installed a compactor")
	}
}

func TestWithTurnMonitorOptionsIsDefinitionPolicy(t *testing.T) {
	options := TurnMonitorOptions{
		IdleWarningAfter:    3 * time.Second,
		PingDelayAfterIdle:  time.Second,
		MinimumPingInterval: 4 * time.Second,
	}
	a := NewAgent(WithTurnMonitorOptions(options))
	if got := a.Definition().Monitor; got != options {
		t.Fatalf("monitor policy = %+v, want %+v", got, options)
	}
	// The mutable ping bookkeeping stays runtime state, not policy, and it
	// lives with the ActivityMonitor owner rather than on the agent.
	if !a.monitor.lastPingAt.IsZero() || a.monitor.pingInFlight.Load() {
		t.Fatal("construction seeded mutable monitor state")
	}
}

func TestWithAppConfigRecordsDefaultModelIdentity(t *testing.T) {
	appConfig := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Model: "model-a", APIKey: "secret-api-key"},
		},
	}
	a := NewAgent(WithAppConfig(appConfig))
	if got := a.Definition().DefaultModel; got != (model.Ref{ProviderKey: "provider-a", ID: "model-a"}) {
		t.Fatalf("default model = %+v, want the configured provider and model", got)
	}
	state := a.ActiveModelState()
	if state.ProviderKey != "provider-a" || state.ModelID != "model-a" || state.ProviderName != "Provider A" {
		t.Fatalf("active model state = %+v, want it seeded from the definition", state)
	}
	if encoded := fmt.Sprintf("%+v", a.Definition()); strings.Contains(encoded, "secret-api-key") {
		t.Fatalf("the definition exposes provider secrets: %s", encoded)
	}

	// A configuration naming a provider that does not exist keeps the partial
	// identity the agent had before the extraction.
	broken := NewAgent(WithAppConfig(&config.Config{
		DefaultProvider: "missing",
		Providers:       map[string]provider.ProviderConfig{"other": {Model: "model-b"}},
	}))
	if got := broken.Definition().DefaultModel; got != (model.Ref{ProviderKey: "missing"}) {
		t.Fatalf("default model = %+v, want only the configured provider key", got)
	}
	if state := broken.ActiveModelState(); state.ProviderKey != "missing" || state.ModelID != "" {
		t.Fatalf("active model state = %+v, want no model for a missing provider", state)
	}

	// WithAppConfig(nil) keeps the default provider key.
	withoutConfig := NewAgent(WithAppConfig(nil))
	if got := withoutConfig.Definition().DefaultModel; got != (model.Ref{ProviderKey: DefaultProviderKey}) {
		t.Fatalf("default model = %+v, want the default provider key", got)
	}
}

// TestWithAppConfigOrderingComposesOneActiveModel pins the ordering of repeated
// WithAppConfig options. Before the extraction each option wrote the active model
// directly, so a later configuration naming a provider that does not exist left
// the agent holding a model, and a provider-config copy, taken from the
// superseded configuration: the agent kept describing a model its current
// configuration no longer offered. The composition now derives the active-model
// state from the last configuration, so a superseded identity is reported as
// unavailable instead of being carried over.
func TestWithAppConfigOrderingComposesOneActiveModel(t *testing.T) {
	first := &config.Config{
		DefaultProvider: "provider-a",
		Providers: map[string]provider.ProviderConfig{
			"provider-a": {Name: "Provider A", Model: "model-a"},
		},
	}
	second := &config.Config{
		DefaultProvider: "provider-b",
		Providers: map[string]provider.ProviderConfig{
			"provider-b": {Name: "Provider B", Model: "model-b"},
		},
	}

	// valid -> valid: the last configuration owns both the policy identity and the
	// seeded runtime state.
	a := NewAgent(WithAppConfig(first), WithAppConfig(second))
	if got := a.Definition().DefaultModel; got != (model.Ref{ProviderKey: "provider-b", ID: "model-b"}) {
		t.Fatalf("default model = %+v, want the last configured identity", got)
	}
	if state := a.ActiveModelState(); state.ProviderKey != "provider-b" || state.ModelID != "model-b" || state.ProviderName != "Provider B" {
		t.Fatalf("active model state = %+v, want the last configured provider", state)
	}
	if a.dependencies.AppConfig != second {
		t.Fatal("a superseded application configuration stayed installed")
	}

	// valid -> provider that does not exist: the agent reports the superseding
	// configuration instead of keeping the earlier model.
	broken := &config.Config{
		DefaultProvider: "missing",
		Providers:       map[string]provider.ProviderConfig{"other": {Name: "Other", Model: "model-c"}},
	}
	superseded := NewAgent(WithAppConfig(first), WithAppConfig(broken))
	if got := superseded.Definition().DefaultModel; got != (model.Ref{ProviderKey: "missing"}) {
		t.Fatalf("default model = %+v, want only the last configured provider key", got)
	}
	// ActiveModelState falls back to the provider key when no provider
	// configuration is installed, which is how the absent model stays observable.
	if state := superseded.ActiveModelState(); state.ProviderKey != "missing" || state.ModelID != "" || state.ProviderName != "missing" {
		t.Fatalf("active model state = %+v, want no model carried over from the superseded configuration", state)
	}
	if superseded.dependencies.AppConfig != broken {
		t.Fatal("a superseded application configuration survived the last option")
	}
}

// TestComposedConfigurationReportsEachProblemOnce keeps one misconfiguration from
// producing two diagnostics: an empty default provider is a single root cause,
// not both a definition problem and a dependency problem.
func TestComposedConfigurationReportsEachProblemOnce(t *testing.T) {
	logs := captureDefaultLogger(t)
	NewAgent(WithAppConfig(&config.Config{
		DefaultProvider: "",
		Providers:       map[string]provider.ProviderConfig{"other": {Name: "Other", Model: "model-x"}},
	}))
	if definitions, dependencies := strings.Count(logs.String(), "Invalid agent definition"), strings.Count(logs.String(), "Invalid agent dependencies"); definitions != 1 || dependencies != 0 {
		t.Fatalf("empty default provider reported %d definition and %d dependency problems, want one report: %q", definitions, dependencies, logs.String())
	}

	// A named but absent provider is still reported, once, as a dependency problem.
	logs.Reset()
	NewAgent(WithAppConfig(&config.Config{
		DefaultProvider: "missing",
		Providers:       map[string]provider.ProviderConfig{"other": {Name: "Other", Model: "model-y"}},
	}))
	if definitions, dependencies := strings.Count(logs.String(), "Invalid agent definition"), strings.Count(logs.String(), "Invalid agent dependencies"); definitions != 0 || dependencies != 1 {
		t.Fatalf("missing provider reported %d definition and %d dependency problems, want one report: %q", definitions, dependencies, logs.String())
	}
}

func TestAgentDefinitionCopiesCallerSkills(t *testing.T) {
	skills := tool.SkillInfos{
		"alpha": {Name: "alpha", Description: "first skill", Path: "/skills/alpha"},
	}
	a := NewAgent(WithSkills(skills))
	definition := a.Definition()
	if definition.Skills["alpha"].Description != "first skill" {
		t.Fatalf("configured skills = %+v", definition.Skills)
	}
	// The caller edits the map it handed to the constructor.
	skills["beta"] = tool.SkillInfo{Name: "beta", Description: "injected later", Path: "/skills/beta"}
	delete(skills, "alpha")

	if got := a.Definition().Skills; len(got) != 1 || got["alpha"].Description != "first skill" {
		t.Fatalf("caller edits changed the definition: %+v", got)
	}
	a.InitializeHistory()
	history, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if system := systemPromptText(t, history); !strings.Contains(system, "first skill") || strings.Contains(system, "injected later") {
		t.Fatalf("caller edits changed the initialized system message: %s", system)
	}
	// The bound skill tools use the copied descriptors too.
	listSkills, ok := a.dependencies.Tools.Get("list_skills")
	if !ok {
		t.Fatal("configured skills did not bind the skill tools")
	}
	result, err := listSkills.Use(a.dependencies.Context, "{}")
	if err != nil {
		t.Fatalf("list skills: %v", err)
	}
	reported := fmt.Sprint(result)
	if !strings.Contains(reported, "first skill") || strings.Contains(reported, "injected later") {
		t.Fatalf("the skill tools share the caller's map: %s", reported)
	}
}

func TestAgentsBuiltFromOneInputDoNotShareDefinitionData(t *testing.T) {
	skills := tool.SkillInfos{
		"alpha": {Name: "alpha", Description: "first skill", Path: "/skills/alpha"},
	}
	first := NewAgent(WithSkills(skills))
	second := NewAgent(WithSkills(skills))
	skills["beta"] = tool.SkillInfo{Name: "beta", Description: "injected later", Path: "/skills/beta"}

	first.InitializeHistory()
	second.InitializeHistory()
	for index, a := range []*Agent{first, second} {
		if got := a.Definition().Skills; len(got) != 1 || got["alpha"].Description != "first skill" {
			t.Fatalf("agent %d shares the caller's skills: %+v", index, got)
		}
		history, err := a.GetHistory()
		if err != nil {
			t.Fatal(err)
		}
		if system := systemPromptText(t, history); strings.Contains(system, "injected later") {
			t.Fatalf("agent %d shares the caller's skills: %s", index, system)
		}
	}

	// A policy change to one agent cannot reach the other.
	first.SetSystemPrompt("first agent only")
	if second.Definition().SystemPrompt == "first agent only" {
		t.Fatal("the agents share one mutable definition")
	}
	// Their execution state is separate as well.
	if first.dependencies.Tools == second.dependencies.Tools {
		t.Fatal("the agents share one tool registry")
	}
	if first.events == second.events || first.chRequests == second.chRequests || first.chDone == second.chDone {
		t.Fatal("the agents share channels")
	}
	if first.id == second.id {
		t.Fatal("the agents share an actor identity")
	}
}

func TestSetSystemPromptGuidesFreshHistoryOnly(t *testing.T) {
	a := NewAgent()
	a.SetSystemPrompt("policy before initialization")
	a.InitializeHistory()
	history, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if system := systemPromptText(t, history); !strings.Contains(system, "policy before initialization") {
		t.Fatalf("SetSystemPrompt did not guide initialization: %s", system)
	}

	// A later policy change does not rewrite an initialized history.
	a.SetSystemPrompt("policy after initialization")
	history, err = a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if system := systemPromptText(t, history); strings.Contains(system, "policy after initialization") {
		t.Fatalf("SetSystemPrompt rewrote initialized history: %s", system)
	}
	if got := a.Definition().SystemPrompt; got != "policy after initialization" {
		t.Fatalf("definition prompt = %q, want the controlled update", got)
	}

	// Restoration keeps its own system message and is not re-initialized.
	encoded, err := a.EncodeHistory()
	if err != nil {
		t.Fatal(err)
	}
	restored := NewAgent()
	restored.SetSystemPrompt("restored agent prompt")
	if err := restored.RestoreHistory(encoded); err != nil {
		t.Fatalf("restore history: %v", err)
	}
	restored.InitializeHistory()
	restoredHistory, err := restored.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(restoredHistory) != len(history) {
		t.Fatalf("restored history grew to %d messages, want %d", len(restoredHistory), len(history))
	}
	if systemPromptText(t, restoredHistory) != systemPromptText(t, history) {
		t.Fatalf("restoration replaced the saved system message: %s", systemPromptText(t, restoredHistory))
	}
}

func TestInitializeHistoryIsIdempotent(t *testing.T) {
	a := NewAgent()
	a.InitializeHistory()
	a.InitializeHistory()
	history, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 {
		t.Fatalf("history has %d messages, want one system message", len(history))
	}
}

// TestControlledDefinitionUpdatesAreSerialized keeps the definition lock honest:
// a controlled policy update racing history initialization and policy reads must
// not corrupt either, and must not add a second system message.
func TestControlledDefinitionUpdatesAreSerialized(t *testing.T) {
	a := NewAgent()
	updates := make(chan struct{})
	go func() {
		defer close(updates)
		for index := range 200 {
			a.SetSystemPrompt(fmt.Sprintf("policy %d", index))
			a.InitializeHistory()
			if history, err := a.GetHistory(); err == nil && len(history) != 1 {
				t.Errorf("concurrent update produced %d messages", len(history))
				return
			}
		}
	}()
	for range 200 {
		if prompt := a.Definition().SystemPrompt; prompt == "" {
			t.Fatalf("concurrent read saw an empty system prompt")
		}
	}
	<-updates
	if got := a.Definition().SystemPrompt; !strings.HasPrefix(got, "policy ") {
		t.Fatalf("system prompt = %q, want a controlled update", got)
	}
}

func TestWithFirstMessageIsStartupInputNotDefinitionPolicy(t *testing.T) {
	a := NewAgent(WithFirstMessage("please start working"))
	definition := a.Definition()
	if definition.SystemPrompt != DefaultSystemPrompt {
		t.Errorf("system prompt = %q, want the default prompt", definition.SystemPrompt)
	}
	if strings.Contains(definition.UnfinishedToken, "please start working") {
		t.Fatalf("the first message became policy: %+v", definition)
	}

	go a.Run()
	t.Cleanup(func() {
		a.Terminate()
		_ = a.Exit()
	})
	deadline := time.After(time.Second)
	for {
		history, err := a.GetHistory()
		if err == nil && len(history) > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the agent never initialized its history")
		case <-time.After(5 * time.Millisecond):
		}
	}
	history, err := a.GetHistory()
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range history {
		if message.Role == llms.ChatMessageTypeHuman {
			t.Fatalf("the startup prompt triggered an implicit turn: %#v", history)
		}
	}
}

func TestAgentOptionPrecedenceIsPreserved(t *testing.T) {
	skills := tool.SkillInfos{"one": {Name: "one", Description: "configured skill"}}
	a := NewAgent(
		WithContext(nil),
		WithSystemPrompt("first prompt"),
		WithSystemPrompt("last prompt"),
		WithUnfinishedToken("[first]"),
		WithUnfinishedToken("[last]"),
		WithActorType(ActorTypeSubAgent),
		WithSkills(skills),
		WithTools(tool.NewRegistry(tool.NewReadFile())),
	)
	definition := a.Definition()
	if definition.SystemPrompt != "last prompt" {
		t.Errorf("system prompt = %q, want the last option", definition.SystemPrompt)
	}
	if definition.UnfinishedToken != "[last]" {
		t.Errorf("unfinished token = %q, want the last option", definition.UnfinishedToken)
	}
	if definition.ActorRole != ActorTypeSubAgent {
		t.Errorf("actor role = %s, want the last option", definition.ActorRole)
	}
	if !definition.ToolPolicy.SkillTools {
		t.Error("configured skills did not record the skill tool capability")
	}
	if !definition.ToolPolicy.CustomRegistry {
		t.Error("a supplied registry did not record the custom capability source")
	}
	if got := len(a.dependencies.Tools.Tools()); got != 1 {
		t.Fatalf("tool registry has %d tools, want the supplied registry", got)
	}
	if a.dependencies.Context == nil {
		t.Fatal("dependencies did not default the context")
	}
}

func TestSkillsWithoutRegistryBindSkillTools(t *testing.T) {
	skills := tool.SkillInfos{"one": {Name: "one", Description: "configured skill"}}
	withSkills := NewAgent(WithSkills(skills))
	withoutSkills := NewAgent()
	if _, ok := withSkills.dependencies.Tools.Get("skill"); !ok {
		t.Fatal("configured skills did not bind the skill tool")
	}
	if _, ok := withoutSkills.dependencies.Tools.Get("skill"); ok {
		t.Fatal("an agent without skills bound the skill tool")
	}
	if len(withSkills.dependencies.Tools.Tools()) <= len(withoutSkills.dependencies.Tools.Tools()) {
		t.Fatal("skill tools did not extend the built-in capability set")
	}
}

func TestSessionDirectoryIsADependency(t *testing.T) {
	store := newFakeSessionStore()
	canonical, err := session.CanonicalDirectory(".")
	if err != nil {
		t.Fatal(err)
	}

	fallback := NewAgent(WithSessionStore(store))
	if fallback.dependencies.SessionDirectory != canonical {
		t.Fatalf("session directory = %q, want the canonical working directory %q", fallback.dependencies.SessionDirectory, canonical)
	}
	custom := NewAgent(WithSessionStore(store), WithSessionDirectory("/custom/directory"))
	if custom.dependencies.SessionDirectory != "/custom/directory" {
		t.Fatalf("session directory = %q, want the supplied directory", custom.dependencies.SessionDirectory)
	}
	// A store-less agent keeps no directory, exactly as before.
	withoutStore := NewAgent()
	if withoutStore.dependencies.SessionDirectory != "" {
		t.Fatalf("session directory = %q, want none without a session store", withoutStore.dependencies.SessionDirectory)
	}
	if encoded := fmt.Sprintf("%+v", fallback.Definition()); strings.Contains(encoded, canonical) {
		t.Fatalf("the definition carries the session directory: %s", encoded)
	}
}
