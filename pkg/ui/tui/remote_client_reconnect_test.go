package tui

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yookoala/golemmus/pkg/wire"
)

// fakeHubServerConn serves JSON-RPC frames over the server side of a net.Pipe.
type fakeHubServerConn struct {
	conn       net.Conn
	mu         sync.Mutex
	methods    []string
	authTokens []string
	blackhole  atomic.Bool
	done       chan struct{}
}

func newFakeHubPipe(t *testing.T, blackhole bool) (net.Conn, *fakeHubServerConn) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	srv := &fakeHubServerConn{
		conn: serverConn,
		done: make(chan struct{}),
	}
	srv.blackhole.Store(blackhole)
	go srv.serve()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	return clientConn, srv
}

func (s *fakeHubServerConn) serve() {
	defer close(s.done)
	reader := bufio.NewReader(s.conn)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var req wire.Request
			if json.Unmarshal(line, &req) == nil {
				s.mu.Lock()
				s.methods = append(s.methods, req.Method)
				if req.Method == wire.MethodAuth {
					var p wire.AuthParams
					_ = json.Unmarshal(req.Params, &p)
					s.authTokens = append(s.authTokens, p.Token)
				}
				s.mu.Unlock()

				if s.blackhole.Load() {
					// Simulate a blackholed socket: read request, never reply.
					continue
				}
				resp := wire.Response{ID: req.ID, Result: json.RawMessage(`{"status":"ok"}`)}
				encoded, _ := json.Marshal(resp)
				_, _ = s.conn.Write(append(encoded, '\n'))
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *fakeHubServerConn) Methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.methods...)
}

func (s *fakeHubServerConn) AuthTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.authTokens...)
}

func TestRemoteAgentClient_ReconnectBackoffAuthPingAndEvents(t *testing.T) {
	conn1, srv1 := newFakeHubPipe(t, false)
	client := NewRemoteAgentClient(conn1)
	defer client.Close()

	client.reconnectGracePeriod = 0
	client.reconnectInitialBackoff = 15 * time.Millisecond
	client.reconnectMaxBackoff = 40 * time.Millisecond
	client.heartbeatInterval = 5 * time.Second
	client.heartbeatIdleThreshold = 10 * time.Second
	client.SetAuthToken("secret-token")

	var (
		evMu   sync.Mutex
		events []HubReconnectEvent
	)
	reconnectedCh := make(chan struct{}, 1)
	client.SetReconnectHandler(func(ev HubReconnectEvent) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
		if ev.State == HubConnReconnected {
			select {
			case reconnectedCh <- struct{}{}:
			default:
			}
		}
	})

	var dialAttempts atomic.Int32
	var srv2 *fakeHubServerConn
	var srv2Mu sync.Mutex
	client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
		n := dialAttempts.Add(1)
		if n <= 2 {
			return nil, errors.New("network unreachable")
		}
		c2, s2 := newFakeHubPipe(t, false)
		srv2Mu.Lock()
		srv2 = s2
		srv2Mu.Unlock()
		return c2, nil
	})

	// Sanity check initial connection works.
	if err := client.PingWithTimeout(time.Second); err != nil {
		t.Fatalf("initial PingWithTimeout: %v", err)
	}

	// Drop the first transport from the server side.
	_ = srv1.conn.Close()

	select {
	case <-reconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for HubConnReconnected")
	}

	if got := dialAttempts.Load(); got != 3 {
		t.Fatalf("dialAttempts = %d, want 3", got)
	}

	// Verify Auth + Ping ran on the reconnected stream before HubConnReconnected.
	srv2Mu.Lock()
	s2 := srv2
	srv2Mu.Unlock()
	methods := s2.Methods()
	if len(methods) < 2 || methods[0] != wire.MethodAuth || methods[1] != wire.MethodPing {
		t.Fatalf("reconnected server methods = %v, want [auth ping ...]", methods)
	}
	tokens := s2.AuthTokens()
	if len(tokens) != 1 || tokens[0] != "secret-token" {
		t.Fatalf("auth tokens = %v, want [secret-token]", tokens)
	}

	// Verify subsequent RPCs succeed over the new transport.
	if err := client.PingWithTimeout(time.Second); err != nil {
		t.Fatalf("post-reconnect PingWithTimeout: %v", err)
	}

	// Verify Reconnecting -> Reconnected event sequence.
	evMu.Lock()
	defer evMu.Unlock()
	if len(events) < 2 {
		t.Fatalf("expected at least 2 reconnect events, got %+v", events)
	}
	if events[0].State != HubConnReconnecting {
		t.Fatalf("first event state = %q, want %q", events[0].State, HubConnReconnecting)
	}
	if events[len(events)-1].State != HubConnReconnected {
		t.Fatalf("last event state = %q, want %q", events[len(events)-1].State, HubConnReconnected)
	}
}

