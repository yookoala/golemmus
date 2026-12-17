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

// PauseScope coordinates reusable opportunistic pause/unpause cycles across a
// root agent, pause-aware tools, and nested child subagents via context.Context.
// External callbacks (onChange and subscribers) are never invoked while holding
// internal mutexes.
type PauseScope struct {
	mu           sync.Mutex
	requested    bool
	pauseCh      chan struct{}
	unpauseCh    chan struct{}
	waitCount    int
	onChange     func()
	nextSubID    uint64
	subs         map[uint64]func(requested bool)
	nextPartID   uint64
	participants map[uint64]*participantState
}

// NewPauseScope creates an active PauseScope. onChange (optional) is invoked
// outside the scope's mutex whenever pause state, wait state, or participant
// status changes.
func NewPauseScope(onChange func()) *PauseScope {
	return &PauseScope{
		pauseCh:      make(chan struct{}),
		onChange:     onChange,
		subs:         make(map[uint64]func(requested bool)),
		participants: make(map[uint64]*participantState),
	}
}

// RequestPause signals pause across the scope (idempotent). Returns true if
// pause transitioned from inactive to requested.
func (s *PauseScope) RequestPause() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	if s.requested {
		s.mu.Unlock()
		return false
	}
	s.requested = true
	s.unpauseCh = make(chan struct{})
	close(s.pauseCh)
	subs := s.snapshotSubsLocked()
	onChange := s.onChange
	s.mu.Unlock()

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
	if s == nil {
		return false
	}
	s.mu.Lock()
	if !s.requested {
		s.mu.Unlock()
		return false
	}
	s.requested = false
	ch := s.unpauseCh
	s.unpauseCh = nil
	s.pauseCh = make(chan struct{})
	subs := s.snapshotSubsLocked()
	onChange := s.onChange
	s.mu.Unlock()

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
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requested
}

// PauseCh returns a channel that is closed while pause is requested and open
// while active. Because a scope supports repeated pause/unpause cycles, callers
// should re-fetch PauseCh() after an unpause.
func (s *PauseScope) PauseCh() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pauseCh
}

// Subscribe registers a listener invoked on RequestPause (requested=true) and
// Unpause (requested=false). Returns an idempotent unsubscribe function.
func (s *PauseScope) Subscribe(fn func(requested bool)) func() {
	if s == nil || fn == nil {
		return func() {}
	}
	s.mu.Lock()
	s.nextSubID++
	id := s.nextSubID
	s.subs[id] = fn
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.subs, id)
			s.mu.Unlock()
		})
	}
}

// WaitIfPaused blocks while pause is requested on this scope, returning nil on
// Unpause() or ctx.Err() if ctx is canceled.
func (s *PauseScope) WaitIfPaused(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if !s.requested {
		s.mu.Unlock()
		return nil
	}
	ch := s.unpauseCh
	s.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EnterWait marks the primary caller as parked while waiting on a pause-aware
// foreground tool (e.g. spawn_subagent), returning an idempotent leave closure.
func (s *PauseScope) EnterWait() func() {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	s.waitCount++
	req := s.requested
	onChange := s.onChange
	s.mu.Unlock()

	if req && onChange != nil {
		onChange()
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if s.waitCount > 0 {
				s.waitCount--
			}
			req := s.requested
			onChange := s.onChange
			s.mu.Unlock()
			if req && onChange != nil {
				onChange()
			}
		})
	}
}

// InWait reports whether at least one EnterWait guard is currently active.
func (s *PauseScope) InWait() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitCount > 0
}

// Join registers a pause-aware tool or child subagent as a participant in this
// scope. Callers should defer participant.Leave() so completion, cancellation,
// or panic never leaves a stale blocker behind.
func (s *PauseScope) Join(name string) *PauseParticipant {
	if s == nil {
		return &PauseParticipant{}
	}
	s.mu.Lock()
	s.nextPartID++
	id := s.nextPartID
	s.participants[id] = &participantState{id: id, name: name}
	req := s.requested
	onChange := s.onChange
	s.mu.Unlock()

	if req && onChange != nil {
		onChange()
	}
	return &PauseParticipant{scope: s, id: id}
}

// ActiveBlockers returns human-readable blockers for every participant that has
// not yet reported SetPaused(), ordered deterministically by join order.
func (s *PauseScope) ActiveBlockers() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if len(s.participants) == 0 {
		s.mu.Unlock()
		return nil
	}
	states := make([]participantState, 0, len(s.participants))
	for _, p := range s.participants {
		if !p.paused {
			states = append(states, *p)
		}
	}
	s.mu.Unlock()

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

func (s *PauseScope) snapshotSubsLocked() []func(requested bool) {
	if len(s.subs) == 0 {
		return nil
	}
	out := make([]func(requested bool), 0, len(s.subs))
	for _, fn := range s.subs {
		out = append(out, fn)
	}
	return out
}

// PauseParticipant represents a single pause-aware tool or child agent
// participating in a PauseScope.
type PauseParticipant struct {
	scope     *PauseScope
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
	if p == nil || p.scope == nil {
		return
	}
	p.leaveOnce.Do(func() {
		s := p.scope
		s.mu.Lock()
		_, existed := s.participants[p.id]
		delete(s.participants, p.id)
		req := s.requested
		onChange := s.onChange
		s.mu.Unlock()
		if existed && req && onChange != nil {
			onChange()
		}
	})
}

func (p *PauseParticipant) update(paused bool, detail string) {
	if p == nil || p.scope == nil {
		return
	}
	s := p.scope
	s.mu.Lock()
	state, ok := s.participants[p.id]
	if !ok {
		s.mu.Unlock()
		return
	}
	changed := state.paused != paused || state.detail != detail
	state.paused = paused
	state.detail = detail
	req := s.requested
	onChange := s.onChange
	s.mu.Unlock()

	if changed && req && onChange != nil {
		onChange()
	}
}
