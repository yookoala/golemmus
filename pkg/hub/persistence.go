package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tmc/langchaingo/llms"
	"github.com/yookoala/golemmus/pkg/agent"
	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/provider"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/transcript"
	"github.com/yookoala/golemmus/pkg/wire"
)

// sessionLeaseTTL is the hub-side conversation lease window.
const sessionLeaseTTL = 30 * time.Second

// coordinator is the hub-side persistence owner: it owns the conversation
// session row, its lease, and autosave fan-in from agent history mutations
// and canonical transcript snapshots. Snapshot shape, save points, and lease
// semantics are the hub's own since the TUI-side coordinator was deleted;
// every runtime owns its coordinator.
type coordinator struct {
	database         *db.DB
	directory        string
	leaseToken       string
	sessionID        string
	agent            *agent.Agent
	projector        projectorRef
	timeline         *session.Timeline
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

	// Hub-side title generation (summarizer.go): defaultRoute/defaultModel are
	// the daemon configuration's fallback route, fixed when the coordinator is
	// built; the conversation's own active model is preferred at attempt time.
	// titleRequested records the single attempt.
	defaultRoute   *provider.ProviderConfig
	defaultModel   string
	titleTimeout   time.Duration
	titleRequested bool

	persistWG sync.WaitGroup
	mu        sync.Mutex
}

// projectorRef re-resolves the runtime's canonical projector so restore swaps
// are visible to autosave without rebuilding the coordinator.
type projectorRef struct {
	runtime *Runtime
}

// SubscribeTranscript registers the autosave listener while holding projMu:
// the initial snapshot delivery inside Subscribe must be atomic against
// recorder mutations, otherwise a snapshot read races with transcript writes
// (and can panic mid-map-iteration when events are still streaming).
func (r projectorRef) SubscribeTranscript(listener func(transcript.Snapshot)) func() {
	r.runtime.projMu.Lock()
	defer r.runtime.projMu.Unlock()
	return r.runtime.Projector.Transcript().Subscribe(listener)
}

func (r projectorRef) Snapshot() transcript.Snapshot {
	r.runtime.projMu.Lock()
	defer r.runtime.projMu.Unlock()
	return r.runtime.Projector.Snapshot()
}

func newCoordinator(database *db.DB, conversation db.ConversationSession, leaseToken string, rt *Runtime, timeline *session.Timeline, onStatus func(wire.SessionStatus)) *coordinator {
	return &coordinator{
		database: database, directory: conversation.Directory, sessionID: conversation.ID, leaseToken: leaseToken,
		agent: rt.Agent, projector: projectorRef{runtime: rt}, timeline: timeline, onStatus: onStatus,
		defaultRoute: rt.titleRoute, defaultModel: rt.titleModel, titleTimeout: rt.titleSummarizeTimeout,
		snapshot: db.SessionSnapshot{History: append([]byte(nil), conversation.History...), Transcript: append([]byte(nil), conversation.Transcript...), Checkpoints: append([]byte(nil), conversation.Checkpoints...), Queue: append([]byte(nil), conversation.Queue...), Preview: conversation.Preview, Title: conversation.Title},
	}
}

// startCoordinator creates the runtime's conversation session row, takes the
// lease, and begins observing agent history and canonical transcript changes.
func (rt *Runtime) startCoordinator() (*coordinator, db.ConversationSession, error) {
	database, directory := rt.Database, rt.Directory
	if database == nil || directory == "" {
		return nil, db.ConversationSession{}, fmt.Errorf("hub persistence requires a database and session directory")
	}
	snapshot, err := rt.coordinatorSnapshot()
	if err != nil {
		return nil, db.ConversationSession{}, err
	}
	conversation, err := database.CreateConversationSession(directory, snapshot)
	if err != nil {
		return nil, db.ConversationSession{}, err
	}
	coordinator := newCoordinator(database, conversation, uuid.NewString(), rt, rt.currentTimeline(), rt.notifySessionStatus)
	if _, err := database.LeaseConversationSession(conversation.ID, conversation.Directory, coordinator.leaseToken, sessionLeaseTTL); err != nil {
		return nil, db.ConversationSession{}, err
	}
	coordinator.Observe()
	return coordinator, conversation, nil
}

