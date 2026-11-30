package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// sessionLeaseTTL matches the TUI coordinator lease window.
const sessionLeaseTTL = 30 * time.Second

// coordinator is the hub-side port of the TUI SessionCoordinator: it owns
// the conversation session row, its lease, and autosave fan-in from agent
// history mutations and canonical transcript snapshots. Persistence
// behavior (snapshot shape, save points, lease semantics) mirrors the TUI
// coordinator verbatim so hub-written rows restore through the legacy
// restore path unchanged.
type coordinator struct {
	database         *db.DB
	directory        string
	leaseToken       string
	sessionID        string
	agent            *agent.Agent
	projector        projectorRef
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
	onStatus         func(wire.SessionStatus)
	mu               sync.Mutex
}

// projectorRef re-resolves the canonical projector so restore swaps are
// visible to autosave without rebuilding the coordinator.
type projectorRef struct {
	hub *Hub
}

// SubscribeTranscript registers the autosave listener while holding projMu:
// the initial snapshot delivery inside Subscribe must be atomic against
// recorder mutations, otherwise a snapshot read races with transcript writes
// (and can panic mid-map-iteration when events are still streaming).
func (r projectorRef) SubscribeTranscript(listener func(transcript.Snapshot)) func() {
	r.hub.projMu.Lock()
	defer r.hub.projMu.Unlock()
	return r.hub.rt.Projector.Transcript().Subscribe(listener)
}

func (r projectorRef) Snapshot() transcript.Snapshot {
	r.hub.projMu.Lock()
	defer r.hub.projMu.Unlock()
	return r.hub.rt.Projector.Snapshot()
}

func newCoordinator(database *db.DB, conversation db.ConversationSession, leaseToken string, h *Hub, onStatus func(wire.SessionStatus)) *coordinator {
	return &coordinator{
		database: database, directory: conversation.Directory, sessionID: conversation.ID, leaseToken: leaseToken,
		agent: h.rt.Agent, projector: projectorRef{hub: h}, onStatus: onStatus,
		snapshot: db.SessionSnapshot{History: append([]byte(nil), conversation.History...), Transcript: append([]byte(nil), conversation.Transcript...), Preview: conversation.Preview, Title: conversation.Title},
	}
}

// startCoordinator creates the hub-owned conversation session row, takes the
// lease, and begins observing agent history and canonical transcript changes.
func startCoordinator(h *Hub) (*coordinator, error) {
	database, directory := h.rt.Database, h.rt.Directory
	if database == nil || directory == "" {
		return nil, fmt.Errorf("hub persistence requires a database and session directory")
	}
	snapshot, err := coordinatorSnapshot(h)
	if err != nil {
		return nil, err
	}
	conversation, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		return nil, err
	}
	coordinator := newCoordinator(database, conversation, uuid.NewString(), h, h.notifySessionStatus)
	if _, err := database.LeaseConversationSession(conversation.ID, conversation.Directory, coordinator.leaseToken, sessionLeaseTTL); err != nil {
		return nil, err
	}
	coordinator.Observe()
	return coordinator, nil
}

// adoptCoordinator attaches the hub to a conversation session whose lease
// was already acquired by a restore handoff. It validates the lease and
// seeds the coordinator but does not start observing yet: installRestore
// observes only after the canonical projector has been swapped, so the
// adopted row can never be written from the outgoing projector.
func adoptCoordinator(h *Hub, conversation db.ConversationSession, leaseToken string) (*coordinator, error) {
	if h.rt.Database == nil {
		return nil, fmt.Errorf("hub persistence requires a database")
	}
	if conversation.Directory != h.rt.Directory {
		return nil, fmt.Errorf("restored session does not belong to the hub directory")
	}
	current, err := h.rt.Database.GetConversationSession(conversation.ID, conversation.Directory)
	if err != nil {
		return nil, err
	}
	if current.LeaseToken != leaseToken || current.LeaseExpiresAt == nil || !current.LeaseExpiresAt.After(time.Now()) {
		return nil, db.ErrSessionOwnershipLost
	}
	coordinator := newCoordinator(h.rt.Database, current, leaseToken, h, h.notifySessionStatus)
	return coordinator, nil
}

