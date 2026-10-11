package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/tool"
)

// TurnRunner executes one turn: the generation and tool round loop that takes the
// caller's history and tools, generates a response, validates and executes its
// tool calls, and repeats until the turn reaches an end. It is the reusable
// one-turn execution boundary. It is not an agent loop: it owns no request intake,
// no operation acquisition or release, no model installation, no storage, and no
// UI state, and it holds no pointer back to the Agent that built it. The caller
// acquires the operation boundary, snapshots the committed model after any pending
// switch has resolved, supplies the history and tools this turn runs on, and
// releases the boundary when RunTurn returns.
//
// Everything the loop reaches is a value or an injected interface the caller
// supplied: the operation-scoped context, the model snapshot, the history owner
// behind TurnHistory, the tool registry behind TurnTools, the definition policy
// values behind TurnPolicy, the generation seam behind ContentGeneratorFactory,
// the per-agent monitor runtime, and the turn's scoped event sink.
type TurnRunner struct {
	// monitor is the per-agent monitor runtime the runner starts one scoped
	// monitor on per generation. The runner does not own it: the agent does, and
	// compaction starts monitors on the same runtime.
	monitor *ActivityMonitor

	// generate is the generation seam. Production builds the existing
	// CustomOpenAILLM provider adapter from the model snapshot; orchestration and
	// tests inject a scripted generator.
	generate ContentGeneratorFactory

	// logger reports generation, validation, and tool failures the turn's events
	// describe but cannot carry in full.
	logger *slog.Logger
}

