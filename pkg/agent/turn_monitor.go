package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yookoala/golemmus/pkg/provider"
)

// TurnMonitor watches an in-flight LLM generation or compaction and emits
// diagnostic phases when the stream goes idle.
type TurnMonitor interface {
	Monitor(ctx context.Context, stopped <-chan struct{}, activity *InferenceActivity, cfg *provider.ProviderConfig, emit func(*Event))
}

type TurnMonitorOptions struct {
	IdleWarningAfter    time.Duration
	PingDelayAfterIdle  time.Duration
	MinimumPingInterval time.Duration
}

func DefaultTurnMonitorOptions() TurnMonitorOptions {
	return TurnMonitorOptions{
		IdleWarningAfter:    10 * time.Second,
		PingDelayAfterIdle:  0,
		MinimumPingInterval: 15 * time.Second,
	}
}

type providerPingMonitor struct {
	options      TurnMonitorOptions
	lastPingMu   sync.Mutex
	lastPingAt   time.Time
	pingInFlight atomic.Bool
}

func newProviderPingMonitor(options TurnMonitorOptions) *providerPingMonitor {
	return &providerPingMonitor{options: options}
}

func (monitor *providerPingMonitor) SetOptions(options TurnMonitorOptions) {
	monitor.lastPingMu.Lock()
	monitor.options = options
	monitor.lastPingMu.Unlock()
}

func (monitor *providerPingMonitor) monitorOptions() TurnMonitorOptions {
	monitor.lastPingMu.Lock()
	defer monitor.lastPingMu.Unlock()
	return monitor.options
}

func (monitor *providerPingMonitor) Monitor(ctx context.Context, stopped <-chan struct{}, activity *InferenceActivity, cfg *provider.ProviderConfig, emit func(*Event)) {
	options := monitor.monitorOptions()
	timer := time.NewTimer(options.IdleWarningAfter)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stopped:
			return
		case <-activity.changed:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(options.IdleWarningAfter)
		case <-timer.C:
			if ctx.Err() != nil || channelClosed(stopped) {
				return
			}
			version, lastActivity := activity.snapshot()
			emit(&Event{
				Type:   EventTypeOperation,
				Phase:  TurnPhaseNoRecentActivity,
				Detail: time.Since(lastActivity).Round(time.Second).String(),
			})
			if options.PingDelayAfterIdle > 0 {
				delay := time.NewTimer(options.PingDelayAfterIdle)
				select {
				case <-ctx.Done():
					delay.Stop()
					return
				case <-stopped:
					delay.Stop()
					return
				case <-delay.C:
				}
			}
			if !monitor.reserveProviderPing(time.Now(), options.MinimumPingInterval) {
				return
			}
			emit(&Event{Type: EventTypeOperation, Phase: TurnPhaseCheckingProvider})
			result := make(chan error, 1)
			// ProviderType.Ping has no context; built-in clients bound this request with a 10-second timeout.
			go func() {
				defer monitor.pingInFlight.Store(false)
				result <- monitor.pingProvider(cfg)
			}()
			select {
			case <-ctx.Done():
				return
			case <-stopped:
				return
			case pingErr := <-result:
				if ctx.Err() != nil || channelClosed(stopped) {
					return
				}
				activity.emitIfUnchanged(version, func() {
					phase := TurnPhaseProviderReachable
					detail := "provider accepted a new health request"
					if pingErr != nil {
						phase, detail = TurnPhaseProviderUnavailable, pingErr.Error()
					}
					emit(&Event{Type: EventTypeOperation, Phase: phase, Detail: detail})
				})
				return
			}
		}
	}
}

func (monitor *providerPingMonitor) reserveProviderPing(now time.Time, minimumInterval time.Duration) bool {
	if !monitor.pingInFlight.CompareAndSwap(false, true) {
		return false
	}
	monitor.lastPingMu.Lock()
	defer monitor.lastPingMu.Unlock()
	if !monitor.lastPingAt.IsZero() && now.Sub(monitor.lastPingAt) < minimumInterval {
		monitor.pingInFlight.Store(false)
		return false
	}
	monitor.lastPingAt = now
	return true
}

func (monitor *providerPingMonitor) pingProvider(cfg *provider.ProviderConfig) error {
	if cfg == nil {
		return errors.New("active provider is not configured")
	}
	providerType, ok := provider.Index.Get(cfg.Type)
	if !ok {
		return fmt.Errorf("provider type %q is not registered", cfg.Type)
	}
	return providerType.Ping(cfg)
}

// InferenceActivity tracks stream progress during an active generation or compaction.
type InferenceActivity struct {
	mu      sync.Mutex
	version uint64
	last    time.Time
	changed chan struct{}
}

type inferenceActivity = InferenceActivity

func NewInferenceActivity() *InferenceActivity {
	return &InferenceActivity{last: time.Now(), changed: make(chan struct{}, 1)}
}

func newInferenceActivity() *InferenceActivity {
	return NewInferenceActivity()
}

func (activity *InferenceActivity) Touch() {
	activity.touch()
}

func (activity *InferenceActivity) Changed() <-chan struct{} {
	return activity.changed
}

func (activity *InferenceActivity) Snapshot() (uint64, time.Time) {
	return activity.snapshot()
}

func (activity *InferenceActivity) EmitIfUnchanged(version uint64, emit func()) bool {
	return activity.emitIfUnchanged(version, emit)
}

func (activity *InferenceActivity) touch() {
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
