import { useState } from "preact/hooks";
import type { ExecutorsListResult, SandboxStartParams } from "../wire/types";

export interface ExecutorsModalProps {
  data: ExecutorsListResult | null;
  loading: boolean;
  isController: boolean;
  defaultWorkDir: string;
  onRefresh: () => void;
  onSwitchExecutor: (executorId: string) => Promise<void>;
  onStartSandbox: (params: SandboxStartParams) => Promise<void>;
  onCancelSandbox: () => Promise<void>;
  onClose: () => void;
}

export function ExecutorsModal({
  data,
  loading,
  isController,
  defaultWorkDir,
  onRefresh,
  onSwitchExecutor,
  onStartSandbox,
  onCancelSandbox,
  onClose,
}: ExecutorsModalProps) {
  const [sandboxProfileId, setSandboxProfileId] = useState("");
  const [sandboxWorkDir, setSandboxWorkDir] = useState(defaultWorkDir);
  const [busy, setBusy] = useState(false);

  const executors = data?.executors ?? [];
  const sandboxProfiles = data?.sandbox_profiles ?? [];

  const handleSwitch = async (id: string) => {
    setBusy(true);
    try {
      await onSwitchExecutor(id);
    } finally {
      setBusy(false);
    }
  };

  const handleSandboxStart = async (e: Event) => {
    e.preventDefault();
    const pid = sandboxProfileId || sandboxProfiles[0]?.id;
    if (!pid || !sandboxWorkDir.trim()) return;
    setBusy(true);
    try {
      await onStartSandbox({
        profile_id: pid,
        work_dir: sandboxWorkDir.trim(),
      });
    } finally {
      setBusy(false);
    }
  };

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal modal-wide"
        role="dialog"
        aria-modal="true"
        aria-label="Executors and Sandboxes"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>Executors &amp; Light Sandboxes</h3>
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
            <div class="muted modal-loading">Loading executors…</div>
          ) : (
            <>
              <div>
                <h4 class="section-subtitle">Connected Executors</h4>
                <div class="parity-list">
                  {data?.allow_local && (
                    <div class="parity-row">
                      <div class="parity-row-top">
                        <strong>Local Hub Host</strong>
                        <button
                          type="button"
                          class="btn-ghost btn-xs"
                          disabled={!isController || busy}
                          onClick={() => void handleSwitch("local")}
                        >
                          Use Local
                        </button>
                      </div>
                    </div>
                  )}
                  {!data?.allow_local && executors.length === 0 && (
                    <div class="muted">No remote executors connected.</div>
                  )}
                  {executors.map((ex) => (
                    <div key={ex.id} class="parity-row">
                      <div class="parity-row-top">
                        <strong>{ex.label || ex.id}</strong>
                        <span class={`tool-badge ${ex.ready ? "badge-ok" : "badge-running"}`}>
                          {ex.ready ? "ready" : "connecting"}
                        </span>
                      </div>
                      <div class="parity-row-meta muted">
                        <span>
                          {ex.is_remote ? `${ex.user ? `${ex.user}@` : ""}${ex.host}` : "local"}
                        </span>
                        <span>{ex.work_dir || ""}</span>
                      </div>
                      <div class="parity-row-actions">
                        <button
                          type="button"
                          class="btn-primary btn-xs"
                          disabled={!isController || busy || !ex.ready}
                          onClick={() => void handleSwitch(ex.id)}
                        >
                          Switch to Executor
                        </button>
                      </div>
                    </div>
                  ))}
                </div>
              </div>

              <div>
                <h4 class="section-subtitle">Light Sandbox (Podman)</h4>
                {sandboxProfiles.length === 0 ? (
                  <div class="muted">No Light Sandbox profiles configured on this hub.</div>
                ) : (
                  <form class="connect-form" onSubmit={(e) => void handleSandboxStart(e)}>
                    <select
                      class="select select-sm"
                      value={sandboxProfileId || sandboxProfiles[0]?.id || ""}
                      onChange={(e) => setSandboxProfileId((e.target as HTMLSelectElement).value)}
                      disabled={!isController || busy}
                    >
                      {sandboxProfiles.map((p) => (
                        <option key={p.id} value={p.id}>
                          {p.label || p.name} ({p.source_type})
                        </option>
                      ))}
                    </select>
                    <input
                      class="input input-sm"
                      type="text"
                      placeholder="Work directory inside sandbox"
                      value={sandboxWorkDir}
                      onInput={(e) => setSandboxWorkDir((e.target as HTMLInputElement).value)}
                      disabled={!isController || busy}
                    />
                    <div class="modal-footer">
                      <button
                        type="button"
                        class="btn-ghost btn-xs"
                        disabled={!isController}
                        onClick={() => void onCancelSandbox()}
                      >
                        Cancel Sandbox Startup
                      </button>
                      <button
                        type="submit"
                        class="btn-primary btn-xs"
                        disabled={!isController || busy || !sandboxWorkDir.trim()}
                      >
                        Start Sandbox
                      </button>
                    </div>
                  </form>
                )}
              </div>
            </>
          )}
        </div>
      </div>
    </div>
  );
}
