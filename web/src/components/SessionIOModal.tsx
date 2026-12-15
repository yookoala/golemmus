import { useState } from "preact/hooks";
import type { ImportedSessionRecord, SessionsExportParams } from "../wire/types";

export interface SessionIOModalProps {
  activeSessionId: string | null;
  onExport: (params: SessionsExportParams) => Promise<{ filename: string; count: number } | null>;
  onImport: (
    base64Archive: string,
    conflictPolicy: string,
    dryRun: boolean
  ) => Promise<ImportedSessionRecord[]>;
  onClose: () => void;
}

function bytesToBase64(bytes: Uint8Array): string {
  let binary = "";
  const chunkSize = 0x8000;
  for (let i = 0; i < bytes.length; i += chunkSize) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunkSize));
  }
  return btoa(binary);
}

export function SessionIOModal({
  activeSessionId,
  onExport,
  onImport,
  onClose,
}: SessionIOModalProps) {
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<string | null>(null);
  const [conflictPolicy, setConflictPolicy] = useState("new_id");
  const [dryRun, setDryRun] = useState(false);
  const [imported, setImported] = useState<ImportedSessionRecord[]>([]);

  const handleExport = async (all: boolean) => {
    setBusy(true);
    setMessage(null);
    try {
      const res = await onExport(
        all
          ? { all: true, include_checkpoints: true }
          : { session_ids: activeSessionId ? [activeSessionId] : [], include_checkpoints: true }
      );
      if (res) {
        setMessage(`Exported ${res.count} session(s) as ${res.filename}.`);
      }
    } catch (err) {
      setMessage(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const handleFileChange = async (e: Event) => {
    const file = (e.target as HTMLInputElement).files?.[0];
    if (!file) return;
    setBusy(true);
    setMessage(null);
    try {
      const buf = new Uint8Array(await file.arrayBuffer());
      const records = await onImport(bytesToBase64(buf), conflictPolicy, dryRun);
      setImported(records);
      setMessage(
        `${dryRun ? "Dry-run preview" : "Imported"} ${records.length} session(s) from ${file.name}.`
      );
    } catch (err) {
      setMessage(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div class="modal-backdrop" onClick={onClose}>
      <div
        class="modal"
        role="dialog"
        aria-modal="true"
        aria-label="Session Export and Import"
        onClick={(e) => e.stopPropagation()}
      >
        <div class="modal-header">
          <h3>Export &amp; Import Sessions</h3>
          <button type="button" class="btn-ghost btn-sm" onClick={onClose}>
            ✕
          </button>
        </div>

        <div class="modal-body">
          {message && <div class="banner banner-info">{message}</div>}

          <div>
            <h4 class="section-subtitle">Export (.tar.gz)</h4>
            <div class="parity-row-actions">
              <button
                type="button"
                class="btn-primary btn-sm"
                disabled={busy || !activeSessionId}
                onClick={() => void handleExport(false)}
              >
                Export Current Session
              </button>
              <button
                type="button"
                class="btn-ghost btn-sm"
                disabled={busy}
                onClick={() => void handleExport(true)}
              >
                Export All Sessions
              </button>
            </div>
          </div>

          <div>
            <h4 class="section-subtitle">Import (.tar.gz / .tar)</h4>
            <div class="connect-form">
              <select
                class="select select-sm"
                value={conflictPolicy}
                onChange={(e) => setConflictPolicy((e.target as HTMLSelectElement).value)}
                disabled={busy}
              >
                <option value="new_id">On conflict: assign new ID</option>
                <option value="skip">On conflict: skip existing</option>
                <option value="overwrite">On conflict: overwrite existing</option>
              </select>
              <label class="checkbox-row">
                <input
                  type="checkbox"
                  checked={dryRun}
                  onChange={(e) => setDryRun((e.target as HTMLInputElement).checked)}
                  disabled={busy}
                />
                <span>Dry run (preview without writing)</span>
              </label>
              <input
                type="file"
                accept=".tar.gz,.tgz,.tar"
                disabled={busy}
                onChange={(e) => void handleFileChange(e)}
              />
            </div>

            {imported.length > 0 && (
              <div class="parity-list" style="margin-top:0.65rem">
                {imported.map((rec) => (
                  <div key={rec.final_id || rec.original_id} class="parity-row">
                    <div class="parity-row-top">
                      <strong>{rec.title || rec.preview || rec.final_id}</strong>
                      <span class="tool-badge badge-ok">{rec.outcome}</span>
                    </div>
                    <div class="parity-row-meta muted">
                      <span>{rec.directory}</span>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
