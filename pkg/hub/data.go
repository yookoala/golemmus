package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// handlePromptHistoryList serves the prompt history table the TUI used to
// read straight from the database. Accepts *conn so follow-up per-user DB
// scoping plugs in without changing dispatch signatures.
func (h *Hub) handlePromptHistoryList(c *conn, request wire.Request) (any, string) {
	_ = c.principal()
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	prompts, err := database.ListPrompts()
	if err != nil {
		return nil, fmt.Sprintf("prompt_history_list: %v", err)
	}
	records := make([]wire.PromptRecord, 0, len(prompts))
	for _, prompt := range prompts {
		records = append(records, promptRecordOf(prompt))
	}
	return records, ""
}

// handlePromptHistoryRecord inserts one submitted prompt.
func (h *Hub) handlePromptHistoryRecord(c *conn, request wire.Request) (any, string) {
	_ = c.principal()
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.PromptHistoryRecordParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	prompt, err := database.RecordPromptEntry(params.Content)
	if err != nil {
		return nil, fmt.Sprintf("prompt_history_record: %v", err)
	}
	return promptRecordOf(prompt), ""
}

// handleSettingsGet serves the TUI settings map.
func (h *Hub) handleSettingsGet(c *conn, request wire.Request) (any, string) {
	_ = c.principal()
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	settings, err := database.GetTUISettings()
	if err != nil {
		return nil, fmt.Sprintf("settings_get: %v", err)
	}
	return wire.SettingsResult{Settings: settings}, ""
}

// handleSettingsSet writes one TUI setting.
func (h *Hub) handleSettingsSet(c *conn, request wire.Request) (any, string) {
	_ = c.principal()
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.SettingsSetParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.Key == "" {
		return nil, "settings_set requires a key"
	}
	if err := database.SetTUISetting(params.Key, params.Value); err != nil {
		return nil, fmt.Sprintf("settings_set: %v", err)
	}
	return map[string]bool{"ok": true}, ""
}

// handleSessionsNewestAvailable picks the newest conversation session the
// hub can take for a resume, mirroring the pre-hub CLI resume pick: rows a
// live lease holds and rows that fail session validation are skipped; an
// empty or fully ineligible directory reports none rather than an error.
func (h *Hub) handleSessionsNewestAvailable(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.NewestAvailableParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	dir := params.Directory
	if dir != "" {
		expanded, err := expandHomeDir(dir)
		if err != nil {
			return nil, fmt.Sprintf("sessions_newest_available: %v", err)
		}
		dir = expanded
	}
	listed, err := database.ListConversationSessions(dir)
	if err != nil {
		return nil, fmt.Sprintf("sessions_newest_available: %v", err)
	}
	now := time.Now()
	for _, conversation := range listed {
		if !sessionHasContent(conversation.History, conversation.Transcript, conversation.Queue) {
			continue
		}
		if session.Validate(conversation, now) != nil {
			continue
		}
		return wire.NewestAvailableResult{
			Session:   sessionSummaryOf(conversation),
			Available: true,
		}, ""
	}
	return wire.NewestAvailableResult{}, ""
}

// dataDatabase resolves the hub's data-plane database for a request,
// rejecting data RPCs on a hub without a persistence binding. The supervisor's
// configured database is the hub's; a hub adopted from one persistence-bound
// runtime reports that runtime's binding.
func (h *Hub) dataDatabase(request wire.Request) (*db.DB, string) {
	database := h.sup.database()
	if database == nil {
		return nil, fmt.Sprintf("%s requires a hub with session persistence", request.Method)
	}
	return database, ""
}

// handleSessionsList reports the hub's non-empty conversation rows, each tagged
// with the hub-side state of the runtime driving it. Empty sessions (no user
// prompt) are hidden, and idle unleased empty rows are automatically forgotten.
func (h *Hub) handleSessionsList(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.SessionsListParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	dir := params.Directory
	if dir != "" {
		expanded, err := expandHomeDir(dir)
		if err != nil {
			return nil, fmt.Sprintf("sessions_list: %v", err)
		}
		dir = expanded
	}
	listed, err := database.ListConversationSessions(dir)
	if err != nil {
		return nil, fmt.Sprintf("sessions_list: %v", err)
	}
	now := time.Now()
	visible := make([]db.ConversationSession, 0, len(listed))
	for _, row := range listed {
		if !sessionHasContent(row.History, row.Transcript, row.Queue) {
			if h.sup.runtimeFor(row.ID) == nil && (row.LeaseExpiresAt == nil || !row.LeaseExpiresAt.After(now)) {
				_ = database.DeleteConversationSession(row.ID, "")
			}
			continue
		}
		visible = append(visible, row)
	}
	return h.sup.listSessions(visible), ""
}

