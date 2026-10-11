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

// TurnRunner executes one turn: the generation/tool round loop that takes the
// caller's history and tools, generates a response, validates and executes its
// tool calls, and repeats until the turn reaches an end. It is the reusable
// one-turn execution boundary. It is not an agent loop: it owns no request
// intake, no operation acquisition or release, no model installation, no
// storage, and no UI state, and it holds no pointer back to the Agent that
// built it. The caller acquires the operation boundary, snapshots the committed
// model after any pending switch has resolved, supplies the history and tools
// this turn runs on, and releases the boundary when RunTurn returns.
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
// turn's. It is a role name for the existing emitter, not a second producer path.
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
// caller's model snapshot. Building one per generation is what the production
// loop has always done: each generation runs on the committed configuration it
// read and owns its own client.
type ContentGeneratorFactory func(snapshot modelRuntimeSnapshot) ContentGenerator

// customOpenAIGeneratorFactory is the production factory: it builds the existing
// CustomOpenAILLM adapter from the snapshot's provider configuration and model
// ID. RunTurn reports a snapshot with no provider configuration before it asks
// for a generator, so the factory never receives one.
func customOpenAIGeneratorFactory() ContentGeneratorFactory {
	return func(snapshot modelRuntimeSnapshot) ContentGenerator {
		providerConfig := snapshot.ProviderCfg
		return NewCustomOpenAILLM(providerConfig.APIKey, providerConfig.BaseURL, snapshot.ModelID)
	}
}

