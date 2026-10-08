package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/ui/tui/component"
)

const sessionLeaseTTL = 30 * time.Second

type historySnapshotClient interface {
	EncodeHistory() ([]byte, error)
}

type SessionCoordinator struct {
	database   *db.DB
	directory  string
	leaseToken string
	sessionID  string
	history    historySnapshotClient
	lostLease  bool
	mu         sync.Mutex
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
	coordinator := &SessionCoordinator{database: database, directory: session.Directory, leaseToken: uuid.NewString(), sessionID: session.ID, history: history}
	if _, err := database.LeaseConversationSession(session.ID, session.Directory, coordinator.leaseToken, sessionLeaseTTL); err != nil {
		return nil, err
	}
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
	return &SessionCoordinator{database: database, directory: leased.Directory, leaseToken: leaseToken, sessionID: leased.ID, history: history}, nil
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
	return &SessionCoordinator{database: database, directory: directory, leaseToken: leaseToken, sessionID: session.ID, history: history}, nil
}

func prepareSessionHandoff(database *db.DB, directory string, client AgentClient, handoff *agent.SessionRestoreHandoff) (*component.ConversationModel, *SessionCoordinator, error) {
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

func (s *SessionCoordinator) Save(conversation *component.ConversationModel) error {
	if s == nil || conversation == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lostLease {
		return db.ErrSessionOwnershipLost
	}
	snapshot, err := sessionSnapshot(s.history, conversation)
	if err != nil {
		return err
	}
	err = s.database.SaveConversationSession(s.sessionID, s.leaseToken, snapshot)
	if errors.Is(err, db.ErrSessionOwnershipLost) {
		s.lostLease = true
	}
	return err
}

func (s *SessionCoordinator) Heartbeat() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lostLease {
		return db.ErrSessionOwnershipLost
	}
	err := s.database.RenewConversationSessionLease(s.sessionID, s.leaseToken, sessionLeaseTTL)
	if errors.Is(err, db.ErrSessionOwnershipLost) {
		s.lostLease = true
	}
	return err
}

func (s *SessionCoordinator) Close() error {
	if s == nil {
		return nil
	}
	return s.database.ReleaseConversationSessionLease(s.sessionID, s.leaseToken)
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
			if len(item.Text) > 80 {
				return item.Text[:80]
			}
			return item.Text
		}
	}
	return "New conversation"
}
