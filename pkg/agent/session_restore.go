package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

var ErrSessionRestoreBusy = errors.New("session restore is unavailable while the agent is busy")

const sessionRestoreLeaseTTL = 30 * time.Second

type SessionRestoreHandoff struct {
	client        *Agent
	operation     *OperationHandle
	session       session.Session
	lease         session.Lease
	messages      []llms.MessageContent
	lastUserIndex int
	transcript    *transcript.Transcript
	mu            sync.Mutex
	done          chan struct{}
	resolved      bool
	err           error
}

// PrepareSessionRestore takes the operation boundary for the restore and hands
// it to the returned handoff, which holds it until the installation is
// acknowledged or rejected.
func (a *Agent) PrepareSessionRestore(id string) (*SessionRestoreHandoff, error) {
	operation, ok := a.tryAcquireOperation()
	if !ok {
		return nil, ErrSessionRestoreBusy
	}
	return a.prepareSessionRestore(id, operation)
}

func (a *Agent) prepareSessionRestore(id string, operation *OperationHandle) (handoff *SessionRestoreHandoff, err error) {
	var lease session.Lease
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	defer func() {
		if err != nil {
			if lease != "" {
				_ = a.dependencies.Sessions.ReleaseLease(context.Background(), id, lease)
			}
			operation.finish()
		}
	}()
	if a.dependencies.Sessions == nil || a.dependencies.SessionDirectory == "" || a.isShuttingDown() {
		return nil, errors.New("conversation restoration is unavailable")
	}
	leased, acquired, err := a.dependencies.Sessions.AcquireLease(context.Background(), id, a.dependencies.SessionDirectory, sessionRestoreLeaseTTL)
	if err != nil {
		return nil, err
	}
	lease = acquired
	if leased.Directory != a.dependencies.SessionDirectory || leased.Version != session.Version {
		return nil, errors.New("incompatible conversation session")
	}
	messages, lastUserIndex, err := DecodeHistory(leased.History)
	if err != nil {
		return nil, err
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(leased.Transcript, &snapshot); err != nil {
		return nil, fmt.Errorf("decode session transcript: %w", err)
	}
	normalized, err := transcript.NormalizeInterrupted(snapshot)
	if err != nil {
		return nil, err
	}
	restored, err := transcript.Restore(normalized)
	if err != nil {
		return nil, err
	}
	handoff = &SessionRestoreHandoff{client: a, operation: operation, session: leased, lease: lease, messages: messages, lastUserIndex: lastUserIndex, transcript: restored, done: make(chan struct{})}
	go handoff.monitor()
	return handoff, nil
}

// Session returns the aggregate acquired during preparation, as a defensive
// copy suitable for public events. The lease capability is deliberately not
// part of this value; it is exposed only through Lease.
func (handoff *SessionRestoreHandoff) Session() session.Session {
	value := handoff.session.Clone()
	value.Lease = ""
	value.LeaseExpiresAt = nil
	return value
}

// Lease returns the internal lease capability held by this handoff. It must
// not be published as wire data.
func (handoff *SessionRestoreHandoff) Lease() session.Lease {
	return handoff.lease
}

func (handoff *SessionRestoreHandoff) Transcript() transcript.Snapshot {
	return handoff.transcript.Snapshot()
}

func (handoff *SessionRestoreHandoff) Commit(install func() error) error {
	handoff.mu.Lock()
	if handoff.resolved {
		handoff.mu.Unlock()
		return errors.New("session restore handoff is no longer pending")
	}
	err := handoff.commit(install)
	handoff.resolve(err)
	handoff.mu.Unlock()
	handoff.operation.finish()
	close(handoff.done)
	return err
}

func (handoff *SessionRestoreHandoff) commit(install func() error) error {
	if install == nil || handoff.client.isShuttingDown() {
		return errors.New("session restore handoff cannot be installed")
	}
	if err := handoff.operation.Context().Err(); err != nil {
		return err
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	current, err := handoff.client.dependencies.Sessions.Load(context.Background(), handoff.session.ID, handoff.session.Directory)
	if err != nil {
		return err
	}
	if current.Directory != handoff.session.Directory || current.Lease != handoff.lease {
		return session.ErrOwnershipLost
	}
	if err := handoff.client.dependencies.Sessions.RenewLease(context.Background(), current.ID, handoff.lease, sessionRestoreLeaseTTL); err != nil {
		return err
	}
	if err := install(); err != nil {
		return err
	}
	handoff.client.history.Install(handoff.messages, handoff.lastUserIndex)
	return nil
}

func (handoff *SessionRestoreHandoff) Reject(err error) {
	handoff.mu.Lock()
	if handoff.resolved {
		handoff.mu.Unlock()
		return
	}
	if err == nil {
		err = errors.New("session restore handoff rejected")
	}
	handoff.resolve(err)
	handoff.mu.Unlock()
	handoff.operation.finish()
	close(handoff.done)
}

func (handoff *SessionRestoreHandoff) resolve(err error) {
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	if err != nil {
		if releaseErr := handoff.client.dependencies.Sessions.ReleaseLease(context.Background(), handoff.session.ID, handoff.lease); releaseErr != nil && !errors.Is(releaseErr, session.ErrNotFound) {
			err = errors.Join(err, releaseErr)
		}
	}
	handoff.err = err
	handoff.resolved = true
}

func (handoff *SessionRestoreHandoff) Wait() error {
	<-handoff.done
	return handoff.err
}

func (handoff *SessionRestoreHandoff) monitor() {
	timer := time.NewTimer(sessionRestoreLeaseTTL)
	defer timer.Stop()
	select {
	case <-handoff.done:
	case <-handoff.client.chDone:
		handoff.Reject(errors.New("agent stopped during session restore"))
	case <-handoff.operation.Context().Done():
		handoff.Reject(handoff.operation.Context().Err())
	case <-timer.C:
		handoff.Reject(errors.New("session restore handoff timed out"))
	}
}