// adoptCoordinator attaches the runtime to a conversation session whose lease
// was already acquired by a restore handoff. It validates the lease and
// seeds the coordinator but does not start observing yet: installRestore
// observes only after the canonical projector has been swapped, so the
// adopted row can never be written from the outgoing projector.
func (rt *Runtime) adoptCoordinator(conversation db.ConversationSession, leaseToken string, timeline *session.Timeline) (*coordinator, error) {
	if rt.Database == nil {
		return nil, fmt.Errorf("hub persistence requires a database")
	}
	// No directory guard here: the runtime that adopted this session was built
	// with a directory-matched sessions manager (supervisor.go), so the handoff
	// it leases already belongs to it, and the fetch below is ID-first — the
	// cross-directory attach of Phase 4 depends on that.
	current, err := rt.Database.GetConversationSession(conversation.ID, "")
	if err != nil {
		return nil, err
	}
	if current.LeaseToken != leaseToken || current.LeaseExpiresAt == nil || !current.LeaseExpiresAt.After(time.Now()) {
		return nil, db.ErrSessionOwnershipLost
	}
	coordinator := newCoordinator(rt.Database, current, leaseToken, rt, timeline, rt.notifySessionStatus)
	return coordinator, nil
}

func (rt *Runtime) coordinatorSnapshot() (db.SessionSnapshot, error) {
	historyData, err := rt.Agent.EncodeHistory()
	if err != nil {
		return db.SessionSnapshot{}, fmt.Errorf("encode agent history: %w", err)
	}
	// The recorder mutates the canonical projector under projMu while a
	// first-send coordinator snapshot is taken, so the read must be locked.
	rt.projMu.Lock()
	snapshot := rt.Projector.Snapshot()
	rt.projMu.Unlock()
	transcriptData, err := json.Marshal(snapshot)
	if err != nil {
		return db.SessionSnapshot{}, fmt.Errorf("encode transcript: %w", err)
	}
	var checkpointsData []byte
	if tl := rt.currentTimeline(); tl != nil {
		checkpointsData, _ = tl.EncodePersisted()
	}
	var queueData []byte
	if rt.Queue != nil {
		queueData, _ = rt.Queue.EncodeQueueState()
	}
	return db.SessionSnapshot{History: historyData, Transcript: transcriptData, Checkpoints: checkpointsData, Queue: queueData, Preview: sessionPreview(snapshot)}, nil
}

// ensureCoordinator creates this runtime's conversation session row if it does
// not already have one, returning its summary when freshly created.
func (rt *Runtime) ensureCoordinator() (wire.SessionSummary, error) {
	rt.coordinatorMu.Lock()
	if rt.coordinator != nil || rt.Database == nil || rt.Directory == "" {
		rt.coordinatorMu.Unlock()
		return wire.SessionSummary{}, nil
	}
	coordinator, conversation, err := rt.startCoordinator()
	if err != nil {
		rt.coordinatorMu.Unlock()
		return wire.SessionSummary{}, err
	}
	rt.coordinator = coordinator
	rt.coordinatorMu.Unlock()
	if rt.hub != nil {
		// coordinator.ID() needs no lock, and the supervisor must never be
		// reached while coordinatorMu is held.
		rt.hub.sup.indexRuntime(rt, coordinator.ID())
	}
	return sessionSummaryOf(conversation), nil
}

