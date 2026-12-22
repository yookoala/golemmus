package tui

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxPersistedDrafts = 200

// SessionDraft stores the unsent prompt text and logical cursor coordinates
// for a single conversation session.
type SessionDraft struct {
	Text       string    `json:"text"`
	CursorLine int       `json:"cursor_line"`
	CursorCol  int       `json:"cursor_col"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// DraftStore persists per-session unsent drafts across TUI restarts.
type DraftStore interface {
	LoadAll() (map[string]SessionDraft, error)
	Save(sessionID string, draft SessionDraft) error
	Delete(sessionID string) error
}

// DefaultDraftStorePath returns ~/.local/share/golemmus/session_drafts.json.
func DefaultDraftStorePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.Getenv("HOME")
	}
	return filepath.Join(home, ".local", "share", "golemmus", "session_drafts.json")
}

// FileDraftStore is a JSON-file-backed DraftStore with atomic temp-file +
// rename writes, 0600 file permissions, corrupt-file resilience, and a 200-entry
// LRU cap ordered by UpdatedAt.
type FileDraftStore struct {
	mu   sync.Mutex
	path string
}

// NewFileDraftStore constructs a FileDraftStore backed by path.
func NewFileDraftStore(path string) *FileDraftStore {
	return &FileDraftStore{path: path}
}

// Path returns the backing JSON file path.
func (s *FileDraftStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

func (s *FileDraftStore) LoadAll() (map[string]SessionDraft, error) {
	if s == nil || s.path == "" {
		return map[string]SessionDraft{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadUnlocked()
}

func (s *FileDraftStore) loadUnlocked() (map[string]SessionDraft, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]SessionDraft{}, nil
		}
		return map[string]SessionDraft{}, err
	}
	if len(data) == 0 {
		return map[string]SessionDraft{}, nil
	}
	var raw map[string]SessionDraft
	if err := json.Unmarshal(data, &raw); err != nil {
		slog.Warn("corrupt session drafts file ignored", "path", s.path, "error", err)
		return map[string]SessionDraft{}, nil
	}
	out := make(map[string]SessionDraft, len(raw))
	for id, draft := range raw {
		if id == "" || draft.Text == "" {
			continue
		}
		out[id] = draft
	}
	return out, nil
}

func (s *FileDraftStore) Save(sessionID string, draft SessionDraft) error {
	if s == nil || s.path == "" || sessionID == "" {
		return nil
	}
	if draft.Text == "" {
		return s.Delete(sessionID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	drafts, err := s.loadUnlocked()
	if err != nil {
		drafts = map[string]SessionDraft{}
	}
	if draft.UpdatedAt.IsZero() {
		draft.UpdatedAt = time.Now().UTC()
	}
	drafts[sessionID] = draft
	pruneDrafts(drafts, maxPersistedDrafts)
	return s.writeUnlocked(drafts)
}

func (s *FileDraftStore) Delete(sessionID string) error {
	if s == nil || s.path == "" || sessionID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	drafts, err := s.loadUnlocked()
	if err != nil {
		return nil
	}
	if _, exists := drafts[sessionID]; !exists {
		return nil
	}
	delete(drafts, sessionID)
	return s.writeUnlocked(drafts)
}

func pruneDrafts(drafts map[string]SessionDraft, limit int) {
	for id, draft := range drafts {
		if id == "" || draft.Text == "" {
			delete(drafts, id)
		}
	}
	if limit <= 0 || len(drafts) <= limit {
		return
	}
	type entry struct {
		id        string
		updatedAt time.Time
	}
	entries := make([]entry, 0, len(drafts))
	for id, draft := range drafts {
		entries = append(entries, entry{id: id, updatedAt: draft.UpdatedAt})
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].updatedAt.Equal(entries[j].updatedAt) {
			return entries[i].updatedAt.After(entries[j].updatedAt)
		}
		return entries[i].id < entries[j].id
	})
	for _, drop := range entries[limit:] {
		delete(drafts, drop.id)
	}
}

func (s *FileDraftStore) writeUnlocked(drafts map[string]SessionDraft) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(drafts, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session_drafts-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

var (
	defaultDraftStoreMu sync.RWMutex
	defaultDraftStore   DraftStore
)

// SetDefaultDraftStore configures the DraftStore used by new TUI sessions.
// Left nil by default so unit tests never touch the user's real $HOME.
func SetDefaultDraftStore(store DraftStore) {
	defaultDraftStoreMu.Lock()
	defaultDraftStore = store
	defaultDraftStoreMu.Unlock()
}

func configuredDefaultDraftStore() DraftStore {
	defaultDraftStoreMu.RLock()
	defer defaultDraftStoreMu.RUnlock()
	return defaultDraftStore
}

func (g *GlobalState) loadSessionDraftsOnce() {
	if g == nil || g.draftsLoaded {
		return
	}
	g.draftsLoaded = true
	if g.DraftStore == nil {
		return
	}
	loaded, err := g.DraftStore.LoadAll()
	if err != nil || len(loaded) == 0 {
		return
	}
	if g.SessionDrafts == nil {
		g.SessionDrafts = make(map[string]SessionDraft, len(loaded))
	}
	for id, draft := range loaded {
		if _, exists := g.SessionDrafts[id]; !exists {
			g.SessionDrafts[id] = draft
		}
	}
}

func (g *GlobalState) clearSessionDraft(sessionID string) {
	if g == nil || sessionID == "" {
		return
	}
	if g.SessionDrafts != nil {
		delete(g.SessionDrafts, sessionID)
	}
	if g.DraftStore != nil {
		_ = g.DraftStore.Delete(sessionID)
	}
}

func (m *BasicStateModel) saveCurrentSessionDraft() {
	text := m.InputBox.Value()
	line, col := m.InputBox.CursorPos()
	if m.paletteSaveActive {
		text = m.paletteSavedDraft
		lines := strings.Split(text, "\n")
		line = max(0, len(lines)-1)
		col = len([]rune(lines[line]))
	}
	m.PromptDraft = m.InputBox.Value()
	m.PromptCursorLine, m.PromptCursorCol = m.InputBox.CursorPos()

	sid := m.currentSessionID()
	if sid == "" {
		return
	}
	m.loadSessionDraftsOnce()
	if text == "" {
		m.clearSessionDraft(sid)
		return
	}
	if m.SessionDrafts == nil {
		m.SessionDrafts = make(map[string]SessionDraft)
	}
	draft := SessionDraft{
		Text:       text,
		CursorLine: line,
		CursorCol:  col,
		UpdatedAt:  m.now().UTC(),
	}
	m.SessionDrafts[sid] = draft
	if m.DraftStore != nil {
		_ = m.DraftStore.Save(sid, draft)
	}
}

func (m *BasicStateModel) restoreSessionDraft(sessionID string) {
	m.loadSessionDraftsOnce()
	m.resetPromptHistoryNavigation()
	m.paletteSaveActive = false
	m.paletteSavedDraft = ""
	m.InputBox.ResetUndoHistory()

	if sessionID != "" && m.SessionDrafts != nil {
		if draft, ok := m.SessionDrafts[sessionID]; ok && draft.Text != "" {
			m.InputBox.SetValue(draft.Text)
			m.InputBox.SetCursorPos(draft.CursorLine, draft.CursorCol)
			m.PromptDraft = draft.Text
			m.PromptCursorLine, m.PromptCursorCol = m.InputBox.CursorPos()
			m.resize(m.ViewWidth, m.ViewHeight)
			return
		}
	}
	m.InputBox.SetValue("")
	m.InputBox.SetCursorPos(0, 0)
	m.PromptDraft = ""
	m.PromptCursorLine, m.PromptCursorCol = 0, 0
	m.resize(m.ViewWidth, m.ViewHeight)
}
