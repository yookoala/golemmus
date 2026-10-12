package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
)

var ErrSessionRestoreBusy = errors.New("session restore is unavailable while the agent is busy")

const sessionRestoreLeaseTTL = 30 * time.Second

type SessionRestoreHandoff struct {
	client        *Agent
	session       db.ConversationSession
	leaseToken    string
	messages      []llms.MessageContent
	lastUserIndex int
	transcript    *transcript.Transcript
	mu            sync.Mutex
	done          chan struct{}
	resolved      bool
	err           error
}

func (a *Agent) PrepareSessionRestore(id string) (*SessionRestoreHandoff, error) {
	if !a.tryBeginCommandOperation() {
		return nil, ErrSessionRestoreBusy
	}
	return a.prepareSessionRestore(id)
}

func (a *Agent) prepareSessionRestore(id string) (handoff *SessionRestoreHandoff, err error) {
	leaseToken := uuid.NewString()
	leased := false
	defer func() {
		if err != nil {
			if leased {
				_ = a.db.ReleaseConversationSessionLease(id, leaseToken)
			}
			a.finishOperation()
		}
	}()
	if a.db == nil || a.sessionDirectory == "" || a.isShuttingDown() {
		return nil, errors.New("conversation restoration is unavailable")
	}
	session, err := a.db.LeaseConversationSession(id, a.sessionDirectory, leaseToken, sessionRestoreLeaseTTL)
	if err != nil {
		return nil, err
	}
	leased = true
	if session.Directory != a.sessionDirectory || session.Version != db.ConversationSessionVersion {
		return nil, errors.New("incompatible conversation session")
	}
	messages, lastUserIndex, err := DecodeHistory(session.History)
	if err != nil {
		return nil, err
	}
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(session.Transcript, &snapshot); err != nil {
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
	handoff = &SessionRestoreHandoff{client: a, session: session, leaseToken: leaseToken, messages: messages, lastUserIndex: lastUserIndex, transcript: restored, done: make(chan struct{})}
	go handoff.monitor()
	return handoff, nil
}

func (handoff *SessionRestoreHandoff) Session() db.ConversationSession {
	session := handoff.session
	session.History = append([]byte(nil), session.History...)
	session.Transcript = append([]byte(nil), session.Transcript...)
	if session.LeaseExpiresAt != nil {
		expiresAt := *session.LeaseExpiresAt
		session.LeaseExpiresAt = &expiresAt
	}
	return session
}

func (handoff *SessionRestoreHandoff) LeaseToken() string {
	return handoff.leaseToken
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
	handoff.client.finishOperation()
	close(handoff.done)
	return err
}

func (handoff *SessionRestoreHandoff) commit(install func() error) error {
	if install == nil || handoff.client.isShuttingDown() {
		return errors.New("session restore handoff cannot be installed")
	}
	if err := handoff.client.ctx.Err(); err != nil {
		return err
	}
	current, err := handoff.client.db.GetConversationSession(handoff.session.ID, handoff.session.Directory)
	if err != nil {
		return err
	}
	if current.Directory != handoff.session.Directory || current.LeaseToken != handoff.leaseToken {
		return db.ErrSessionOwnershipLost
	}
	if err := handoff.client.db.RenewConversationSessionLease(current.ID, handoff.leaseToken, sessionRestoreLeaseTTL); err != nil {
		return err
	}
	if err := install(); err != nil {
		return err
	}
	handoff.client.session.historyMu.Lock()
	handoff.client.session.messages = cloneMessages(handoff.messages)
	handoff.client.session.lastUserIndex = handoff.lastUserIndex
	handoff.client.session.historyVersion++
	publish := handoff.client.session.historyPublicationLocked()
	handoff.client.session.historyMu.Unlock()
	publish()
	handoff.client.setEventContext("", "")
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
	handoff.client.finishOperation()
	close(handoff.done)
}

func (handoff *SessionRestoreHandoff) resolve(err error) {
	if err != nil {
		if releaseErr := handoff.client.db.ReleaseConversationSessionLease(handoff.session.ID, handoff.leaseToken); releaseErr != nil && !errors.Is(releaseErr, db.ErrSessionNotFound) {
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
	case <-handoff.client.ctx.Done():
		handoff.Reject(handoff.client.ctx.Err())
	case <-timer.C:
		handoff.Reject(errors.New("session restore handoff timed out"))
	}
}
