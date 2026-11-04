package agent

import (
	"context"
	"fmt"
	"sync"
)

type operationGate struct {
	chDone           chan int
	exitOnce         sync.Once
	operationMu      sync.Mutex
	operationActive  bool
	operationDone    chan struct{}
	pendingAction    func()
	pendingActionKey any
	commandInFlight  int
	commandsResolved chan struct{}
	cancelMu         sync.Mutex
	cancelFunc       context.CancelFunc
}

type ScheduleOutcome int

const (
	ScheduleShutdown ScheduleOutcome = iota
	ScheduleDeferred
	ScheduleImmediate
)

func newOperationGate() *operationGate {
	return &operationGate{chDone: make(chan int)}
}

func (g *operationGate) Done() <-chan int {
	return g.chDone
}

func (g *operationGate) IsShuttingDown() bool {
	select {
	case <-g.chDone:
		return true
	default:
		return false
	}
}

func (g *operationGate) Exit(onExit func()) {
	g.exitOnce.Do(func() {
		close(g.chDone)
		if onExit != nil {
			onExit()
		}
	})
}

func (g *operationGate) WithCancelContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	g.cancelMu.Lock()
	g.cancelFunc = cancel
	g.cancelMu.Unlock()
	return ctx, func() {
		cancel()
		g.cancelMu.Lock()
		g.cancelFunc = nil
		g.cancelMu.Unlock()
	}
}

func (g *operationGate) Terminate() {
	g.cancelMu.Lock()
	defer g.cancelMu.Unlock()
	if g.cancelFunc != nil {
		g.cancelFunc()
	}
}

func (g *operationGate) BeginOperation() bool {
	for {
		g.operationMu.Lock()
		if g.IsShuttingDown() {
			g.pendingAction = nil
			g.pendingActionKey = nil
			g.operationMu.Unlock()
			return false
		}
		if g.operationActive {
			done := g.operationDone
			g.operationMu.Unlock()
			if done == nil {
				return false
			}
			select {
			case <-done:
				continue
			case <-g.Done():
				return false
			}
		}
		if g.commandInFlight != 0 {
			resolved := g.commandsResolved
			g.operationMu.Unlock()
			select {
			case <-resolved:
				continue
			case <-g.Done():
				return false
			}
		}
		if g.pendingAction != nil {
			action := g.pendingAction
			g.pendingAction = nil
			g.pendingActionKey = nil
			g.operationActive = true
			g.operationDone = make(chan struct{})
			g.operationMu.Unlock()
			action()
			g.FinishOperation()
			continue
		}
		g.operationActive = true
		g.operationDone = make(chan struct{})
		g.operationMu.Unlock()
		return true
	}
}

func (g *operationGate) TryBeginCommand() bool {
	g.operationMu.Lock()
	defer g.operationMu.Unlock()
	if g.operationActive || g.pendingAction != nil || g.commandInFlight != 0 {
		return false
	}
	g.operationActive = true
	g.operationDone = make(chan struct{})
	return true
}

func (g *operationGate) FinishOperation() {
	for {
		g.operationMu.Lock()
		if g.IsShuttingDown() {
			g.pendingAction = nil
			g.pendingActionKey = nil
			g.operationActive = false
			done := g.operationDone
			g.operationDone = nil
			if done != nil {
				close(done)
			}
			g.operationMu.Unlock()
			return
		}
		if g.pendingAction != nil {
			action := g.pendingAction
			g.pendingAction = nil
			g.pendingActionKey = nil
			g.operationMu.Unlock()
			action()
			continue
		}
		if g.commandInFlight != 0 {
			resolved := g.commandsResolved
			g.operationMu.Unlock()
			select {
			case <-resolved:
				continue
			case <-g.Done():
				continue
			}
		}
		g.operationActive = false
		done := g.operationDone
		g.operationDone = nil
		if done != nil {
			close(done)
		}
		g.operationMu.Unlock()
		return
	}
}

func (g *operationGate) TrackCommandSend(enqueue func() error) error {
	g.operationMu.Lock()
	defer g.operationMu.Unlock()
	if g.IsShuttingDown() {
		return fmt.Errorf("agent is done")
	}
	if g.commandInFlight == 0 {
		g.commandsResolved = make(chan struct{})
	}
	g.commandInFlight++
	if err := enqueue(); err != nil {
		g.resolveTrackedCommandLocked()
		return err
	}
	return nil
}

func (g *operationGate) QueueOrRunAction(key any, action func()) (ScheduleOutcome, any) {
	return g.ScheduleOrDefer(key, action)
}

func (g *operationGate) ResolveTrackedCommand() {
	g.operationMu.Lock()
	g.resolveTrackedCommandLocked()
	g.operationMu.Unlock()
}

func (g *operationGate) resolveTrackedCommandLocked() {
	if g.commandInFlight == 0 {
		return
	}
	g.commandInFlight--
	if g.commandInFlight == 0 {
		close(g.commandsResolved)
		g.commandsResolved = nil
	}
}

func (g *operationGate) OperationDone() <-chan struct{} {
	g.operationMu.Lock()
	defer g.operationMu.Unlock()
	return g.operationDone
}

func (g *operationGate) IsOperationActive() bool {
	g.operationMu.Lock()
	defer g.operationMu.Unlock()
	return g.operationActive
}

func (g *operationGate) IsBusy() bool {
	g.operationMu.Lock()
	defer g.operationMu.Unlock()
	return g.operationActive || g.commandInFlight != 0 || g.pendingAction != nil
}

func (g *operationGate) ScheduleOrDefer(key any, action func()) (ScheduleOutcome, any) {
	g.operationMu.Lock()
	if g.IsShuttingDown() {
		g.operationMu.Unlock()
		return ScheduleShutdown, nil
	}
	if g.operationActive {
		previous := g.pendingActionKey
		g.pendingActionKey = key
		g.pendingAction = action
		g.operationMu.Unlock()
		return ScheduleDeferred, previous
	}
	g.operationActive = true
	g.operationDone = make(chan struct{})
	g.operationMu.Unlock()
	return ScheduleImmediate, nil
}
