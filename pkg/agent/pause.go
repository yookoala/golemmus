package agent

import (
	"context"
	"slices"
	"sync"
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

// pauseController coordinates opportunistic pause/unpause independently of
// operationGate so control-plane requests never block on an active turn.
type pauseController struct {
	mu          sync.Mutex
	requested   bool
	parkedCount int
	activity    string
	unpauseCh   chan struct{}
	eval        func() (busy bool, childBlockers []string, bgWarnings []string)
	onChange    func(PauseStatus)
	emitMu      sync.Mutex
	lastEmitted PauseStatus
}

func newPauseController(
	eval func() (busy bool, childBlockers []string, bgWarnings []string),
	onChange func(PauseStatus),
) *pauseController {
	return &pauseController{
		eval:        eval,
		onChange:    onChange,
		lastEmitted: PauseStatus{State: PauseStateActive},
	}
}

// RequestPause marks pause as requested (idempotent). Returns true if pause
// transitioned from inactive to requested.
func (p *pauseController) RequestPause() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	if p.requested {
		p.mu.Unlock()
		p.Refresh()
		return false
	}
	p.requested = true
	p.unpauseCh = make(chan struct{})
	p.mu.Unlock()
	p.Refresh()
	return true
}

// Unpause clears the pause request and wakes all parked checkpoints (idempotent).
// Returns true if pause transitioned from requested to active.
func (p *pauseController) Unpause() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	if !p.requested {
		p.mu.Unlock()
		return false
	}
	p.requested = false
	ch := p.unpauseCh
	p.unpauseCh = nil
	p.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	p.Refresh()
	return true
}

// IsRequested reports whether the controller is in pausing or paused state.
func (p *pauseController) IsRequested() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requested
}

// SetActivity updates the current in-flight parent activity label (e.g.
// "streaming response", "running tool: bash"). If pause is requested, any
// status change is published immediately.
func (p *pauseController) SetActivity(activity string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	changed := p.activity != activity
	p.activity = activity
	requested := p.requested
	p.mu.Unlock()
	if changed && requested {
		p.Refresh()
	}
}

// EnterWait marks the caller as parked while waiting on a pausable child
// (such as a foreground subagent) so the parent can settle into paused once
// all active children are paused.
func (p *pauseController) EnterWait() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.parkedCount++
	requested := p.requested
	p.mu.Unlock()
	if requested {
		p.Refresh()
	}
}

// LeaveWait clears a wait registered by EnterWait.
func (p *pauseController) LeaveWait() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.parkedCount > 0 {
		p.parkedCount--
	}
	requested := p.requested
	p.mu.Unlock()
	if requested {
		p.Refresh()
	}
}

// WaitIfPaused parks the caller at a safe checkpoint while pause is requested.
// It returns nil once Unpause() is called, or ctx.Err() if canceled.
func (p *pauseController) WaitIfPaused(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if !p.requested {
		p.mu.Unlock()
		return nil
	}
	ch := p.unpauseCh
	p.parkedCount++
	p.activity = ""
	p.mu.Unlock()
	p.Refresh()

	var err error
	select {
	case <-ch:
	case <-ctx.Done():
		err = ctx.Err()
	}

	p.mu.Lock()
	if p.parkedCount > 0 {
		p.parkedCount--
	}
	p.mu.Unlock()
	p.Refresh()
	return err
}

// Status computes the current PauseStatus without holding p.mu while querying
// external components (operationGate, SubagentManager, BashJobManager).
func (p *pauseController) Status() PauseStatus {
	if p == nil {
		return PauseStatus{State: PauseStateActive}
	}
	p.mu.Lock()
	requested := p.requested
	parked := p.parkedCount > 0
	activity := p.activity
	eval := p.eval
	p.mu.Unlock()

	if !requested {
		return PauseStatus{State: PauseStateActive}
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
