import type { ContextUsageSnapshot } from "../wire/types";
import { formatTokens } from "../lib/format";

export interface ContextPanelModalProps {
  usage: ContextUsageSnapshot | null;
  loading: boolean;
  canCompact: boolean;
  onCompact: () => void;
  onRefresh: () => void;
  onClose: () => void;
}

const GRID_CELLS = 100;

export function ContextPanelModal({
  usage,
  loading,
  canCompact,
  onCompact,
  onRefresh,
  onClose,
}: ContextPanelModalProps) {
  const ctxSize = usage?.context_size || 0;
  const total = usage?.total_tokens || 0;
  const ratio = ctxSize > 0 ? Math.min(1, total / ctxSize) : 0;
  const pct = ctxSize > 0 ? (ratio * 100).toFixed(1) : null;

  const categories = usage
    ? [
        { key: "system", label: "System", tokens: usage.system_tokens, color: "ctx-sys" },
        { key: "tools", label: "Tool Schemas", tokens: usage.tool_schema_tokens, color: "ctx-schema" },
        { key: "user", label: "User", tokens: usage.user_tokens, color: "ctx-user" },
        { key: "assistant", label: "Assistant", tokens: usage.assistant_tokens, color: "ctx-asst" },
        { key: "reasoning", label: "Reasoning", tokens: usage.reasoning_tokens || 0, color: "ctx-reasoning" },
        { key: "toolio", label: "Tool I/O", tokens: usage.tool_io_tokens, color: "ctx-toolio" },
      ]
    : [];

  // Build 100-cell visual block grid proportional to context_size (or total if context_size unknown).
  const denom = ctxSize > 0 ? ctxSize : Math.max(1, total);
  const cells: string[] = [];
  for (const cat of categories) {
    const count = Math.round((cat.tokens / denom) * GRID_CELLS);
    for (let i = 0; i < count && cells.length < GRID_CELLS; i++) {
      cells.push(cat.color);
    }
  }
  while (cells.length < GRID_CELLS) {
    cells.push("ctx-free");
  }

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal"
        role="dialog"
        aria-modal="true"
        aria-label="Context Usage"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>Context Usage</h3>
          <button type="button" class="btn-ghost btn-sm" onClick={onClose}>
            ✕
          </button>
        </div>

        <div class="modal-body">
          {loading || !usage ? (
            <div class="muted modal-loading">Calculating context usage…</div>
          ) : (
            <>
              <div class="ctx-headline">
                <div>
                  <strong>{formatTokens(total)}</strong>
                  {ctxSize > 0 && (
                    <span class="muted">
                      {" "}
                      / {formatTokens(ctxSize)} tokens ({pct}%)
                    </span>
                  )}
                  {ctxSize === 0 && <span class="muted"> tokens (window size unknown)</span>}
                </div>
                {usage.model_id && (
                  <span class="muted">
                    {usage.provider_name ? `${usage.provider_name} / ` : ""}
                    {usage.model_id}
                  </span>
                )}
              </div>

              <div class="ctx-grid" aria-label="Context usage block grid">
                {cells.map((cls, idx) => (
                  <span key={idx} class={`ctx-cell ${cls}`} />
                ))}
              </div>

              <div class="ctx-legend">
                {categories.map((cat) => {
                  const catPct =
                    denom > 0 ? ((cat.tokens / denom) * 100).toFixed(1) : "0.0";
                  return (
                    <div key={cat.key} class="ctx-legend-item">
                      <span class={`ctx-swatch ${cat.color}`} />
                      <span>{cat.label}</span>
                      <strong class="ctx-legend-val">
                        {formatTokens(cat.tokens)} ({catPct}%)
                      </strong>
                    </div>
                  );
                })}
              </div>

              <div class="ctx-meta muted">
                <span>Messages: {usage.message_count}</span>
                <span>Tool calls: {usage.tool_call_count}</span>
                {!!usage.trigger_tokens && (
                  <span>Auto-compact trigger: {formatTokens(usage.trigger_tokens)}</span>
                )}
              </div>

              <div class="modal-footer">
                <button type="button" class="btn-ghost btn-sm" onClick={onRefresh}>
                  Refresh
                </button>
                <button
                  type="button"
                  class="btn-primary btn-sm"
                  onClick={onCompact}
                  disabled={!canCompact}
                >
                  Compact Conversation
                </button>
              </div>
            </>
          )}
        </div>
      </div>
    </div>
  );
}
