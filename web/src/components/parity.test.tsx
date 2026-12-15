import { describe, expect, it, vi } from "vitest";
import { render } from "preact";
import { SubagentsModal } from "./SubagentsModal";
import { BashJobsModal } from "./BashJobsModal";
import { RewindModal } from "./RewindModal";
import { ExecutorsModal } from "./ExecutorsModal";
import { SessionIOModal } from "./SessionIOModal";

describe("Phase 4 Parity Modals & Viewer Role Gating", () => {
  it("SubagentsModal disables controller actions for viewers and enables for controllers", () => {
    const subs = [
      {
        id: "sa-1",
        description: "Research task",
        state: "running",
        elapsed_seconds: 12.5,
        background: false,
      },
    ];

    const viewerRoot = document.createElement("div");
    render(
      <SubagentsModal
        subagents={subs}
        loading={false}
        isController={false}
        onRefresh={() => {}}
        onInspect={async () => null}
        onBackground={async () => {}}
        onTerminate={async () => {}}
        onClose={() => {}}
      />,
      viewerRoot
    );
    const bgViewer = Array.from(viewerRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Background"
    );
    const killViewer = Array.from(viewerRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Terminate"
    );
    expect(bgViewer?.disabled).toBe(true);
    expect(killViewer?.disabled).toBe(true);

    const ctrlRoot = document.createElement("div");
    const onBg = vi.fn(async () => {});
    render(
      <SubagentsModal
        subagents={subs}
        loading={false}
        isController={true}
        onRefresh={() => {}}
        onInspect={async () => null}
        onBackground={onBg}
        onTerminate={async () => {}}
        onClose={() => {}}
      />,
      ctrlRoot
    );
    const bgCtrl = Array.from(ctrlRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Background"
    );
    expect(bgCtrl?.disabled).toBe(false);
    bgCtrl!.click();
    expect(onBg).toHaveBeenCalledWith("sa-1");
  });

  it("BashJobsModal gates Terminate and Background Active by controller role", () => {
    const jobs = [
      {
        job_id: "job-1",
        command: "npm run watch",
        background: true,
        state: "running",
        started_at: new Date().toISOString(),
      },
    ];
    const root = document.createElement("div");
    render(
      <BashJobsModal
        jobs={jobs}
        loading={false}
        isController={false}
        onRefresh={() => {}}
        onInspect={async () => null}
        onBackgroundActive={async () => {}}
        onTerminate={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    const termBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Terminate"
    );
    expect(termBtn?.disabled).toBe(true);
  });

  it("RewindModal gates rewind_execute by controller role and invokes callback", () => {
    const onExec = vi.fn(async () => {});
    const tl = {
      entries: [{ id: "cp-1", kind: "prompt", prompt: "initial prompt" }],
      position: 1,
      has_forward: false,
    };

    const viewerRoot = document.createElement("div");
    render(
      <RewindModal
        timeline={tl}
        loading={false}
        isController={false}
        onPreview={async () => null}
        onExecute={onExec}
        onClose={() => {}}
      />,
      viewerRoot
    );
    const rwViewer = Array.from(viewerRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Rewind here"
    );
    expect(rwViewer?.disabled).toBe(true);

    const ctrlRoot = document.createElement("div");
    render(
      <RewindModal
        timeline={tl}
        loading={false}
        isController={true}
        onPreview={async () => null}
        onExecute={onExec}
        onClose={() => {}}
      />,
      ctrlRoot
    );
    const rwCtrl = Array.from(ctrlRoot.querySelectorAll("button")).find(
      (b) => b.textContent === "Rewind here"
    );
    expect(rwCtrl?.disabled).toBe(false);
    rwCtrl!.click();
    expect(onExec).toHaveBeenCalledWith("cp-1", "rewind");
  });

  it("ExecutorsModal gates executor_switch and sandbox_start by controller role", () => {
    const data = {
      executors: [{ id: "ssh-1", label: "Devbox", is_remote: true, host: "dev.local", ready: true }],
      profiles: [],
      sandbox_profiles: [{ id: "sb-1", name: "Go", label: "Go 1.24", source_type: "image" }],
    };
    const root = document.createElement("div");
    render(
      <ExecutorsModal
        data={data}
        loading={false}
        isController={false}
        defaultWorkDir="/work"
        onRefresh={() => {}}
        onSwitchExecutor={async () => {}}
        onStartSandbox={async () => {}}
        onCancelSandbox={async () => {}}
        onClose={() => {}}
      />,
      root
    );
    const switchBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Switch to Executor"
    );
    const startBtn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Start Sandbox"
    );
    expect(switchBtn?.disabled).toBe(true);
    expect(startBtn?.disabled).toBe(true);
  });

  it("SessionIOModal triggers sessions_export for active session", () => {
    const onExport = vi.fn(async () => ({ filename: "test.tar.gz", count: 1 }));
    const root = document.createElement("div");
    render(
      <SessionIOModal
        activeSessionId="sess-1"
        onExport={onExport}
        onImport={async () => []}
        onClose={() => {}}
      />,
      root
    );
    const btn = Array.from(root.querySelectorAll("button")).find(
      (b) => b.textContent === "Export Current Session"
    );
    btn!.click();
    expect(onExport).toHaveBeenCalledWith({
      session_ids: ["sess-1"],
      include_checkpoints: true,
    });
  });
});