func TestRemoteAgentClient_StaleReadFramesEOFIgnored(t *testing.T) {
	conn1, srv1 := newFakeHubPipe(t, false)
	client := NewRemoteAgentClient(conn1)
	defer client.Close()

	client.reconnectGracePeriod = 0
	client.reconnectInitialBackoff = 10 * time.Millisecond
	client.reconnectMaxBackoff = 20 * time.Millisecond
	client.heartbeatInterval = 5 * time.Second

	reconnectedCh := make(chan struct{}, 2)
	var reconnectingAfterSuccess atomic.Int32
	var reconnectedOnce atomic.Bool
	client.SetReconnectHandler(func(ev HubReconnectEvent) {
		if ev.State == HubConnReconnected {
			reconnectedOnce.Store(true)
			select {
			case reconnectedCh <- struct{}{}:
			default:
			}
		} else if ev.State == HubConnReconnecting && reconnectedOnce.Load() {
			reconnectingAfterSuccess.Add(1)
		}
	})

	client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
		c2, _ := newFakeHubPipe(t, false)
		return c2, nil
	})

	// Drop connection 1 -> reconnect to generation 2.
	_ = srv1.conn.Close()
	select {
	case <-reconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect")
	}

	// Simulate a late EOF from stale generation 1.
	client.handleTransportDrop(1, io.EOF)

	// New connection (generation 2) must remain healthy and not re-enter reconnect.
	if err := client.PingWithTimeout(time.Second); err != nil {
		t.Fatalf("PingWithTimeout after stale drop failed: %v", err)
	}
	if got := reconnectingAfterSuccess.Load(); got != 0 {
		t.Fatalf("stale drop triggered %d reconnect(s), want 0", got)
	}
}

func TestRemoteAgentClient_HeartbeatTimeoutKillsBlackholedConnAndReconnects(t *testing.T) {
	// First connection is blackholed (accepts writes, never replies).
	conn1, _ := newFakeHubPipe(t, true)
	client := NewRemoteAgentClient(conn1)
	defer client.Close()

	client.heartbeatInterval = 20 * time.Millisecond
	client.heartbeatIdleThreshold = 20 * time.Millisecond
	client.heartbeatPingTimeout = 40 * time.Millisecond
	client.reconnectGracePeriod = 0
	client.reconnectInitialBackoff = 10 * time.Millisecond
	client.reconnectMaxBackoff = 20 * time.Millisecond

	reconnectedCh := make(chan struct{}, 1)
	client.SetReconnectHandler(func(ev HubReconnectEvent) {
		if ev.State == HubConnReconnected {
			select {
			case reconnectedCh <- struct{}{}:
			default:
			}
		}
	})

	client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
		c2, _ := newFakeHubPipe(t, false)
		return c2, nil
	})

	select {
	case <-reconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for heartbeat to kill blackholed conn and reconnect")
	}

	if err := client.PingWithTimeout(time.Second); err != nil {
		t.Fatalf("post-heartbeat-reconnect PingWithTimeout: %v", err)
	}
}

func TestRemoteAgentClient_CloseDuringBackoffCancelsCleanly(t *testing.T) {
	conn1, srv1 := newFakeHubPipe(t, false)
	client := NewRemoteAgentClient(conn1)

	client.reconnectGracePeriod = 0
	client.reconnectInitialBackoff = 5 * time.Second
	client.reconnectMaxBackoff = 15 * time.Second
	client.heartbeatInterval = 5 * time.Second

	backoffEntered := make(chan struct{}, 1)
	client.SetReconnectHandler(func(ev HubReconnectEvent) {
		if ev.State == HubConnReconnecting && ev.NextRetryIn > 0 {
			select {
			case backoffEntered <- struct{}{}:
			default:
			}
		}
	})

	client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
		return nil, errors.New("still offline")
	})

	// Drop connection to enter backoff wait.
	_ = srv1.conn.Close()

	select {
	case <-backoffEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting to enter reconnect backoff")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- client.Close()
	}()

	select {
	case <-closeDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Close() blocked during active reconnect backoff")
	}

	// Context must be cancelled and subsequent RPCs must fail immediately.
	if client.clientCtx.Err() == nil {
		t.Fatal("expected clientCtx to be cancelled after Close()")
	}
	if err := client.PingWithTimeout(time.Second); err == nil {
		t.Fatal("expected PingWithTimeout after Close() to fail")
	}
}