func coordinatorSnapshot(h *Hub) (db.SessionSnapshot, error) {
	historyData, err := h.rt.Agent.EncodeHistory()
	if err != nil {
		return db.SessionSnapshot{}, fmt.Errorf("encode agent history: %w", err)
	}
	// The recorder mutates the canonical projector under projMu while a
	// first-send coordinator snapshot is taken, so the read must be locked.
	h.projMu.Lock()
	snapshot := h.rt.Projector.Snapshot()
	h.projMu.Unlock()
	transcriptData, err := json.Marshal(snapshot)
	if err != nil {
		return db.SessionSnapshot{}, fmt.Errorf("encode transcript: %w", err)
	}
	return db.SessionSnapshot{History: historyData, Transcript: transcriptData, Preview: sessionPreview(snapshot)}, nil
}

// Observe subscribes to agent history mutations and transcript snapshots.
func (s *coordinator) Observe() {
	snapshot := s.projector.Snapshot()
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
	if s.agent != nil {
		cancelHistory = s.agent.SubscribeHistory(s.receiveHistory)
	}
	cancelTranscript := s.projector.SubscribeTranscript(s.receiveTranscript)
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

func (s *coordinator) receiveHistory(mutation session.HistoryMutation) {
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

func (s *coordinator) receiveTranscript(snapshot transcript.Snapshot) {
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

func (s *coordinator) SetTitle(title string) {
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

func (s *coordinator) Save() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *coordinator) saveLocked() error {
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

func (s *coordinator) recordSaveErrorLocked(err error) {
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

func (s *coordinator) notifyLocked() {
	status := wire.SessionStatus{}
	if s.saveErr != nil {
		status.Error = s.saveErr.Error()
	}
	if s.leaseErr != nil && status.Error == "" {
		status.Error = s.leaseErr.Error()
	}
	status.OwnershipLost = s.lostLease
	if s.onStatus != nil {
		s.onStatus(status)
	}
}

func (s *coordinator) Error() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lostLease {
		return db.ErrSessionOwnershipLost
	}
	return errors.Join(s.saveErr, s.leaseErr)
}

func (s *coordinator) Heartbeat() error {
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

// Close performs the final save, unsubscribes, and releases the lease.
func (s *coordinator) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	saveErr := s.saveLocked()
	s.closed = true
	lostLease := s.lostLease
	cancelHistory, cancelTranscript := s.cancelHistory, s.cancelTranscript
	s.cancelHistory, s.cancelTranscript = nil, nil
	s.mu.Unlock()
	if cancelHistory != nil {
		cancelHistory()
	}
	if cancelTranscript != nil {
		cancelTranscript()
	}
	if lostLease {
		return errors.Join(saveErr, db.ErrSessionOwnershipLost)
	}
	err := s.database.ReleaseConversationSessionLease(s.sessionID, s.leaseToken)
	if err != nil {
		slog.Error("conversation lease release failed", "session_id", s.sessionID, "error", err)
	}
	return errors.Join(saveErr, err)
}

func (s *coordinator) ID() string {
	if s == nil {
		return ""
	}
	return s.sessionID
}

func (s *coordinator) OwnershipLost() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lostLease
}

// heartbeat keeps the hub lease alive at the same TTL/3 cadence the TUI used
// through its tea tick.
func (h *Hub) heartbeat() {
	ticker := time.NewTicker(sessionLeaseTTL / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			h.coordinatorMu.Lock()
			coordinator := h.coordinator
			h.coordinatorMu.Unlock()
			if coordinator != nil {
				_ = coordinator.Heartbeat()
			}
		case <-h.persistenceDone:
			return
		}
	}
}

func (h *Hub) notifySessionStatus(status wire.SessionStatus) {
	h.connMu.Lock()
	defer h.connMu.Unlock()
	for c := range h.conns {
		c.notify(wire.NotifySessionStatus, status)
	}
}

func sessionPreview(snapshot transcript.Snapshot) string {
	for _, item := range snapshot.Items {
		if item.Kind == transcript.KindUserMessage {
			return truncatePreview(item.Text)
		}
	}
	return "New conversation"
}

func truncatePreview(title string) string {
	if len(title) > 80 {
		return title[:80]
	}
	return title
}
