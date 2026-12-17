package agent

import (
	"context"
	"slices"
	"sync"

	"github.com/yookoala/golemmus/pkg/tool"
)

// PauseState represents the opportunistic session pause lifecycle.
type PauseState string

const (
	PauseStateActive  PauseState = "active"
	PauseStatePausing PauseState = "pausing"
	PauseStatePaused  PauseState = "paused"
)

// PauseStatus summarizes the current pause state and any active blockers
// (or non-blocking warnings such as detached background bash jobs while paused).
type PauseStatus struct {
	State    PauseState `json:"state"`
	Blockers []string   `json:"blockers,omitempty"`
}

func (s PauseStatus) Equal(other PauseStatus) bool {
	return s.State == other.State && slices.Equal(s.Blockers, other.Blockers)
}

func (s PauseStatus) Clone() PauseStatus {
	out := PauseStatus{State: s.State}
	if len(s.Blockers) > 0 {
		out.Blockers = append([]string(nil), s.Blockers...)
	}
	return out
}

// pauseController coordinates opportunistic pause/unpause for an Agent on top
// of a context-carried *tool.PauseScope, independently of operationGate so
// control-plane requests never block on an active turn.
type pauseController struct {
	scope         *tool.PauseScope
	isParticipant bool

	mu          sync.Mutex
	parkedCount int
	activity    string

	eval        func() (busy bool, childBlockers []string, bgWarnings []string)
	onChange    func(PauseStatus)
	emitMu      sync.Mutex
	lastEmitted PauseStatus
}

func newPauseController(
	scope *tool.PauseScope,
	isParticipant bool,
	eval func() (busy bool, childBlockers []string, bgWarnings []string),
	onChange func(PauseStatus),
) *pauseController {
	return &pauseController{
		scope:         scope,
		isParticipant: isParticipant,
		eval:          eval,
		onChange:      onChange,
		lastEmitted:   PauseStatus{State: PauseStateActive},
	}
}

// RequestPause signals pause on the underlying PauseScope (idempotent).
func (p *pauseController) RequestPause() bool {
	if p == nil || p.scope == nil {
		return false
	}
	changed := p.scope.RequestPause()
	p.Refresh()
	return changed
}

// Unpause clears pause on the underlying PauseScope and wakes parked callers.
func (p *pauseController) Unpause() bool {
	if p == nil || p.scope == nil {
		return false
	}
	changed := p.scope.Unpause()
	p.Refresh()
	return changed
}

// IsRequested reports whether pause is currently requested on the scope.
func (p *pauseController) IsRequested() bool {
	if p == nil || p.scope == nil {
		return false
	}
	return p.scope.IsRequested()
}

// SetActivity updates the current in-flight activity label (e.g.
// "streaming response", "running tool: bash"). If pause is requested, any
// status change is published immediately.
func (p *pauseController) SetActivity(activity string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	changed := p.activity != activity
	p.activity = activity
	p.mu.Unlock()
	if changed && p.IsRequested() {
		p.Refresh()
	}
}

// WaitIfPaused parks the caller at a safe checkpoint while pause is requested.
// It returns nil once Unpause() is called, or ctx.Err() if canceled.
func (p *pauseController) WaitIfPaused(ctx context.Context) error {
	if p == nil || p.scope == nil || !p.scope.IsRequested() {
		return nil
	}
	p.mu.Lock()
	p.parkedCount++
	p.activity = ""
	p.mu.Unlock()
	p.Refresh()

	err := p.scope.WaitIfPaused(ctx)

	p.mu.Lock()
	if p.parkedCount > 0 {
		p.parkedCount--
	}
	p.mu.Unlock()
	p.Refresh()
	return err
}

// Status computes the current PauseStatus without holding p.mu while querying
// external components (operationGate, PauseScope participants, BashJobManager).
func (p *pauseController) Status() PauseStatus {
	if p == nil || p.scope == nil || !p.scope.IsRequested() {
		return PauseStatus{State: PauseStateActive}
	}
	p.mu.Lock()
	parked := p.parkedCount > 0
	activity := p.activity
	eval := p.eval
	p.mu.Unlock()

	if !p.isParticipant && p.scope.InWait() {
		parked = true
	}

	var (
		busy          bool
		childBlockers []string
		bgWarnings    []string
	)
	if eval != nil {
		busy, childBlockers, bgWarnings = eval()
	}

	var blockers []string
	if busy && !parked {
		if activity != "" {
			blockers = append(blockers, activity)
		} else {
			blockers = append(blockers, "active turn")
		}
	}
	blockers = append(blockers, childBlockers...)
	if len(blockers) > 0 {
		return PauseStatus{
			State:    PauseStatePausing,
			Blockers: blockers,
		}
	}
	return PauseStatus{
		State:    PauseStatePaused,
		Blockers: bgWarnings,
	}
}

// Refresh recomputes PauseStatus and invokes onChange if the status changed.
// Status evaluation and emission are serialized under emitMu so a stale
// snapshot cannot overwrite or overtake a newer transition.
func (p *pauseController) Refresh() PauseStatus {
	if p == nil {
		return PauseStatus{State: PauseStateActive}
	}
	p.emitMu.Lock()
	defer p.emitMu.Unlock()
	status := p.Status()
	if !p.lastEmitted.Equal(status) {
		p.lastEmitted = status.Clone()
		if p.onChange != nil {
			p.onChange(status.Clone())
		}
	}
	return status
}
