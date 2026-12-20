import { useState } from "preact/hooks";
import type { ModelState, SessionRole } from "../wire/types";
import { formatDuration } from "../lib/format";

export interface ComposerProps {
  role: SessionRole;
  isRunning: boolean;
  phase: string;
  elapsedSec: number;
  tokensPerSec: number;
  activeModel: ModelState | null;
  disabled: boolean;
  takingOver: boolean;
  onSend: (text: string) => void;
  onTerminate: () => void;
  onTakeControl: () => void;
  onOpenModels: () => void;
  onOpenContext: () => void;
  hasActiveSession?: boolean;
  onOpenQueue?: () => void;
}

export function Composer({
  role,
  isRunning,
  phase,
  elapsedSec,
  tokensPerSec,
  activeModel,
  disabled,
  takingOver,
  onSend,
  onTerminate,
  onTakeControl,
  onOpenModels,
  onOpenContext,
  hasActiveSession,
  onOpenQueue,
}: ComposerProps) {
  const [text, setText] = useState("");
  const [ctrlEnterMode, setCtrlEnterMode] = useState(false);

  const isViewer = role === "viewer";

  const submit = () => {
    const trimmed = text.trim();
    if (!trimmed || disabled || isViewer) return;
    onSend(trimmed);
    setText("");
  };

  const handleKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Enter") return;
    if (ctrlEnterMode) {
      if (e.ctrlKey || e.metaKey) {
        e.preventDefault();
        submit();
      }
    } else if (!e.shiftKey && !e.isComposing) {
      e.preventDefault();
      submit();
    }
  };

  const modelLabel = activeModel
    ? activeModel.provider_name
      ? `${activeModel.provider_name} / ${activeModel.model_id}`
      : activeModel.model_id
    : "Models";

  return (
    <div class="composer-wrap">
      {isViewer && (
        <div class="viewer-banner" role="status">
          <span>Viewing live session (read-only)</span>
          <button
            type="button"
            class="btn-primary btn-sm"
            onClick={onTakeControl}
            disabled={takingOver}
          >
            {takingOver ? "Taking control…" : "Take Control"}
          </button>
        </div>
      )}

      <div class="composer-box">
        <textarea
          class="composer-input"
          rows={3}
          placeholder={
            isViewer
              ? "Click “Take Control” above to send messages…"
              : ctrlEnterMode
                ? "Write a message… (Ctrl+Enter to send)"
                : "Write a message… (Enter to send, Shift+Enter for newline)"
          }
          value={text}
          disabled={disabled || isViewer}
          onInput={(e) => setText((e.target as HTMLTextAreaElement).value)}
          onKeyDown={handleKeyDown}
        />
        <div class="composer-actions">
          <div class="composer-left-tools">
            <button
              type="button"
              class="btn-ghost btn-xs"
              onClick={onOpenModels}
              disabled={disabled || isViewer}
              title="Switch model (/models)"
            >
              {modelLabel}
            </button>
            <button
              type="button"
              class="btn-ghost btn-xs"
              onClick={onOpenContext}
              disabled={disabled}
              title="Inspect context usage (/context)"
            >
              Context
            </button>
            {hasActiveSession && onOpenQueue && (
              <button
                type="button"
                class="btn-ghost btn-xs"
                onClick={onOpenQueue}
                disabled={disabled}
                title="Open instruction queue (/queue)"
              >
                Queue
              </button>
            )}
            <label class="checkbox-inline muted" title="Require Ctrl+Enter / Cmd+Enter to submit">
              <input
                type="checkbox"
                checked={ctrlEnterMode}
                onChange={(e) => setCtrlEnterMode((e.target as HTMLInputElement).checked)}
              />
              <span>Ctrl+Enter</span>
            </label>
          </div>

          <div class="composer-right-tools">
            {isRunning && (
              <span class="live-status muted">
                <span class="status-spinner" />
                <span>{phase || "running"}</span>
                <span>{formatDuration(elapsedSec)}</span>
                {tokensPerSec > 0 && <span>{tokensPerSec.toFixed(1)} tok/s</span>}
              </span>
            )}
            {isRunning && !isViewer && (
              <button type="button" class="btn-danger btn-sm" onClick={onTerminate}>
                Cancel
              </button>
            )}
            <button
              type="button"
              class="btn-primary btn-sm"
              onClick={submit}
              disabled={disabled || isViewer || !text.trim()}
            >
              Send
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
