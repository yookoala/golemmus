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
	mu           sync.Mutex
	requested    bool
	parked       bool
	activity     string
	unpauseCh    chan struct{}
	eval         func() (busy bool, childBlockers []string, bgWarnings []string)
	onChange     func(PauseStatus)
	emitMu       sync.Mutex
	lastEmitted  PauseStatus
	hasEmitted   bool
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
	p.parked = true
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
	p.parked = false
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
	parked := p.parked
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
func (p *pauseController) Refresh() PauseStatus {
	if p == nil {
		return PauseStatus{State: PauseStateActive}
	}
	status := p.Status()
	p.emitMu.Lock()
	changed := !p.hasEmitted || !p.lastEmitted.Equal(status)
	if changed {
		p.lastEmitted = status.Clone()
		p.hasEmitted = true
	}
	onChange := p.onChange
	p.emitMu.Unlock()
	if changed && onChange != nil {
		onChange(status.Clone())
	}
	return status
}
