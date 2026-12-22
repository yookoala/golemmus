package tui

import (
	"sync"

	tea "github.com/charmbracelet/bubbletea"
)

// teaMsgDispatcher bridges synchronous wire-reader callbacks (such as
// RemoteAgentClient.readFrames) onto Bubble Tea's blocking Program.Send
// without ever blocking the caller or reordering notifications.
//
// Enqueue is O(1) and strictly non-blocking: messages are appended to a
// mutex-guarded FIFO queue and drained in arrival order by a single
// background goroutine. Close drops any undelivered messages and signals
// the pump goroutine to exit cleanly without blocking on a stuck send.
type teaMsgDispatcher struct {
	send     func(tea.Msg)
	mu       sync.Mutex
	queue    []tea.Msg
	closed   bool
	notifyCh chan struct{}
	doneCh   chan struct{}
}

func newTeaMsgDispatcher(send func(tea.Msg)) *teaMsgDispatcher {
	d := &teaMsgDispatcher{
		send:     send,
		notifyCh: make(chan struct{}, 1),
		doneCh:   make(chan struct{}),
	}
	go d.run()
	return d
}

// Enqueue appends msg to the FIFO queue without blocking. Calls after Close
// are ignored.
func (d *teaMsgDispatcher) Enqueue(msg tea.Msg) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.queue = append(d.queue, msg)
	select {
	case d.notifyCh <- struct{}{}:
	default:
	}
	d.mu.Unlock()
}

func (d *teaMsgDispatcher) run() {
	defer close(d.doneCh)
	for {
		d.mu.Lock()
		if d.closed {
			d.queue = nil
			d.mu.Unlock()
			return
		}
		if len(d.queue) == 0 {
			d.mu.Unlock()
			<-d.notifyCh
			continue
		}
		msg := d.queue[0]
		d.queue[0] = nil
		d.queue = d.queue[1:]
		if len(d.queue) == 0 {
			d.queue = nil
		}
		d.mu.Unlock()

		if d.send != nil {
			d.send(msg)
		}
	}
}

// Close marks the dispatcher closed, drops any undelivered queued messages,
// and wakes the background pump so it exits cleanly. It is idempotent and
// never blocks even if an in-flight send has not yet returned.
func (d *teaMsgDispatcher) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.queue = nil
	select {
	case d.notifyCh <- struct{}{}:
	default:
	}
	d.mu.Unlock()
}

// done returns a channel closed when the pump goroutine has exited.
func (d *teaMsgDispatcher) done() <-chan struct{} {
	return d.doneCh
}
