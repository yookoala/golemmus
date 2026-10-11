package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/provider"
)

// The monitor tests drive ActivityMonitor through its scoped handles. Idle and
// ping-delay timings use short real durations from the agent's definition
// policy; probe completion is controlled by the test's own channels; the
// throttle rule is tested directly against injected clock values. Cleanup is
// asserted through Wait, not by sleeping for idle intervals.

// waitMonitor joins one monitor with a test deadline, so a broken join bound
// fails the test instead of hanging it.
func waitMonitor(t *testing.T, monitor *MonitoredOperation, purpose string) {
	t.Helper()
	waited := make(chan struct{})
	go func() {
		monitor.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(time.Second):
		t.Fatalf("monitor did not finish (%s)", purpose)
	}
}

// drainMonitorEvents collects every event the monitors published. It is called
// after each monitor's Wait has returned, so every monitor emit has already
// completed and the subscriber queue holds the full monitor event set.
func drainMonitorEvents(stream <-chan *Event) []*Event {
	var events []*Event
	for {
		select {
		case event, ok := <-stream:
			if !ok {
				return events
			}
			events = append(events, event)
		default:
			return events
		}
	}
}

// nextMonitorEvent waits for the next turn event on the stream.
func nextMonitorEvent(t *testing.T, stream <-chan *Event) *Event {
	t.Helper()
	for {
		select {
		case event := <-stream:
			if event.Kind == EventKindTurn {
				return event
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for a monitor event")
		}
	}
}

func TestMonitorDiscardsPingResultAfterNewActivity(t *testing.T) {
	pingStarted := make(chan struct{})
	pingResult := make(chan error, 1)
	var pingCalls atomic.Int32
	provider.Index.Register(&MockProvider{
		id: "monitor-test-stale",
		pingFunc: func(*provider.ProviderConfig) error {
			pingCalls.Add(1)
			close(pingStarted)
			return <-pingResult
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	activity := newInferenceActivity()
	monitor := a.monitor.Start(ctx, a.Definition().Monitor, provider.ProviderConfig{Type: "monitor-test-stale"}, activity, a.emitter("", ""))

	var phases []TurnPhase
	for len(phases) < 2 {
		phases = append(phases, nextMonitorEvent(t, eventStream).Phase)
	}
	select {
	case <-pingStarted:
	case <-time.After(time.Second):
		t.Fatal("provider ping did not start after inactivity")
	}
	if phases[0] != TurnPhaseNoRecentActivity || phases[1] != TurnPhaseCheckingProvider {
		t.Fatalf("monitor phase order = %v", phases)
	}
	activity.touch()
	pingResult <- nil
	waitMonitor(t, monitor, "stale probe result")
	if got := pingCalls.Load(); got != 1 {
		t.Fatalf("ping called %d times, want exactly once", got)
	}
	for _, event := range drainMonitorEvents(eventStream) {
		t.Fatalf("stale ping result emitted phase %q after new activity", event.Phase)
	}
}

func TestMonitorProviderFailureIsNonTerminal(t *testing.T) {
	provider.Index.Register(&MockProvider{
		id: "monitor-test-failure",
		pingFunc: func(*provider.ProviderConfig) error {
			return errors.New("probe failed")
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	monitor := a.monitor.Start(context.Background(), a.Definition().Monitor, provider.ProviderConfig{Type: "monitor-test-failure"}, newInferenceActivity(), a.emitter("", ""))
	var unavailable *Event
	for unavailable == nil {
		event := nextMonitorEvent(t, eventStream)
		if event.Phase == TurnPhaseProviderUnavailable {
			unavailable = event
		}
	}
	waitMonitor(t, monitor, "provider failure diagnostic")
	if unavailable.End || unavailable.Detail != "probe failed" {
		t.Fatalf("provider failure event = %+v, want non-terminal diagnostic", unavailable)
	}
}

// TestActivityMonitorSimultaneousStartsProbeOnce pins the shared throttle:
// while one operation's probe is in flight, a second monitor started on the
// same ActivityMonitor must not probe, must not emit a reachability
// conclusion, and must still join promptly. Each monitor's events keep their
// own turn attribution.
func TestActivityMonitorSimultaneousStartsProbeOnce(t *testing.T) {
	pingStarted := make(chan struct{})
	pingRelease := make(chan struct{})
	var pingCalls atomic.Int32
	provider.Index.Register(&MockProvider{
		id: "monitor-test-simultaneous",
		pingFunc: func(*provider.ProviderConfig) error {
			pingCalls.Add(1)
			close(pingStarted)
			<-pingRelease
			return nil
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	first := a.monitor.Start(ctx, a.Definition().Monitor, provider.ProviderConfig{Type: "monitor-test-simultaneous"}, newInferenceActivity(), a.emitter("turn-first", ""))
	var seen []*Event
	for {
		event := nextMonitorEvent(t, eventStream)
		seen = append(seen, event)
		if event.Phase == TurnPhaseCheckingProvider {
			if event.TurnID != "turn-first" {
				t.Fatalf("checking-provider event attributed to turn %q", event.TurnID)
			}
			break
		}
	}
	select {
	case <-pingStarted:
	case <-time.After(time.Second):
		t.Fatal("provider ping did not start after inactivity")
	}

	second := a.monitor.Start(ctx, a.Definition().Monitor, provider.ProviderConfig{Type: "monitor-test-simultaneous"}, newInferenceActivity(), a.emitter("turn-second", ""))
	// The second monitor's probe is rejected by the in-flight reservation, so
	// its loop exits and its join returns while the first probe is still
	// outstanding.
	waitMonitor(t, second, "throttled second monitor")
	if got := pingCalls.Load(); got != 1 {
		t.Fatalf("ping called %d times while one probe was in flight, want exactly once", got)
	}

	close(pingRelease)
	waitMonitor(t, first, "first monitor")

	seen = append(seen, drainMonitorEvents(eventStream)...)
	phases := map[string][]TurnPhase{}
	for _, event := range seen {
		phases[event.TurnID] = append(phases[event.TurnID], event.Phase)
	}
	if got := phases["turn-first"]; len(got) != 3 || got[0] != TurnPhaseNoRecentActivity || got[1] != TurnPhaseCheckingProvider || got[2] != TurnPhaseProviderReachable {
		t.Fatalf("turn-first monitor phases = %v, want idle, checking, reachable", got)
	}
	if got := phases["turn-second"]; len(got) != 1 || got[0] != TurnPhaseNoRecentActivity {
		t.Fatalf("turn-second monitor phases = %v, want only the idle warning", got)
	}
}

// TestActivityMonitorStopDuringProbeDiscardsConclusion pins the stop/join
// contract: the loop exits promptly on Stop even while the probe goroutine is
// outstanding, Wait covers that outstanding probe within its bounded probe
// timeout, and a stopped monitor emits no reachability conclusion.
func TestActivityMonitorStopDuringProbeDiscardsConclusion(t *testing.T) {
	pingStarted := make(chan struct{})
	pingRelease := make(chan struct{})
	var pingCalls atomic.Int32
	provider.Index.Register(&MockProvider{
		id: "monitor-test-stop",
		pingFunc: func(*provider.ProviderConfig) error {
			pingCalls.Add(1)
			close(pingStarted)
			<-pingRelease
			return nil
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	monitor := a.monitor.Start(ctx, a.Definition().Monitor, provider.ProviderConfig{Type: "monitor-test-stop"}, newInferenceActivity(), a.emitter("", ""))
	for {
		if nextMonitorEvent(t, eventStream).Phase == TurnPhaseCheckingProvider {
			break
		}
	}
	select {
	case <-pingStarted:
	case <-time.After(time.Second):
		t.Fatal("provider ping did not start after inactivity")
	}

	monitor.Stop()
	// The monitor loop exits promptly even though the probe is still running.
	select {
	case <-monitor.loopDone:
	case <-time.After(time.Second):
		t.Fatal("monitor loop did not exit promptly after Stop")
	}

	// Wait covers the outstanding probe: while the probe is still held, Wait
	// must not return.
	joined := make(chan struct{})
	go func() {
		monitor.Wait()
		close(joined)
	}()
	select {
	case <-joined:
		t.Fatal("monitor Wait returned while the probe was still outstanding")
	case <-time.After(150 * time.Millisecond):
	}
	// Wait completes once the probe finishes; the probe's own bounded client
	// timeout is the outer limit.
	close(pingRelease)
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("monitor did not finish (join over an outstanding probe)")
	}
	if got := pingCalls.Load(); got != 1 {
		t.Fatalf("ping called %d times, want exactly once", got)
	}
	for _, event := range drainMonitorEvents(eventStream) {
		if event.Phase == TurnPhaseProviderReachable || event.Phase == TurnPhaseProviderUnavailable {
			t.Fatalf("stopped monitor emitted conclusion phase %q", event.Phase)
		}
		if event.End {
			t.Fatalf("stopped monitor emitted terminal event phase %q", event.Phase)
		}
	}
}

// TestActivityMonitorCancellationDiscardsConclusion pins the same contract for
// a canceled operation context: the loop exits promptly, the outstanding probe
// result is discarded, and no misleading conclusion is emitted.
func TestActivityMonitorCancellationDiscardsConclusion(t *testing.T) {
	pingStarted := make(chan struct{})
	pingRelease := make(chan struct{})
	var pingCalls atomic.Int32
	provider.Index.Register(&MockProvider{
		id: "monitor-test-cancel",
		pingFunc: func(*provider.ProviderConfig) error {
			pingCalls.Add(1)
			close(pingStarted)
			<-pingRelease
			return nil
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	monitor := a.monitor.Start(ctx, a.Definition().Monitor, provider.ProviderConfig{Type: "monitor-test-cancel"}, newInferenceActivity(), a.emitter("", ""))
	for {
		if nextMonitorEvent(t, eventStream).Phase == TurnPhaseCheckingProvider {
			break
		}
	}
	select {
	case <-pingStarted:
	case <-time.After(time.Second):
		t.Fatal("provider ping did not start after inactivity")
	}

	cancel()
	select {
	case <-monitor.loopDone:
	case <-time.After(time.Second):
		t.Fatal("monitor loop did not exit promptly after cancellation")
	}
	// Wait covers the outstanding probe: while the probe is still held, Wait
	// must not return.
	joined := make(chan struct{})
	go func() {
		monitor.Wait()
		close(joined)
	}()
	select {
	case <-joined:
		t.Fatal("monitor Wait returned while the probe was still outstanding")
	case <-time.After(150 * time.Millisecond):
	}
	// Wait completes once the probe finishes; the probe's own bounded client
	// timeout is the outer limit.
	close(pingRelease)
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("monitor did not finish (join over a probe of a canceled operation)")
	}
	if got := pingCalls.Load(); got != 1 {
		t.Fatalf("ping called %d times, want exactly once", got)
	}
	for _, event := range drainMonitorEvents(eventStream) {
		if event.Phase == TurnPhaseProviderReachable || event.Phase == TurnPhaseProviderUnavailable {
			t.Fatalf("canceled monitor emitted conclusion phase %q", event.Phase)
		}
		if event.End {
			t.Fatalf("canceled monitor emitted terminal event phase %q", event.Phase)
		}
	}
}

// TestActivityMonitorStopDuringPingDelayStartsNoProbe pins the optional
// ping-delay window: a monitor stopped after the idle warning but before the
// delay elapses never probes, and its join returns without waiting on a probe
// that was never started.
func TestActivityMonitorStopDuringPingDelayStartsNoProbe(t *testing.T) {
	var pingCalls atomic.Int32
	provider.Index.Register(&MockProvider{
		id: "monitor-test-ping-delay",
		pingFunc: func(*provider.ProviderConfig) error {
			pingCalls.Add(1)
			return nil
		},
	})
	a := NewAgent(WithTurnMonitorOptions(TurnMonitorOptions{
		IdleWarningAfter:    5 * time.Millisecond,
		PingDelayAfterIdle:  500 * time.Millisecond,
		MinimumPingInterval: time.Second,
	}))
	eventStream, unsubscribe := a.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	monitor := a.monitor.Start(ctx, a.Definition().Monitor, provider.ProviderConfig{Type: "monitor-test-ping-delay"}, newInferenceActivity(), a.emitter("", ""))
	if phase := nextMonitorEvent(t, eventStream).Phase; phase != TurnPhaseNoRecentActivity {
		t.Fatalf("first monitor phase = %q, want the idle warning", phase)
	}
	monitor.Stop()
	waitMonitor(t, monitor, "monitor stopped during the ping delay")
	if got := pingCalls.Load(); got != 0 {
		t.Fatalf("ping called %d times, want none after a stop during the ping delay", got)
	}
	for _, event := range drainMonitorEvents(eventStream) {
		if event.Phase == TurnPhaseCheckingProvider || event.Phase == TurnPhaseProviderReachable || event.Phase == TurnPhaseProviderUnavailable {
			t.Fatalf("monitor stopped during the ping delay emitted phase %q", event.Phase)
		}
	}
}

// TestActivityMonitorPingThrottleUsesInjectedClock tests the throttle rule
// directly against injected clock values, with no timers involved: one probe
// at a time, and no new probe inside the minimum interval.
func TestActivityMonitorPingThrottleUsesInjectedClock(t *testing.T) {
	m := newActivityMonitor(newProviderTypeLifecycle(provider.Index))
	base := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	if !m.reservePing(base, 15*time.Second) {
		t.Fatal("the first probe was not reserved")
	}
	if m.reservePing(base.Add(time.Second), 15*time.Second) {
		t.Fatal("a second probe was reserved while one was in flight")
	}
	// This is the release the probe goroutine performs when it finishes.
	m.pingInFlight.Store(false)
	if m.reservePing(base.Add(time.Second), 15*time.Second) {
		t.Fatal("a probe was reserved inside the minimum interval")
	}
	if !m.reservePing(base.Add(16*time.Second), 15*time.Second) {
		t.Fatal("a probe was refused after the minimum interval")
	}
	if !m.lastPingAt.Equal(base.Add(16 * time.Second)) {
		t.Fatalf("last probe time = %v, want the reserved clock value", m.lastPingAt)
	}
}