// TurnHistory is the history view a turn runs on: the cloned snapshot a generation
// is asked to continue, and the append path that records the assistant message,
// the correction prompt, the tool results, and an interrupted generation.
// ConversationHistory is the production implementation. The runner never holds the
// owner's slice and never replaces a whole history: compaction is not the runner's
// work.
type TurnHistory interface {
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

// RunTurn executes one turn on the operation context the caller acquired. The
// context spans every generation, every tool call, and every round in between:
// each generation derives its own cancellable context from it and releases that
// derivation when the round exits, and canceling the operation context reaches all
// of them at once. RunTurn does not wait for a request, does not acquire or release
// the operation boundary, and does not end the caller's loop: it completes one turn
// and returns.
func (r *TurnRunner) RunTurn(operationCtx context.Context, input TurnInput, sink EventSink) {
	recoveryAttempts := 0
	toolFailureAttempts := 0
	for {
		var fullResponse string
		generationID := uuid.NewString()
		generation := sink.generation(generationID)
		generation.emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateStarted})

		// Generate on the model snapshot the caller committed this turn to: the
		// copied provider configuration and model ID it owns. Reading it takes no
		// provider or preference work, and it cannot report a model an install is
		// still working on.
		snapshot := input.Model

		// Setup cancelable context for this generation run, derived from the
		// context the caller's operation handle owns.
		reqCtx, cancel := context.WithCancel(operationCtx)
		finishRequest := cancel

		ctx, l := reqCtx, r.logger

		if snapshot.ProviderCfg == nil {
			l.Error("Active provider is not configured")
			finishRequest()
			generation.emit(&Event{Type: EventTypeText, Content: "[Error: active provider is not configured]", Phase: TurnPhaseFailed, GenerationState: GenerationStateFailed, End: true})
			break
		}

		providerConfig := *snapshot.ProviderCfg
		generator := r.generate(snapshot)
		generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseConnecting})
		activity := newInferenceActivity()
		monitor := r.monitor.Start(ctx, input.Policy.Monitor, providerConfig, activity, generation)

		// Call GenerateContent with the streaming function option and tools
		history, _, _ := input.History.Snapshot()
		completion, err := generator.GenerateContent(ctx, history,
			llms.WithTools(input.Tools.Info()),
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
			if errors.Is(err, context.Canceled) {
				phase = TurnPhaseCanceled
				content = "[Turn canceled]"
				detail = "context canceled"
				if fullResponse != "" {
					fullResponse += input.Policy.UnfinishedToken
					input.History.Append(llms.TextParts(llms.ChatMessageTypeAI, fullResponse))
				}
			}
			generationState := GenerationStateFailed
			if phase == TurnPhaseCanceled {
				generationState = GenerationStateCanceled
			}
			generation.emit(&Event{Type: EventTypeText, Content: content, Phase: phase, Detail: detail, GenerationState: generationState, End: true})
			finishRequest()
			break // break the round loop, let the caller try again
		}
		if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
			l.Error("Model returned no choices", "model", snapshot.ModelID)
			generation.emit(&Event{Type: EventTypeText, Content: "[Error: model returned no choices]", Phase: TurnPhaseFailed, Detail: "model returned no choices", GenerationState: GenerationStateFailed, End: true})
			finishRequest()
			break
		}

		choice := completion.Choices[0]

		if choice.StopReason == "length" || choice.StopReason == "content_filter" {
			detail := fmt.Sprintf("Provider stopped with finish reason %q; no tools executed. Retry with a smaller request or adjust provider limits.", choice.StopReason)
			l.Error("Incomplete model response", "model", snapshot.ModelID, "finish_reason", choice.StopReason)
			generation.emit(&Event{Type: EventTypeText, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, GenerationState: GenerationStateIncomplete, End: true})
			finishRequest()
			break
		}
		if err := validateToolCalls(input.Tools, choice); err != nil {
			recoveryAttempts++
			l.Error("Invalid model tool call", "model", snapshot.ModelID, "finish_reason", choice.StopReason, "attempt", recoveryAttempts, "error", err)
			detail := fmt.Sprintf("Invalid tool call: %s", err)
			if recoveryAttempts > 2 {
				generation.emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "; correction limit reached]", Phase: TurnPhaseFailed, Detail: detail + "; correction limit reached", GenerationState: GenerationStateFailed, End: true})
				finishRequest()
				break
			}
			generation.emit(&Event{Type: EventTypeError, Content: fmt.Sprintf("[%s; requesting correction %d/2]", detail, recoveryAttempts), Detail: detail, GenerationState: GenerationStateFailed})
			input.History.Append(llms.TextParts(llms.ChatMessageTypeHuman,
				"Your previous response could not be used: "+err.Error()+". Return a complete structured tool call using the supplied tools, with a function name and JSON object arguments. Do not output arguments alone as text. No tools from that response were executed."))
			finishRequest()
			continue
		}
		generation.emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateSucceeded})
		assistant := llms.MessageContent{Role: llms.ChatMessageTypeAI}
		if choice.Content != "" {
			assistant.Parts = append(assistant.Parts, llms.TextContent{Text: choice.Content})
		}
		for _, call := range choice.ToolCalls {
			assistant.Parts = append(assistant.Parts, call)
		}
		if len(assistant.Parts) > 0 {
			input.History.Append(assistant)
		}
		if len(choice.ToolCalls) == 0 {
			generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCompleted, End: true})
			finishRequest()
			break
		}
		failedTools := false
		for _, call := range choice.ToolCalls {
			toolName := call.FunctionCall.Name
			intent := fmt.Sprintf("Use tool %q", toolName)
			if registeredTool, ok := input.Tools.Get(toolName); ok {
				intent = registeredTool.Describe(ctx, call.FunctionCall.Arguments)
			}
			callEvent := &ToolCallEvent{CallID: call.ID, Name: toolName, Arguments: call.FunctionCall.Arguments, Intent: intent, State: ToolCallStateStarted}
			generation.emit(&Event{Type: EventTypeToolCallResponse, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: callEvent})
			var toolResult string
			toolErr := ctx.Err()
			if toolErr == nil {
				toolResult, toolErr = input.Tools.UseWithDiagnostics(ctx, toolName, call.FunctionCall.Arguments)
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
			input.History.Append(llms.MessageContent{
				Role:  llms.ChatMessageTypeTool,
				Parts: []llms.ContentPart{llms.ToolCallResponse{ToolCallID: call.ID, Name: toolName, Content: toolResult}},
			})
		}
		if ctx.Err() != nil {
			detail := ctx.Err().Error()
			finishRequest()
			generation.emit(&Event{Type: EventTypeError, Content: "[Turn canceled: " + detail + "]", Phase: TurnPhaseCanceled, Detail: detail, End: true})
			break
		}
		finishRequest()
		if failedTools {
			toolFailureAttempts++
		} else {
			toolFailureAttempts = 0
		}
		if toolFailureAttempts >= 3 {
			detail := "Tools failed in three consecutive responses; stopping to prevent an error loop. Check the tool errors above before retrying."
			l.Error("Tool recovery limit reached", "model", snapshot.ModelID)
			generation.emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, End: true})
			break
		}
		generation.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseWaitingForModel})
	}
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
