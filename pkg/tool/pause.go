package tool

import (
	"context"
	"fmt"
	"sort"
	"sync"
)

type pauseScopeContextKey struct{}

// WithPauseScope attaches a PauseScope to ctx so tools and child subagents
// can observe opportunistic session pause/unpause signals and report their
// own draining/paused status.
func WithPauseScope(ctx context.Context, scope *PauseScope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if scope == nil {
		return ctx
	}
	return context.WithValue(ctx, pauseScopeContextKey{}, scope)
}

// PauseScopeFrom retrieves the PauseScope attached to ctx, or nil if none.
func PauseScopeFrom(ctx context.Context) *PauseScope {
	if ctx == nil {
		return nil
	}
	scope, _ := ctx.Value(pauseScopeContextKey{}).(*PauseScope)
	return scope
}

type participantState struct {
	id     uint64
	name   string
	paused bool
	detail string
}

// pauseCore holds the session-wide pause signal, subscribers, and joined
// participants shared across a root PauseScope and all forked child views.
type pauseCore struct {
	mu           sync.Mutex
	requested    bool
	pauseCh      chan struct{}
	unpauseCh    chan struct{}
	onChange     func()
	nextSubID    uint64
	subs         map[uint64]func(requested bool)
	nextPartID   uint64
	participants map[uint64]*participantState
}

func (c *pauseCore) isRequested() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.requested
}

func (c *pauseCore) snapshotSubsLocked() []func(requested bool) {
	if len(c.subs) == 0 {
		return nil
	}
	out := make([]func(requested bool), 0, len(c.subs))
	for _, fn := range c.subs {
		out = append(out, fn)
	}
	return out
}

// PauseScope is a per-agent view over a shared session pause core. Pause/unpause
// signals, subscribers, and participants are shared across Fork() views, while
// EnterWait()/InWait() is isolated to each view so a foreground tool wait on one
// agent never falsely marks another agent as parked.
// External callbacks are never invoked while holding internal mutexes.
type PauseScope struct {
	core         *pauseCore
	waitMu       sync.Mutex
	waitCount    int
	onWaitChange func()
}

// NewPauseScope creates a root PauseScope. onChange (optional) is invoked
// outside internal mutexes whenever pause state, wait state, or participant
// status changes.
func NewPauseScope(onChange func()) *PauseScope {
	core := &pauseCore{
		pauseCh:      make(chan struct{}),
		onChange:     onChange,
		subs:         make(map[uint64]func(requested bool)),
		participants: make(map[uint64]*participantState),
	}
	return &PauseScope{
		core:         core,
		onWaitChange: onChange,
	}
}

// Fork creates a child PauseScope view sharing the same underlying pause signal,
// subscribers, and participant registry, but with its own isolated EnterWait /
// InWait tracking and onWaitChange callback.
func (s *PauseScope) Fork(onWaitChange func()) *PauseScope {
	if s == nil || s.core == nil {
		return nil
	}
	return &PauseScope{
		core:         s.core,
		onWaitChange: onWaitChange,
	}
}

// RequestPause signals pause across the shared scope (idempotent). Returns true
// if pause transitioned from inactive to requested.
func (s *PauseScope) RequestPause() bool {
	if s == nil || s.core == nil {
		return false
	}
	c := s.core
	c.mu.Lock()
	if c.requested {
		c.mu.Unlock()
		return false
	}
	c.requested = true
	c.unpauseCh = make(chan struct{})
	close(c.pauseCh)
	subs := c.snapshotSubsLocked()
	onChange := c.onChange
	c.mu.Unlock()

	for _, fn := range subs {
		fn(true)
	}
	if onChange != nil {
		onChange()
	}
	return true
}

// Unpause clears the pause request and wakes all callers parked in
// WaitIfPaused (idempotent). Returns true if pause transitioned from requested
// to active.
func (s *PauseScope) Unpause() bool {
	if s == nil || s.core == nil {
		return false
	}
	c := s.core
	c.mu.Lock()
	if !c.requested {
		c.mu.Unlock()
		return false
	}
	c.requested = false
	ch := c.unpauseCh
	c.unpauseCh = nil
	c.pauseCh = make(chan struct{})
	subs := c.snapshotSubsLocked()
	onChange := c.onChange
	c.mu.Unlock()

	if ch != nil {
		close(ch)
	}
	for _, fn := range subs {
		fn(false)
	}
	if onChange != nil {
		onChange()
	}
	return true
}

// IsRequested reports whether pause is currently requested on this scope.
func (s *PauseScope) IsRequested() bool {
	if s == nil || s.core == nil {
		return false
	}
	return s.core.isRequested()
}

// PauseCh returns a channel that is closed while pause is requested and open
// while active. Because a scope supports repeated pause/unpause cycles, callers
// should re-fetch PauseCh() after an unpause.
func (s *PauseScope) PauseCh() <-chan struct{} {
	if s == nil || s.core == nil {
		return nil
	}
	c := s.core
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pauseCh
}

