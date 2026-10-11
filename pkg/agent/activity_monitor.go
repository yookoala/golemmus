package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yookoala/golemmus/pkg/provider"
)

// ActivityMonitor owns this agent's turn-monitor runtime: the per-agent probe
// throttle (the last probe time and the single in-flight probe flag) shared by
// every monitor the agent starts, so simultaneous operations cannot probe
// concurrently or twice inside the minimum interval. It is the only owner of
// that state; Agent keeps no probe fields or probe methods of its own.
//
// A monitor is scoped to one operation. Start begins a monitor for one
// generation or compaction run and returns the handle that stops and joins it.
// Each monitor runs only on the values it was started with: the operation
// context, the timing options from the definition policy, the caller's copied
// provider configuration, the activity source the monitored operation records
// into, and the scoped emitter that carries the operation's turn and
// generation attribution. A monitor never reads live Agent state, and its
// events are observational only: a monitor never ends a turn, mutates history,
// selects a model, or reaches storage.
//
// The probe reaches the provider only through the injected ProviderLifecycle
// seam. ProviderType.Ping takes no context, so a probe is bounded by the
// provider client's own timeout (the built-in clients use a shared 10-second
// HTTP client timeout) rather than by fabricated cancellation.
type ActivityMonitor struct {
	lifecycle ProviderLifecycle

	lastPingMu   sync.Mutex
	lastPingAt   time.Time
	pingInFlight atomic.Bool
}

// newActivityMonitor builds the monitor runtime for one agent. The lifecycle
// seam is required: a monitor with no seam has no way to probe a provider.
func newActivityMonitor(lifecycle ProviderLifecycle) *ActivityMonitor {
	return &ActivityMonitor{lifecycle: lifecycle}
}

// MonitoredOperation is the scoped handle for one started monitor. It carries
// the stop signal and the two completion signals Wait joins.
type MonitoredOperation struct {
	stopOnce sync.Once
	stopped  chan struct{}

	// loopDone closes when the monitor loop exits. The loop exits promptly on
	// stop or cancellation.
	loopDone chan struct{}

	// probeDone closes when the probe goroutine this monitor started has
	// finished, or immediately when the monitor never started one. The probe
	// goroutine is bounded by the provider client's own timeout, never by
	// cancellation, so it is the outer bound of Wait.
	probeDone chan struct{}
}

// Start begins one scoped monitor for one generation or compaction operation.
// The timings are the caller's definition-policy values, the provider
// configuration is the caller's own copy that the monitor takes by value, and
// the activity source is the one the monitored operation records token, tool,
// and progress activity into. The emitter is the operation's scoped emitter:
// every monitor event carries that operation's attribution, and a monitor
// started by another operation cannot attribute events to this one. The
// activity source is an unexported type: this component is an in-package seam
// consumed from within pkg/agent (generation, compaction, and the later
// children that share it), not from outside the package.
func (m *ActivityMonitor) Start(ctx context.Context, timings TurnMonitorOptions, cfg provider.ProviderConfig, activity *inferenceActivity, emitter EventEmitter) *MonitoredOperation {
	operation := &MonitoredOperation{
		stopped:   make(chan struct{}),
		loopDone:  make(chan struct{}),
		probeDone: make(chan struct{}),
	}
	go m.run(ctx, timings, cfg, activity, emitter, operation)
	return operation
}

// Stop ends the monitor loop. It is idempotent, and it never emits: a stopped
// monitor reports no reachability conclusion and no terminal outcome.
func (operation *MonitoredOperation) Stop() {
	operation.stopOnce.Do(func() { close(operation.stopped) })
}

// Wait joins the monitor's owned work. It returns when the monitor loop has
// exited and, if the monitor started a provider probe, when that probe
// goroutine has finished. The join is bounded: the loop exits promptly on Stop
// or cancellation, and an outstanding probe is bounded by the provider
// client's own timeout (10 seconds for the built-in clients), so Wait never
// blocks indefinitely. An outstanding probe's result is discarded after a stop
// or cancellation; it is never emitted.
func (operation *MonitoredOperation) Wait() {
	<-operation.loopDone
	<-operation.probeDone
}

