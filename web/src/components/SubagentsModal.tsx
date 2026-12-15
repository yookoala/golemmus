import { useState } from "preact/hooks";
import type { SubagentInspectResult, SubagentSummary } from "../wire/types";
import { formatDuration } from "../lib/format";
import { SafeMarkdown } from "../lib/markdown";
import { ToolCallCard } from "./ToolCallCard";

export interface SubagentsModalProps {
  subagents: SubagentSummary[];
  loading: boolean;
  isController: boolean;
  onRefresh: () => void;
  onInspect: (subagentId: string) => Promise<SubagentInspectResult | null>;
  onBackground: (subagentId: string) => Promise<void>;
  onTerminate: (subagentId: string) => Promise<void>;
  onClose: () => void;
}

export function SubagentsModal({
  subagents,
  loading,
  isController,
  onRefresh,
  onInspect,
  onBackground,
  onTerminate,
  onClose,
}: SubagentsModalProps) {
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [inspectData, setInspectData] = useState<SubagentInspectResult | null>(null);
  const [inspectLoading, setInspectLoading] = useState(false);
  const [confirmKillId, setConfirmKillId] = useState<string | null>(null);

  const handleSelect = async (id: string) => {
    setSelectedId(id);
    setInspectLoading(true);
    try {
      const res = await onInspect(id);
      setInspectData(res);
    } finally {
      setInspectLoading(false);
    }
  };

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="Subagents"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>Subagents</h3>
          <div class="modal-header-actions">
            <button type="button" class="btn-ghost btn-xs" onClick={onRefresh}>
              Refresh
            </button>
            <button type="button" class="btn-ghost btn-sm" onClick={onClose}>
              ✕
            </button>
          </div>
        </div>

        <div class="modal-body">
          {loading ? (
            <div class="muted modal-loading">Loading subagents…</div>
          ) : subagents.length === 0 ? (
            <div class="muted empty-hint">No subagents in this session.</div>
          ) : (
            <div class="parity-split">
              <div class="parity-list">
                {subagents.map((sa) => (
                  <div
                    key={sa.id}
                    class={`parity-row ${selectedId === sa.id ? "parity-row-active" : ""}`}
                    onClick={() => void handleSelect(sa.id)}
                  >
                    <div class="parity-row-top">
                      <strong>{sa.description || sa.id}</strong>
                      <span
                        class={`tool-badge ${
                          sa.state === "running"
                            ? "badge-running"
                            : sa.state === "failed"
                              ? "badge-error"
                              : "badge-ok"
                        }`}
                      >
                        {sa.state}
                      </span>
                    </div>
                    <div class="parity-row-meta muted">
                      <span>{sa.model_label || sa.provider_name || "default"}</span>
                      <span>{formatDuration(sa.elapsed_seconds)}</span>
                    </div>
                    {sa.state === "running" && (
                      <div class="parity-row-actions" onClick={(e) => e.stopPropagation()}>
                        {!sa.background && (
                          <button
                            type="button"
                            class="btn-ghost btn-xs"
                            disabled={!isController}
                            onClick={() => void onBackground(sa.id)}
                          >
                            Background
                          </button>
                        )}
                        {confirmKillId === sa.id ? (
                          <>
                            <button
                              type="button"
                              class="btn-danger btn-xs"
                              disabled={!isController}
                              onClick={() => {
                                setConfirmKillId(null);
                                void onTerminate(sa.id);
                              }}
                            >
                              Confirm Kill
                            </button>
                            <button
                              type="button"
                              class="btn-ghost btn-xs"
                              onClick={() => setConfirmKillId(null)}
                            >
                              Cancel
                            </button>
                          </>
                        ) : (
                          <button
                            type="button"
                            class="btn-ghost btn-xs btn-danger-text"
                            disabled={!isController}
                            onClick={() => setConfirmKillId(sa.id)}
                          >
                            Terminate
                          </button>
                        )}
                      </div>
                    )}
                  </div>
                ))}
              </div>

              <div class="parity-detail">
                {!selectedId ? (
                  <div class="muted empty-hint">Select a subagent to inspect its transcript.</div>
                ) : inspectLoading ? (
                  <div class="muted modal-loading">Loading subagent transcript…</div>
                ) : !inspectData || inspectData.window.items.length === 0 ? (
                  <div class="muted empty-hint">No transcript items yet.</div>
                ) : (
                  <div class="subagent-transcript">
                    {inspectData.window.items.map((item) =>
                      item.kind === "tool_invocation" && item.tool ? (
                        <ToolCallCard key={item.id} tool={item.tool} state={item.state} />
                      ) : (
                        <div key={item.id} class="msg msg-assistant">
                          <div class="msg-role">{item.kind}</div>
                          <SafeMarkdown content={item.text || ""} />
                        </div>
                      )
                    )}
                  </div>
                )}
              </div>
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
