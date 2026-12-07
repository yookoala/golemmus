package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/yookoala/golemmus/pkg/db"
	"github.com/yookoala/golemmus/pkg/session"
	"github.com/yookoala/golemmus/pkg/wire"
)

// shortcut: single-frame base64 wire transfer capped at 64 MiB compressed;
// upgrade to chunked/streaming RPC if future file-version archives exceed this.
const maxWireArchiveBytes = 64 << 20

// handleSessionsExport exports one or more conversation sessions from the hub's
// database (incorporating live runtime state when present) as a .tar.gz archive.
func (h *Hub) handleSessionsExport(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.SessionsExportParams
	if len(request.Params) > 0 {
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
		}
	}

	rows, err := h.selectSessionsForExport(database, params)
	if err != nil {
		return nil, fmt.Sprintf("sessions_export: %v", err)
	}

	var liveWarnings []string
	subagentsBySession := make(map[string][]db.SubagentSession, len(rows))
	for i := range rows {
		persistedSubs, subErr := database.ListSubagentSessions(rows[i].ID)
		if subErr != nil {
			return nil, fmt.Sprintf("sessions_export: list subagents for %s: %v", rows[i].ID, subErr)
		}
		merged := persistedSubs
		rt := h.sup.runtimeFor(rows[i].ID)
		if rt != nil && !rt.isClosed() {
			if snap, snapErr := rt.coordinatorSnapshot(); snapErr == nil && len(snap.History) > 0 && len(snap.Transcript) > 0 {
				rows[i].History = snap.History
				rows[i].Transcript = snap.Transcript
				rows[i].Checkpoints = snap.Checkpoints
				if snap.Preview != "" {
					rows[i].Preview = snap.Preview
				}
			}
			if liveSubs := rt.liveSubagentSessions(rows[i].ID); len(liveSubs) > 0 {
				byID := make(map[string]db.SubagentSession, len(liveSubs))
				for _, ls := range liveSubs {
					byID[ls.SubagentID] = ls
				}
				combined := make([]db.SubagentSession, 0, len(persistedSubs)+len(liveSubs))
				seen := make(map[string]bool, len(persistedSubs)+len(liveSubs))
				for _, ps := range persistedSubs {
					if ls, ok := byID[ps.SubagentID]; ok {
						combined = append(combined, ls)
					} else {
						combined = append(combined, ps)
					}
					seen[ps.SubagentID] = true
				}
				for _, ls := range liveSubs {
					if !seen[ls.SubagentID] {
						combined = append(combined, ls)
					}
				}
				merged = combined
			}
			if rt.hasActiveWork() {
				liveWarnings = append(liveWarnings, fmt.Sprintf("session %s has an in-flight turn; exported snapshot may be incomplete", rows[i].ID))
			}
		}
		if len(merged) > 0 {
			subagentsBySession[rows[i].ID] = merged
		}
	}

	var buf bytes.Buffer
	res, err := session.WriteArchive(&buf, rows, session.ExportOptions{
		IncludeCheckpoints: params.IncludeCheckpoints,
		Raw:                params.Raw,
		SubagentsBySession: subagentsBySession,
	})
	if err != nil {
		return nil, fmt.Sprintf("sessions_export: %v", err)
	}
	if buf.Len() > maxWireArchiveBytes {
		return nil, fmt.Sprintf("sessions_export: archive size %d exceeds wire limit (%d bytes)", buf.Len(), maxWireArchiveBytes)
	}

	warnings := make([]string, 0, len(liveWarnings)+len(res.Warnings))
	warnings = append(warnings, liveWarnings...)
	warnings = append(warnings, res.Warnings...)

	return wire.SessionsExportResult{
		Archive:  buf.Bytes(),
		Count:    res.Count,
		Warnings: warnings,
	}, ""
}