func TestRemoteAgentClient_CloseDuringVerificationEmitsNoBackoffEvent(t *testing.T) {
	conn1, srv1 := newFakeHubPipe(t, false)
	client := NewRemoteAgentClient(conn1)

	client.reconnectGracePeriod = 0
	client.reconnectInitialBackoff = 5 * time.Second
	client.reconnectMaxBackoff = 15 * time.Second
	client.heartbeatInterval = 5 * time.Second
	client.heartbeatPingTimeout = 5 * time.Second
	client.SetAuthToken("secret-token")

	var (
		evMu          sync.Mutex
		backoffEvents []HubReconnectEvent
	)
	client.SetReconnectHandler(func(ev HubReconnectEvent) {
		if ev.State == HubConnReconnecting && ev.NextRetryIn > 0 {
			evMu.Lock()
			backoffEvents = append(backoffEvents, ev)
			evMu.Unlock()
		}
	})

	dialedCh := make(chan struct{}, 1)
	client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
		// Return a blackholed pipe so Auth verification blocks until Close().
		c2, _ := newFakeHubPipe(t, true)
		select {
		case dialedCh <- struct{}{}:
		default:
		}
		return c2, nil
	})

	_ = srv1.conn.Close()

	select {
	case <-dialedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect dial")
	}
	// Give reconnectLoop a brief moment to enter Auth verification.
	time.Sleep(25 * time.Millisecond)

	if err := client.Close(); err != nil {
		// Close may return an error if pipe already closed; that's fine.
		_ = err
	}
	time.Sleep(25 * time.Millisecond)

	evMu.Lock()
	defer evMu.Unlock()
	if len(backoffEvents) != 0 {
		t.Fatalf("expected no backoff HubConnReconnecting events after Close() during verification, got %+v", backoffEvents)
	}
}

func TestRemoteAgentClient_WithoutDialerPreservesHubDisconnectedBehavior(t *testing.T) {
	conn1, srv1 := newFakeHubPipe(t, false)
	client := NewRemoteAgentClient(conn1)
	defer client.Close()

	statusCh := make(chan wire.SessionStatus, 1)
	client.SetSessionStatusHandler(func(status wire.SessionStatus) {
		select {
		case statusCh <- status:
		default:
		}
	})

	_ = srv1.conn.Close()

	select {
	case status := <-statusCh:
		if status.Error != "hub_disconnected" {
			t.Fatalf("status.Error = %q, want hub_disconnected", status.Error)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hub_disconnected status")
	}

	select {
	case <-client.closed:
	case <-time.After(time.Second):
		t.Fatal("expected client.closed to be closed when dialer == nil")
	}
}

func TestRemoteAgentClient_EventGapReconnectsInsteadOfTerminating(t *testing.T) {
	conn1, srv1 := newFakeHubPipe(t, false)
	client := NewRemoteAgentClient(conn1)
	defer client.Close()

	client.SetReconnectTiming(0, 10*time.Millisecond, 30*time.Millisecond)
	client.heartbeatInterval = 5 * time.Second

	var (
		evMu          sync.Mutex
		sawDisconnect bool
		sawReconnect  bool
	)
	reconnectedCh := make(chan struct{}, 2)
	client.SetReconnectHandler(func(ev HubReconnectEvent) {
		evMu.Lock()
		if ev.State == HubConnDisconnected {
			sawDisconnect = true
		}
		if ev.State == HubConnReconnecting {
			sawReconnect = true
		}
		evMu.Unlock()
		if ev.State == HubConnReconnected {
			select {
			case reconnectedCh <- struct{}{}:
			default:
			}
		}
	})

	client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
		c2, _ := newFakeHubPipe(t, false)
		return c2, nil
	})

	if err := client.PingWithTimeout(time.Second); err != nil {
		t.Fatalf("initial ping: %v", err)
	}

	// Exhaust event_gap retry budget (remoteGapRetryBudget == 1, so 2nd gap exhausts it).
	client.gapMu.Lock()
	client.gapRetries = remoteGapRetryBudget
	client.gapMu.Unlock()
	client.handleEventGap(wire.EventGapParams{FromSeq: 5})

	select {
	case <-reconnectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect after event_gap budget exhaustion")
	}

	select {
	case <-client.closed:
		t.Fatal("client.closed should NOT be closed on event_gap when dialer is configured")
	default:
	}

	evMu.Lock()
	disc := sawDisconnect
	reconn := sawReconnect
	evMu.Unlock()
	if disc {
		t.Fatal("unexpected HubConnDisconnected on event_gap with dialer configured")
	}
	if !reconn {
		t.Fatal("expected HubConnReconnecting on event_gap")
	}
	_ = srv1
	if err := client.PingWithTimeout(time.Second); err != nil {
		t.Fatalf("post-event_gap reconnect ping failed: %v", err)
	}
}