// newTurnRunner composes the one-turn executor for an agent. The monitor runtime,
// the generation factory, and the logger are the resolved values the agent runs
// on; a caller that wants a different generation seam builds a runner of its own.
func newTurnRunner(monitor *ActivityMonitor, generate ContentGeneratorFactory, logger *slog.Logger) *TurnRunner {
	if monitor == nil {
		panic("agent: newTurnRunner requires an activity monitor")
	}
	if generate == nil {
		panic("agent: newTurnRunner requires a content generator factory")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &TurnRunner{monitor: monitor, generate: generate, logger: logger}
}

// EventSink is the event sink a turn publishes to. The scoped EventEmitter is the
// sink: it carries the turn's attribution, and RunTurn derives one scoped child
// per generation, so a generation's events can never be attributed to another
// turn's. It names the role the existing emitter plays for a turn; it is not a
// second producer path, and a turn's events reach the same hub the agent's other
// producers use.
type EventSink = EventEmitter

// ContentGenerator is the generation seam one generation runs on: the streaming
// completion call the runner makes once per round. CustomOpenAILLM is the
// production implementation. The go-openai message and completion types are the
// vocabulary of the seam: the runner keeps the provider-protocol message model
// rather than inventing a parallel one.
type ContentGenerator interface {
	GenerateContent(ctx context.Context, messages []llms.MessageContent, options ...llms.CallOption) (*llms.ContentResponse, error)
}

// ContentGeneratorFactory builds the generator one generation runs on from the
// caller's model snapshot. Building one per generation is what the production loop
// has always done: each generation runs on the committed configuration it read and
// owns its own client.
type ContentGeneratorFactory func(snapshot modelRuntimeSnapshot) ContentGenerator

// customOpenAIGeneratorFactory is the production factory: it builds the existing
// CustomOpenAILLM adapter from the snapshot's provider configuration and model ID.
// A round reports a snapshot with no provider configuration before it asks for a
// generator, so the factory never receives one.
func customOpenAIGeneratorFactory() ContentGeneratorFactory {
	return func(snapshot modelRuntimeSnapshot) ContentGenerator {
		providerConfig := snapshot.ProviderCfg
		return NewCustomOpenAILLM(providerConfig.APIKey, providerConfig.BaseURL, snapshot.ModelID)
	}
}

// TurnHistory is the history view a turn runs on: the cloned snapshot a generation
// is asked to continue, and the append path that records the assistant message, the
// correction prompt, the tool results, and an interrupted generation.
// ConversationHistory is the production implementation. The runner never holds the
// owner's slice and never replaces a whole history.
//
// Snapshot keeps the owner's full signature. The last-user index and the mutation
// version are ConversationHistory's own values, and the seam names them so the
// owner satisfies it directly instead of through an adapter that would have to drop
// them. RunTurn reads neither: a turn never compares-and-replaces a history, which
// is the compactor's work, so the version and the index cross the seam for the
// owner's benefit and not the runner's.
type TurnHistory interface {
	// Snapshot returns the messages one generation is asked to continue, together
	// with the owner's last-user index and mutation version. RunTurn uses only the
	// messages.
	Snapshot() ([]llms.MessageContent, int, uint64)
	Append(message llms.MessageContent)
}

// TurnTools is the tool seam a turn runs on. The advertised tools and the
// dispatched tools come from the same registry, exactly as they did when the loop
// read the agent's dependency directly: Info is what a generation is offered, Get
// is what validation and the intent description consult, and UseWithDiagnostics is
// what executes a call. tool.Registry is the production implementation.
type TurnTools interface {
	Info() []llms.Tool
	Get(name string) (tool.Tool, bool)
	UseWithDiagnostics(ctx context.Context, name string, input string) (string, error)
}

// TurnPolicy is the definition policy a turn runs on: the token that labels text
// cut short by cancellation, and the monitor timings each generation's monitor is
// started with. It is a value copy the caller took, so the runner never reads the
// agent's live definition.
type TurnPolicy struct {
	UnfinishedToken string
	Monitor         TurnMonitorOptions
}

// TurnInput is everything one turn runs on, supplied by the caller that owns the
// operation boundary.
type TurnInput struct {
	// TurnID is the turn the runner attributes its events and its result to. The
	// caller names the turn; the runner never invents one.
	TurnID string

	// Model is the committed model snapshot this turn generates on, read by the
	// caller after any pending model switch has resolved. The runner cannot install
	// a model, and it uses this one snapshot for every generation of the turn: a
	// turn holds the operation boundary, so no switch can commit underneath it.
	Model modelRuntimeSnapshot

	// History is the conversation the turn continues and appends to.
	History TurnHistory

	// Tools is the registry the turn advertises and executes.
	Tools TurnTools

	// Policy is the definition policy values the turn runs on.
	Policy TurnPolicy
}

// validate reports a turn input the runner cannot execute. Every problem is a
// caller wiring error: the production intake always supplies a named turn, the
// history owner, the resolved registry, and a definition policy that passed
// validation. The monitor rule is reported through TurnMonitorOptions.validate so
// the one definition of a runnable monitor policy stays in the options that carry
// it: a turn whose timings are out of range cannot watch its own generations, and
// refusing it is safer than running it unwatched.
func (in TurnInput) validate() error {
	if in.TurnID == "" {
		return errors.New("turn input has no turn ID")
	}
	if in.History == nil {
		return errors.New("turn input has no history")
	}
	if in.Tools == nil {
		return errors.New("turn input has no tool registry")
	}
	if err := in.Policy.Monitor.validate(); err != nil {
		return err
	}
	return nil
}

// TurnOutcome is the one terminal outcome a turn reaches. It is the runner's
// conclusion about the turn as a whole, distinct from every generation's own
// GenerationState: a turn can complete while an earlier generation failed and
// recovered, and a generation can succeed while the turn ends canceled because its
// tools were cut short.
type TurnOutcome string

const (
	// TurnOutcomeCompleted reports a turn whose final generation answered without
	// leaving a tool call unexecuted.
	TurnOutcomeCompleted TurnOutcome = "completed"
	// TurnOutcomeFailed reports a turn that stopped because a generation failed, a
	// tool call could not be validated, or the correction or repeated-tool-failure
	// limits were reached.
	TurnOutcomeFailed TurnOutcome = "failed"
	// TurnOutcomeCanceled reports a turn the caller's operation context ended.
	TurnOutcomeCanceled TurnOutcome = "canceled"
	// TurnOutcomeIncomplete reports a turn whose provider stopped for a length or
	// content-filter reason, so the response was cut short and no tool from it ran.
	TurnOutcomeIncomplete TurnOutcome = "incomplete"
)

// GenerationOutcome is one generation's own outcome, recorded independently of the
// turn's. A generation that failed and was corrected still appears in the result,
// so a caller can see how many generations a turn spent and how each ended.
type GenerationOutcome struct {
	ID    string
	State GenerationState
}

// TurnResult is what one turn produced, independently of whether anyone observed
// its events. A caller that missed every event can still tell which turn ran, how
// it ended, which generations it spent, and what assistant text the conversation is
// left with.
//
// Text is the assistant text the turn last committed to history as an assistant
// message. It never carries streamed reasoning, tool arguments, or tool output. A
// generation cut short by cancellation contributes the partial text it streamed,
// labeled with the definition's unfinished token, which is the same value the
// history was given; a turn that committed no assistant text reports an empty one.
// An outcome other than completed is never reported as an answer: the outcome field
// is what says whether the turn succeeded.
type TurnResult struct {
	// TurnID is the turn the caller named.
	TurnID string

	// Outcome is the turn's one terminal outcome.
	Outcome TurnOutcome

	// Phase is the terminal phase the turn's terminal event reported.
	Phase TurnPhase

	// Detail is the terminal event's detail: the failure, cancellation, or
	// provider-stop reason, or empty when the turn completed.
	Detail string

	// Text is the assistant text the conversation is left with.
	Text string

	// Generations lists every generation the turn ran, in order, with its own
	// outcome.
	Generations []GenerationOutcome
}

// RunTurn executes one turn and returns what it produced.
//
// The context is the operation context the caller acquired, and it spans the whole
// turn: every generation, every tool call, and every round in between runs on a
// context derived from it, so canceling it reaches all of them at once. RunTurn
// does not wait for a request, does not acquire or release the operation boundary,
// does not install a model, and does not end the caller's loop: it completes one
// turn and returns.
//
// The error reports a turn that could not run at all, which is a caller wiring
// failure rather than a turn outcome: an input with no turn ID, no history, no tool
// registry, or a monitor policy it cannot drive. A refused turn publishes nothing:
// RunTurn emits no event on the sink when it returns an error, so the caller that
// named the turn owns that turn's terminal event and has to publish it itself. A
// turn that ran and was canceled, failed, or was cut short reports that through its
// result and its terminal event, not through an error.
func (r *TurnRunner) RunTurn(operationCtx context.Context, input TurnInput, sink EventSink) (TurnResult, error) {
	if err := input.validate(); err != nil {
		return TurnResult{}, err
	}
	turn := &turnExecution{
		runner: r,
		input:  input,
		sink:   sink,
		result: TurnResult{TurnID: input.TurnID},
	}
	turn.run(operationCtx)
	return turn.result, nil
}

// roundResult reports whether a round ended the turn.
type roundResult int

const (
	// roundContinues means the turn runs another generation.
	roundContinues roundResult = iota
	// roundEnded means the turn reached its terminal outcome and its terminal event.
	roundEnded
)

// turnExecution is one turn in progress: the input it runs on, the sink it
// publishes to, the result being built, and the counters that carry the correction
// and repeated-tool-failure limits across its rounds.
type turnExecution struct {
	runner *TurnRunner
	input  TurnInput
	sink   EventSink

	// result is built as the turn runs: each generation appends its own outcome,
	// and the completion path fills in the turn's one terminal outcome.
	result TurnResult

	// assistantText is the assistant text the turn last committed to history, which
	// is what the result reports as its text.
	assistantText string

	// correctionAttempts counts invalid tool-call responses this turn has asked the
	// provider to correct, and toolFailureRounds counts consecutive rounds whose
	// tools failed. Both are per turn, and a clean round resets the tool count.
	correctionAttempts int
	toolFailureRounds  int
}

// run drives the turn's rounds until one of them ends the turn.
func (t *turnExecution) run(operationCtx context.Context) {
	for {
		if t.runRound(operationCtx) == roundEnded {
			return
		}
	}
}

// runRound runs one generation and the tool calls its response asked for. It
// returns roundContinues when the turn runs another generation, and roundEnded when
// the turn reached its terminal outcome.
func (t *turnExecution) runRound(operationCtx context.Context) roundResult {
	generation := t.beginGeneration()
	generation.emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateStarted})

	// The round's context derives from the operation context the caller acquired,
	// and the derivation is released when this round exits, on every exit path. The
	// operation context itself stays installed for the whole turn: canceling it
	// reaches this generation, its tool calls, and the between-round check at once,
	// and no round's cleanup clears cancellation for a later round.
	reqCtx, finishRequest := context.WithCancel(operationCtx)
	defer finishRequest()

	ctx, l := reqCtx, t.runner.logger
	snapshot := t.input.Model
	var fullResponse string

	if snapshot.ProviderCfg == nil {
		l.Error("Active provider is not configured")
		return t.complete(generation, turnTerminal{
			outcome:         TurnOutcomeFailed,
			eventType:       EventTypeText,
			content:         "[Error: active provider is not configured]",
			phase:           TurnPhaseFailed,
			generationState: GenerationStateFailed,
		})
	}

	providerConfig := *snapshot.ProviderCfg
	generator := t.runner.generate(snapshot)
	generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseConnecting})
	activity := newInferenceActivity()
	monitor := t.runner.monitor.Start(ctx, t.input.Policy.Monitor, providerConfig, activity, generation.emitter)

	// Call GenerateContent with the streaming function option and tools
	history, _, _ := t.input.History.Snapshot()
	completion, err := generator.GenerateContent(ctx, history,
		llms.WithTools(t.input.Tools.Info()),
		llms.WithStreamingFunc(
			func(ctx context.Context, chunk []byte) error {
				text := string(chunk)

				contentType, _ := ctx.Value(StreamContextKey).(StreamContentType)
				if contentType == StreamContentTypeText {
					fullResponse += text
				}
				eventType := EventTypeText
				phase := TurnPhaseStreamingText

				switch contentType {
				case StreamContentTypeToolCall:
					eventType = EventTypeToolCallRequest
					phase = TurnPhaseStreamingToolCall
				case StreamContentTypeReasoning:
					eventType = EventTypeReasoning
					phase = TurnPhaseStreamingReasoning
				}

				activity.touch()
				generation.emit(&Event{Type: eventType, Content: text, Phase: phase})
				return nil
			},
		),
	)
	monitor.Stop()
	monitor.Wait()

	if err != nil {
		l.Error("Model generation failed", "model", snapshot.ModelID, "error", err)
		phase := TurnPhaseFailed
		content := fmt.Sprintf("[Error: %s]", err)
		detail := err.Error()
		generationState := GenerationStateFailed
		if errors.Is(err, context.Canceled) {
			phase = TurnPhaseCanceled
			content = "[Turn canceled]"
			detail = "context canceled"
			generationState = GenerationStateCanceled
			if fullResponse != "" {
				// The partial answer is kept, labeled as unfinished, so the
				// conversation and the result both say the text was cut short
				// rather than presenting it as a completed answer.
				fullResponse += t.input.Policy.UnfinishedToken
				t.input.History.Append(llms.TextParts(llms.ChatMessageTypeAI, fullResponse))
				t.assistantText = fullResponse
			}
		}
		return t.complete(generation, turnTerminal{
			outcome:         outcomeForGenerationState(generationState),
			eventType:       EventTypeText,
			content:         content,
			phase:           phase,
			detail:          detail,
			generationState: generationState,
		})
	}
	if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
		l.Error("Model returned no choices", "model", snapshot.ModelID)
		return t.complete(generation, turnTerminal{
			outcome:         TurnOutcomeFailed,
			eventType:       EventTypeText,
			content:         "[Error: model returned no choices]",
			phase:           TurnPhaseFailed,
			detail:          "model returned no choices",
			generationState: GenerationStateFailed,
		})
	}

	choice := completion.Choices[0]

	if choice.StopReason == "length" || choice.StopReason == "content_filter" {
		detail := fmt.Sprintf("Provider stopped with finish reason %q; no tools executed. Retry with a smaller request or adjust provider limits.", choice.StopReason)
		l.Error("Incomplete model response", "model", snapshot.ModelID, "finish_reason", choice.StopReason)
		return t.complete(generation, turnTerminal{
			outcome:         TurnOutcomeIncomplete,
			eventType:       EventTypeText,
			content:         "[Turn failed: " + detail + "]",
			phase:           TurnPhaseFailed,
			detail:          detail,
			generationState: GenerationStateIncomplete,
		})
	}
	if err := validateToolCalls(t.input.Tools, choice); err != nil {
		t.correctionAttempts++
		l.Error("Invalid model tool call", "model", snapshot.ModelID, "finish_reason", choice.StopReason, "attempt", t.correctionAttempts, "error", err)
		detail := fmt.Sprintf("Invalid tool call: %s", err)
		if t.correctionAttempts > 2 {
			return t.complete(generation, turnTerminal{
				outcome:         TurnOutcomeFailed,
				eventType:       EventTypeError,
				content:         "[Turn failed: " + detail + "; correction limit reached]",
				phase:           TurnPhaseFailed,
				detail:          detail + "; correction limit reached",
				generationState: GenerationStateFailed,
			})
		}
		generation.emit(&Event{Type: EventTypeError, Content: fmt.Sprintf("[%s; requesting correction %d/2]", detail, t.correctionAttempts), Detail: detail, GenerationState: GenerationStateFailed})
		generation.record(GenerationStateFailed)
		t.input.History.Append(llms.TextParts(llms.ChatMessageTypeHuman,
			"Your previous response could not be used: "+err.Error()+". Return a complete structured tool call using the supplied tools, with a function name and JSON object arguments. Do not output arguments alone as text. No tools from that response were executed."))
		return roundContinues
	}
	generation.emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateSucceeded})
	generation.record(GenerationStateSucceeded)

	// Every tool call the response made is recorded before any of them runs, so the
	// conversation always has an assistant message that matches the results the
	// round appends, in the order the provider reported them.
	assistant := llms.MessageContent{Role: llms.ChatMessageTypeAI}
	if choice.Content != "" {
		assistant.Parts = append(assistant.Parts, llms.TextContent{Text: choice.Content})
		t.assistantText = choice.Content
	}
	for _, call := range choice.ToolCalls {
		assistant.Parts = append(assistant.Parts, call)
	}
	if len(assistant.Parts) > 0 {
		t.input.History.Append(assistant)
	}
	if len(choice.ToolCalls) == 0 {
		return t.complete(generation, turnTerminal{
			outcome:   TurnOutcomeCompleted,
			eventType: EventTypeOperation,
			phase:     TurnPhaseCompleted,
		})
	}

	failedTools := false
	for _, call := range choice.ToolCalls {
		toolName := call.FunctionCall.Name
		intent := fmt.Sprintf("Use tool %q", toolName)
		if registeredTool, ok := t.input.Tools.Get(toolName); ok {
			intent = registeredTool.Describe(ctx, call.FunctionCall.Arguments)
		}
		callEvent := &ToolCallEvent{CallID: call.ID, Name: toolName, Arguments: call.FunctionCall.Arguments, Intent: intent, State: ToolCallStateStarted}
		generation.emit(&Event{Type: EventTypeToolCallResponse, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: callEvent})
		var toolResult string
		toolErr := ctx.Err()
		if toolErr == nil {
			toolResult, toolErr = t.input.Tools.UseWithDiagnostics(ctx, toolName, call.FunctionCall.Arguments)
		} else {
			encoded, _ := json.Marshal(map[string]string{"status": "error", "error": "tool skipped: " + toolErr.Error()})
			toolResult = string(encoded)
		}
		if toolErr != nil {
			failedTools = true
			l.Error("Tool execution failed", "tool", toolName, "call_id", call.ID, "error", toolErr)
			outcome := *callEvent
			outcome.State = ToolCallStateFailed
			if errors.Is(toolErr, context.Canceled) {
				outcome.State = ToolCallStateCanceled
			}
			outcome.Result = toolResult
			outcome.Error = toolErr.Error()
			generation.emit(&Event{Type: EventTypeError, Phase: TurnPhaseExecutingTool, Detail: toolErr.Error(), ToolCall: &outcome})
		} else {
			outcome := *callEvent
			outcome.State = ToolCallStateSucceeded
			outcome.Result = toolResult
			generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: &outcome})
		}
		t.input.History.Append(llms.MessageContent{
			Role:  llms.ChatMessageTypeTool,
			Parts: []llms.ContentPart{llms.ToolCallResponse{ToolCallID: call.ID, Name: toolName, Content: toolResult}},
		})
	}

	// The between-round check is what makes a cancellation that arrived during tool
	// execution end the turn instead of asking the provider for another generation.
	if ctx.Err() != nil {
		detail := ctx.Err().Error()
		return t.complete(generation, turnTerminal{
			outcome:   TurnOutcomeCanceled,
			eventType: EventTypeError,
			content:   "[Turn canceled: " + detail + "]",
			phase:     TurnPhaseCanceled,
			detail:    detail,
		})
	}
	if failedTools {
		t.toolFailureRounds++
	} else {
		t.toolFailureRounds = 0
	}
	if t.toolFailureRounds >= 3 {
		detail := "Tools failed in three consecutive responses; stopping to prevent an error loop. Check the tool errors above before retrying."
		l.Error("Tool recovery limit reached", "model", snapshot.ModelID)
		return t.complete(generation, turnTerminal{
			outcome:   TurnOutcomeFailed,
			eventType: EventTypeError,
			content:   "[Turn failed: " + detail + "]",
			phase:     TurnPhaseFailed,
			detail:    detail,
		})
	}
	generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseWaitingForModel})
	return roundContinues
}

