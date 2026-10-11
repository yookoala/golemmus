package agent

import (
	"context"
	"errors"
	"log/slog"

	"github.com/tmc/langchaingo/llms"
)

// CompactionService orchestrates one compaction run: it captures the history,
// the last-user index, and the mutation version in one snapshot, segments and
// summarizes outside every history lock, validates the assembled history,
// rechecks cancellation, and then compares-and-replaces the version it
// captured. A failed, canceled, stale, or invalid run leaves the history, the
// last-user index, and the version untouched and publishes nothing; a
// successful run publishes the replacement through the history owner before the
// service reports success, because Replace publishes the committed mutation as
// part of the replacement.
//
// It is not an agent loop and not a workflow engine: it runs the one compaction
// sequence the compact command has always run, and it reaches only the values
// and seams its caller supplies. It acquires no operation boundary of its own
// (the caller passes the context of the handle it already holds and releases
// the boundary itself), installs no model, and holds no pointer back to the
// Agent, no database, and no UI state. The summarization strategy stays in
// ConversationCompactor: the service selects and runs a compactor, it never
// summarizes or segments a conversation itself.
type CompactionService struct {
	// monitor is the per-agent monitor runtime the service starts its one
	// scoped monitor on. Like the agent's compaction path before it, the
	// service monitors only the default LLM compactor: an injected compactor
	// is the caller's own strategy and is not watched.
	monitor *ActivityMonitor

	// compactor is the injected strategy the agent was composed with, or nil
	// when the agent runs on the default LLM compactor, which the service
	// builds per run from the caller's committed model snapshot.
	compactor ConversationCompactor

	// logger reports the failures the terminal event describes but cannot
	// carry in full.
	logger *slog.Logger
}