func (h *Hub) selectSessionsForExport(database *db.DB, params wire.SessionsExportParams) ([]db.ConversationSession, error) {
	hasIDs := len(params.SessionIDs) > 0
	hasDir := params.Directory != ""

	modes := 0
	if hasIDs {
		modes++
	}
	if params.Latest {
		modes++
	}
	if params.All {
		modes++
	}
	if hasDir && !params.Latest {
		modes++
	}
	if modes == 0 {
		return nil, errors.New("specify session_ids, latest, directory, or all")
	}
	if modes > 1 {
		return nil, errors.New("session_ids, latest, directory, and all are mutually exclusive (only latest may combine with directory)")
	}
	if hasIDs && hasDir {
		return nil, errors.New("session_ids cannot be combined with directory")
	}
	if params.All && hasDir {
		return nil, errors.New("all cannot be combined with directory")
	}

	switch {
	case hasIDs:
		seen := make(map[string]struct{}, len(params.SessionIDs))
		rows := make([]db.ConversationSession, 0, len(params.SessionIDs))
		for _, id := range params.SessionIDs {
			if id == "" {
				return nil, errors.New("empty session id")
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			row, err := database.GetConversationSession(id, "")
			if err != nil {
				return nil, fmt.Errorf("session %s: %w", id, err)
			}
			rows = append(rows, row)
		}
		return rows, nil

	case params.Latest:
		dir := params.Directory
		if dir == "" {
			dir = h.sup.cfg.WorkDir
		}
		if dir == "" {
			return nil, errors.New("latest requires a directory or hub default work directory")
		}
		listed, err := database.ListConversationSessions(dir)
		if err != nil {
			return nil, err
		}
		if len(listed) == 0 {
			return nil, fmt.Errorf("no sessions found in %q", dir)
		}
		return listed[:1], nil

	case hasDir:
		listed, err := database.ListConversationSessions(params.Directory)
		if err != nil {
			return nil, err
		}
		if len(listed) == 0 {
			return nil, fmt.Errorf("no sessions found in %q", params.Directory)
		}
		return listed, nil

	default: // params.All
		listed, err := database.ListConversationSessions("")
		if err != nil {
			return nil, err
		}
		if len(listed) == 0 {
			return nil, errors.New("no sessions found")
		}
		return listed, nil
	}
}

// handleSessionsImport validates and imports conversation sessions from a
// .tar.gz or .tar archive into the hub's database, resolving directories
// hub-side and respecting live runtimes and DB leases.
func (h *Hub) handleSessionsImport(request wire.Request) (any, string) {
	database, failure := h.dataDatabase(request)
	if database == nil {
		return nil, failure
	}
	var params wire.SessionsImportParams
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, fmt.Sprintf("invalid %s params: %v", request.Method, err)
	}
	if len(params.Archive) == 0 {
		return nil, "sessions_import: archive is empty"
	}
	if len(params.Archive) > maxWireArchiveBytes {
		return nil, fmt.Sprintf("sessions_import: archive size %d exceeds wire limit (%d bytes)", len(params.Archive), maxWireArchiveBytes)
	}

	policy := db.ImportConflictPolicy(params.ConflictPolicy)
	if policy == "" {
		policy = db.ImportConflictNewID
	}
	switch policy {
	case db.ImportConflictNewID, db.ImportConflictSkip, db.ImportConflictOverwrite:
	default:
		return nil, fmt.Sprintf("sessions_import: unsupported conflict_policy %q (use new-id, skip, or overwrite)", params.ConflictPolicy)
	}

	decoded, err := session.ReadArchive(bytes.NewReader(params.Archive))
	if err != nil {
		return nil, fmt.Sprintf("sessions_import: %v", err)
	}

	// Validate and prepare every session (and its subagents) before mutating the database.
	prepared := make([]db.ConversationSession, 0, len(decoded.Sessions))
	preparedSubagents := make([][]db.SubagentSession, 0, len(decoded.Sessions))
	for _, item := range decoded.Sessions {
		row, err := session.PrepareImportRow(item, params.Directory)
		if err != nil {
			return nil, fmt.Sprintf("sessions_import: %v", err)
		}
		subRows, err := session.PrepareImportSubagentRows(item, row.ID)
		if err != nil {
			return nil, fmt.Sprintf("sessions_import: %v", err)
		}
		prepared = append(prepared, row)
		preparedSubagents = append(preparedSubagents, subRows)
	}

	if params.DryRun {
		records, errMsg := h.dryRunImport(database, prepared, policy)
		if errMsg != "" {
			return nil, errMsg
		}
		return wire.SessionsImportResult{
			Sessions: records,
			DryRun:   true,
		}, ""
	}

	records := make([]wire.ImportedSessionRecord, 0, len(prepared))
	for i, row := range prepared {
		if policy == db.ImportConflictOverwrite {
			if rt := h.sup.runtimeFor(row.ID); rt != nil && !rt.isClosed() {
				if !h.sup.evictIfIdle(rt) {
					return nil, fmt.Sprintf("%s: cannot overwrite active session %s", sessionBusyReason, row.ID)
				}
			}
		}
		stored, outcome, err := database.ImportConversationSession(row, policy)
		if err != nil {
			if errors.Is(err, db.ErrSessionLeased) {
				return nil, fmt.Sprintf("%s: session %s has an active lease", sessionBusyReason, row.ID)
			}
			return nil, fmt.Sprintf("sessions_import: %v", err)
		}
		if outcome != db.ImportOutcomeSkipped && (len(preparedSubagents[i]) > 0 || outcome == db.ImportOutcomeOverwritten) {
			if err := database.ReplaceSubagentSessions(stored.ID, preparedSubagents[i]); err != nil {
				return nil, fmt.Sprintf("sessions_import: store subagents for %s: %v", stored.ID, err)
			}
		}
		records = append(records, wire.ImportedSessionRecord{
			OriginalID: row.ID,
			FinalID:    stored.ID,
			Directory:  stored.Directory,
			Title:      stored.Title,
			Preview:    stored.Preview,
			Outcome:    string(outcome),
		})
	}

	return wire.SessionsImportResult{
		Sessions: records,
	}, ""
}

