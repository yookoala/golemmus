package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

const sessionLeaseTTL = 30 * time.Second

type historySnapshotClient interface {
	EncodeHistory() ([]byte, error)
}

type SessionCoordinator struct {
	store            session.Store
	directory        string
	lease            session.Lease
	sessionID        string
	history          historySnapshotClient
	lostLease        bool
	closed           bool
	paused           bool
	observing        bool
	historyObserved  bool
	historyVersion   uint64
	historyErr       error
	snapshot         session.Checkpoint
	saveErr          error
	leaseErr         error
	cancelHistory    func()
	cancelTranscript func()
	changed          chan struct{}
	done             chan struct{}
	mu               sync.Mutex
}

func newSessionCoordinator(store session.Store, value session.Session, lease session.Lease, history historySnapshotClient) *SessionCoordinator {
	return &SessionCoordinator{
		store: store, directory: value.Directory, sessionID: value.ID, lease: lease, history: history,
		snapshot: session.Checkpoint{History: append([]byte(nil), value.History...), Transcript: append([]byte(nil), value.Transcript...), Preview: value.Preview},
		changed:  make(chan struct{}, 1), done: make(chan struct{}),
	}
}

func NewSessionCoordinator(store session.Store, directory string, history historySnapshotClient, conversation *component.ConversationModel) (*SessionCoordinator, error) {
	if store == nil || history == nil || conversation == nil {
		return nil, fmt.Errorf("session store, history client, and conversation are required")
	}
	checkpoint, err := sessionSnapshot(history, conversation)
	if err != nil {
		return nil, err
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	value, err := store.Create(context.Background(), directory, checkpoint)
	if err != nil {
		return nil, err
	}
	coordinator := newSessionCoordinator(store, value, "", history)
	leased, lease, err := store.AcquireLease(context.Background(), value.ID, value.Directory, sessionLeaseTTL)
	if err != nil {
		return nil, err
	}
	coordinator.lease = lease
	coordinator.snapshot = session.Checkpoint{History: append([]byte(nil), leased.History...), Transcript: append([]byte(nil), leased.Transcript...), Preview: leased.Preview}
	coordinator.Observe(conversation)
	return coordinator, nil
}

func RestoreSessionCoordinator(store session.Store, directory string, value session.Session, history historySnapshotClient) (*SessionCoordinator, error) {
	if store == nil || history == nil {
		return nil, fmt.Errorf("session store and history client are required")
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	leased, lease, err := store.AcquireLease(context.Background(), value.ID, directory, sessionLeaseTTL)
	if err != nil {
		return nil, err
	}
	return newSessionCoordinator(store, leased, lease, history), nil
}

func AdoptRestoredSessionCoordinator(store session.Store, directory string, value session.Session, lease session.Lease, history historySnapshotClient) (*SessionCoordinator, error) {
	if store == nil || history == nil || lease == "" {
		return nil, fmt.Errorf("session store, history client, and lease capability are required")
	}
	if directory != value.Directory {
		return nil, fmt.Errorf("restored session does not belong to the startup directory")
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	current, err := store.Load(context.Background(), value.ID, directory)
	if err != nil {
		return nil, err
	}
	if current.Lease != lease || current.LeaseExpiresAt == nil || !current.LeaseExpiresAt.After(time.Now()) {
		return nil, session.ErrOwnershipLost
	}
	return newSessionCoordinator(store, current, lease, history), nil
}

func prepareSessionHandoff(store session.Store, directory string, client AgentClient, handoff *agent.SessionRestoreHandoff) (*component.ConversationModel, *SessionCoordinator, error) {
	history, ok := client.(historySnapshotClient)
	if !ok || handoff == nil {
		return nil, nil, errors.New("agent client does not support session restoration")
	}
	conversation, err := component.RestoreConversationModel(handoff.Transcript())
	if err != nil {
		return nil, nil, err
	}
	coordinator, err := AdoptRestoredSessionCoordinator(store, directory, handoff.Session(), handoff.Lease(), history)
	if err != nil {
		return nil, nil, err
	}
	return conversation, coordinator, nil
}

func restoreConversation(data []byte) (*component.ConversationModel, error) {
	var snapshot transcript.Snapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("decode transcript: %w", err)
	}
	normalized, err := transcript.NormalizeInterrupted(snapshot)
	if err != nil {
		return nil, err
	}
	return component.RestoreConversationModel(normalized)
}

func (s *SessionCoordinator) Observe(conversation *component.ConversationModel) {
	snapshot := conversation.Transcript.Snapshot()
	data, err := json.Marshal(snapshot)
	s.mu.Lock()
	if s.closed || s.paused || s.observing {
		s.mu.Unlock()
		return
	}
	if err != nil {
		s.recordSaveErrorLocked(err)
		s.mu.Unlock()
		return
	}
	s.snapshot.Transcript, s.snapshot.Preview = data, sessionPreview(snapshot)
	s.observing = true
	s.mu.Unlock()
	var cancelHistory func()
	if publisher, ok := s.history.(interface {
		SubscribeHistory(func(agent.HistoryMutation)) func()
	}); ok {
		cancelHistory = publisher.SubscribeHistory(s.receiveHistory)
	}
	cancelTranscript := conversation.Transcript.Subscribe(s.receiveTranscript)
	s.mu.Lock()
	if s.closed || s.paused {
		s.mu.Unlock()
		if cancelHistory != nil {
			cancelHistory()
		}
		cancelTranscript()
		return
	}
	s.cancelHistory, s.cancelTranscript = cancelHistory, cancelTranscript
	s.mu.Unlock()
}

func (s *SessionCoordinator) StopObserving() error {
	s.mu.Lock()
	if !s.closed && !s.paused {
		if err := s.saveLocked(); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.paused = true
	cancelHistory, cancelTranscript := s.cancelHistory, s.cancelTranscript
	s.cancelHistory, s.cancelTranscript = nil, nil
	s.mu.Unlock()
	if cancelHistory != nil {
		cancelHistory()
	}
	if cancelTranscript != nil {
		cancelTranscript()
	}
	return nil
}

func (s *SessionCoordinator) receiveHistory(mutation agent.HistoryMutation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.paused || (s.historyObserved && mutation.Version <= s.historyVersion) {
		return
	}
	s.historyObserved, s.historyVersion = true, mutation.Version
	s.historyErr = mutation.Err
	if mutation.Err != nil {
		s.recordSaveErrorLocked(mutation.Err)
		return
	}
	s.snapshot.History = append([]byte(nil), mutation.Data...)
	_ = s.saveLocked()
}

func (s *SessionCoordinator) receiveTranscript(snapshot transcript.Snapshot) {
	data, err := json.Marshal(snapshot)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.paused {
		return
	}
	if err != nil {
		s.recordSaveErrorLocked(err)
		return
	}
	s.snapshot.Transcript, s.snapshot.Preview = data, sessionPreview(snapshot)
	_ = s.saveLocked()
}

func (s *SessionCoordinator) Save(conversation *component.ConversationModel) error {
	if s == nil || conversation == nil {
		return nil
	}
	s.mu.Lock()
	if s.historyObserved && s.observing {
		defer s.mu.Unlock()
		return s.saveLocked()
	}
	s.mu.Unlock()
	checkpoint, err := sessionSnapshot(s.history, conversation)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.recordSaveErrorLocked(err)
		return err
	}
	if !s.historyObserved {
		s.snapshot.History = checkpoint.History
	}
	if !s.observing {
		s.snapshot.Transcript, s.snapshot.Preview = checkpoint.Transcript, checkpoint.Preview
	}
	return s.saveLocked()
}

func (s *SessionCoordinator) saveLocked() error {
	if s.closed || s.paused {
		return nil
	}
	if s.lostLease {
		return session.ErrOwnershipLost
	}
	if s.historyErr != nil {
		s.recordSaveErrorLocked(s.historyErr)
		return s.historyErr
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	err := s.store.Save(context.Background(), s.sessionID, s.lease, s.snapshot)
	s.recordSaveErrorLocked(err)
	return err
}

func (s *SessionCoordinator) recordSaveErrorLocked(err error) {
	hadError := s.saveErr != nil
	s.saveErr = err
	if errors.Is(err, session.ErrOwnershipLost) {
		s.lostLease = true
	}
	if err != nil {
		slog.Error("conversation autosave failed", "session_id", s.sessionID, "error", err)
	}
	if hadError || err != nil {
		s.notifyLocked()
	}
}

func (s *SessionCoordinator) notifyLocked() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *SessionCoordinator) Error() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lostLease {
		return session.ErrOwnershipLost
	}
	return errors.Join(s.saveErr, s.leaseErr)
}

func (s *SessionCoordinator) Heartbeat() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.paused {
		return nil
	}
	if s.lostLease {
		return session.ErrOwnershipLost
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	err := s.store.RenewLease(context.Background(), s.sessionID, s.lease, sessionLeaseTTL)
	hadError := s.leaseErr != nil
	s.leaseErr = err
	if errors.Is(err, session.ErrOwnershipLost) {
		s.lostLease = true
	}
	if err != nil {
		slog.Error("conversation lease renewal failed", "session_id", s.sessionID, "error", err)
	}
	if hadError || err != nil {
		s.notifyLocked()
	}
	return err
}

func (s *SessionCoordinator) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	lostLease := s.lostLease
	lease := s.lease
	cancelHistory, cancelTranscript := s.cancelHistory, s.cancelTranscript
	s.cancelHistory, s.cancelTranscript = nil, nil
	close(s.done)
	s.mu.Unlock()
	if cancelHistory != nil {
		cancelHistory()
	}
	if cancelTranscript != nil {
		cancelTranscript()
	}
	if lostLease {
		return nil
	}
	// TODO(008/016): thread the owning operation context; Background preserves pre-refactor semantics.
	err := s.store.ReleaseLease(context.Background(), s.sessionID, lease)
	if err != nil {
		slog.Error("conversation lease release failed", "session_id", s.sessionID, "error", err)
	}
	return err
}

func (s *SessionCoordinator) ID() string {
	if s == nil {
		return ""
	}
	return s.sessionID
}

func (s *SessionCoordinator) OwnershipLost() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lostLease
}

func sessionSnapshot(history historySnapshotClient, conversation *component.ConversationModel) (session.Checkpoint, error) {
	historyData, err := history.EncodeHistory()
	if err != nil {
		return session.Checkpoint{}, fmt.Errorf("encode agent history: %w", err)
	}
	transcriptData, err := json.Marshal(conversation.Transcript.Snapshot())
	if err != nil {
		return session.Checkpoint{}, fmt.Errorf("encode transcript: %w", err)
	}
	return session.Checkpoint{History: historyData, Transcript: transcriptData, Preview: sessionPreview(conversation.Transcript.Snapshot())}, nil
}

func sessionPreview(snapshot transcript.Snapshot) string {
	for _, item := range snapshot.Items {
		if item.Kind == transcript.KindUserMessage {
			if len(item.Text) > 80 {
				return item.Text[:80]
			}
			return item.Text
		}
	}
	return "New conversation"
}