// beginGeneration starts one generation: it opens the generation's own outcome in
// the result and returns the scoped emitter its events carry.
func (t *turnExecution) beginGeneration() *turnGeneration {
	generationID := uuid.NewString()
	t.result.Generations = append(t.result.Generations, GenerationOutcome{ID: generationID})
	return &turnGeneration{
		turn:    t,
		id:      generationID,
		emitter: t.sink.generation(generationID),
		index:   len(t.result.Generations) - 1,
	}
}

// turnGeneration is one generation of the turn in progress. Its events and its
// outcome are its own: a generation's state is never what ends the turn.
type turnGeneration struct {
	turn    *turnExecution
	id      string
	emitter EventEmitter
	index   int
}

func (g *turnGeneration) emit(event *Event) {
	g.emitter.emit(event)
}

// record stores the generation's own outcome in the turn result.
func (g *turnGeneration) record(state GenerationState) {
	g.turn.result.Generations[g.index].State = state
}

// turnTerminal is one turn's terminal outcome: the event that reports it and the
// result that records it, described together in one value so what a turn publishes
// and what it returns cannot diverge.
type turnTerminal struct {
	outcome TurnOutcome

	// eventType, content, phase, and detail are the terminal event's payload.
	eventType EventType
	content   string
	phase     TurnPhase
	detail    string

	// generationState is the generation state the terminal event carries. It is
	// empty on the paths whose terminal event reports only the turn: a generation
	// that already reported its own state does not report it twice.
	generationState GenerationState
}

