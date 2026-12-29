package agent

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// modelCommand implements the /models command: discovery, selection ordering,
// deferred switching. It plugs into Agent's generic operation gate.
type modelCommand struct {
	a          *Agent
	mu         sync.Mutex // was modelSelectionMu
	dispatchMu sync.Mutex // was modelSelectionDispatchMu
	order      uint64     // was modelSelectionOrder
	nextOrder  uint64     // was nextModelSelectionOrder
	results    map[uint64]modelSelectionCompletion
}

func newModelCommand(a *Agent) *modelCommand {
	return &modelCommand{
		a:         a,
		nextOrder: 1,
		results:   make(map[uint64]modelSelectionCompletion),
	}
}

type pendingModelSwitch struct {
	RequestID string
	Model     ModelInfo
}

type modelSelectionState struct {
	Targets []modelSelectionTarget `json:"targets"`
}

type modelSelectionTarget struct {
	OptionID string    `json:"option_id"`
	Model    ModelInfo `json:"model"`
	Disabled bool      `json:"disabled,omitempty"`
}

type modelSelectionCompletion struct {
	request *Request
	model   *ModelInfo
	status  CommandStatus
	code    string
	message string
}

func (mc *modelCommand) isFinalizedModelSelection(request *Request) bool {
	if request == nil || request.Kind != RequestKindCommand || request.Command == nil || request.Command.Name != CommandModel {
		return false
	}
	command := request.Command
	return len(command.Continuation) != 0 && command.Result != nil && !command.Result.Cancelled
}

func (mc *modelCommand) sendFinalizedModelSelection(request *Request) error {
	a := mc.a
	return a.gate.TrackCommandSend(func() error {
		request.modelSelectionOrder = mc.reserveModelSelectionOrder()
		request.modelSelectionTracked = true
		if err := a.commands.EnqueueTracked(request); err != nil {
			request.modelSelectionTracked = false
			return err
		}
		return nil
	})
}

func (mc *modelCommand) resolveSelection(request *Request) {
	if request == nil || !request.modelSelectionTracked {
		return
	}
	request.modelSelectionTracked = false
	mc.a.gate.ResolveTrackedCommand()
}

func (mc *modelCommand) rejectModelSelection(request *Request, status CommandStatus, code, message string) {
	if request.modelSelectionOrder != 0 {
		mc.completeModelSelection(request, nil, status, code, message)
		return
	}
	mc.a.emitCommandEvent(request, status, code, message)
}

func (mc *modelCommand) Name() CommandName { return CommandModel }

func (mc *modelCommand) Description() string { return "Show or switch the active model" }

func (mc *modelCommand) Handle(request *Request) {
	a := mc.a
	command := request.Command
	if len(command.Continuation) == 0 {
		if command.Result != nil {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_result", "selection result requires continuation metadata")
			return
		}
		if len(command.Arguments) != 0 && len(command.Arguments) != 2 {
			a.emitCommandEvent(request, CommandStatusRejected, "invalid_arguments", "usage: /models [provider model]")
			return
		}
		if len(command.Arguments) == 2 {
			request.modelSelectionOrder = mc.reserveModelSelectionOrder()
		}
		mc.startModelDiscovery(request)
		return
	}
	if len(command.Arguments) != 0 || command.Result == nil {
		mc.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "model continuation requires a result and no arguments")
		return
	}
	continuation, err := ParseCommandContinuation(command.Continuation, CommandModel)
	if err != nil {
		mc.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", err.Error())
		return
	}
	if continuation.Correlation != request.ID {
		mc.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "selection continuation does not match this request")
		return
	}
	if err := command.Result.Validate(); err != nil {
		mc.rejectModelSelection(request, CommandStatusRejected, "invalid_result", err.Error())
		return
	}
	if command.Result.Cancelled {
		a.emitCommandEvent(request, CommandStatusCanceled, "", "model selection canceled")
		return
	}
	var state modelSelectionState
	if err := json.Unmarshal(continuation.State, &state); err != nil {
		mc.rejectModelSelection(request, CommandStatusRejected, "invalid_continuation", "model selection state is invalid")
		return
	}
	if request.modelSelectionOrder == 0 {
		request.modelSelectionOrder = mc.reserveModelSelectionOrder()
	}
	mc.startModelSelection(request, state, command.Result.OptionID)
}

func (mc *modelCommand) startModelDiscovery(request *Request) {
	a := mc.a
	if a.commands.TryRunWorker(func() { mc.discoverModelsForCommand(request) }) {
		return
	}
	if !a.gate.IsShuttingDown() {
		a.emitCommandEvent(request, CommandStatusRejected, "busy", "model discovery is busy; try again shortly")
	}
}