func (h *Hub) dryRunImport(database *db.DB, prepared []db.ConversationSession, policy db.ImportConflictPolicy) ([]wire.ImportedSessionRecord, string) {
	now := time.Now()
	records := make([]wire.ImportedSessionRecord, 0, len(prepared))
	for _, row := range prepared {
		existing, err := database.GetConversationSession(row.ID, "")
		if errors.Is(err, db.ErrSessionNotFound) {
			records = append(records, wire.ImportedSessionRecord{
				OriginalID: row.ID,
				FinalID:    row.ID,
				Directory:  row.Directory,
				Title:      row.Title,
				Preview:    row.Preview,
				Outcome:    string(db.ImportOutcomeCreated),
			})
			continue
		}
		if err != nil {
			return nil, fmt.Sprintf("sessions_import: %v", err)
		}

		switch policy {
		case db.ImportConflictSkip:
			records = append(records, wire.ImportedSessionRecord{
				OriginalID: row.ID,
				FinalID:    existing.ID,
				Directory:  existing.Directory,
				Title:      existing.Title,
				Preview:    existing.Preview,
				Outcome:    string(db.ImportOutcomeSkipped),
			})
		case db.ImportConflictNewID:
			records = append(records, wire.ImportedSessionRecord{
				OriginalID: row.ID,
				FinalID:    "<new-id>",
				Directory:  row.Directory,
				Title:      row.Title,
				Preview:    row.Preview,
				Outcome:    string(db.ImportOutcomeCreatedNew),
			})
		case db.ImportConflictOverwrite:
			if rt := h.sup.runtimeFor(row.ID); rt != nil && !rt.isClosed() {
				h.sup.mu.Lock()
				busy := rt.isClosing() || rt.idleSince.IsZero() || rt.hasActiveWork() || rt.controller != nil || h.sup.attachedConnCount(rt) > 0
				h.sup.mu.Unlock()
				if busy {
					return nil, fmt.Sprintf("%s: cannot overwrite active session %s", sessionBusyReason, row.ID)
				}
			} else if existing.LeaseToken != "" && existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now) {
				return nil, fmt.Sprintf("%s: session %s has an active lease", sessionBusyReason, row.ID)
			}
			records = append(records, wire.ImportedSessionRecord{
				OriginalID: row.ID,
				FinalID:    row.ID,
				Directory:  row.Directory,
				Title:      row.Title,
				Preview:    row.Preview,
				Outcome:    string(db.ImportOutcomeOverwritten),
			})
		}
	}
	return records, ""
}