// newCompactionService composes the compaction orchestrator for an agent. The
// monitor runtime, the injected compactor (nil means the default), and the
// logger are the resolved values the agent runs on; the history owner, the
// model snapshot, the monitor timings, and the scoped emitter are supplied per
// run by the caller that owns the operation boundary.
func newCompactionService(monitor *ActivityMonitor, compactor ConversationCompactor, logger *slog.Logger) *CompactionService {
	if monitor == nil {
		panic("agent: newCompactionService requires an activity monitor")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &CompactionService{monitor: monitor, compactor: compactor, logger: logger}
}

// CompactionHistory is the history view a compaction run works on: the cloned
// snapshot it segments together with the last-user index and mutation version
// it compares-and-replaces against, and the compare-and-replace that commits
// the assembled result. ConversationHistory is the production implementation
// and satisfies the seam directly. The service never holds the owner's slice
// and mutates the history through no other path.
type CompactionHistory interface {
	// Snapshot returns the messages to segment, together with the owner's
	// last-user index and mutation version.
	Snapshot() ([]llms.MessageContent, int, uint64)
	// Replace installs the assembled history only when the expected version
	// still matches, and publishes the committed mutation.
	Replace(expectedVersion uint64, messages []llms.MessageContent, lastUserIndex int) error
}

// CompactionRequest is everything one compaction run works on, supplied by the
// caller that owns the operation boundary.
type CompactionRequest struct {
	// History is the conversation to compact and the owner the replacement
	// commits through.
	History CompactionHistory

	// Model is the committed model snapshot the default compactor summarizes
	// with and the monitor probes, read by the caller while it holds the
	// boundary, so no switch can commit underneath the run.
	Model modelRuntimeSnapshot

	// Monitor is the definition-policy timing set the default compactor's
	// monitor runs on.
	Monitor TurnMonitorOptions

	// Emitter is the compact operation's scoped emitter: every progress and
	// terminal event carries that operation's attribution.
	Emitter EventEmitter
}

// CompactionOutcome is the one terminal outcome a compaction run reached. It
// reports the same phase and detail the run's one terminal event published, so
// what the run says and what it did cannot diverge.
type CompactionOutcome struct {
	// Phase is the terminal phase: compacted (including a nothing-to-compact
	// no-op), failed, or canceled.
	Phase TurnPhase

	// Detail is the terminal event's detail: the failure or cancellation
	// reason, the no-op reason, or empty for a completed compaction.
	Detail string
}

// Compact runs one compaction on the request's history and returns its terminal
// outcome. The context is the operation context the caller acquired; Compact
// does not acquire or release the boundary, does not install a model, and does
// not wait for anything outside the run.
//
// The run captures the history, index, and version, segments the conversation,
// and hands the segments to the compactor while holding no history lock. It
// validates the assembled history, rechecks cancellation before committing, and
// then compares-and-replaces the captured version; a conversation that moved on
// while the compactor ran is reported and left untouched. Progress and the one
// terminal event publish through the request's scoped emitter.
func (s *CompactionService) Compact(ctx context.Context, request CompactionRequest) CompactionOutcome {
	history, lastUserIndex, version := request.History.Snapshot()
	if lastUserIndex <= 0 || lastUserIndex >= len(history) || history[lastUserIndex].Role != llms.ChatMessageTypeHuman {
		return s.end(request.Emitter, TurnPhaseCompacted, "[Nothing to compact]", "no tracked user prompt")
	}
	originalSystem, input, err := segmentConversation(history, lastUserIndex)
	if err != nil {
		return s.end(request.Emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
	}
	if len(input.BeforeLastUser) == 0 && len(input.AfterLastUser) == 0 {
		return s.end(request.Emitter, TurnPhaseCompacted, "[Nothing to compact]", "no messages to summarize")
	}

	// Compaction runs on the committed model snapshot the caller read, the
	// same value a generation runs on: a copied provider configuration this
	// run owns and the model ID it summarizes with. It never reads the
	// controller's live state.
	snapshot := request.Model
	compactor := s.compactor
	providerConfig := snapshot.ProviderCfg
	useDefaultCompactor := compactor == nil
	if compactor == nil {
		if providerConfig == nil {
			err = errors.New("active provider is not configured")
		} else {
			compactor = newLLMConversationCompactor(*providerConfig, snapshot.ModelID)
		}
	}
	if err != nil {
		return s.end(request.Emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
	}

	activity := newInferenceActivity()
	input.Progress = func(stage CompactionStage) {
		activity.touch()
		detail := string(stage)
		content := "[Compacting recent work]"
		if stage == CompactionStagePriorContext {
			content = "[Compacting prior context]"
		}
		request.Emitter.emit(&Event{Type: EventTypeOperation, Content: content, Phase: TurnPhaseCompacting, Detail: detail})
	}
	var monitor *MonitoredOperation
	if useDefaultCompactor && providerConfig != nil {
		monitor = s.monitor.Start(ctx, request.Monitor, *providerConfig, activity, request.Emitter)
	}
	result, err := compactor.Compact(ctx, input)
	if monitor != nil {
		monitor.Stop()
		monitor.Wait()
	}
	// The cancellation check after the compactor returns is what turns a
	// canceled run that still produced a result into a canceled outcome.
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		phase, content := TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]"
		if errors.Is(err, context.Canceled) {
			phase, content = TurnPhaseCanceled, "[Compaction canceled]"
			s.logger.Debug("Compaction canceled", "error", err)
		} else {
			s.logger.Error("Compaction failed", "error", err)
		}
		return s.end(request.Emitter, phase, content, err.Error())
	}

	compacted, compactedLastUserIndex, err := assembleCompactedHistory(originalSystem, input, result)
	if err != nil {
		s.logger.Error("Compaction result rejected", "error", err)
		return s.end(request.Emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
	}
	// The recheck before the replacement is what keeps a run that was canceled
	// after its compactor finished from committing a stale result.
	if ctx.Err() != nil {
		err = ctx.Err()
		s.logger.Debug("Compaction canceled before replacement", "error", err)
		return s.end(request.Emitter, TurnPhaseCanceled, "[Compaction canceled]", err.Error())
	}

	// The replacement is a compare-and-replace against the version the
	// compaction read. A conversation that moved on while the compactor ran is
	// reported and left untouched.
	if err := request.History.Replace(version, compacted, compactedLastUserIndex); err != nil {
		if errors.Is(err, ErrHistoryVersionConflict) {
			err = errors.New("conversation changed while compaction was running")
		}
		s.logger.Error("Compaction replacement rejected", "error", err)
		return s.end(request.Emitter, TurnPhaseFailed, "[Compaction failed: "+err.Error()+"]", err.Error())
	}
	return s.end(request.Emitter, TurnPhaseCompacted, "[Conversation compacted]", "")
}

// end publishes the run's one terminal event and reports the matching outcome.
// A failed or canceled terminal is an error event; a compacted terminal,
// including a nothing-to-compact no-op, is an operation event.
func (s *CompactionService) end(emitter EventEmitter, phase TurnPhase, content, detail string) CompactionOutcome {
	typeOfEvent := EventTypeOperation
	if phase == TurnPhaseFailed || phase == TurnPhaseCanceled {
		typeOfEvent = EventTypeError
	}
	emitter.emit(&Event{Type: typeOfEvent, Content: content, Phase: phase, Detail: detail, End: true})
	return CompactionOutcome{Phase: phase, Detail: detail}
}
