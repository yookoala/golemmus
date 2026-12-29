package agent

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/modelcatalog"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

type testConversationCompactor struct{}

func (testConversationCompactor) Compact(context.Context, session.CompactionInput) (session.CompactionResult, error) {
	return session.CompactionResult{}, nil
}

type testTurnMonitor struct{}

func (testTurnMonitor) Monitor(context.Context, <-chan struct{}, *InferenceActivity, *provider.ProviderConfig, func(*Event)) {
}

type testEventPublisher struct{}

func (testEventPublisher) SetContext(string, string)                           {}
func (testEventPublisher) Emit(*Event)                                         {}
func (testEventPublisher) EmitStandalone(*Event)                               {}
func (testEventPublisher) EmitCommand(*Request, CommandStatus, string, string) {}
func (testEventPublisher) Subscribe(ModelState) (<-chan *Event, func())        { return nil, nil }
func (testEventPublisher) Receive() (*Event, error)                            { return nil, nil }
func (testEventPublisher) Close()                                              {}

func TestAgentOptionsString(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	apiKey := strings.Join([]string{"example", "key"}, "-")
	appConfig := &config.Config{
		DefaultProvider: "primary",
		Providers: map[string]provider.ProviderConfig{
			"primary":   {APIKey: apiKey},
			"secondary": {},
		},
	}
	tools := tool.NewRegistry()
	compactor := testConversationCompactor{}
	monitor := testTurnMonitor{}
	eventPublisher := testEventPublisher{}
	database := &db.DB{}
	options := []struct {
		option AgentOption
		want   string
	}{
		{WithTurnMonitorOptions(TurnMonitorOptions{IdleWarningAfter: time.Second, PingDelayAfterIdle: 2 * time.Second, MinimumPingInterval: 3 * time.Second}), "set turn monitor options (idle=1s, delay=2s, minPing=3s)"},
		{WithActorType(ActorTypeAgent), "set actor type to ActorType(Agent)"},
		{WithAppConfig(nil), "set app config to <nil>"},
		{WithAppConfig(appConfig), "set app config (default provider: \"primary\", providers: 2)"},
		{WithLogger(nil), "set logger (nil=true)"},
		{WithLogger(logger), "set logger (nil=false)"},
		{WithSystemPrompt("prompt"), "set system prompt (6 chars)"},
		{WithUnfinishedToken("[STOP]"), "set unfinished token to \"[STOP]\""},
		{WithContext(nil), "set base context (nil=true)"},
		{WithContext(ctx), "set base context (nil=false)"},
		{WithFirstMessage("hello"), "set first message (5 chars)"},
		{WithSkills(tool.SkillInfos{"one": {Name: "one"}}), "set skills (1 skills)"},
		{WithTools(nil), "set custom tool registry (nil=true)"},
		{WithTools(tools), "set custom tool registry (nil=false)"},
		{WithConversationCompactor(compactor), "set conversation compactor (agent.testConversationCompactor)"},
		{WithTurnMonitor(monitor), "set custom turn monitor (agent.testTurnMonitor)"},
		{WithEventPublisher(eventPublisher), "set custom event publisher (agent.testEventPublisher)"},
		{WithDB(nil), "set database connection (nil=true)"},
		{WithDB(database), "set database connection (nil=false)"},
		{WithSessionDirectory("/tmp/sessions"), "set session directory to \"/tmp/sessions\""},
	}

	for _, test := range options {
		t.Run(test.want, func(t *testing.T) {
			if got := test.option.String(); got != test.want {
				t.Fatalf("String() = %q, want %q", got, test.want)
			}
			if strings.Contains(test.option.String(), apiKey) {
				t.Fatal("option description leaked the provider API key")
			}
		})
	}
}