// SessionID reports the conversation session id this runtime drives, or its
// synthetic id for an in-memory runtime without persistence.
func (rt *Runtime) SessionID() string {
	rt.coordinatorMu.Lock()
	defer rt.coordinatorMu.Unlock()
	if rt.coordinator != nil {
		return rt.coordinator.ID()
	}
	return rt.syntheticID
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
	if s.closed || s.paused || (s.historyObserved && mutation.Version <= s.historyVersion) {
		s.mu.Unlock()
		return
	}
	s.historyObserved, s.historyVersion = true, mutation.Version
	s.historyErr = mutation.Err
	if mutation.Err != nil {
		s.recordSaveErrorLocked(mutation.Err)
		s.mu.Unlock()
		return
	}
	s.snapshot.History = append([]byte(nil), mutation.Data...)
	err := s.saveLocked()
	sessionID := s.sessionID
	rt := s.projector.runtime
	persist := err == nil && !s.closed && !s.paused && rt != nil && sessionID != ""
	if persist {
		s.persistWG.Add(1)
	}
	s.mu.Unlock()
	if persist {
		defer s.persistWG.Done()
		rt.persistAllSubagentsForSession(sessionID)
	}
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
	s.maybeSummarizeTitleLocked(snapshot)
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
	s.titleRequested = true
	s.snapshot.Title = title
	_ = s.saveLocked()
	s.notifyLocked()
}

