package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
)

const leaseTTL = 30 * time.Second

// PrepareOptions wires the caller-side runtime into a restore handoff: the
// session that receives the restored history, the caller context and done
// signal that the lease monitor watches, the callback that releases the
// caller's operation gate exactly once, and the callback that runs after the
// restored history has been installed.
type PrepareOptions struct {
	Target     *session.Session
	Ctx        context.Context
	AgentDone  <-chan int
	OnResolve  func()
	OnRestored func()
}

// SessionRestoreHandoff holds a leased conversation session whose decoded
// history and normalized transcript are prepared for installation. The
// caller acknowledges the handoff with Commit (which re-validates the lease,
// installs the aggregate into the target session, and releases the operation
// gate) or refuses it with Reject. The handoff also rejects itself when the
// caller stops, its context ends, or the lease monitor times out.
type SessionRestoreHandoff struct {
	manager       *Manager
	session       db.ConversationSession
	leaseToken    string
	messages      []llms.MessageContent
	lastUserIndex int
	transcript    *transcript.Transcript
	target        *session.Session
	ctx           context.Context
	agentDone     <-chan int
	onResolve     func()
	onRestored    func()
	mu            sync.Mutex
	done          chan struct{}
	resolved      bool
	err           error
}

// PrepareRestore acquires the conversation session lease and prepares the
// restore handoff for id. On preparation failure the lease is released before
// the error is returned.
func (m *Manager) PrepareRestore(id string, opts PrepareOptions) (handoff *SessionRestoreHandoff, err error) {
	leaseToken := uuid.NewString()
	leased := false
	defer func() {
		if err != nil && leased {
			_ = m.db.ReleaseConversationSessionLease(id, leaseToken)
		}
	}()
	conversation, err := m.db.LeaseConversationSession(id, m.directory, leaseToken, leaseTTL)
	if err != nil {
		return nil, err
	}
	leased = true
	if conversation.Directory != m.directory || conversation.Version != db.ConversationSessionVersion {
		return nil, errors.New("incompatible conversation session")
	}
	messages, lastUserIndex, err := session.DecodeHistory(conversation.History)
	if err != nil {
		return nil, err
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(conversation.Transcript, &snapshot); err != nil {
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
	handoff = &SessionRestoreHandoff{manager: m, session: conversation, leaseToken: leaseToken, messages: messages, lastUserIndex: lastUserIndex, transcript: restored, target: opts.Target, ctx: opts.Ctx, agentDone: opts.AgentDone, onResolve: opts.OnResolve, onRestored: opts.OnRestored, done: make(chan struct{})}
	go handoff.monitor()
	return handoff, nil
}

// Session returns a cloned snapshot of the acquired conversation session.
func (handoff *SessionRestoreHandoff) Session() db.ConversationSession {
	conversation := handoff.session
	conversation.History = append([]byte(nil), conversation.History...)
	conversation.Transcript = append([]byte(nil), conversation.Transcript...)
	if conversation.LeaseExpiresAt != nil {
		expiresAt := *conversation.LeaseExpiresAt
		conversation.LeaseExpiresAt = &expiresAt
	}
	return conversation
}

// LeaseToken returns the lease token held by the handoff.
func (handoff *SessionRestoreHandoff) LeaseToken() string {
	return handoff.leaseToken
}

// Transcript returns the normalized transcript prepared from the acquired aggregate.
func (handoff *SessionRestoreHandoff) Transcript() transcript.Snapshot {
	return handoff.transcript.Snapshot()
}

// Commit re-validates the lease, runs install, installs the prepared history
// into the target session, resolves the handoff, and releases the caller's
// operation gate exactly once.
func (handoff *SessionRestoreHandoff) Commit(install func() error) error {
	handoff.mu.Lock()
	if handoff.resolved {
		handoff.mu.Unlock()
		return errors.New("session restore handoff is no longer pending")
	}
	err := handoff.commit(install)
	handoff.resolve(err)
	handoff.mu.Unlock()
	if handoff.onResolve != nil {
		handoff.onResolve()
	}
	close(handoff.done)
	return err
}

func (handoff *SessionRestoreHandoff) commit(install func() error) error {
	if install == nil || handoff.shuttingDown() {
		return errors.New("session restore handoff cannot be installed")
	}
	if err := handoff.ctx.Err(); err != nil {
		return err
	}
	current, err := handoff.manager.db.GetConversationSession(handoff.session.ID, handoff.session.Directory)
	if err != nil {
		return err
	}
	if current.Directory != handoff.session.Directory || current.LeaseToken != handoff.leaseToken {
		return db.ErrSessionOwnershipLost
	}
	if err := handoff.manager.db.RenewConversationSessionLease(current.ID, handoff.leaseToken, leaseTTL); err != nil {
		return err
	}
	if err := install(); err != nil {
		return err
	}
	handoff.target.InstallRestored(session.CloneMessages(handoff.messages), handoff.lastUserIndex)
	if handoff.onRestored != nil {
		handoff.onRestored()
	}
	return nil
}

// Reject refuses the handoff, releasing the lease and resolving the handoff
// exactly once.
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
	if handoff.onResolve != nil {
		handoff.onResolve()
	}
	close(handoff.done)
}

func (handoff *SessionRestoreHandoff) resolve(err error) {
	if err != nil {
		if releaseErr := handoff.manager.db.ReleaseConversationSessionLease(handoff.session.ID, handoff.leaseToken); releaseErr != nil && !errors.Is(releaseErr, db.ErrSessionNotFound) {
			err = errors.Join(err, releaseErr)
		}
	}
	handoff.err = err
	handoff.resolved = true
}

// Wait blocks until the handoff resolves and returns its outcome.
func (handoff *SessionRestoreHandoff) Wait() error {
	<-handoff.done
	return handoff.err
}

func (handoff *SessionRestoreHandoff) shuttingDown() bool {
	select {
	case <-handoff.agentDone:
		return true
	default:
		return false
	}
}

func (handoff *SessionRestoreHandoff) monitor() {
	timer := time.NewTimer(leaseTTL)
	defer timer.Stop()
	select {
	case <-handoff.done:
	case <-handoff.agentDone:
		handoff.Reject(errors.New("agent stopped during session restore"))
	case <-handoff.ctx.Done():
		handoff.Reject(handoff.ctx.Err())
	case <-timer.C:
		handoff.Reject(errors.New("session restore handoff timed out"))
	}
}
