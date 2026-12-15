import { useState } from "preact/hooks";
import type { ToolDiffDisplay, ToolInvocation, TranscriptState } from "../wire/types";

export interface ToolCallCardProps {
  tool: ToolInvocation;
  state: TranscriptState;
}

function DiffViewer({ diff }: { diff: ToolDiffDisplay }) {
  const [mode, setMode] = useState<"unified" | "split">("unified");
  const oldLines = diff.old_text ? diff.old_text.split("\n") : [];
  const newLines = diff.new_text ? diff.new_text.split("\n") : [];

  return (
    <div class="diff-widget">
      <div class="diff-header">
        <span class="diff-path">
          <code>{diff.path}</code>
          <span class="diff-op">{diff.operation}</span>
        </span>
        <span class="diff-stats">
          {!!diff.lines_added && <span class="diff-add-stat">+{diff.lines_added}</span>}
          {!!diff.lines_removed && <span class="diff-del-stat">-{diff.lines_removed}</span>}
          <button
            type="button"
            class="btn-ghost btn-xs"
            onClick={() => setMode((m) => (m === "unified" ? "split" : "unified"))}
          >
            {mode === "unified" ? "Side-by-side" : "Unified"}
          </button>
        </span>
      </div>

      {mode === "unified" ? (
        <pre class="diff-pre">
          {(diff.before_context || []).map((line, i) => (
            <div key={`bc-${i}`} class="diff-line diff-ctx">
              {"  "}
              {line}
            </div>
          ))}
          {oldLines.map((line, i) => (
            <div key={`old-${i}`} class="diff-line diff-del">
              {"- "}
              {line}
            </div>
          ))}
          {newLines.map((line, i) => (
            <div key={`new-${i}`} class="diff-line diff-add">
              {"+ "}
              {line}
            </div>
          ))}
          {(diff.after_context || []).map((line, i) => (
            <div key={`ac-${i}`} class="diff-line diff-ctx">
              {"  "}
              {line}
            </div>
          ))}
        </pre>
      ) : (
        <div class="diff-split">
          <pre class="diff-pre diff-col">
            {oldLines.map((line, i) => (
              <div key={`so-${i}`} class="diff-line diff-del">
                {line}
              </div>
            ))}
          </pre>
          <pre class="diff-pre diff-col">
            {newLines.map((line, i) => (
              <div key={`sn-${i}`} class="diff-line diff-add">
                {line}
              </div>
            ))}
          </pre>
        </div>
      )}
    </div>
  );
}

export function ToolCallCard({ tool, state }: ToolCallCardProps) {
  const [expanded, setExpanded] = useState(
    Boolean(tool.display?.diff || tool.error || (tool.output_chunks && tool.output_chunks.length > 0))
  );

  const badgeClass =
    state === "running"
      ? "badge-running"
      : state === "failed"
        ? "badge-error"
        : "badge-ok";

  const fileDisplay = tool.display?.file;
  const diffDisplay = tool.display?.diff;
  const hasBashChunks = Boolean(tool.output_chunks && tool.output_chunks.length > 0);

  return (
    <div class="tool-card">
      <button
        type="button"
        class="tool-card-header"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
      >
        <span class={`tool-badge ${badgeClass}`}>{state === "running" ? "…" : state}</span>
        <strong class="tool-name">{tool.name}</strong>
        {tool.intent && <span class="tool-intent muted">{tool.intent}</span>}
        {fileDisplay && (
          <span class="tool-summary muted">
            <code>{fileDisplay.path}</code>
            {fileDisplay.start_line && fileDisplay.end_line
              ? ` (L${fileDisplay.start_line}–L${fileDisplay.end_line})`
              : fileDisplay.is_dir
                ? ` (${fileDisplay.entry_count ?? 0} entries)`
                : ""}
          </span>
        )}
        {tool.bash_exit_code !== undefined && (
          <span class={`tool-badge ${tool.bash_exit_code === 0 ? "badge-ok" : "badge-error"}`}>
            exit {tool.bash_exit_code}
          </span>
        )}
        <span class="tool-chevron">{expanded ? "▾" : "▸"}</span>
      </button>

      {expanded && (
        <div class="tool-card-body">
          {diffDisplay && <DiffViewer diff={diffDisplay} />}

          {hasBashChunks && (
            <pre class="bash-output">
              {tool.output_chunks!.map((chunk, idx) => (
                <span
                  key={idx}
                  class={chunk.stream === "stderr" ? "bash-stderr" : "bash-stdout"}
                >
                  {chunk.data}
                </span>
              ))}
            </pre>
          )}

          {tool.arguments && (
            <details class="tool-details">
              <summary>Arguments</summary>
              <pre class="tool-pre">{tool.arguments}</pre>
            </details>
          )}

          {tool.error && <div class="tool-error">{tool.error}</div>}

          {tool.result && !diffDisplay && !hasBashChunks && (
            <pre class="tool-pre tool-result">{tool.result}</pre>
          )}
        </div>
      )}
    </div>
  );
}
