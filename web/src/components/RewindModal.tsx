import { useState } from "preact/hooks";
import type { RewindEntry, RewindTimelineResult } from "../wire/types";

export interface RewindModalProps {
  timeline: RewindTimelineResult | null;
  loading: boolean;
  isController: boolean;
  onPreview: () => Promise<string | null>;
  onExecute: (targetId: string, mode: "rewind" | "fast-forward") => Promise<void>;
  onClose: () => void;
}

export function RewindModal({
  timeline,
  loading,
  isController,
  onPreview,
  onExecute,
  onClose,
}: RewindModalProps) {
  const [previewText, setPreviewText] = useState<string | null>(null);
  const [executingId, setExecutingId] = useState<string | null>(null);

  const entries: RewindEntry[] = timeline?.entries ?? [];
  const queued: RewindEntry[] = timeline?.queued ?? [];
  const position = timeline?.position ?? entries.length;

  const handlePreview = async () => {
    const text = await onPreview();
    setPreviewText(text);
  };

  const handleRun = async (targetId: string, mode: "rewind" | "fast-forward") => {
    setExecutingId(targetId);
    try {
      await onExecute(targetId, mode);
    } finally {
      setExecutingId(null);
    }
  };

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="Rewind Timeline"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>Rewind Timeline</h3>
          <div class="modal-header-actions">
            <button type="button" class="btn-ghost btn-xs" onClick={() => void handlePreview()}>
              Preview Snapshot
            </button>
            <button type="button" class="btn-ghost btn-sm" onClick={onClose}>
              ✕
            </button>
          </div>
        </div>

        <div class="modal-body">
          {loading ? (
            <div class="muted modal-loading">Loading rewind timeline…</div>
          ) : (
            <>
              {entries.length === 0 ? (
                <div class="muted empty-hint">No rewind checkpoints recorded yet.</div>
              ) : (
                <div class="rewind-list">
                  {entries.map((entry, idx) => {
                    const isAfterCursor = idx >= position;
                    const mode: "rewind" | "fast-forward" = isAfterCursor ? "fast-forward" : "rewind";
                    const isCompaction = entry.kind === "compaction";
                    return (
                      <div key={entry.id} class="parity-row">
                        <div class="parity-row-top">
                          <span>
                            <code>{entry.id}</code>{" "}
                            <strong>{entry.prompt || `(${entry.kind})`}</strong>
                          </span>
                          <span class="tool-badge badge-ok">{entry.kind}</span>
                        </div>
                        {!isCompaction && (
                          <div class="parity-row-actions">
                            <button
                              type="button"
                              class="btn-primary btn-xs"
                              disabled={!isController || executingId !== null}
                              onClick={() => void handleRun(entry.id, mode)}
                            >
                              {executingId === entry.id
                                ? "Working…"
                                : mode === "rewind"
                                  ? "Rewind here"
                                  : "Fast-forward here"}
                            </button>
                          </div>
                        )}
                      </div>
                    );
                  })}

                  {timeline?.has_forward && (
                    <div class="modal-footer">
                      <button
                        type="button"
                        class="btn-primary btn-sm"
                        disabled={!isController || executingId !== null}
                        onClick={() => void handleRun("head", "fast-forward")}
                      >
                        Fast-forward to Head
                      </button>
                    </div>
                  )}
                </div>
              )}

              {queued.length > 0 && (
                <div class="rewind-queued-section">
                  <div class="muted">Queued instructions (not rewind targets)</div>
                  {queued.map((entry) => (
                    <div key={entry.id} class="parity-row">
                      <div class="parity-row-top">
                        <span>
                          <code>{entry.id}</code>{" "}
                          <span>{entry.prompt || "(empty instruction)"}</span>
                        </span>
                        <span class="tool-badge badge-todo">{entry.kind || "queued"}</span>
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </>
          )}

          {previewText && (
            <details open class="tool-details">
              <summary>Timeline Preview</summary>
              <pre class="tool-pre">{previewText}</pre>
            </details>
          )}
        </div>
      </div>
    </div>
  );
}