// handleSessionsDirectories reports every directory that holds at least one
// non-empty conversation session, newest first.
func (h *Hub) handleSessionsDirectories(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	listed, err := database.ListConversationSessions("")
	if err != nil {
		return nil, fmt.Sprintf("sessions_directories: %v", err)
	}
	seen := make(map[string]struct{})
	directories := make([]string, 0)
	for _, row := range listed {
		if !sessionHasContent(row.History, row.Transcript, row.Queue) {
			continue
		}
		if _, ok := seen[row.Directory]; ok {
			continue
		}
		seen[row.Directory] = struct{}{}
		directories = append(directories, row.Directory)
	}
	return directories, ""
}

// handleSessionsDelete deletes one idle, unleased conversation session row.
// If the session still has a warm idle-cooldown runtime in memory (no active
// work, no controller, no viewers), that runtime is evicted first to release
// its DB lease. Active ("running", "attached", or viewer-watched) sessions or
// rows holding an external DB lease are rejected with session_busy.
func (h *Hub) handleSessionsDelete(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.SessionsSessionParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if params.SessionID == "" {
		return nil, "sessions_delete requires a session id"
	}
	if rt := h.sup.runtimeFor(params.SessionID); rt != nil && !rt.isClosed() {
		if !h.sup.evictIfIdle(rt) {
			return nil, fmt.Sprintf("%s: cannot delete active session %s", sessionBusyReason, params.SessionID)
		}
	}
	sess, err := database.GetConversationSession(params.SessionID, "")
	if err != nil {
		if errors.Is(err, db.ErrSessionNotFound) {
			return map[string]bool{"deleted": true}, ""
		}
		return nil, fmt.Sprintf("sessions_delete: %v", err)
	}
	if sess.LeaseToken != "" && sess.LeaseExpiresAt != nil && sess.LeaseExpiresAt.After(time.Now()) {
		return nil, fmt.Sprintf("%s: session %s has an active lease", sessionBusyReason, params.SessionID)
	}
	if err := database.DeleteConversationSession(params.SessionID, ""); err != nil {
		return nil, fmt.Sprintf("sessions_delete: %v", err)
	}
	return map[string]bool{"deleted": true}, ""
}

// handleSessionsRename updates the attached session's persisted title and
// broadcasts the new title to all attached connections.
func (h *Hub) handleSessionsRename(c *conn, request wire.Request) (any, string) {
	runtime := c.attachedRuntime()
	if runtime == nil {
		return nil, "sessions_rename: no attached session"
	}
	var params wire.SessionsRenameParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	title := strings.Join(strings.Fields(params.Title), " ")
	if title == "" {
		return nil, "sessions_rename requires a non-empty title"
	}
	if runes := []rune(title); len(runes) > 120 {
		title = strings.TrimSpace(string(runes[:120]))
	}
	if runtime.Database != nil && runtime.Directory != "" {
		if _, err := runtime.ensureCoordinator(); err != nil {
			return nil, fmt.Sprintf("sessions_rename: %v", err)
		}
	}
	runtime.coordinatorMu.Lock()
	coord := runtime.coordinator
	runtime.coordinatorMu.Unlock()
	if coord != nil {
		coord.SetTitle(title)
	}
	runtime.emitMultiUserNotice(c, fmt.Sprintf("renamed the session to %q", title))
	return wire.SessionsRenameResult{Title: title}, ""
}

func promptRecordOf(prompt db.PromptHistory) wire.PromptRecord {
	return wire.PromptRecord{ID: prompt.ID, Content: prompt.Content, CreatedAt: prompt.CreatedAt}
}
