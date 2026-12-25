import { useEffect, useRef, useState } from "preact/hooks";
import type { TranscriptItem } from "../wire/types";
import { SafeMarkdown } from "../lib/markdown";
import { formatDuration } from "../lib/format";
import { ToolCallCard } from "./ToolCallCard";

export interface TranscriptViewProps {
  items: TranscriptItem[];
  hasMore: boolean;
  loadingMore: boolean;
  onLoadMore: () => void;
  sessionTitle?: string;
  sessionDir?: string;
}

function ReasoningBlock({ item }: { item: TranscriptItem }) {
  const [open, setOpen] = useState(item.state === "streaming");
  const [elapsed, setElapsed] = useState<number>(() => {
    if (!item.started_at) return 0;
    const end = item.finished_at ? new Date(item.finished_at).getTime() : Date.now();
    return Math.max(0, (end - new Date(item.started_at).getTime()) / 1000);
  });

  useEffect(() => {
    if (item.state !== "streaming" || !item.started_at) {
      if (item.started_at && item.finished_at) {
        setElapsed(
          Math.max(
            0,
            (new Date(item.finished_at).getTime() - new Date(item.started_at).getTime()) / 1000
          )
        );
      }
      return;
    }
    const startMs = new Date(item.started_at).getTime();
    const timer = setInterval(() => {
      setElapsed(Math.max(0, (Date.now() - startMs) / 1000));
    }, 200);
    return () => clearInterval(timer);
  }, [item.state, item.started_at, item.finished_at]);

  return (
    <div class="reasoning-block">
      <button
        type="button"
        class="reasoning-toggle"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
      >
        <span>{open ? "▾" : "▸"}</span>
        <span>{item.state === "streaming" ? "Thinking…" : "Thought"}</span>
        <span class="muted">{formatDuration(elapsed)}</span>
      </button>
      {open && <pre class="reasoning-body">{item.text || ""}</pre>}
    </div>
  );
}

export function TranscriptView({
  items,
  hasMore,
  loadingMore,
  onLoadMore,
  sessionTitle,
  sessionDir,
}: TranscriptViewProps) {
  const scrollRef = useRef<HTMLDivElement>(null);
  const [pinned, setPinned] = useState(true);

  const scrollToBottom = () => {
    const el = scrollRef.current;
    if (!el) return;
    el.scrollTop = el.scrollHeight;
    setPinned(true);
  };

  useEffect(() => {
    if (pinned) {
      const el = scrollRef.current;
      if (el) {
        el.scrollTop = el.scrollHeight;
      }
    }
  }, [items, pinned]);

  const handleScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    setPinned(distanceFromBottom < 48);

    if (el.scrollTop < 60 && hasMore && !loadingMore) {
      onLoadMore();
    }
  };

  return (
    <div class="transcript-container">
      <div class="transcript-scroll" ref={scrollRef} onScroll={handleScroll}>
        {hasMore && (
          <div class="load-more-row">
            <button
              type="button"
              class="btn-ghost btn-sm"
              onClick={onLoadMore}
              disabled={loadingMore}
            >
              {loadingMore ? "Loading earlier messages…" : "Load earlier messages"}
            </button>
          </div>
        )}

        {items.length === 0 ? (
          <div class="welcome-banner">
            <div class="welcome-glyph">🐹</div>
            <h2>Go Lemmus</h2>
            <p class="muted">
              {sessionTitle || "New session"}
              {sessionDir ? ` · ${sessionDir}` : ""}
            </p>
            <p class="muted">
              Ask a question, describe a coding task, or open Models / Context below.
            </p>
          </div>
        ) : (
          <div class="transcript-items">
            {items.map((item) => {
              switch (item.kind) {
                case "user_message": {
                  const authorLabel =
                    item.author_name && item.author_name !== "local"
                      ? item.author_name
                      : "You";
                  return (
                    <div key={item.id} class="msg msg-user">
                      <div class="msg-role">{authorLabel}</div>
                      <div class="msg-user-text">{item.text || ""}</div>
                    </div>
                  );
                }
                case "reasoning":
                  return <ReasoningBlock key={item.id} item={item} />;
                case "assistant_text":
                  return (
                    <div key={item.id} class="msg msg-assistant">
                      <div class="msg-role">
                        Assistant
                        {item.model && <span class="muted"> · {item.model}</span>}
                      </div>
                      <SafeMarkdown content={item.text || ""} />
                    </div>
                  );
                case "tool_invocation":
                  return item.tool ? (
                    <ToolCallCard key={item.id} tool={item.tool} state={item.state} />
                  ) : null;
                case "notice":
                  return (
                    <div
                      key={item.id}
                      class={`msg-notice ${item.state === "failed" ? "msg-notice-error" : ""}`}
                    >
                      {item.text || ""}
                    </div>
                  );
                default:
                  return null;
              }
            })}
          </div>
        )}
      </div>

      {!pinned && (
        <button
          type="button"
          class="jump-latest-btn"
          onClick={scrollToBottom}
        >
          ↓ Jump to latest
        </button>
      )}
    </div>
  );
}