func TestAgentOptionsApply(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	appConfig := &config.Config{
		DefaultProvider: "primary",
		Providers:       map[string]provider.ProviderConfig{"primary": {Model: "model-a"}},
	}
	skills := tool.SkillInfos{"one": {Name: "one"}}
	tools := tool.NewRegistry()
	database := &db.DB{}
	compactor := testConversationCompactor{}
	monitor := testTurnMonitor{}
	eventPublisher := testEventPublisher{}
	monitorOptions := TurnMonitorOptions{IdleWarningAfter: time.Second, PingDelayAfterIdle: 2 * time.Second, MinimumPingInterval: 3 * time.Second}
	options := []AgentOption{
		WithTurnMonitorOptions(monitorOptions),
		WithActorType(ActorTypeAgent),
		WithAppConfig(appConfig),
		WithLogger(logger),
		WithSystemPrompt("custom system prompt"),
		WithUnfinishedToken("[STOP]"),
		WithContext(ctx),
		WithFirstMessage("first message"),
		WithSkills(skills),
		WithTools(tools),
		WithConversationCompactor(compactor),
		WithTurnMonitor(monitor),
		WithEventPublisher(eventPublisher),
		WithDB(database),
		WithSessionDirectory("/tmp/sessions"),
	}
	a := NewAgent()
	if err := WithTurnMonitorOptions(monitorOptions).Apply(a); err != nil {
		t.Fatalf("Apply(turn monitor options): %v", err)
	}
	if pm, ok := a.runner.Monitor().(*providerPingMonitor); !ok || pm.monitorOptions() != monitorOptions {
		t.Fatalf("default monitor options = %#v, want %#v", a.runner.Monitor(), monitorOptions)
	}
	for _, option := range options {
		if err := option.Apply(a); err != nil {
			t.Fatalf("Apply(%q): %v", option, err)
		}
	}

	if a.runner.Monitor() != monitor || a.spec.ActorType() != ActorTypeAgent || a.modelRegistry.AppConfig() != appConfig || a.spec.Logger() != logger || a.spec.SystemPrompt() != "custom system prompt" || a.sess.UnfinishedToken() != "[STOP]" || a.spec.Context() != ctx || a.spec.FirstMessage() != "first message" || a.spec.Skills()["one"].Name != "one" || a.tools != tools || a.runner.Compactor() != compactor || a.events != eventPublisher || a.commands.Events() != eventPublisher || a.spec.DB() != database || a.spec.StartupDirectory() != "/tmp/sessions" {
		t.Fatal("one or more options did not configure the agent")
	}
	if state := a.modelRegistry.ActiveModelState(); state.ProviderKey != "primary" || state.ModelID != "model-a" {
		t.Fatalf("active route = %#v, want primary/model-a", state)
	}
}

func TestAgentOptionsValidateOnApply(t *testing.T) {
	invalidMonitor := WithTurnMonitorOptions(TurnMonitorOptions{PingDelayAfterIdle: -time.Second})
	if err := invalidMonitor.Apply(NewAgent()); err == nil || err.Error() != "invalid turn monitor timing options" {
		t.Fatalf("invalid turn monitor Apply() error = %v", err)
	}
	invalidCompactor := WithConversationCompactor(nil)
	if err := invalidCompactor.Apply(NewAgent()); err == nil || err.Error() != "conversation compactor cannot be nil" {
		t.Fatalf("nil compactor Apply() error = %v", err)
	}
	invalidCustomMonitor := WithTurnMonitor(nil)
	if err := invalidCustomMonitor.Apply(NewAgent()); err == nil || err.Error() != "turn monitor cannot be nil" {
		t.Fatalf("nil monitor Apply() error = %v", err)
	}
	invalidEventPublisher := WithEventPublisher(nil)
	if err := invalidEventPublisher.Apply(NewAgent()); err == nil || err.Error() != "event publisher cannot be nil" {
		t.Fatalf("nil event publisher Apply() error = %v", err)
	}
}

func TestOptionsFromConfig(t *testing.T) {
	apiKey := strings.Join([]string{"test", "key"}, "-")
	eventPublisher := testEventPublisher{}
	monitor := testTurnMonitor{}
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	compactor := testConversationCompactor{}
	estimator := func([]session.Message, []llms.Tool) int { return 7 }
	configOptions := OptionsFromConfig(AgentConfig{
		Context:               context.Background(),
		ActorType:             ActorTypeAgent,
		AppConfig:             &config.Config{DefaultProvider: "primary", Providers: map[string]provider.ProviderConfig{"primary": {APIKey: apiKey}}},
		Logger:                logger,
		SystemPrompt:          "configured prompt",
		UnfinishedToken:       "[END]",
		FirstMessage:          "start",
		Skills:                tool.SkillInfos{"one": {Name: "one"}},
		Tools:                 tool.NewRegistry(),
		ConversationCompactor: compactor,
		DB:                    &db.DB{},
		SessionDirectory:      "/tmp/configured-sessions",
		TurnMonitorOptions: &TurnMonitorOptions{
			IdleWarningAfter: time.Second, PingDelayAfterIdle: time.Second, MinimumPingInterval: time.Second,
		},
		EventPublisher: eventPublisher,
		TurnMonitor:    monitor,
		TokenEstimator: estimator,
	})
	wantDescriptions := []string{
		"set base context (nil=false)",
		"set actor type to ActorType(Agent)",
		"set app config (default provider: \"primary\", providers: 1)",
		"set logger (nil=false)",
		"set system prompt (17 chars)",
		"set unfinished token to \"[END]\"",
		"set first message (5 chars)",
		"set skills (1 skills)",
		"set custom tool registry (nil=false)",
		"set conversation compactor (agent.testConversationCompactor)",
		"set database connection (nil=false)",
		"set session directory to \"/tmp/configured-sessions\"",
		"set turn monitor options (idle=1s, delay=1s, minPing=1s)",
		"set custom turn monitor (agent.testTurnMonitor)",
		"set custom event publisher (agent.testEventPublisher)",
		"set custom token estimator",
	}
	if len(configOptions) != len(wantDescriptions) {
		t.Fatalf("OptionsFromConfig() returned %d options, want %d", len(configOptions), len(wantDescriptions))
	}
	for i, option := range configOptions {
		if got := option.String(); got != wantDescriptions[i] {
			t.Errorf("option %d String() = %q, want %q", i, got, wantDescriptions[i])
		}
	}
	if got := OptionsFromConfig(AgentConfig{}); len(got) != 0 {
		t.Fatalf("OptionsFromConfig(empty) returned %d options, want none", len(got))
	}

	a := NewAgent(configOptions...)
	if a.spec.ID() == uuid.Nil || a.spec.Logger() != logger || a.runner.Compactor() != compactor || a.runner.tokenEstimator(nil, nil) != 7 || a.spec.SystemPrompt() != "configured prompt" || a.spec.FirstMessage() != "start" || a.spec.ActorType() != ActorTypeAgent || a.events != eventPublisher || a.runner.Monitor() != monitor {
		t.Fatal("OptionsFromConfig options did not configure agent")
	}
}