func TestRemoteAgentClient_GracePeriodHonoredAndNudgeable(t *testing.T) {
	t.Run("honors grace period before first dial", func(t *testing.T) {
		conn1, srv1 := newFakeHubPipe(t, false)
		client := NewRemoteAgentClient(conn1)
		defer client.Close()

		grace := 120 * time.Millisecond
		client.SetReconnectTiming(grace, 10*time.Millisecond, 30*time.Millisecond)
		client.heartbeatInterval = 5 * time.Second

		graceEventCh := make(chan HubReconnectEvent, 1)
		reconnectedCh := make(chan struct{}, 1)
		client.SetReconnectHandler(func(ev HubReconnectEvent) {
			if ev.State == HubConnReconnecting && ev.NextRetryIn == grace {
				select {
				case graceEventCh <- ev:
				default:
				}
			}
			if ev.State == HubConnReconnected {
				select {
				case reconnectedCh <- struct{}{}:
				default:
				}
			}
		})

		dropAt := time.Now()
		var firstDialAt atomic.Int64
		client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
			firstDialAt.CompareAndSwap(0, time.Now().UnixNano())
			c2, _ := newFakeHubPipe(t, false)
			return c2, nil
		})

		_ = srv1.conn.Close()

		select {
		case ev := <-graceEventCh:
			if ev.Attempt != 1 || ev.NextRetryIn != grace {
				t.Fatalf("grace event = %+v, want Attempt=1 NextRetryIn=%v", ev, grace)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for grace period HubConnReconnecting event")
		}

		select {
		case <-reconnectedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for reconnect after grace period")
		}

		elapsed := time.Unix(0, firstDialAt.Load()).Sub(dropAt)
		if elapsed < 80*time.Millisecond {
			t.Fatalf("first dial happened too early (%v < 80ms); grace period %v was not honored", elapsed, grace)
		}
	})

	t.Run("TriggerReconnect interrupts grace period immediately", func(t *testing.T) {
		conn1, srv1 := newFakeHubPipe(t, false)
		client := NewRemoteAgentClient(conn1)
		defer client.Close()

		client.SetReconnectTiming(5*time.Second, 10*time.Millisecond, 30*time.Millisecond)
		client.heartbeatInterval = 5 * time.Second

		graceEntered := make(chan struct{}, 1)
		reconnectedCh := make(chan struct{}, 1)
		client.SetReconnectHandler(func(ev HubReconnectEvent) {
			if ev.State == HubConnReconnecting && ev.NextRetryIn == 5*time.Second {
				select {
				case graceEntered <- struct{}{}:
				default:
				}
			}
			if ev.State == HubConnReconnected {
				select {
				case reconnectedCh <- struct{}{}:
				default:
				}
			}
		})

		client.SetDialer(func(ctx context.Context) (io.ReadWriteCloser, error) {
			c2, _ := newFakeHubPipe(t, false)
			return c2, nil
		})

		_ = srv1.conn.Close()

		select {
		case <-graceEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for grace period")
		}

		nudgeAt := time.Now()
		client.TriggerReconnect()

		select {
		case <-reconnectedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for nudged reconnect")
		}
		if elapsed := time.Since(nudgeAt); elapsed > time.Second {
			t.Fatalf("nudged reconnect took %v, expected immediate retry", elapsed)
		}
	})
}