// run is one monitor loop. It preserves the timing behavior the agent has
// always had: an idle warning after IdleWarningAfter without activity, an
// optional PingDelayAfterIdle window before probing for resumed activity, the
// shared minimum-interval throttle, and stale-result suppression when activity
// resumes while a probe is in flight. After one probe conclusion (or a
// rejected probe reservation) the monitor is done; the next operation starts a
// new monitor on the same ActivityMonitor.
func (m *ActivityMonitor) run(ctx context.Context, timings TurnMonitorOptions, cfg provider.ProviderConfig, activity *inferenceActivity, emitter EventEmitter, operation *MonitoredOperation) {
	defer close(operation.loopDone)
	probeOutstanding := false
	defer func() {
		if !probeOutstanding {
			close(operation.probeDone)
		}
	}()

	timer := time.NewTimer(timings.IdleWarningAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-operation.stopped:
			return
		case <-activity.changed:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(timings.IdleWarningAfter)
		case <-timer.C:
			if ctx.Err() != nil || channelClosed(operation.stopped) {
				return
			}
			version, lastActivity := activity.snapshot()
			emitter.emit(&Event{
				Type:   EventTypeOperation,
				Phase:  TurnPhaseNoRecentActivity,
				Detail: time.Since(lastActivity).Round(time.Second).String(),
			})
			if timings.PingDelayAfterIdle > 0 {
				delay := time.NewTimer(timings.PingDelayAfterIdle)
				select {
				case <-ctx.Done():
					delay.Stop()
					return
				case <-operation.stopped:
					delay.Stop()
					return
				case <-delay.C:
				}
			}
			if !m.reservePing(time.Now(), timings.MinimumPingInterval) {
				return
			}
			emitter.emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCheckingProvider})
			result := make(chan error, 1)
			probeOutstanding = true
			// ProviderType.Ping has no context; built-in clients bound this request with a 10-second timeout.
			go func() {
				// Defers run in reverse order: release the throttle flag
				// first, then close probeDone, so Wait can never return
				// while the in-flight flag is still set.
				defer close(operation.probeDone)
				defer m.pingInFlight.Store(false)
				result <- m.ping(cfg)
			}()
			select {
			case <-ctx.Done():
				return
			case <-operation.stopped:
				return
			case pingErr := <-result:
				if ctx.Err() != nil || channelClosed(operation.stopped) {
					return
				}
				activity.emitIfUnchanged(version, func() {
					phase := TurnPhaseProviderReachable
					detail := "provider accepted a new health request"
					if pingErr != nil {
						phase, detail = TurnPhaseProviderUnavailable, pingErr.Error()
					}
					emitter.emit(&Event{Type: EventTypeOperation, Phase: phase, Detail: detail})
				})
				return
			}
		}
	}
}

// reservePing applies the shared throttle: one probe at a time, and no new
// probe within minimumInterval of the last reserved probe. The clock value is
// a parameter so the rule is testable without timers.
func (m *ActivityMonitor) reservePing(now time.Time, minimumInterval time.Duration) bool {
	if !m.pingInFlight.CompareAndSwap(false, true) {
		return false
	}
	m.lastPingMu.Lock()
	defer m.lastPingMu.Unlock()
	if !m.lastPingAt.IsZero() && now.Sub(m.lastPingAt) < minimumInterval {
		m.pingInFlight.Store(false)
		return false
	}
	m.lastPingAt = now
	return true
}

// ping probes one provider endpoint through the injected lifecycle seam. The
// configuration is the monitor's own copy, so the probe never reaches the
// model controller's committed state.
func (m *ActivityMonitor) ping(cfg provider.ProviderConfig) error {
	return m.lifecycle.Ping(cfg)
}

// inferenceActivity is the activity source a monitored operation records into.
// Every token, tool, and progress touch bumps its version and wakes the
// monitor's idle timer; the version lets the monitor discard a probe
// conclusion when activity resumed while the probe was in flight.
type inferenceActivity struct {
	mu      sync.Mutex
	version uint64
	last    time.Time
	changed chan struct{}
}

func newInferenceActivity() *inferenceActivity {
	return &inferenceActivity{last: time.Now(), changed: make(chan struct{}, 1)}
}

func (activity *inferenceActivity) touch() {
	activity.mu.Lock()
	activity.version++
	activity.last = time.Now()
	activity.mu.Unlock()
	select {
	case activity.changed <- struct{}{}:
	default:
	}
}

func (activity *inferenceActivity) snapshot() (uint64, time.Time) {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	return activity.version, activity.last
}

func (activity *inferenceActivity) emitIfUnchanged(version uint64, emit func()) bool {
	activity.mu.Lock()
	defer activity.mu.Unlock()
	if activity.version != version {
		return false
	}
	emit()
	return true
}

func channelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
