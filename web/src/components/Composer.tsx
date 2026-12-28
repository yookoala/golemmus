import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import type { ModelState, SessionRole, SkillInspectionEntry } from "../wire/types";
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
  skills?: SkillInspectionEntry[];
}

interface ActiveSkillMention {
  start: number;
  end: number;
  query: string;
}

const SKILL_TOKEN_CHAR = /^[A-Za-z0-9._-]$/;
const SKILL_BOUNDARY_CHAR = /^[\s([{'"]$/;

function findActiveSkillMention(value: string, cursor: number): ActiveSkillMention | null {
  const clamped = Math.max(0, Math.min(cursor, value.length));
  if (clamped === 0) return null;
  let i = clamped - 1;
  while (i >= 0 && SKILL_TOKEN_CHAR.test(value[i])) {
    i--;
  }
  if (i < 0 || value[i] !== "@") return null;
  if (i > 0 && !SKILL_BOUNDARY_CHAR.test(value[i - 1])) return null;
  return {
    start: i,
    end: clamped,
    query: value.slice(i + 1, clamped),
  };
}

function filterSkillMatches(
  skills: SkillInspectionEntry[],
  query: string
): SkillInspectionEntry[] {
  const q = query.toLowerCase();
  const prefix: SkillInspectionEntry[] = [];
  const substring: SkillInspectionEntry[] = [];
  for (const skill of skills) {
    const lower = skill.name.toLowerCase();
    if (!q || lower.startsWith(q)) {
      prefix.push(skill);
    } else if (lower.includes(q)) {
      substring.push(skill);
    }
  }
  return [...prefix, ...substring];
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
  skills = [],
}: ComposerProps) {
  const [text, setText] = useState("");
  const [caretPos, setCaretPos] = useState(0);
  const [highlightIndex, setHighlightIndex] = useState(0);
  const [dismissedAt, setDismissedAt] = useState<string | null>(null);
  const [ctrlEnterMode, setCtrlEnterMode] = useState(false);

  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const pendingCaretRef = useRef<number | null>(null);

  const isViewer = role === "viewer";

  useEffect(() => {
    if (pendingCaretRef.current === null) return;
    const pos = pendingCaretRef.current;
    pendingCaretRef.current = null;
    const el = textareaRef.current;
    if (el) {
      el.focus();
      el.setSelectionRange(pos, pos);
    }
  }, [text]);

  const activeMention = useMemo(() => {
    if (disabled || isViewer || skills.length === 0 || dismissedAt === text) {
      return null;
    }
    return findActiveSkillMention(text, caretPos);
  }, [disabled, isViewer, skills.length, dismissedAt, text, caretPos]);

  const skillMatches = useMemo(() => {
    if (!activeMention) return [];
    return filterSkillMatches(skills, activeMention.query);
  }, [activeMention, skills]);

  const menuOpen = activeMention !== null && skillMatches.length > 0;
  const activeIndex = menuOpen ? Math.min(highlightIndex, skillMatches.length - 1) : 0;

  const applyCompletion = (skillName: string) => {
    if (!activeMention) return;
    const inserted = `@${skillName} `;
    const nextText = text.slice(0, activeMention.start) + inserted + text.slice(activeMention.end);
    const nextCaret = activeMention.start + inserted.length;
    pendingCaretRef.current = nextCaret;
    setText(nextText);
    setCaretPos(nextCaret);
    setHighlightIndex(0);
    setDismissedAt(null);
  };

  const syncCaret = (target: EventTarget | null) => {
    const el = target as HTMLTextAreaElement | null;
    if (!el) return;
    setCaretPos(el.selectionStart ?? el.value.length);
  };

  const submit = () => {
    const trimmed = text.trim();
    if (!trimmed || disabled || isViewer) return;
    onSend(trimmed);
    setText("");
    setCaretPos(0);
    setHighlightIndex(0);
    setDismissedAt(null);
  };

  const handleKeyDown = (e: KeyboardEvent) => {
    if (e.isComposing) return;

    if (menuOpen) {
      if (e.key === "ArrowUp") {
        e.preventDefault();
        setHighlightIndex((prev) => (prev + skillMatches.length - 1) % skillMatches.length);
        return;
      }
      if (e.key === "ArrowDown") {
        e.preventDefault();
        setHighlightIndex((prev) => (prev + 1) % skillMatches.length);
        return;
      }
      if (e.key === "Escape") {
        e.preventDefault();
        setDismissedAt(text);
        return;
      }
      if (e.key === "Tab") {
        e.preventDefault();
        applyCompletion(skillMatches[activeIndex].name);
        return;
      }
      if (e.key === "Enter") {
        if (ctrlEnterMode && (e.ctrlKey || e.metaKey)) {
          e.preventDefault();
          submit();
          return;
        }
        if (!e.shiftKey) {
          e.preventDefault();
          applyCompletion(skillMatches[activeIndex].name);
          return;
        }
      }
    }

    if (e.key !== "Enter") return;
    if (ctrlEnterMode) {
      if (e.ctrlKey || e.metaKey) {
        e.preventDefault();
        submit();
      }
    } else if (!e.shiftKey) {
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
        <div class="composer-input-wrap">
          {menuOpen && (
            <div class="skill-autocomplete" role="listbox" aria-label="Skills">
              {skillMatches.map((skill, idx) => (
                <button
                  key={skill.name}
                  type="button"
                  role="option"
                  aria-selected={idx === activeIndex}
                  class={`skill-autocomplete-item ${idx === activeIndex ? "active" : ""}`}
                  onMouseDown={(e) => {
                    e.preventDefault();
                    applyCompletion(skill.name);
                  }}
                  onMouseEnter={() => setHighlightIndex(idx)}
                >
                  <span class="skill-autocomplete-name">@{skill.name}</span>
                  {skill.scope && <span class="skill-autocomplete-scope">{skill.scope}</span>}
                  {skill.description && (
                    <span class="skill-autocomplete-desc">{skill.description}</span>
                  )}
                </button>
              ))}
            </div>
          )}
          <textarea
            ref={textareaRef}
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
            onInput={(e) => {
              const el = e.target as HTMLTextAreaElement;
              const nextValue = el.value;
              setText(nextValue);
              setCaretPos(el.selectionStart ?? nextValue.length);
              setHighlightIndex(0);
              if (dismissedAt !== null && dismissedAt !== nextValue) {
                setDismissedAt(null);
              }
            }}
            onClick={(e) => syncCaret(e.target)}
            onKeyUp={(e) => syncCaret(e.target)}
            onSelect={(e) => syncCaret(e.target)}
            onKeyDown={handleKeyDown}
          />
        </div>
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
