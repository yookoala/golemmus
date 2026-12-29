package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/config"
	"github.com/yookoala/golemmus/pkg/executor"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/tool"
)

type turnRunner struct {
	spec               *agentSpec
	sess               *session.Session
	modelRegistry      *modelRegistry
	tools              *tool.Registry
	events             EventPublisher
	gate               *operationGate
	pause              *pauseController
	monitor            TurnMonitor
	compactor          session.ConversationCompactor
	tokenEstimator     func([]session.Message, []llms.Tool) int
	maxToolGenerations int
	stallPolicies      map[StallClass]StallPolicy

	lazyMu            sync.Mutex
	lazyPolicy        config.LazyLoadPolicy
	lazyAutoEvaluated bool
	lazyAutoActive    bool

	noticesMu            sync.Mutex
	inToolBatch          bool
	pendingSystemNotices []string
}

// TurnOutcome summarizes the terminal result of a single user turn.
type TurnOutcome struct {
	Status      string
	FinalOutput string
	Error       string
	FailureCode string
	Phase       TurnPhase
}

func newTurnRunner(spec *agentSpec, sess *session.Session, modelRegistry *modelRegistry, gate *operationGate, monitor TurnMonitor) *turnRunner {
	return &turnRunner{
		spec:               spec,
		sess:               sess,
		modelRegistry:      modelRegistry,
		gate:               gate,
		monitor:            monitor,
		tokenEstimator:     EstimateTokens,
		maxToolGenerations: 0,
		lazyPolicy:         config.DefaultLazyLoadPolicy(),
	}
}

func (r *turnRunner) SetLazyLoadPolicy(policy config.LazyLoadPolicy) {
	r.lazyMu.Lock()
	r.lazyPolicy = policy
	r.lazyAutoEvaluated = false
	r.lazyAutoActive = false
	r.lazyMu.Unlock()
}

func (r *turnRunner) ResetLazyAuto() {
	r.lazyMu.Lock()
	r.lazyAutoEvaluated = false
	r.lazyAutoActive = false
	r.lazyMu.Unlock()
}

// resolveLazyMode evaluates and latches lazy tool loading for auto mode using
// the resolved model context size (falling back to auto_min_tools when context
// size is unknown).
func (r *turnRunner) resolveLazyMode(ctx context.Context, contextSize int) {
	if r.tools == nil {
		return
	}
	r.lazyMu.Lock()
	policy := r.lazyPolicy
	evaluated := r.lazyAutoEvaluated
	latched := r.lazyAutoActive
	r.lazyMu.Unlock()

	switch policy.Mode {
	case config.LazyLoadModeOff:
		r.tools.SetLazyLoading(false)
		return
	case config.LazyLoadModeAlways:
		r.tools.SetLazyLoading(true)
		return
	default: // LazyLoadModeAuto
		if evaluated {
			r.tools.SetLazyLoading(latched)
			return
		}
		active := false
		if len(r.tools.DeferredNamesForContext(ctx)) > 0 {
			allPermitted := r.tools.AllPermittedInfoForContext(ctx)
			if contextSize > 0 {
				toolTokens := r.tokenEstimator(nil, allPermitted)
				active = toolTokens*100 >= contextSize*policy.AutoThresholdPercent
			} else {
				active = len(allPermitted) >= policy.AutoMinTools
			}
		}
		wasLazy := r.tools.LazyLoading()
		r.lazyMu.Lock()
		r.lazyAutoEvaluated = true
		r.lazyAutoActive = active
		r.lazyMu.Unlock()
		r.tools.SetLazyLoading(active)
		if active != wasLazy && r.sess != nil {
			r.sess.SetSystemPrompt(r.spec.ComposedSystemPrompt())
		}
	}
}

func (r *turnRunner) Monitor() TurnMonitor { return r.monitor }

func (r *turnRunner) SetMonitor(monitor TurnMonitor) { r.monitor = monitor }

func (r *turnRunner) SetMonitorOptions(options TurnMonitorOptions) {
	if pm, ok := r.monitor.(*providerPingMonitor); ok {
		pm.SetOptions(options)
	}
}

func (r *turnRunner) Compactor() session.ConversationCompactor { return r.compactor }

func (r *turnRunner) SetCompactor(compactor session.ConversationCompactor) { r.compactor = compactor }

func (r *turnRunner) SetTools(tools *tool.Registry) { r.tools = tools }

func (r *turnRunner) SetTokenEstimator(estimator func([]session.Message, []llms.Tool) int) {
	r.tokenEstimator = estimator
}

func (r *turnRunner) SetMaxToolGenerations(max int) {
	if max >= 0 {
		r.maxToolGenerations = max
	}
}