func TestAgentSpecComposedSystemPrompt(t *testing.T) {
	spec := newAgentSpec()
	spec.SetSystemPrompt("base")
	spec.SetSkills(tool.SkillInfos{"one": {Name: "one", Description: "skill description"}})
	got := spec.ComposedSystemPrompt()
	if !strings.HasPrefix(got, "base\n\n") || !strings.Contains(got, "skill description") {
		t.Fatalf("ComposedSystemPrompt() = %q", got)
	}
}

func TestOperationGateBeginOperationReturnsFalseAfterExit(t *testing.T) {
	gate := newOperationGate()
	gate.Exit(nil)
	if gate.BeginOperation() {
		t.Fatal("BeginOperation() = true after Exit(), want false")
	}
}

func TestNewAgentDoesNotPanicWhenOptionFailsAfterNilLogger(t *testing.T) {
	_ = NewAgent(WithLogger(nil), WithTurnMonitorOptions(TurnMonitorOptions{}))
}

func TestLightSandboxComposedSystemPromptAndDefaultSecurityContext(t *testing.T) {
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	roFile := outsideDir + "/readonly.json"

	a := NewAgent()
	sandbox := newTestSandboxExecutor(
		workDir, "sandbox-opt", "Rust Sandbox", "image", "docker.io/library/rust:1.85",
		[]executor.MountSpec{
			{Path: workDir, ReadOnly: false},
			{Path: roFile, ReadOnly: true},
		},
	)
	if err := a.SwitchExecutor(sandbox); err != nil {
		t.Fatalf("SwitchExecutor: %v", err)
	}

	prompt := a.spec.ComposedSystemPrompt()
	if strings.Contains(prompt, "<remote_executor>") {
		t.Fatal("Light Sandbox prompt should not emit <remote_executor>")
	}
	for _, want := range []string{
		"<light_sandbox_executor>",
		"Active executor: Rust Sandbox (source: docker.io/library/rust:1.85, workdir: " + workDir + ")",
		"Mounted host paths (1:1 path mapping): " + workDir + ", " + roFile + " (ro)",
		"</light_sandbox_executor>",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("ComposedSystemPrompt missing %q:\n%s", want, prompt)
		}
	}

	// Default agent profile (zero explicit Rules) must still supply a SecurityContext carrying AllowedPaths
	// so CheckPathPermission enforces ReadOnly mounts.
	sc := a.spec.SecurityContext()
	if sc == nil {
		t.Fatal("SecurityContext() = nil when Light Sandbox is active, want AllowedPaths populated")
	}
	ctx := tool.WithSecurityContext(context.Background(), sc)
	if err := tool.CheckPathPermission(ctx, "read", roFile); err != nil {
		t.Fatalf("CheckPathPermission(read, roFile) error = %v, want nil", err)
	}
	if err := tool.CheckPathPermission(ctx, "write_file", roFile); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("CheckPathPermission(write_file, roFile) error = %v, want read-only denial", err)
	}
}

func TestOptionsFromConfigModelResolver(t *testing.T) {
	if opts := OptionsFromConfig(AgentConfig{}); len(opts) != 0 {
		t.Fatalf("empty AgentConfig produced %d options, want 0", len(opts))
	}

	resolver := modelcatalog.NewResolver(nil, nil, true, nil)
	opts := OptionsFromConfig(AgentConfig{ModelResolver: resolver})
	if len(opts) != 1 {
		t.Fatalf("AgentConfig with ModelResolver produced %d options, want 1", len(opts))
	}

	a := NewAgent(opts...)
	if got := a.modelRegistry.ModelResolver(); got != resolver {
		t.Fatalf("modelRegistry.ModelResolver() = %p, want %p", got, resolver)
	}
}
