package hub

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// handlePromptHistoryList serves the prompt history table the TUI used to
// read straight from the database.
func (h *Hub) handlePromptHistoryList(request wire.Request) (any, string) {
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
func (h *Hub) handlePromptHistoryRecord(request wire.Request) (any, string) {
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
func (h *Hub) handleSettingsGet(request wire.Request) (any, string) {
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
func (h *Hub) handleSettingsSet(request wire.Request) (any, string) {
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
	listed, err := database.ListConversationSessions(params.Directory)
	if err != nil {
		return nil, fmt.Sprintf("sessions_newest_available: %v", err)
	}
	now := time.Now()
	for _, conversation := range listed {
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

// handleSessionsList reports the hub's conversation rows, each tagged with the
// hub-side state of the runtime driving it: the session browser's listing.
func (h *Hub) handleSessionsList(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.SessionsListParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	listed, err := database.ListConversationSessions(params.Directory)
	if err != nil {
		return nil, fmt.Sprintf("sessions_list: %v", err)
	}
	return h.sup.listSessions(listed), ""
}

// handleSessionsDirectories reports every directory that holds conversation
// sessions, newest first: the hub's directory-selector surface.
func (h *Hub) handleSessionsDirectories(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	directories, err := database.ListConversationSessionDirectories()
	if err != nil {
		return nil, fmt.Sprintf("sessions_directories: %v", err)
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

func promptRecordOf(prompt db.PromptHistory) wire.PromptRecord {
	return wire.PromptRecord{ID: prompt.ID, Content: prompt.Content, CreatedAt: prompt.CreatedAt}
}