// Subscribe registers a listener invoked on RequestPause (requested=true) and
// Unpause (requested=false). Returns an idempotent unsubscribe function.
func (s *PauseScope) Subscribe(fn func(requested bool)) func() {
	if s == nil || s.core == nil || fn == nil {
		return func() {}
	}
	c := s.core
	c.mu.Lock()
	c.nextSubID++
	id := c.nextSubID
	c.subs[id] = fn
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.subs, id)
			c.mu.Unlock()
		})
	}
}

// WaitIfPaused blocks while pause is requested on this scope, returning nil on
// Unpause() or ctx.Err() if ctx is canceled.
func (s *PauseScope) WaitIfPaused(ctx context.Context) error {
	if s == nil || s.core == nil {
		return nil
	}
	c := s.core
	c.mu.Lock()
	if !c.requested {
		c.mu.Unlock()
		return nil
	}
	ch := c.unpauseCh
	c.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EnterWait marks this PauseScope view's owner as parked while waiting on a
// pause-aware foreground tool (e.g. spawn_subagent), returning an idempotent
// leave closure. Wait state is isolated to this view and does not affect parent
// or sibling Fork() views.
func (s *PauseScope) EnterWait() func() {
	if s == nil || s.core == nil {
		return func() {}
	}
	s.waitMu.Lock()
	s.waitCount++
	onWaitChange := s.onWaitChange
	s.waitMu.Unlock()

	if s.core.isRequested() && onWaitChange != nil {
		onWaitChange()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			s.waitMu.Lock()
			if s.waitCount > 0 {
				s.waitCount--
			}
			onWaitChange := s.onWaitChange
			s.waitMu.Unlock()
			if s.core.isRequested() && onWaitChange != nil {
				onWaitChange()
			}
		})
	}
}

// InWait reports whether at least one EnterWait guard is currently active on
// this PauseScope view.
func (s *PauseScope) InWait() bool {
	if s == nil {
		return false
	}
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	return s.waitCount > 0
}

// Join registers a pause-aware tool or child subagent as a participant in the
// shared scope. Callers should defer participant.Leave() so completion,
// cancellation, or panic never leaves a stale blocker behind.
func (s *PauseScope) Join(name string) *PauseParticipant {
	if s == nil || s.core == nil {
		return &PauseParticipant{}
	}
	c := s.core
	c.mu.Lock()
	c.nextPartID++
	id := c.nextPartID
	c.participants[id] = &participantState{id: id, name: name}
	req := c.requested
	onChange := c.onChange
	c.mu.Unlock()

	if req && onChange != nil {
		onChange()
	}
	return &PauseParticipant{core: c, id: id}
}

// ActiveBlockers returns human-readable blockers for every participant that has
// not yet reported SetPaused(), ordered deterministically by join order.
func (s *PauseScope) ActiveBlockers() []string {
	if s == nil || s.core == nil {
		return nil
	}
	c := s.core
	c.mu.Lock()
	if len(c.participants) == 0 {
		c.mu.Unlock()
		return nil
	}
	states := make([]participantState, 0, len(c.participants))
	for _, p := range c.participants {
		if !p.paused {
			states = append(states, *p)
		}
	}
	c.mu.Unlock()

	if len(states) == 0 {
		return nil
	}
	sort.Slice(states, func(i, j int) bool { return states[i].id < states[j].id })
	blockers := make([]string, 0, len(states))
	for _, p := range states {
		switch {
		case p.name != "" && p.detail != "":
			blockers = append(blockers, fmt.Sprintf("%s: %s", p.name, p.detail))
		case p.name != "":
			blockers = append(blockers, p.name)
		case p.detail != "":
			blockers = append(blockers, p.detail)
		default:
			blockers = append(blockers, "active task")
		}
	}
	return blockers
}

// PauseParticipant represents a single pause-aware tool or child agent
// participating in a PauseScope.
type PauseParticipant struct {
	core      *pauseCore
	id        uint64
	leaveOnce sync.Once
}

// SetDraining reports that the participant is still winding down toward a safe
// pause checkpoint with an optional human-readable detail.
func (p *PauseParticipant) SetDraining(detail string) {
	p.update(false, detail)
}

// SetPaused reports that the participant has reached a safe paused checkpoint.
func (p *PauseParticipant) SetPaused() {
	p.update(true, "")
}

// SetActive reports normal active execution.
func (p *PauseParticipant) SetActive() {
	p.update(false, "")
}

// Leave unregisters the participant from its scope. It is idempotent and safe
// to defer on tool or subagent exit.
func (p *PauseParticipant) Leave() {
	if p == nil || p.core == nil {
		return
	}
	p.leaveOnce.Do(func() {
		c := p.core
		c.mu.Lock()
		_, existed := c.participants[p.id]
		delete(c.participants, p.id)
		req := c.requested
		onChange := c.onChange
		c.mu.Unlock()
		if existed && req && onChange != nil {
			onChange()
		}
	})
}

func (p *PauseParticipant) update(paused bool, detail string) {
	if p == nil || p.core == nil {
		return
	}
	c := p.core
	c.mu.Lock()
	state, ok := c.participants[p.id]
	if !ok {
		c.mu.Unlock()
		return
	}
	changed := state.paused != paused || state.detail != detail
	state.paused = paused
	state.detail = detail
	req := c.requested
	onChange := c.onChange
	c.mu.Unlock()

	if changed && req && onChange != nil {
		onChange()
	}
}
