import { describe, expect, it, vi } from "vitest";
import { render } from "preact";
import { Composer } from "./Composer";
import type { SkillInspectionEntry } from "../wire/types";

const flush = () => new Promise((r) => setTimeout(r, 0));

const sampleSkills: SkillInspectionEntry[] = [
  { name: "code-review", description: "Review code changes", scope: "project" },
  { name: "deploy", description: "Deploy to staging", scope: "global" },
  { name: "go-review", description: "Go lint and review", scope: "project" },
];

function renderComposer(overrides: Partial<Parameters<typeof Composer>[0]> = {}) {
  const root = document.createElement("div");
  document.body.appendChild(root);
  const onSend = vi.fn();
  render(
    <Composer
      role="controller"
      isRunning={false}
      phase=""
      elapsedSec={0}
      tokensPerSec={0}
      activeModel={null}
      disabled={false}
      takingOver={false}
      onSend={onSend}
      onTerminate={() => {}}
      onTakeControl={() => {}}
      onOpenModels={() => {}}
      onOpenContext={() => {}}
      skills={sampleSkills}
      {...overrides}
    />,
    root
  );
  const textarea = root.querySelector("textarea") as HTMLTextAreaElement;
  return { root, textarea, onSend };
}

function setTextareaValue(el: HTMLTextAreaElement, value: string, cursor = value.length) {
  el.value = value;
  el.setSelectionRange(cursor, cursor);
  el.dispatchEvent(new Event("input", { bubbles: true }));
}

describe("Composer @ skill autocomplete", () => {
  it("opens autocomplete on @query, navigates with ArrowDown, and inserts on Tab without submitting", async () => {
    const { root, textarea, onSend } = renderComposer();
    setTextareaValue(textarea, "Please run @rev");
    await flush();

    const options = root.querySelectorAll('[role="option"]');
    expect(options.length).toBe(2);
    expect(options[0].textContent).toContain("@code-review");
    expect(options[1].textContent).toContain("@go-review");

    textarea.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true, cancelable: true }));
    await flush();
    expect(root.querySelectorAll('[role="option"]')[1].getAttribute("aria-selected")).toBe("true");

    textarea.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", bubbles: true, cancelable: true }));
    await flush();

    expect(onSend).not.toHaveBeenCalled();
    expect(textarea.value).toBe("Please run @go-review ");
    expect(root.querySelector('[role="listbox"]')).toBeNull();
  });

  it("inserts on Enter without submitting, and submits on subsequent Enter", async () => {
    const { root, textarea, onSend } = renderComposer();
    setTextareaValue(textarea, "Check @dep");
    await flush();

    expect(root.querySelectorAll('[role="option"]').length).toBe(1);
    textarea.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    await flush();

    expect(onSend).not.toHaveBeenCalled();
    expect(textarea.value).toBe("Check @deploy ");

    textarea.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    await flush();

    expect(onSend).toHaveBeenCalledWith("Check @deploy");
  });

  it("dismisses on Escape, ignores emails, and inserts on option mousedown", async () => {
    const { root, textarea, onSend } = renderComposer();

    // Email should not open menu.
    setTextareaValue(textarea, "alice@dep");
    await flush();
    expect(root.querySelector('[role="listbox"]')).toBeNull();

    // Open menu then dismiss with Escape.
    setTextareaValue(textarea, "run @dep");
    await flush();
    expect(root.querySelector('[role="listbox"]')).not.toBeNull();

    textarea.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
    await flush();
    expect(root.querySelector('[role="listbox"]')).toBeNull();

    // Typing another char reopens menu; click inserts.
    setTextareaValue(textarea, "run @depl");
    await flush();
    const opt = root.querySelector('[role="option"]') as HTMLButtonElement;
    expect(opt).not.toBeNull();
    opt.dispatchEvent(new MouseEvent("mousedown", { bubbles: true, cancelable: true }));
    await flush();

    expect(onSend).not.toHaveBeenCalled();
    expect(textarea.value).toBe("run @deploy ");
  });
});