// complete ends the turn. It is the only path that ends one: it records the
// terminal outcome in the result and publishes the turn's one terminal event, so a
// turn has exactly one outcome and exactly one event that says the turn is over.
// Generation-level events stay separate from this event; a canceled or failed
// generation that ended the turn is reported here, and one that the turn recovered
// from stays a non-terminal generation event.
func (t *turnExecution) complete(generation *turnGeneration, terminal turnTerminal) roundResult {
	if t.result.Outcome != "" {
		// The round loop returns as soon as a round ends the turn, so a second
		// completion is a broken caller, not another outcome. It is refused rather
		// than published, because a turn with two terminal events cannot be read.
		t.runner.logger.Error("Turn completed more than once", "turn_id", t.result.TurnID, "outcome", t.result.Outcome)
		return roundEnded
	}
	if terminal.generationState != "" {
		generation.record(terminal.generationState)
	}
	t.result.Outcome = terminal.outcome
	t.result.Phase = terminal.phase
	t.result.Detail = terminal.detail
	t.result.Text = t.assistantText
	generation.emit(&Event{
		Type:            terminal.eventType,
		Content:         terminal.content,
		Phase:           terminal.phase,
		Detail:          terminal.detail,
		GenerationState: terminal.generationState,
		End:             true,
	})
	return roundEnded
}