func (mc *modelCommand) startModelSelection(request *Request, state modelSelectionState, optionID string) {
	a := mc.a
	var selected *ModelInfo
	for _, target := range state.Targets {
		if target.OptionID == optionID {
			if target.Disabled {
				mc.completeModelSelection(request, nil, CommandStatusRejected, "disabled_option", "selected model option is disabled")
				return
			}
			model := target.Model
			selected = &model
			break
		}
	}
	if selected == nil {
		mc.completeModelSelection(request, nil, CommandStatusRejected, "unknown_option", "selected model option is not available")
		return
	}
	ready := make(chan struct{})
	if a.commands.TryRunWorker(func() {
		<-ready
		defer func() {
			if request.modelSelectionTracked {
				mc.resolveSelection(request)
			}
		}()
		if a.gate.IsShuttingDown() {
			return
		}
		// Validate against the same snapshot the selection popup was built
		// from; switchActiveModel still re-checks the provider live.
		candidates := a.CachedModels()
		if len(candidates) == 0 {
			candidates = a.ListAllModels()
		}
		for _, available := range candidates {
			if available.ProviderKey == selected.ProviderKey && available.ID == selected.ID {
				mc.completeModelSelection(request, &available, CommandStatusAccepted, "", "")
				return
			}
		}
		mc.completeModelSelection(request, nil, CommandStatusRejected, "model_unavailable", "selected model is no longer available")
	}) {
		if request.modelSelectionTracked {
			request.modelSelectionAsync = true
		}
		close(ready)
		return
	}
	if !a.gate.IsShuttingDown() {
		mc.completeModelSelection(request, nil, CommandStatusRejected, "busy", "model selection validation is busy; try again shortly")
	}
}

