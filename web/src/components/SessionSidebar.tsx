import { useState } from "preact/hooks";
import type { SessionRuntimeInfo } from "../wire/types";
import { basename, formatRelativeTimestamp } from "../lib/format";

export interface SessionSidebarProps {
  sessions: SessionRuntimeInfo[];
  directories: string[];
  selectedDirectory: string;
  allDirectories: boolean;
  activeSessionId: string | null;
  open: boolean;
  onToggleOpen: () => void;
  onSelectDirectory: (dir: string) => void;
  onToggleAllDirectories: (all: boolean) => void;
  onSelectSession: (session: SessionRuntimeInfo) => void;
  onCreateSession: (directory?: string) => void;
  onRenameSession: (session: SessionRuntimeInfo, newTitle: string) => void;
  onDeleteSession: (session: SessionRuntimeInfo) => void;
  onDisconnect: () => void;
}

export function SessionSidebar({
  sessions,
  directories,
  selectedDirectory,
  allDirectories,
  activeSessionId,
  open,
  onToggleOpen,
  onSelectDirectory,
  onToggleAllDirectories,
  onSelectSession,
  onCreateSession,
  onRenameSession,
  onDeleteSession,
  onDisconnect,
}: SessionSidebarProps) {
  const [creating, setCreating] = useState(false);
  const [newDir, setNewDir] = useState("");
  const [renamingId, setRenamingId] = useState<string | null>(null);
  const [renameValue, setRenameValue] = useState("");

  const visibleSessions = allDirectories || !selectedDirectory
    ? sessions
    : sessions.filter((s) => s.directory === selectedDirectory);

  const handleCreateSubmit = (e: Event) => {
    e.preventDefault();
    const targetDir = newDir.trim() || (!allDirectories ? selectedDirectory : "");
    onCreateSession(targetDir || undefined);
    setCreating(false);
    setNewDir("");
  };

  const startRename = (s: SessionRuntimeInfo, e: Event) => {
    e.stopPropagation();
    setRenamingId(s.id);
    setRenameValue(s.title || s.preview || "");
  };

  const commitRename = (s: SessionRuntimeInfo, e: Event) => {
    e.preventDefault();
    const trimmed = renameValue.trim();
    if (trimmed) {
      onRenameSession(s, trimmed);
    }
    setRenamingId(null);
  };

  return (
    <aside class={`sidebar ${open ? "sidebar-open" : ""}`} aria-label="Sessions">
      <div class="sidebar-header">
        <div class="sidebar-title">
          <span class="brand-glyph-sm">🐹</span>
          <strong>Golemmus</strong>
        </div>
        <div class="sidebar-header-actions">
          <button
            type="button"
            class="btn-primary btn-sm"
            onClick={() => setCreating((v) => !v)}
            title="New session"
          >
            + New
          </button>
          <button
            type="button"
            class="btn-ghost btn-sm mobile-only"
            onClick={onToggleOpen}
            aria-label="Close sidebar"
          >
            ✕
          </button>
        </div>
      </div>

      {creating && (
        <form class="sidebar-create" onSubmit={handleCreateSubmit}>
          <input
            class="input input-sm"
            type="text"
            placeholder="Directory (optional, defaults to hub work-dir)"
            value={newDir}
            onInput={(e) => setNewDir((e.target as HTMLInputElement).value)}
          />
          <div class="sidebar-create-actions">
            <button type="submit" class="btn-primary btn-xs">
              Create
            </button>
            <button
              type="button"
              class="btn-ghost btn-xs"
              onClick={() => setCreating(false)}
            >
              Cancel
            </button>
          </div>
        </form>
      )}

      <div class="sidebar-filters">
        <label class="checkbox-row">
          <input
            type="checkbox"
            checked={allDirectories}
            onChange={(e) => onToggleAllDirectories((e.target as HTMLInputElement).checked)}
          />
          <span>All directories</span>
        </label>
        {!allDirectories && directories.length > 0 && (
          <select
            class="select select-sm"
            value={selectedDirectory}
            onChange={(e) => onSelectDirectory((e.target as HTMLSelectElement).value)}
            aria-label="Filter by directory"
          >
            <option value="">All directories</option>
            {directories.map((dir) => (
              <option key={dir} value={dir}>
                {basename(dir)} — {dir}
              </option>
            ))}
          </select>
        )}
      </div>

      <div class="session-list" role="list">
        {visibleSessions.length === 0 ? (
          <div class="empty-hint muted">No sessions yet. Click “+ New” to start one.</div>
        ) : (
          visibleSessions.map((s) => {
            const isActive = s.id === activeSessionId;
            const isRunning = s.state === "running";
            const indicator = isRunning ? (
              <span class="status-spinner" title="Running" aria-label="Running" />
            ) : s.unread ? (
              <span class="status-dot status-unread" title="Unread finished" aria-label="Unread">
                ●
              </span>
            ) : (
              <span class="status-dot status-read" title="Finished" aria-label="Read">
                ○
              </span>
            );

            return (
              <div
                key={s.id}
                role="listitem"
                class={`session-item ${isActive ? "session-item-active" : ""}`}
                onClick={() => onSelectSession(s)}
              >
                <div class="session-item-top">
                  {indicator}
                  {renamingId === s.id ? (
                    <form
                      class="rename-inline"
                      onSubmit={(e) => commitRename(s, e)}
                      onClick={(e) => e.stopPropagation()}
                    >
                      <input
                        class="input input-xs"
                        value={renameValue}
                        onInput={(e) => setRenameValue((e.target as HTMLInputElement).value)}
                        onKeyDown={(e) => {
                          if (e.key === "Escape") setRenamingId(null);
                        }}
                        autoFocus
                      />
                    </form>
                  ) : (
                    <span class="session-item-title">
                      {s.title || s.preview || "Untitled session"}
                    </span>
                  )}
                </div>
                <div class="session-item-meta">
                  <span class="session-dir" title={s.directory}>
                    {basename(s.directory)}
                  </span>
                  <span class="session-time">{formatRelativeTimestamp(s.updated_at)}</span>
                </div>
                <div class="session-item-actions" onClick={(e) => e.stopPropagation()}>
                  {isActive && (
                    <button
                      type="button"
                      class="btn-ghost btn-xs"
                      onClick={(e) => startRename(s, e)}
                      title="Rename session"
                    >
                      Rename
                    </button>
                  )}
                  <button
                    type="button"
                    class="btn-ghost btn-xs btn-danger-text"
                    onClick={() => onDeleteSession(s)}
                    title="Delete session"
                  >
                    Delete
                  </button>
                </div>
              </div>
            );
          })
        )}
      </div>

      <div class="sidebar-footer">
        <button type="button" class="btn-ghost btn-sm" onClick={onDisconnect}>
          Disconnect
        </button>
      </div>
    </aside>
  );
}