// outcomeForGenerationState maps a failed generation's own state onto the turn's
// outcome: a canceled generation ends the turn canceled, and any other failed
// generation ends it failed.
func outcomeForGenerationState(state GenerationState) TurnOutcome {
	if state == GenerationStateCanceled {
		return TurnOutcomeCanceled
	}
	return TurnOutcomeFailed
}

// validateToolCalls reports a response whose tool calls cannot be executed or
// cannot be answered in the provider protocol: a call with no name or type, a
// missing or duplicate call ID, a name the registry does not have, or arguments
// that are not a complete JSON object. A response with no structured calls is
// valid unless the provider says it made calls, or its ordinary text is shaped
// like one tool's arguments. A name that only matches a registered tool when
// lowercased is normalized in place, which is what lets the corrected call run.
func validateToolCalls(tools TurnTools, choice *llms.ContentChoice) error {
	if len(choice.ToolCalls) == 0 {
		if choice.StopReason == "tool_calls" || choice.StopReason == "function_call" {
			return errors.New("provider reported a tool call but supplied no structured calls")
		}
		if isToolArgumentText(tools, choice.Content) {
			return errors.New("provider returned tool-shaped arguments as ordinary text, without a structured tool name or call ID")
		}
		return nil
	}
	ids := make(map[string]bool)
	for index := range choice.ToolCalls {
		call := &choice.ToolCalls[index]
		if strings.TrimSpace(call.ID) == "" || ids[call.ID] {
			return fmt.Errorf("call %d has a missing or duplicate call ID", index+1)
		}
		ids[call.ID] = true
		if call.Type != "function" || call.FunctionCall == nil || strings.TrimSpace(call.FunctionCall.Name) == "" {
			return fmt.Errorf("call %q is missing a function name or has an unsupported type", call.ID)
		}
		if _, ok := tools.Get(call.FunctionCall.Name); !ok {
			lower := strings.ToLower(call.FunctionCall.Name)
			if _, ok := tools.Get(lower); !ok {
				return fmt.Errorf("call %q names unknown tool %q", call.ID, call.FunctionCall.Name)
			}
			call.FunctionCall.Name = lower
		}
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(call.FunctionCall.Arguments), &args); err != nil || args == nil {
			return fmt.Errorf("call %q (%s) arguments must be a complete JSON object", call.ID, call.FunctionCall.Name)
		}
	}
	return nil
}

func isToolArgumentText(tools TurnTools, content string) bool {
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &args) != nil || len(args) == 0 {
		return false
	}
	for _, info := range tools.Info() {
		encoded, err := json.Marshal(info.Function.Parameters)
		if err != nil {
			continue
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if json.Unmarshal(encoded, &schema) != nil || len(schema.Required) == 0 {
			continue
		}
		matches := true
		for key := range args {
			if _, ok := schema.Properties[key]; !ok {
				matches = false
			}
		}
		for _, key := range schema.Required {
			if _, ok := args[key]; !ok {
				matches = false
			}
		}
		if matches {
			return true
		}
	}
	return false
}