func (mc *modelCommand) discoverModelsForCommand(request *Request) {
	a := mc.a
	if a.gate.IsShuttingDown() {
		return
	}
	var models []ModelInfo
	if cached := a.CachedModels(); len(cached) > 0 {
		models = cached
		// The cached list may lag the providers; refresh in the background so
		// the next /models serves fresh data. The popup on screen keeps the
		// list it was built from to keep its option IDs stable.
		a.WarmModelsCache()
	} else {
		models = a.RefreshModels()
	}
	if a.gate.IsShuttingDown() {
		return
	}
	if len(request.Command.Arguments) == 2 {
		providerKey, modelID := request.Command.Arguments[0], request.Command.Arguments[1]
		for _, model := range models {
			if model.ProviderKey == providerKey && model.ID == modelID {
				mc.completeModelSelection(request, &model, CommandStatusAccepted, "", "")
				return
			}
		}
		mc.completeModelSelection(request, nil, CommandStatusFailed, "model_unavailable", fmt.Sprintf("model %q is not available for provider %q", modelID, providerKey))
		return
	}
	if len(models) == 0 {
		a.emitCommandEvent(request, CommandStatusFailed, "no_models", "no models are available")
		return
	}
	sorted := append([]ModelInfo(nil), models...)
	sort.Slice(sorted, func(i, j int) bool {
		leftProvider := modelProviderDisplayName(sorted[i])
		rightProvider := modelProviderDisplayName(sorted[j])
		if lp, rp := strings.ToLower(leftProvider), strings.ToLower(rightProvider); lp != rp {
			return lp < rp
		}
		if leftProvider != rightProvider {
			return leftProvider < rightProvider
		}
		if sorted[i].ProviderKey != sorted[j].ProviderKey {
			return sorted[i].ProviderKey < sorted[j].ProviderKey
		}
		if lm, rm := strings.ToLower(sorted[i].ID), strings.ToLower(sorted[j].ID); lm != rm {
			return lm < rm
		}
		return sorted[i].ID < sorted[j].ID
	})
	state := modelSelectionState{Targets: make([]modelSelectionTarget, 0, len(sorted))}
	options := make([]SelectionOption, 0, len(sorted))
	for _, model := range sorted {
		optionID := uuid.NewString()
		state.Targets = append(state.Targets, modelSelectionTarget{OptionID: optionID, Model: model})
		options = append(options, SelectionOption{
			ID:          optionID,
			Label:       modelOptionLabel(model),
			Description: modelOptionDescription(model),
			ProviderKey: model.ProviderKey,
			ModelID:     model.ID,
			Selected:    model.IsActive,
		})
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	continuation, err := (CommandContinuation{
		Version:     CommandContinuationVersion,
		Command:     CommandModel,
		Correlation: request.ID,
		State:       stateJSON,
	}).Marshal()
	if err != nil {
		a.emitCommandEvent(request, CommandStatusFailed, "selection_error", err.Error())
		return
	}
	a.emitCommandEvent(request, CommandStatusAccepted, "selection_required", "choose a model")
	a.emitStandaloneEvent(&Event{
		Kind: EventKindSelection,
		Selection: &SelectionRequest{
			Name:         CommandModel,
			Interaction:  "single_select",
			CommandID:    request.ID,
			Title:        "Select model",
			Options:      options,
			Continuation: continuation,
			Cancellable:  true,
		},
	})
}

func modelProviderDisplayName(model ModelInfo) string {
	if model.ProviderName != "" {
		return model.ProviderName
	}
	return model.ProviderKey
}

func (mc *modelCommand) reserveModelSelectionOrder() uint64 {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.order++
	return mc.order
}

func (mc *modelCommand) completeModelSelection(request *Request, model *ModelInfo, status CommandStatus, code, message string) {
	a := mc.a
	if request.modelSelectionOrder == 0 {
		request.modelSelectionOrder = mc.reserveModelSelectionOrder()
	}
	mc.dispatchMu.Lock()
	defer mc.dispatchMu.Unlock()
	mc.mu.Lock()
	mc.results[request.modelSelectionOrder] = modelSelectionCompletion{
		request: request,
		model:   model,
		status:  status,
		code:    code,
		message: message,
	}
	mc.mu.Unlock()
	for {
		mc.mu.Lock()
		completion, exists := mc.results[mc.nextOrder]
		if exists {
			delete(mc.results, mc.nextOrder)
			mc.nextOrder++
		}
		mc.mu.Unlock()
		if !exists {
			return
		}
		if completion.model == nil {
			a.emitCommandEvent(completion.request, completion.status, completion.code, completion.message)
			continue
		}
		mc.queueModelSwitch(completion.request.ID, *completion.model)
	}
}

func (mc *modelCommand) queueModelSwitch(requestID string, model ModelInfo) {
	a := mc.a
	pending := &pendingModelSwitch{RequestID: requestID, Model: model}
	outcome, previousKey := a.gate.ScheduleOrDefer(pending, func() { mc.applyModelSwitch(pending) })
	switch outcome {
	case ScheduleShutdown:
		a.emitCommandEvent(&Request{ID: requestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusCanceled, "shutdown", "model switch canceled during shutdown")
		return
	case ScheduleDeferred:
		previous, _ := previousKey.(*pendingModelSwitch)
		if previous != nil {
			a.emitCommandEvent(&Request{ID: previous.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusSuperseded, "", "a newer model selection was received")
		}
		a.emitCommandEvent(&Request{ID: requestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusPending, "", "model change will apply after the current operation")
		return
	case ScheduleImmediate:
		a.emitCommandEvent(&Request{ID: requestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusAccepted, "", "model change started")
		go func() {
			mc.applyModelSwitch(pending)
			a.gate.FinishOperation()
		}()
	}
}

func (mc *modelCommand) applyModelSwitch(pending *pendingModelSwitch) {
	a := mc.a
	previous := a.ActiveModelState()
	err := a.modelRegistry.switchActiveModel(pending.Model.ProviderKey, pending.Model.ID)
	state := a.ActiveModelState()
	a.emitStandaloneEvent(&Event{Kind: EventKindModelState, ModelState: &state})
	if err != nil {
		a.emitCommandEvent(&Request{ID: pending.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusFailed, "switch_failed", err.Error())
		return
	}
	a.emitCommandEvent(&Request{ID: pending.RequestID, Command: &UserCommand{Name: CommandModel}}, CommandStatusSucceeded, "", formatModelSwitchMessage(previous, state))
}

func formatModelStateLabel(state ModelState) string {
	provider := strings.TrimSpace(state.ProviderName)
	if provider == "" {
		provider = strings.TrimSpace(state.ProviderKey)
	}
	modelID := strings.TrimSpace(state.ModelID)
	switch {
	case modelID != "" && provider != "":
		return fmt.Sprintf("%s (%s)", modelID, provider)
	case modelID != "":
		return modelID
	case provider != "":
		return provider
	default:
		return ""
	}
}

func formatModelSwitchMessage(previous, next ModelState) string {
	prevLabel := formatModelStateLabel(previous)
	nextLabel := formatModelStateLabel(next)
	switch {
	case prevLabel != "" && nextLabel != "":
		return fmt.Sprintf("Model switched: %s → %s", prevLabel, nextLabel)
	case nextLabel != "":
		return fmt.Sprintf("Model switched to %s", nextLabel)
	default:
		return "Model switched"
	}
}