// setAutoTitle stores a hub-summarized title only if the session still has no
// title, so an in-flight summarization cannot overwrite a manual rename.
func (s *coordinator) setAutoTitle(title string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.paused || strings.TrimSpace(s.snapshot.Title) != "" {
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
	err := s.saveLocked()
	sessionID := s.sessionID
	rt := s.projector.runtime
	persist := err == nil && !s.closed && !s.paused && rt != nil && sessionID != ""
	if persist {
		s.persistWG.Add(1)
	}
	s.mu.Unlock()
	if persist {
		defer s.persistWG.Done()
		rt.persistAllSubagentsForSession(sessionID)
	}
	return err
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
	if s.timeline != nil {
		if encoded, err := s.timeline.EncodePersisted(); err == nil {
			s.snapshot.Checkpoints = encoded
		}
	}
	if s.projector.runtime != nil && s.projector.runtime.Queue != nil {
		if encoded, err := s.projector.runtime.Queue.EncodeQueueState(); err == nil {
			s.snapshot.Queue = encoded
		}
	}
	err := s.database.SaveConversationSession(s.sessionID, s.leaseToken, s.snapshot)
	if errors.Is(err, db.ErrSessionOwnershipLost) {
		// If the lease merely expired while the host slept and nobody else
		// claimed the row, same-token renewal reclaims it and Save retries once.
		if renewErr := s.database.RenewConversationSessionLease(s.sessionID, s.leaseToken, sessionLeaseTTL); renewErr == nil {
			err = s.database.SaveConversationSession(s.sessionID, s.leaseToken, s.snapshot)
		}
	}
	s.recordSaveErrorLocked(err)
	return err
}

// RebindTranscript detaches the transcript subscription from the previous
// projector and subscribes to the runtime's newly swapped projector after a rewind.
func (s *coordinator) RebindTranscript() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed || s.paused || !s.observing {
		s.mu.Unlock()
		return
	}
	oldCancel := s.cancelTranscript
	s.cancelTranscript = nil
	s.mu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	newCancel := s.projector.SubscribeTranscript(s.receiveTranscript)
	s.mu.Lock()
	if s.closed || s.paused {
		s.mu.Unlock()
		newCancel()
		return
	}
	s.cancelTranscript = newCancel
	s.mu.Unlock()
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
	status.Title = s.snapshot.Title
	if s.projector.runtime != nil {
		ps := s.projector.runtime.PauseStatus()
		status.PauseState = string(ps.State)
		status.PauseBlockers = ps.Blockers
	}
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
	hasLiveQueue := queueDataHasLiveItems(s.snapshot.Queue)
	if !hasLiveQueue && s.projector.runtime != nil && s.projector.runtime.Queue != nil {
		hasLiveQueue = s.projector.runtime.Queue.HasLiveItems()
	}
	empty := !sessionHasPrompt(s.snapshot.History, s.snapshot.Transcript) && !hasLiveQueue
	var saveErr error
	if !empty {
		saveErr = s.saveLocked()
	}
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
	s.persistWG.Wait()
	if !empty && !lostLease && s.projector.runtime != nil && s.sessionID != "" {
		s.projector.runtime.persistAllSubagentsForSession(s.sessionID)
	}
	if lostLease {
		return errors.Join(saveErr, db.ErrSessionOwnershipLost)
	}
	err := s.database.ReleaseConversationSessionLease(s.sessionID, s.leaseToken)
	if err != nil {
		slog.Error("conversation lease release failed", "session_id", s.sessionID, "error", err)
	}
	if empty && err == nil {
		_ = s.database.DeleteConversationSession(s.sessionID, "")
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

// heartbeat keeps this runtime's lease alive at the same TTL/3 cadence the TUI
// used through its tea tick. It runs for the whole life of the runtime: a
// detached runtime keeps renewing its lease while its grace period runs, so
// the row stays the hub's until the runtime closes and releases it (no
// lease-skip window for a resume that races the disconnect).
func (rt *Runtime) heartbeat() {
	ticker := time.NewTicker(sessionLeaseTTL / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			rt.coordinatorMu.Lock()
			coordinator := rt.coordinator
			rt.coordinatorMu.Unlock()
			if coordinator != nil {
				_ = coordinator.Heartbeat()
			}
		case <-rt.heartbeatDone:
			return
		}
	}
}

// notifySessionStatus reports this runtime's persistence state to the
// connections attached to it.
func (rt *Runtime) notifySessionStatus(status wire.SessionStatus) {
	if rt.hub == nil {
		return
	}
	rt.hub.connMu.Lock()
	defer rt.hub.connMu.Unlock()
	for c := range rt.hub.conns {
		if c.attachesTo(rt) {
			c.notify(wire.NotifySessionStatus, status)
		}
	}
}

// close shuts this runtime down: pending handoffs rejected, heartbeat
// cancelled, final coordinator save and lease release, recorder detached. The
// closed state is published only after that final save and lease release
// completed: a client that reacts to the close (resume, foreign attach) must
// find the row's lease already free, never busy in the final-save window. It
// returns the persistence outcome.
func (rt *Runtime) close() error {
	var failure error
	rt.closeOnce.Do(func() {
		rt.markClosing()
		rt.abandonSandboxInitAndWait(10 * time.Second)
		for _, attachID := range rt.pendingRestoreIDs() {
			rt.rejectRestore(attachID, errors.New("hub closed"))
		}
		close(rt.heartbeatDone)
		rt.coordinatorMu.Lock()
		coordinator := rt.coordinator
		rt.coordinator = nil
		rt.coordinatorMu.Unlock()
		if coordinator != nil {
			failure = coordinator.Close()
		}
		rt.markClosed()
		if rt.hub != nil {
			rt.hub.sup.unindexRuntime(rt)
		}
		if rt.recorderCancel != nil {
			rt.recorderCancel()
		}
		if rt.recorderDone != nil {
			<-rt.recorderDone
		}
	})
	return failure
}

func sessionPreview(snapshot transcript.Snapshot) string {
	for _, item := range snapshot.Items {
		if item.Kind == transcript.KindUserMessage {
			return truncatePreview(item.Text)
		}
	}
	return "New conversation"
}

// sessionHasContent reports whether a conversation session has at least one
// user prompt or at least one live (non-discarded) queued instruction.
func sessionHasContent(historyData, transcriptData, queueData []byte) bool {
	return sessionHasPrompt(historyData, transcriptData) || queueDataHasLiveItems(queueData)
}

// sessionHasPrompt reports whether a conversation session has at least one
// user prompt in either its transcript or its LLM history.
func sessionHasPrompt(historyData, transcriptData []byte) bool {
	if len(transcriptData) > 0 {
		var snap transcript.Snapshot
		if json.Unmarshal(transcriptData, &snap) == nil {
			for _, item := range snap.Items {
				if item.Kind == transcript.KindUserMessage {
					return true
				}
			}
		}
	}
	if len(historyData) > 0 {
		msgs, lastUserIndex, err := session.DecodeHistory(historyData)
		if err == nil {
			if lastUserIndex >= 0 {
				return true
			}
			for _, msg := range msgs {
				if msg.Role == llms.ChatMessageTypeHuman {
					return true
				}
			}
		}
	}
	return false
}

func truncatePreview(title string) string {
	if len(title) > 80 {
		return title[:80]
	}
	return title
}
