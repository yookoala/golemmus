import { useEffect, useMemo, useState } from "preact/hooks";
import type { ModelDetails, SelectionOption, SelectionRequest } from "../wire/types";
import { formatTokens } from "../lib/format";

export interface ModelSelectorModalProps {
  selection: SelectionRequest | null;
  loading: boolean;
  onSelect: (option: SelectionOption) => void;
  onInspect: (providerKey: string, modelId: string) => Promise<ModelDetails | null>;
  onClose: () => void;
}

export function ModelSelectorModal({
  selection,
  loading,
  onSelect,
  onInspect,
  onClose,
}: ModelSelectorModalProps) {
  const [query, setQuery] = useState("");
  const [focusedId, setFocusedId] = useState<string | null>(null);
  const [details, setDetails] = useState<ModelDetails | null>(null);
  const [loadingDetails, setLoadingDetails] = useState(false);

  const options = selection?.options ?? [];

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return options;
    return options.filter(
      (o) =>
        o.label.toLowerCase().includes(q) ||
        (o.description || "").toLowerCase().includes(q) ||
        (o.model_id || "").toLowerCase().includes(q) ||
        (o.provider_key || "").toLowerCase().includes(q)
    );
  }, [options, query]);

  const focusedOption = useMemo(
    () =>
      filtered.find((o) => o.id === focusedId) ||
      filtered.find((o) => o.selected) ||
      filtered[0] ||
      null,
    [filtered, focusedId]
  );

  useEffect(() => {
    if (!focusedOption || !focusedOption.model_id) {
      setDetails(null);
      return;
    }
    let cancelled = false;
    setLoadingDetails(true);
    void onInspect(focusedOption.provider_key || "", focusedOption.model_id)
      .then((d) => {
        if (!cancelled) setDetails(d);
      })
      .finally(() => {
        if (!cancelled) setLoadingDetails(false);
      });
    return () => {
      cancelled = true;
    };
  }, [focusedOption?.provider_key, focusedOption?.model_id, onInspect]);

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="Select Model"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>{selection?.title || "Select Model"}</h3>
          <button type="button" class="btn-ghost btn-sm" onClick={onClose}>
            ✕
          </button>
        </div>

        <div class="modal-body">
          <input
            class="input"
            type="search"
            placeholder="Search models or providers…"
            value={query}
            onInput={(e) => setQuery((e.target as HTMLInputElement).value)}
            autoFocus
          />

          {loading ? (
            <div class="muted modal-loading">Loading available models…</div>
          ) : (
            <div class="model-picker-grid">
              <div class="model-list" role="listbox">
                {filtered.length === 0 ? (
                  <div class="muted empty-hint">No matching models.</div>
                ) : (
                  filtered.map((opt) => (
                    <button
                      key={opt.id}
                      type="button"
                      role="option"
                      aria-selected={opt.selected}
                      disabled={opt.disabled}
                      class={`model-option ${
                        focusedOption?.id === opt.id ? "model-option-focused" : ""
                      } ${opt.selected ? "model-option-selected" : ""}`}
                      onMouseEnter={() => setFocusedId(opt.id)}
                      onFocus={() => setFocusedId(opt.id)}
                      onClick={() => onSelect(opt)}
                    >
                      <div class="model-option-label">
                        <span>{opt.label}</span>
                        {opt.selected && <span class="badge-ok tool-badge">active</span>}
                      </div>
                      {opt.description && (
                        <div class="model-option-desc muted">{opt.description}</div>
                      )}
                    </button>
                  ))
                )}
              </div>

              <div class="model-info-pane">
                <h4>Model Info</h4>
                {loadingDetails ? (
                  <div class="muted">Inspecting model…</div>
                ) : details ? (
                  <dl class="info-dl">
                    <dt>Model ID</dt>
                    <dd><code>{details.model_id}</code></dd>
                    <dt>Provider</dt>
                    <dd>{details.provider_name || details.provider_key}</dd>
                    {details.provider_type && (
                      <>
                        <dt>Type</dt>
                        <dd>{details.provider_type}</dd>
                      </>
                    )}
                    {!!details.context_size && (
                      <>
                        <dt>Context Window</dt>
                        <dd>
                          {formatTokens(details.context_size)} ({details.context_size.toLocaleString()} tokens)
                        </dd>
                      </>
                    )}
                    {details.error && (
                      <>
                        <dt>Note</dt>
                        <dd class="tool-error">{details.error}</dd>
                      </>
                    )}
                  </dl>
                ) : (
                  <div class="muted">Hover or select a model to inspect details.</div>
                )}
              </div>
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
