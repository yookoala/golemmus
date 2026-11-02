package agent

import (
	"context"
	"errors"
	"testing"
)

func TestOperationGateScheduleDefersAndSupersedesActions(t *testing.T) {
	gate := newOperationGate()
	if !gate.BeginOperation() {
		t.Fatal("BeginOperation() = false, want true")
	}

	var ran string
	first := &struct{ name string }{name: "first"}
	second := &struct{ name string }{name: "second"}
	if outcome, previous := gate.ScheduleOrDefer(first, func() { ran = "first" }); outcome != ScheduleDeferred || previous != nil {
		t.Fatalf("first ScheduleOrDefer() = (%v, %v), want (%v, nil)", outcome, previous, ScheduleDeferred)
	}
	if outcome, previous := gate.ScheduleOrDefer(second, func() { ran = "second" }); outcome != ScheduleDeferred || previous != first {
		t.Fatalf("second ScheduleOrDefer() = (%v, %v), want (%v, first)", outcome, previous, ScheduleDeferred)
	}

	gate.FinishOperation()
	if ran != "second" {
		t.Fatalf("deferred action ran %q, want second", ran)
	}
}

func TestOperationGateTrackedCommandDrainsBeforeOperation(t *testing.T) {
	gate := newOperationGate()
	reserved := false
	enqueued := false
	if err := gate.TrackCommandSend(func() { reserved = true }, func() error {
		if !reserved {
			t.Fatal("enqueue callback ran before reservation")
		}
		enqueued = true
		return nil
	}); err != nil {
		t.Fatalf("TrackCommandSend() error = %v", err)
	}
	if !enqueued {
		t.Fatal("enqueue callback was not called")
	}
	if gate.TryBeginCommand() {
		t.Fatal("TryBeginCommand() = true while a command is unresolved, want false")
	}
	gate.ResolveTrackedCommand()
	if !gate.TryBeginCommand() {
		t.Fatal("TryBeginCommand() = false after command resolution, want true")
	}
	gate.FinishOperation()
}

func TestOperationGateTrackCommandSendRollsBackOnEnqueueError(t *testing.T) {
	gate := newOperationGate()
	wantErr := errors.New("command intake is busy")
	if err := gate.TrackCommandSend(func() {}, func() error { return wantErr }); !errors.Is(err, wantErr) {
		t.Fatalf("TrackCommandSend() error = %v, want %v", err, wantErr)
	}
	if !gate.TryBeginCommand() {
		t.Fatal("TryBeginCommand() = false after enqueue rollback, want true")
	}
	gate.FinishOperation()
}

func TestOperationGateShutdownAndCancelContext(t *testing.T) {
	gate := newOperationGate()
	ctx, cleanup := gate.WithCancelContext(context.Background())
	gate.Terminate()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("Terminate() did not cancel the active context")
	}
	cleanup()
	if err := gate.TrackCommandSend(func() {}, func() error { return nil }); err != nil {
		t.Fatalf("TrackCommandSend() before shutdown error = %v", err)
	}
	gate.ResolveTrackedCommand()
	gate.Exit(nil)
	if !gate.IsShuttingDown() {
		t.Fatal("IsShuttingDown() = false after Exit(), want true")
	}
	if err := gate.TrackCommandSend(func() {}, func() error { return nil }); err == nil {
		t.Fatal("TrackCommandSend() after shutdown error = nil, want an error")
	}
}