func (r *turnRunner) SetEvents(events EventPublisher) { r.events = events }

func (r *turnRunner) SetPauseController(pause *pauseController) { r.pause = pause }

func (r *turnRunner) setPauseActivity(activity string) {
	if r.pause != nil {
		r.pause.SetActivity(activity)
	}
}

func (r *turnRunner) waitIfPaused(ctx context.Context) error {
	if r.pause == nil {
		return nil
	}
	return r.pause.WaitIfPaused(ctx)
}

func (r *turnRunner) EnqueueSystemNotice(notice string) {
	if strings.TrimSpace(notice) == "" {
		return
	}
	r.noticesMu.Lock()
	if !r.inToolBatch && r.gate != nil && !r.gate.IsBusy() && len(r.sess.Messages()) > 0 {
		r.noticesMu.Unlock()
		r.sess.Append(session.TextMessage(session.RoleSystem, notice))
		return
	}
	r.pendingSystemNotices = append(r.pendingSystemNotices, notice)
	r.noticesMu.Unlock()
}

func (r *turnRunner) beginToolBatch() {
	r.flushPendingSystemNotices()
	r.noticesMu.Lock()
	r.inToolBatch = true
	r.noticesMu.Unlock()
}

func (r *turnRunner) finishToolBatchAndFlush() {
	r.noticesMu.Lock()
	r.inToolBatch = false
	notices := r.pendingSystemNotices
	r.pendingSystemNotices = nil
	r.noticesMu.Unlock()
	for _, notice := range notices {
		r.sess.Append(session.TextMessage(session.RoleSystem, notice))
	}
}

func (r *turnRunner) flushPendingSystemNotices() {
	r.noticesMu.Lock()
	if r.inToolBatch || len(r.pendingSystemNotices) == 0 {
		r.noticesMu.Unlock()
		return
	}
	notices := r.pendingSystemNotices
	r.pendingSystemNotices = nil
	r.noticesMu.Unlock()
	for _, notice := range notices {
		r.sess.Append(session.TextMessage(session.RoleSystem, notice))
	}
}

func (r *turnRunner) MonitorInference(ctx context.Context, stopped <-chan struct{}, activity *InferenceActivity, cfg *provider.ProviderConfig) {
	r.monitorInference(ctx, stopped, activity, cfg, r.events.Emit)
}

func (r *turnRunner) monitorInference(ctx context.Context, stopped <-chan struct{}, activity *InferenceActivity, cfg *provider.ProviderConfig, emit func(*Event)) {
	if r.monitor != nil {
		r.monitor.Monitor(ctx, stopped, activity, cfg, emit)
	}
}

func (r *turnRunner) RunTurn(req *Request) {
	_ = r.RunTurnWithOutcome(req)
}

