package tool

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPauseScopeContextRoundTrip(t *testing.T) {
	if got := PauseScopeFrom(context.Background()); got != nil {
		t.Fatalf("PauseScopeFrom(Background) = %v, want nil", got)
	}
	scope := NewPauseScope(nil)
	ctx := WithPauseScope(context.Background(), scope)
	if got := PauseScopeFrom(ctx); got != scope {
		t.Fatalf("PauseScopeFrom(ctx) = %v, want %v", got, scope)
	}
}

func TestPauseScopeParticipantsBlockersAndOnChange(t *testing.T) {
	var changes atomic.Int32
	scope := NewPauseScope(func() {
		changes.Add(1)
	})

	p1 := scope.Join("subagent reviewer")
	p2 := scope.Join("custom-tool")

	p1.SetDraining("streaming response")
	p2.SetDraining("flushing batch")

	// Before RequestPause, ActiveBlockers still lists non-paused participants.
	want := []string{"subagent reviewer: streaming response", "custom-tool: flushing batch"}
	if got := scope.ActiveBlockers(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ActiveBlockers = %v, want %v", got, want)
	}

	if !scope.RequestPause() {
		t.Fatal("RequestPause() = false, want true")
	}
	if scope.RequestPause() {
		t.Fatal("second RequestPause() = true, want false (idempotent)")
	}

	p1.SetPaused()
	want = []string{"custom-tool: flushing batch"}
	if got := scope.ActiveBlockers(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ActiveBlockers after p1 paused = %v, want %v", got, want)
	}

	// Idempotent Leave() clears p2 cleanly.
	p2.Leave()
	p2.Leave()
	if got := scope.ActiveBlockers(); len(got) != 0 {
		t.Fatalf("ActiveBlockers after p2 leave = %v, want empty", got)
	}

	p1.Leave()
	if changes.Load() < 3 {
		t.Fatalf("expected onChange notifications, got %d", changes.Load())
	}
}

func TestPauseScopeRepeatedCyclesWaitAndSubscribe(t *testing.T) {
	scope := NewPauseScope(nil)
	var events []bool
	var mu sync.Mutex
	unsub := scope.Subscribe(func(requested bool) {
		mu.Lock()
		events = append(events, requested)
		mu.Unlock()
	})
	defer unsub()

	for cycle := 0; cycle < 3; cycle++ {
		pauseCh := scope.PauseCh()
		select {
		case <-pauseCh:
			t.Fatalf("cycle %d: pauseCh closed before RequestPause", cycle)
		default:
		}

		if !scope.RequestPause() {
			t.Fatalf("cycle %d: RequestPause() = false", cycle)
		}
		select {
		case <-pauseCh:
		default:
			t.Fatalf("cycle %d: pauseCh not closed after RequestPause", cycle)
		}

		done := make(chan error, 1)
		go func() {
			done <- scope.WaitIfPaused(context.Background())
		}()

		time.Sleep(10 * time.Millisecond)
		if !scope.Unpause() {
			t.Fatalf("cycle %d: Unpause() = false", cycle)
		}
		if scope.Unpause() {
			t.Fatalf("cycle %d: second Unpause() = true, want false", cycle)
		}

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("cycle %d: WaitIfPaused err = %v, want nil", cycle, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("cycle %d: WaitIfPaused did not wake on Unpause", cycle)
		}
	}

	mu.Lock()
	wantEvents := []bool{true, false, true, false, true, false}
	if !reflect.DeepEqual(events, wantEvents) {
		mu.Unlock()
		t.Fatalf("subscriber events = %v, want %v", events, wantEvents)
	}
	mu.Unlock()

	// Cancel wakes WaitIfPaused with context.Canceled.
	scope.RequestPause()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- scope.WaitIfPaused(ctx)
	}()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitIfPaused on cancel = %v, want context.Canceled", err)
	}
	scope.Unpause()
}

func TestPauseScopeEnterWaitAndConcurrency(t *testing.T) {
	var scope *PauseScope
	scope = NewPauseScope(func() {
		// Re-entering read methods from onChange must never deadlock.
		_ = scope.IsRequested()
		_ = scope.InWait()
		_ = scope.ActiveBlockers()
	})

	leaveWait := scope.EnterWait()
	if !scope.InWait() {
		t.Fatal("InWait() = false after EnterWait()")
	}
	leaveWait()
	leaveWait() // idempotent
	if scope.InWait() {
		t.Fatal("InWait() = true after leaveWait()")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := scope.Join("worker")
			defer p.Leave()
			for j := 0; j < 20; j++ {
				p.SetDraining("step")
				scope.RequestPause()
				p.SetPaused()
				_ = scope.ActiveBlockers()
				scope.Unpause()
				p.SetActive()
			}
		}()
	}
	wg.Wait()
}

func TestPauseScopeForkSharesSignalAndIsolatesEnterWait(t *testing.T) {
	var rootChanges, childWaitChanges atomic.Int32
	root := NewPauseScope(func() { rootChanges.Add(1) })
	child := root.Fork(func() { childWaitChanges.Add(1) })

	// Participants joined via child are visible on root.
	p := child.Join("depth-1")
	defer p.Leave()
	p.SetDraining("running")
	if blockers := root.ActiveBlockers(); len(blockers) != 1 || blockers[0] != "depth-1: running" {
		t.Fatalf("root.ActiveBlockers() = %v, want [depth-1: running]", blockers)
	}

	// Pause/unpause is shared between root and child.
	root.RequestPause()
	if !child.IsRequested() {
		t.Fatal("child.IsRequested() = false after root.RequestPause()")
	}

	// EnterWait on child MUST NOT affect root.InWait(), and vice versa.
	leaveChildWait := child.EnterWait()
	if !child.InWait() {
		t.Fatal("child.InWait() = false after child.EnterWait()")
	}
	if root.InWait() {
		t.Fatal("root.InWait() = true after child.EnterWait(); wait state leaked across Fork")
	}
	if childWaitChanges.Load() == 0 {
		t.Fatal("expected child onWaitChange callback to fire while paused")
	}

	leaveRootWait := root.EnterWait()
	if !root.InWait() {
		t.Fatal("root.InWait() = false after root.EnterWait()")
	}
	leaveChildWait()
	if child.InWait() {
		t.Fatal("child.InWait() = true after leaveChildWait()")
	}
	if !root.InWait() {
		t.Fatal("root.InWait() = false after leaveChildWait(); wait state leaked across Fork")
	}
	leaveRootWait()

	root.Unpause()
	if child.IsRequested() {
		t.Fatal("child.IsRequested() = true after root.Unpause()")
	}
}
