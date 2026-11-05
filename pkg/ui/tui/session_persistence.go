package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

const sessionLeaseTTL = 30 * time.Second

type historySnapshotClient interface {
	EncodeHistory() ([]byte, error)
}

type SessionCoordinator struct {
	database         *db.DB
	directory        string
	leaseToken       string
	sessionID        string
	history          historySnapshotClient
	lostLease        bool
	closed           bool
	paused           bool
	observing        bool
	historyObserved  bool
	historyVersion   uint64
	historyErr       error
	snapshot         db.SessionSnapshot
	saveErr          error
	leaseErr         error
	cancelHistory    func()
	cancelTranscript func()
	changed          chan struct{}
	done             chan struct{}
	mu               sync.Mutex
}

func newSessionCoordinator(database *db.DB, session db.ConversationSession, leaseToken string, history historySnapshotClient) *SessionCoordinator {
	return &SessionCoordinator{
		database: database, directory: session.Directory, sessionID: session.ID, leaseToken: leaseToken, history: history,
		snapshot: db.SessionSnapshot{History: append([]byte(nil), session.History...), Transcript: append([]byte(nil), session.Transcript...), Preview: session.Preview, Title: session.Title},
		changed:  make(chan struct{}, 1), done: make(chan struct{}),
	}
}

func NewSessionCoordinator(database *db.DB, directory string, history historySnapshotClient, conversation *component.ConversationModel) (*SessionCoordinator, error) {
	if database == nil || history == nil || conversation == nil {
		return nil, fmt.Errorf("database, history client, and conversation are required")
	}
	snapshot, err := sessionSnapshot(history, conversation)
	if err != nil {
		return nil, err
	}
	session, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		return nil, err
	}
	coordinator := newSessionCoordinator(database, session, uuid.NewString(), history)
	if _, err := database.LeaseConversationSession(session.ID, session.Directory, coordinator.leaseToken, sessionLeaseTTL); err != nil {
		return nil, err
	}
	coordinator.Observe(conversation)
	return coordinator, nil
}

func RestoreSessionCoordinator(database *db.DB, directory string, session db.ConversationSession, history historySnapshotClient) (*SessionCoordinator, error) {
	if database == nil || history == nil {
		return nil, fmt.Errorf("database and history client are required")
	}
	leaseToken := uuid.NewString()
	leased, err := database.LeaseConversationSession(session.ID, directory, leaseToken, sessionLeaseTTL)
	if err != nil {
		return nil, err
	}
	return newSessionCoordinator(database, leased, leaseToken, history), nil
}

func AdoptRestoredSessionCoordinator(database *db.DB, directory string, session db.ConversationSession, leaseToken string, history historySnapshotClient) (*SessionCoordinator, error) {
	if database == nil || history == nil || leaseToken == "" {
		return nil, fmt.Errorf("database, history client, and lease token are required")
	}
	if directory != session.Directory {
		return nil, fmt.Errorf("restored session does not belong to the startup directory")
	}
	current, err := database.GetConversationSession(session.ID, directory)
	if err != nil {
		return nil, err
	}
	if current.LeaseToken != leaseToken || current.LeaseExpiresAt == nil || !current.LeaseExpiresAt.After(time.Now()) {
		return nil, db.ErrSessionOwnershipLost
	}
	return newSessionCoordinator(database, current, leaseToken, history), nil
}

func prepareSessionHandoff(database *db.DB, directory string, client AgentClient, handoff *session.SessionRestoreHandoff) (*component.ConversationModel, *SessionCoordinator, error) {
	history, ok := client.(historySnapshotClient)
	if !ok || handoff == nil {
		return nil, nil, errors.New("agent client does not support session restoration")
	}
	conversation, err := component.RestoreConversationModel(handoff.Transcript())
	if err != nil {
		return nil, nil, err
	}
	coordinator, err := AdoptRestoredSessionCoordinator(database, directory, handoff.Session(), handoff.LeaseToken(), history)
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
		SubscribeHistory(func(session.HistoryMutation)) func()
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

func (s *SessionCoordinator) receiveHistory(mutation session.HistoryMutation) {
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

func (s *SessionCoordinator) SetTitle(title string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.paused {
		return
	}
	s.snapshot.Title = title
	_ = s.saveLocked()
	s.notifyLocked()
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
	snapshot, err := sessionSnapshot(s.history, conversation)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.recordSaveErrorLocked(err)
		return err
	}
	if !s.historyObserved {
		s.snapshot.History = snapshot.History
	}
	if !s.observing {
		s.snapshot.Transcript, s.snapshot.Preview = snapshot.Transcript, snapshot.Preview
	}
	return s.saveLocked()
}

func (s *SessionCoordinator) saveLocked() error {
	if s.closed || s.paused {
		return nil
	}
	if s.lostLease {
		return db.ErrSessionOwnershipLost
	}
	if s.historyErr != nil {
		s.recordSaveErrorLocked(s.historyErr)
		return s.historyErr
	}
	err := s.database.SaveConversationSession(s.sessionID, s.leaseToken, s.snapshot)
	s.recordSaveErrorLocked(err)
	return err
}

func (s *SessionCoordinator) recordSaveErrorLocked(err error) {
	hadError := s.saveErr != nil
	s.saveErr = err
	if errors.Is(err, db.ErrSessionOwnershipLost) {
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
		return db.ErrSessionOwnershipLost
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
		return db.ErrSessionOwnershipLost
	}
	err := s.database.RenewConversationSessionLease(s.sessionID, s.leaseToken, sessionLeaseTTL)
	hadError := s.leaseErr != nil
	s.leaseErr = err
	if errors.Is(err, db.ErrSessionOwnershipLost) {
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
	err := s.database.ReleaseConversationSessionLease(s.sessionID, s.leaseToken)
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

func sessionSnapshot(history historySnapshotClient, conversation *component.ConversationModel) (db.SessionSnapshot, error) {
	historyData, err := history.EncodeHistory()
	if err != nil {
		return db.SessionSnapshot{}, fmt.Errorf("encode agent history: %w", err)
	}
	transcriptData, err := json.Marshal(conversation.Transcript.Snapshot())
	if err != nil {
		return db.SessionSnapshot{}, fmt.Errorf("encode transcript: %w", err)
	}
	return db.SessionSnapshot{History: historyData, Transcript: transcriptData, Preview: sessionPreview(conversation.Transcript.Snapshot())}, nil
}

func sessionPreview(snapshot transcript.Snapshot) string {
	for _, item := range snapshot.Items {
		if item.Kind == transcript.KindUserMessage {
			return truncateSessionTitle(item.Text)
		}
	}
	return "New conversation"
}

func truncateSessionTitle(title string) string {
	if len(title) > 80 {
		return title[:80]
	}
	return title
}
