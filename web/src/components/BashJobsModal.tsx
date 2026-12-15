import { useState } from "preact/hooks";
import type { BashJobInspectResult, BashJobState } from "../wire/types";

export interface BashJobsModalProps {
  jobs: BashJobState[];
  loading: boolean;
  isController: boolean;
  onRefresh: () => void;
  onInspect: (jobId: string) => Promise<BashJobInspectResult | null>;
  onBackgroundActive: () => Promise<void>;
  onTerminate: (jobId: string) => Promise<void>;
  onClose: () => void;
}

export function BashJobsModal({
  jobs,
  loading,
  isController,
  onRefresh,
  onInspect,
  onBackgroundActive,
  onTerminate,
  onClose,
}: BashJobsModalProps) {
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [detail, setDetail] = useState<BashJobState | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);

  const handleInspect = async (jobId: string) => {
    setSelectedId(jobId);
    setDetailLoading(true);
    try {
      const res = await onInspect(jobId);
      setDetail(res?.job ?? null);
    } finally {
      setDetailLoading(false);
    }
  };

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="Bash Jobs"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>Background Bash Jobs</h3>
          <div class="modal-header-actions">
            <button
              type="button"
              class="btn-ghost btn-xs"
              disabled={!isController}
              onClick={() => void onBackgroundActive()}
              title="Move active foreground bash command to background"
            >
              Background Active
            </button>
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
            <div class="muted modal-loading">Loading bash jobs…</div>
          ) : jobs.length === 0 ? (
            <div class="muted empty-hint">No managed bash jobs in this session.</div>
          ) : (
            <div class="parity-split">
              <div class="parity-list">
                {jobs.map((job) => (
                  <div
                    key={job.job_id}
                    class={`parity-row ${selectedId === job.job_id ? "parity-row-active" : ""}`}
                    onClick={() => void handleInspect(job.job_id)}
                  >
                    <div class="parity-row-top">
                      <code class="bash-cmd-preview">{job.command}</code>
                      <span
                        class={`tool-badge ${
                          job.state === "running"
                            ? "badge-running"
                            : job.exit_code && job.exit_code !== 0
                              ? "badge-error"
                              : "badge-ok"
                        }`}
                      >
                        {job.state}
                      </span>
                    </div>
                    <div class="parity-row-meta muted">
                      <span>{job.background ? "background" : "foreground"}</span>
                      {job.exit_code !== undefined && <span>exit {job.exit_code}</span>}
                    </div>
                    {job.state === "running" && (
                      <div class="parity-row-actions" onClick={(e) => e.stopPropagation()}>
                        <button
                          type="button"
                          class="btn-ghost btn-xs btn-danger-text"
                          disabled={!isController}
                          onClick={() => void onTerminate(job.job_id)}
                        >
                          Terminate
                        </button>
                      </div>
                    )}
                  </div>
                ))}
              </div>

              <div class="parity-detail">
                {!selectedId ? (
                  <div class="muted empty-hint">Select a bash job to inspect live output.</div>
                ) : detailLoading ? (
                  <div class="muted modal-loading">Loading job output…</div>
                ) : !detail ? (
                  <div class="muted empty-hint">Job detail unavailable.</div>
                ) : (
                  <div>
                    <div class="parity-row-meta muted" style="margin-bottom:0.5rem">
                      <code>{detail.command}</code>
                    </div>
                    {detail.error && <div class="tool-error">{detail.error}</div>}
                    <pre class="bash-output">
                      {(detail.chunks || []).length === 0
                        ? "(no output yet)"
                        : detail.chunks!.map((ch, idx) => (
                            <span
                              key={idx}
                              class={ch.stream === "stderr" ? "bash-stderr" : "bash-stdout"}
                            >
                              {ch.data}
                            </span>
                          ))}
                    </pre>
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