func (r *turnRunner) RunTurnWithOutcome(req *Request) TurnOutcome {
	if req == nil {
		return failedTurn("request cannot be nil", "generation_failed", TurnPhaseFailed)
	}
	outcome := TurnOutcome{Status: "success", Phase: TurnPhaseCompleted}
	turnID := req.TurnID
	if turnID == "" {
		turnID = uuid.NewString()
	}
	r.events.SetContext(turnID, "")
	if req.Kind == RequestKindSubagentEvent || req.Kind == RequestKindBashEvent {
		notice := strings.SplitN(req.Content, "\n", 2)[0]
		if notice == "" {
			if req.Kind == RequestKindBashEvent {
				notice = "[Background bash command completed]"
			} else {
				notice = "[Subagent completed]"
			}
		}
		r.events.Emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseConnecting, Content: notice})
	}
	if req.Content == "" {
		return outcome
	}

	var extraParts []string
	if req.Kind == "" || req.Kind == RequestKindUser {
		extraParts = r.resolveMentionedSkills(req.Content)
	}
	r.sess.AppendUserPromptWithContext(req.Content, extraParts...)
	r.flushPendingSystemNotices()
	refreshTurns := 5
	maxToolGenerations := r.maxToolGenerations
	if appConfig := r.modelRegistry.AppConfig(); appConfig != nil {
		if policy, err := appConfig.SessionPolicy(); err == nil {
			refreshTurns = policy.Compaction.RefreshTurns
			if maxToolGenerations == 0 {
				maxToolGenerations = policy.MaxToolGenerations
			}
		}
	}
	logger := r.spec.Logger()
	triggerTokens := r.modelRegistry.ResolveTriggerTokens(logger, refreshTurns)
	contextSize := r.modelRegistry.KnownContextSize()
	var lastCompactedVersion uint64
	recoveryAttempts := 0
	toolFailureAttempts := 0
	toolGenerations := 0
	consecutiveSignatures := make(map[string]int)
	pendingToolResults := 0
	defer r.setPauseActivity("")
	for {
		var fullResponse string
		reqCtx, finishRequest := r.gate.WithCancelContext(r.spec.Context())
		// CP1 (Pre-Generation): park before auto-compaction and route resolution
		// so resuming after sleep refreshes provider auth/tokens.
		if err := r.waitIfPaused(reqCtx); err != nil {
			finishRequest()
			r.events.Emit(&Event{Type: EventTypeText, Content: "[Turn canceled]", Phase: TurnPhaseCanceled, Detail: "context canceled", End: true})
			return failedTurn("context canceled", "canceled", TurnPhaseCanceled)
		}
		ctx := tool.WithSecurityContext(reqCtx, r.spec.SecurityContext())
		if localExec, ok := unwrapExecutor(r.spec.ActiveExecutor()).(*executor.LocalExecutor); ok {
			if env := localExec.Env(); len(env) > 0 {
				ctx = tool.WithEnv(ctx, env)
			}
		}
		r.events.SetContext(turnID, "")
		r.resolveLazyMode(ctx, contextSize)
		history, lastUserIndex, version := r.sess.Snapshot()
		toolsForContext := r.tools.InfoForContext(ctx)
		policyProviderKey, policyModelID, policyRetention := r.modelRegistry.ActiveReasoningRetention()
		effectiveForCompaction := session.PrepareMessagesForModel(history, lastUserIndex, policyRetention, policyProviderKey, policyModelID)
		if triggerTokens > 0 && version != lastCompactedVersion && hasCompactableWork(history, lastUserIndex) && r.tokenEstimator(effectiveForCompaction, toolsForContext) >= triggerTokens {
			r.setPauseActivity("compacting context")
			err := r.runCompaction(ctx, false)
			r.setPauseActivity("")
			if err != nil {
				if ctx.Err() != nil {
					finishRequest()
					r.events.Emit(&Event{Type: EventTypeText, Content: "[Turn canceled]", Phase: TurnPhaseCanceled, Detail: "context canceled", End: true})
					return failedTurn("context canceled", "canceled", TurnPhaseCanceled)
				}
				logger.Error("Automatic context compaction failed; continuing without compaction", "error", err)
				r.events.Emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCompacting, Content: "[Auto-compaction skipped: " + err.Error() + "]"})
				lastCompactedVersion = version
			} else {
				_, _, lastCompactedVersion = r.sess.Snapshot()
			}
		}
		generationID := uuid.NewString()
		r.events.SetContext(turnID, generationID)
		r.events.Emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateStarted})
		activeProviderKey, providerCfg, activeModel := r.modelRegistry.ActiveRouteIdentity()

		if providerCfg == nil {
			logger.Error("Active provider is not configured")
			finishRequest()
			r.events.Emit(&Event{Type: EventTypeText, Content: "[Error: active provider is not configured]", Phase: TurnPhaseFailed, GenerationState: GenerationStateFailed, End: true})
			return failedTurn("active provider is not configured", "generation_failed", TurnPhaseFailed)
		}

		providerConfig := *providerCfg
		activeRetention, retentionErr := providerConfig.ResolveReasoningRetention(activeModel)
		if retentionErr != nil {
			logger.Warn("Invalid reasoning retention policy; defaulting to full-history", "provider", activeProviderKey, "model", activeModel, "error", retentionErr)
			activeRetention = provider.ReasoningRetentionFullHistory
		}
		r.setPauseActivity("resolving route")
		providerType, _ := provider.Index.Get(providerConfig.Type)
		apiKey, baseURL, headers, resolveErr := provider.ResolveInferenceRoute(providerType, &providerConfig)
		if resolveErr != nil {
			r.setPauseActivity("")
			logger.Error("Provider inference resolution failed", "model", activeModel, "error", resolveErr)
			finishRequest()
			detail := resolveErr.Error()
			r.events.Emit(&Event{Type: EventTypeText, Content: "[Error: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, GenerationState: GenerationStateFailed, End: true})
			return failedTurn(detail, "generation_failed", TurnPhaseFailed)
		}
		llm := provider.NewCustomOpenAILLM(apiKey, baseURL, activeModel, headers)
		r.setPauseActivity("streaming response")
		r.events.Emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseConnecting})
		activity := newInferenceActivity()
		providerUnavailable := &atomic.Bool{}
		monitorStop := make(chan struct{})
		monitorExited := make(chan struct{})
		go func() {
			defer close(monitorExited)
			r.monitorInference(ctx, monitorStop, activity, &providerConfig, func(event *Event) {
				if event != nil && event.Phase == TurnPhaseProviderUnavailable {
					providerUnavailable.Store(true)
				}
				r.events.Emit(event)
			})
		}()

		history, lastUserIndex, _ = r.sess.Snapshot()
		outgoingHistory := session.PrepareMessagesForModel(history, lastUserIndex, activeRetention, activeProviderKey, activeModel)
		toolsInfo := r.tools.InfoForContext(ctx)
		contextTokens := r.tokenEstimator(outgoingHistory, toolsInfo)
		roundToolResults := pendingToolResults
		reqProgressCtx := provider.WithRequestProgress(ctx, func(stage provider.RequestStage, contentBytes int64) {
			activity.touch()
			switch stage {
			case provider.RequestStageSending:
				r.events.Emit(&Event{
					Type:   EventTypeOperation,
					Phase:  TurnPhaseSendingRequest,
					Detail: formatSendingDetail(roundToolResults, contentBytes),
				})
			case provider.RequestStageWaitingResponse:
				r.events.Emit(&Event{
					Type:   EventTypeOperation,
					Phase:  TurnPhaseEvaluatingContext,
					Detail: formatTokenCount(contextTokens),
				})
			}
		})
		genCtx, cancelGen := context.WithCancelCause(reqProgressCtx)
		var streamMu sync.Mutex
		streamingStarted := false
		var lastTokenAt time.Time
		streamPolicy := stallPolicyFor(r.stallPolicies, StallClassStreaming)
		streamWatchStop := make(chan struct{})
		streamWatchDone := make(chan struct{})
		if streamPolicy.Action == StallActionCancelRequest && streamPolicy.CheckAfter > 0 {
			streamTimeout := streamPolicy.CheckAfter
			go func() {
				defer close(streamWatchDone)
				checkInterval := streamTimeout / 4
				if checkInterval > 250*time.Millisecond {
					checkInterval = 250 * time.Millisecond
				}
				if checkInterval < 10*time.Millisecond {
					checkInterval = 10 * time.Millisecond
				}
				ticker := time.NewTicker(checkInterval)
				defer ticker.Stop()
				for {
					select {
					case <-streamWatchStop:
						return
					case <-genCtx.Done():
						return
					case <-ticker.C:
						streamMu.Lock()
						started := streamingStarted
						last := lastTokenAt
						streamMu.Unlock()
						if started && !last.IsZero() && time.Since(last) >= streamTimeout {
							cancelGen(fmt.Errorf("model stream stalled with no tokens for %s", streamTimeout.Round(time.Millisecond)))
							return
						}
					}
				}
			}()
		} else {
			close(streamWatchDone)
		}

		completion, err := llm.GenerateChat(genCtx, outgoingHistory,
			llms.WithTools(toolsInfo),
			llms.WithStreamingFunc(func(ctx context.Context, chunk []byte) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				text := string(chunk)
				contentType, _ := ctx.Value(provider.StreamContextKey).(provider.StreamContentType)
				if contentType == provider.StreamContentTypeText {
					fullResponse += text
				}
				eventType := EventTypeText
				phase := TurnPhaseStreamingText
				detail := ""
				switch contentType {
				case provider.StreamContentTypeToolCall:
					eventType = EventTypeToolCallRequest
					phase = TurnPhaseStreamingToolCall
					if info, ok := ctx.Value(provider.StreamToolCallKey).(provider.StreamToolCallInfo); ok {
						detail = info.Name
					}
				case provider.StreamContentTypeReasoning:
					eventType = EventTypeReasoning
					phase = TurnPhaseStreamingReasoning
				}
				if len(chunk) > 0 {
					streamMu.Lock()
					streamingStarted = true
					lastTokenAt = time.Now()
					streamMu.Unlock()
				}
				activity.touch()
				r.events.Emit(&Event{Type: eventType, Content: text, Phase: phase, Detail: detail})
				return nil
			}),
		)
		close(streamWatchStop)
		<-streamWatchDone
		streamStallCause := context.Cause(genCtx)
		cancelGen(nil)
		close(monitorStop)
		<-monitorExited
		r.setPauseActivity("")

		if err != nil {
			streamStalled := streamStallCause != nil && ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, streamStallCause))
			if streamStalled {
				err = streamStallCause
			}
			logger.Error("Model generation failed", "model", activeModel, "error", err)
			phase := TurnPhaseFailed
			content := fmt.Sprintf("[Error: %s]", err)
			detail := err.Error()
			if !streamStalled && errors.Is(err, context.Canceled) {
				phase = TurnPhaseCanceled
				content = "[Turn canceled]"
				detail = "context canceled"
				if fullResponse != "" {
					fullResponse += r.sess.UnfinishedToken()
					r.sess.Append(session.TextMessage(session.RoleAssistant, fullResponse))
				}
			}
			generationState := GenerationStateFailed
			failureCode := "generation_failed"
			if streamStalled {
				failureCode = "stream_stalled"
			} else if phase == TurnPhaseCanceled {
				generationState, failureCode = GenerationStateCanceled, "canceled"
			} else if isContextWindowDepletion(detail) {
				failureCode = "context_window_deplete"
			} else if providerUnavailable.Load() {
				failureCode = "provider_unavailable"
			}
			r.events.Emit(&Event{Type: EventTypeText, Content: content, Phase: phase, Detail: detail, GenerationState: generationState, End: true})
			finishRequest()
			return failedTurn(detail, failureCode, phase)
		}
		if completion == nil || len(completion.Choices) == 0 || completion.Choices[0] == nil {
			logger.Error("Model returned no choices", "model", activeModel)
			r.events.Emit(&Event{Type: EventTypeText, Content: "[Error: model returned no choices]", Phase: TurnPhaseFailed, Detail: "model returned no choices", GenerationState: GenerationStateFailed, End: true})
			finishRequest()
			return failedTurn("model returned no choices", "generation_failed", TurnPhaseFailed)
		}

		choice := completion.Choices[0]
		if choice.StopReason == "length" || choice.StopReason == "content_filter" {
			detail := fmt.Sprintf("Provider stopped with finish reason %q; no tools executed. Retry with a smaller request or adjust provider limits.", choice.StopReason)
			logger.Error("Incomplete model response", "model", activeModel, "finish_reason", choice.StopReason)
			r.events.Emit(&Event{Type: EventTypeText, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, GenerationState: GenerationStateIncomplete, End: true})
			finishRequest()
			failureCode := "generation_failed"
			if choice.StopReason == "length" {
				failureCode = "context_window_deplete"
			}
			return failedTurn(detail, failureCode, TurnPhaseFailed)
		}
		if err := r.validateToolCalls(choice); err != nil {
			recoveryAttempts++
			logger.Error("Invalid model tool call", "model", activeModel, "finish_reason", choice.StopReason, "attempt", recoveryAttempts, "error", err)
			detail := fmt.Sprintf("Invalid tool call: %s", err)
			if recoveryAttempts > 2 {
				r.events.Emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "; correction limit reached]", Phase: TurnPhaseFailed, Detail: detail + "; correction limit reached", GenerationState: GenerationStateFailed, End: true})
				finishRequest()
				return failedTurn(detail+"; correction limit reached", "generation_failed", TurnPhaseFailed)
			}
			r.events.Emit(&Event{Type: EventTypeError, Content: fmt.Sprintf("[%s; requesting correction %d/2]", detail, recoveryAttempts), Detail: detail, GenerationState: GenerationStateFailed})
			r.sess.Append(session.TextMessage(session.RoleUser, "Your previous response could not be used: "+err.Error()+". Return a complete structured tool call using the supplied tools, with a function name and JSON object arguments. Do not output arguments alone as text. No tools from that response were executed."))
			finishRequest()
			continue
		}
		if len(choice.ToolCalls) > 0 {
			toolGenerations++
			if maxToolGenerations > 0 && toolGenerations > maxToolGenerations {
				detail := fmt.Sprintf("tool generation limit exceeded (%d)", maxToolGenerations)
				r.events.Emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, GenerationState: GenerationStateFailed, End: true})
				finishRequest()
				return failedTurn(detail, "infinite_loop", TurnPhaseFailed)
			}
			if repeated := repeatedToolCallSignature(choice.ToolCalls, consecutiveSignatures); repeated != "" {
				detail := fmt.Sprintf("tool call %s repeated in three consecutive generations", repeated)
				r.events.Emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, GenerationState: GenerationStateFailed, End: true})
				finishRequest()
				return failedTurn(detail, "infinite_loop", TurnPhaseFailed)
			}
		}
		r.events.Emit(&Event{Type: EventTypeOperation, GenerationState: GenerationStateSucceeded})
		if len(choice.ToolCalls) > 0 {
			// CP2 (Post-Stream / Pre-Tool-Batch): park BEFORE appending
			// assistant(tool_calls) to sess so history never holds dangling
			// tool calls while paused or if canceled while paused.
			if err := r.waitIfPaused(reqCtx); err != nil {
				if choice.Content != "" {
					r.sess.Append(session.TextMessage(session.RoleAssistant, choice.Content))
				}
				finishRequest()
				r.events.Emit(&Event{Type: EventTypeText, Content: "[Turn canceled]", Phase: TurnPhaseCanceled, Detail: "context canceled", End: true})
				return failedTurn("context canceled", "canceled", TurnPhaseCanceled)
			}
			r.beginToolBatch()
		}
		assistant := session.Message{Role: session.RoleAssistant}
		if choice.ReasoningContent != "" && activeRetention != provider.ReasoningRetentionDiscarded {
			assistant.Parts = append(assistant.Parts, session.ReasoningPart{
				Text:     choice.ReasoningContent,
				Provider: activeProviderKey,
				Model:    activeModel,
			})
		}
		if choice.Content != "" {
			assistant.Parts = append(assistant.Parts, session.TextPart{Text: choice.Content})
		}
		for _, call := range choice.ToolCalls {
			tc := session.ToolCallPart{
				ID:   call.ID,
				Type: call.Type,
			}
			if call.FunctionCall != nil {
				tc.Name = call.FunctionCall.Name
				tc.Arguments = call.FunctionCall.Arguments
			}
			assistant.Parts = append(assistant.Parts, tc)
		}
		if len(assistant.Parts) > 0 {
			r.sess.Append(assistant)
		}
		if len(choice.ToolCalls) == 0 {
			r.flushPendingSystemNotices()
			r.events.Emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCompleted, End: true})
			finishRequest()
			outcome.FinalOutput = choice.Content
			return outcome
		}
		failedTools := false
		allBackgroundedCalls := len(choice.ToolCalls) > 0
		backgroundedSubagents := 0
		backgroundedBash := 0
		for _, call := range choice.ToolCalls {
			toolName := call.FunctionCall.Name
			r.setPauseActivity("running tool: " + toolName)
			intent := fmt.Sprintf("Use tool %q", toolName)
			if registeredTool, ok := r.tools.Get(toolName); ok {
				intent = registeredTool.Describe(ctx, call.FunctionCall.Arguments)
			}
			callEvent := &ToolCallEvent{CallID: call.ID, Name: toolName, Arguments: call.FunctionCall.Arguments, Intent: intent, State: ToolCallStateStarted}
			r.events.Emit(&Event{Type: EventTypeToolCallResponse, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: callEvent})
			var toolResult string
			var toolDisplay *tool.DisplayData
			meta := &toolOutcomeMeta{}
			toolErr := ctx.Err()
			if toolErr == nil {
				toolCtx := WithToolOutcomeMeta(WithToolCallID(ctx, call.ID), meta)
				toolResult, toolDisplay, toolErr = r.tools.UseWithOutcome(toolCtx, toolName, call.FunctionCall.Arguments)
			} else {
				encoded, _ := json.Marshal(map[string]string{"status": "error", "error": "tool skipped: " + toolErr.Error()})
				toolResult = string(encoded)
			}
			if toolErr != nil {
				failedTools = true
				logger.Error("Tool execution failed", "tool", toolName, "call_id", call.ID, "error", toolErr)
				toolOutcome := *callEvent
				toolOutcome.State = ToolCallStateFailed
				if errors.Is(toolErr, context.Canceled) {
					toolOutcome.State = ToolCallStateCanceled
				}
				toolOutcome.Result = toolResult
				toolOutcome.Error = toolErr.Error()
				toolOutcome.Display = toolDisplay
				meta.applyTo(&toolOutcome)
				r.events.Emit(&Event{Type: EventTypeError, Phase: TurnPhaseExecutingTool, Detail: toolErr.Error(), ToolCall: &toolOutcome})
			} else {
				toolOutcome := *callEvent
				toolOutcome.State = ToolCallStateSucceeded
				toolOutcome.Result = toolResult
				toolOutcome.Display = toolDisplay
				meta.applyTo(&toolOutcome)
				r.events.Emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseExecutingTool, Detail: toolName, ToolCall: &toolOutcome})
			}
			if toolErr != nil {
				allBackgroundedCalls = false
			} else {
				switch toolName {
				case "subagent_spawn", "subagent_send":
					var response struct {
						Status string `json:"status"`
					}
					if json.Unmarshal([]byte(toolResult), &response) == nil && (response.Status == "spawned" || response.Status == "sent") {
						backgroundedSubagents++
					} else {
						allBackgroundedCalls = false
					}
				case "bash":
					var response struct {
						Background bool   `json:"background"`
						State      string `json:"state"`
					}
					if json.Unmarshal([]byte(toolResult), &response) == nil && response.Background && response.State == "running" {
						backgroundedBash++
					} else {
						allBackgroundedCalls = false
					}
				default:
					allBackgroundedCalls = false
				}
			}
			r.sess.Append(session.Message{
				Role:  session.RoleTool,
				Parts: []session.Part{session.ToolResultPart{ToolCallID: call.ID, Name: toolName, Content: toolResult}},
			})
		}
		r.setPauseActivity("")
		r.finishToolBatchAndFlush()
		if ctx.Err() != nil {
			detail := ctx.Err().Error()
			finishRequest()
			r.events.Emit(&Event{Type: EventTypeError, Content: "[Turn canceled: " + detail + "]", Phase: TurnPhaseCanceled, Detail: detail, End: true})
			return failedTurn(detail, "canceled", TurnPhaseCanceled)
		}
		finishRequest()
		if failedTools {
			toolFailureAttempts++
		} else {
			toolFailureAttempts = 0
		}
		if toolFailureAttempts >= 3 {
			detail := "Tools failed in three consecutive responses; stopping to prevent an error loop. Check the tool errors above before retrying."
			logger.Error("Tool recovery limit reached", "model", activeModel)
			r.events.Emit(&Event{Type: EventTypeError, Content: "[Turn failed: " + detail + "]", Phase: TurnPhaseFailed, Detail: detail, End: true})
			return failedTurn(detail, "generation_failed", TurnPhaseFailed)
		}
		if allBackgroundedCalls && !failedTools {
			waitNotice := "[Background tasks running; waiting for completion notification.]"
			switch {
			case backgroundedSubagents > 0 && backgroundedBash == 0:
				waitNotice = "[Subagent running in background; waiting for completion notification.]"
			case backgroundedBash > 0 && backgroundedSubagents == 0:
				waitNotice = "[Background bash command running; waiting for completion notification.]"
			}
			r.sess.Append(session.TextMessage(session.RoleAssistant, waitNotice))
			r.events.Emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCompleted, End: true})
			return outcome
		}
		pendingToolResults = len(choice.ToolCalls)
		r.events.Emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseWaitingForModel})
	}
}

func formatSendingDetail(toolResults int, contentBytes int64) string {
	label := "prompt"
	if toolResults == 1 {
		label = "tool result"
	} else if toolResults > 1 {
		label = fmt.Sprintf("%d tool results", toolResults)
	}
	if contentBytes <= 0 {
		return label
	}
	return fmt.Sprintf("%s (%s)", label, formatByteSize(contentBytes))
}

func formatByteSize(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	case n >= 1024:
		if n >= 10*1024 {
			return fmt.Sprintf("%d KB", (n+512)/1024)
		}
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatTokenCount(tokens int) string {
	switch {
	case tokens >= 10000:
		return fmt.Sprintf("%dk tok", (tokens+500)/1000)
	case tokens >= 1000:
		return fmt.Sprintf("%.1fk tok", float64(tokens)/1000)
	default:
		return fmt.Sprintf("%d tok", tokens)
	}
}

func failedTurn(detail, code string, phase TurnPhase) TurnOutcome {
	return TurnOutcome{Status: "failure", Error: detail, FailureCode: code, Phase: phase}
}

func isContextWindowDepletion(message string) bool {
	message = strings.ToLower(message)
	for _, marker := range []string{"context_length_exceeded", "maximum context length", "context window", "prompt is too long"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func repeatedToolCallSignature(calls []llms.ToolCall, consecutive map[string]int) string {
	current := make(map[string]bool)
	for _, call := range calls {
		if call.FunctionCall == nil || call.FunctionCall.Name == "subagent_inspect" || call.FunctionCall.Name == "bash_inspect" {
			continue
		}
		arguments := call.FunctionCall.Arguments
		var value any
		if json.Unmarshal([]byte(arguments), &value) == nil {
			if canonical, err := json.Marshal(value); err == nil {
				arguments = string(canonical)
			}
		}
		current[call.FunctionCall.Name+":"+arguments] = true
	}
	for signature := range consecutive {
		if !current[signature] {
			delete(consecutive, signature)
		}
	}
	for signature := range current {
		consecutive[signature]++
		if consecutive[signature] >= 3 {
			return signature
		}
	}
	return ""
}

func (r *turnRunner) CompactConversation() {
	ctx, cleanup := r.gate.WithCancelContext(r.spec.Context())
	defer cleanup()
	_ = r.runCompaction(ctx, true)
}

func (r *turnRunner) runCompaction(ctx context.Context, endTurn bool) error {
	// Pre-check the compaction anchor so the "Nothing to compact" phases are
	// decided before any compactor is selected. Session.Compact re-snapshots
	// the history and guards its rewrite with its own version check.
	history, lastUserIndex, _ := r.sess.Snapshot()
	if lastUserIndex <= 0 || lastUserIndex >= len(history) || history[lastUserIndex].Role != session.RoleUser {
		r.emitCompactionEnd(TurnPhaseCompacted, "[Nothing to compact]", "no tracked user prompt", endTurn)
		return nil
	}
	_, input, err := session.SegmentConversation(history, lastUserIndex)
	if err != nil {
		if endTurn {
			r.emitCompactionEnd(TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error(), true)
		}
		return err
	}
	if len(input.BeforeLastUser) == 0 && len(input.AfterLastUser) == 0 {
		r.emitCompactionEnd(TurnPhaseCompacted, "[Nothing to compact]", "no messages to summarize", endTurn)
		return nil
	}

	providerConfig, model, unlockRoute := r.modelRegistry.SnapshotActiveRoute()
	compactor := r.compactor
	useDefaultCompactor := compactor == nil
	unlockRoute()
	if compactor == nil {
		if providerConfig == nil {
			err = errors.New("active provider is not configured")
		} else {
			compactor = newLLMConversationCompactor(*providerConfig, model)
		}
	}
	if err != nil {
		if endTurn {
			r.emitCompactionEnd(TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error(), true)
		}
		return err
	}

	activity := newInferenceActivity()
	progress := func(stage session.CompactionStage) {
		activity.touch()
		detail := string(stage)
		content := "[Compacting recent work]"
		if stage == session.CompactionStagePriorContext {
			content = "[Compacting prior context]"
		}
		r.events.Emit(&Event{Type: EventTypeOperation, Content: content, Phase: TurnPhaseCompacting, Detail: detail})
	}
	monitorStop := make(chan struct{})
	monitorExited := make(chan struct{})
	if useDefaultCompactor && providerConfig != nil {
		go func() {
			defer close(monitorExited)
			r.MonitorInference(ctx, monitorStop, activity, providerConfig)
		}()
	} else {
		close(monitorExited)
	}
	err = r.sess.Compact(ctx, compactor, progress)
	close(monitorStop)
	<-monitorExited
	if err != nil {
		if endTurn {
			phase, content := TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]"
			if errors.Is(err, context.Canceled) {
				phase, content = TurnPhaseCanceled, "[Compaction canceled]"
			}
			r.emitCompactionEnd(phase, content, err.Error(), true)
		}
		return err
	}
	r.emitCompactionEnd(TurnPhaseCompacted, "[Conversation compacted]", "", endTurn)
	return nil
}

func (r *turnRunner) emitCompactionEnd(phase TurnPhase, content, detail string, endTurn bool) {
	typeOfEvent := EventTypeOperation
	if phase == TurnPhaseFailed || phase == TurnPhaseCanceled {
		typeOfEvent = EventTypeError
	}
	r.events.Emit(&Event{Type: typeOfEvent, Content: content, Phase: phase, Detail: detail, End: endTurn})
}

func (r *turnRunner) validateToolCalls(choice *llms.ContentChoice) error {
	if len(choice.ToolCalls) == 0 {
		if choice.StopReason == "tool_calls" || choice.StopReason == "function_call" {
			return errors.New("provider reported a tool call but supplied no structured calls")
		}
		if r.isToolArgumentText(choice.Content) {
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
		if _, ok := r.tools.Get(call.FunctionCall.Name); !ok {
			lower := strings.ToLower(call.FunctionCall.Name)
			if _, ok := r.tools.Get(lower); !ok {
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

func (r *turnRunner) isToolArgumentText(content string) bool {
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(content), &args) != nil || len(args) == 0 {
		return false
	}
	for _, info := range r.tools.Info() {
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

func (r *turnRunner) resolveMentionedSkills(prompt string) []string {
	if r.spec == nil {
		return nil
	}
	skills := r.spec.Skills()
	names := tool.ExtractSkillMentions(prompt, skills)
	if len(names) == 0 {
		return nil
	}
	baseCtx := r.spec.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	secCtx := tool.WithSecurityContext(baseCtx, r.spec.SecurityContext())
	var extraParts []string
	for _, name := range names {
		skillInfo, ok := skills[name]
		if !ok {
			continue
		}
		if err := tool.CheckCommandPermission(secCtx, "skill", name); err != nil {
			if r.events != nil {
				r.events.Emit(&Event{
					Type:    EventTypeOperation,
					Phase:   TurnPhaseConnecting,
					Content: fmt.Sprintf("Skipped skill @%s: %s", name, err.Error()),
				})
			}
			continue
		}
		formatted, err := tool.FormatSkillContent(skillInfo)
		if err != nil {
			if r.events != nil {
				r.events.Emit(&Event{
					Type:    EventTypeOperation,
					Phase:   TurnPhaseConnecting,
					Content: fmt.Sprintf("Skipped skill @%s: %s", name, err.Error()),
				})
			}
			continue
		}
		extraParts = append(extraParts, "\n\n"+formatted)
		if r.events != nil {
			r.events.Emit(&Event{
				Type:    EventTypeOperation,
				Phase:   TurnPhaseConnecting,
				Content: fmt.Sprintf("Included skill @%s", name),
			})
		}
	}
	return extraParts
}
