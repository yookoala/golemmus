import { describe, expect, it, vi } from "vitest";
import { render } from "preact";
import { ModelSelectorModal, formatModelTags } from "./ModelSelectorModal";
import type { ModelDetails, SelectionRequest } from "../wire/types";

async function flushMicrotasks(): Promise<void> {
  await new Promise((resolve) => setTimeout(resolve, 20));
  await new Promise((resolve) => setTimeout(resolve, 20));
}

describe("ModelSelectorModal catalog metadata", () => {
  it("formatModelTags enforces canonical rank and skips falsy uncensored", () => {
    expect(
      formatModelTags({
        tier: "fast",
        uncensored: "true",
        vendor: "unsloth",
        quant: "UD_IQ3_XXS",
        arch: "moe",
      })
    ).toEqual(["UD_IQ3_XXS", "unsloth", "uncensored", "arch=moe", "tier=fast"]);

    expect(formatModelTags({ quant: "Q8_0", uncensored: "false" })).toEqual(["Q8_0"]);
    expect(formatModelTags(undefined)).toEqual([]);
  });

  it("renders enriched options, searches across display name/tags/raw model_id, and displays Model Info metadata", async () => {
    const selection: SelectionRequest = {
      name: "model",
      interaction: "single_select",
      command_id: "cmd-1",
      title: "Select model",
      cancellable: true,
      options: [
        {
          id: "opt-1",
          label: "Qwen4 35B A3B [UD_IQ3_XXS]",
          description: "local · UD_IQ3_XXS · unsloth · uncensored",
          provider_key: "local",
          model_id: "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
          selected: true,
        },
        {
          id: "opt-2",
          label: "gpt-4o",
          description: "OpenAI",
          provider_key: "openai",
          model_id: "gpt-4o",
          selected: false,
        },
      ],
    };

    const detailsByModel: Record<string, ModelDetails> = {
      "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS": {
        provider_key: "local",
        provider_name: "local",
        provider_type: "llama-server",
        model_id: "unsloth/Qwen4-35B-A3B-GGUF:UD_IQ3_XXS",
        display_name: "Qwen4 35B A3B",
        family: "qwen4",
        tags: {
          tier: "fast",
          uncensored: "true",
          vendor: "unsloth",
          quant: "UD_IQ3_XXS",
        },
        context_size: 262144,
      },
      "gpt-4o": {
        provider_key: "openai",
        provider_name: "OpenAI",
        provider_type: "openai",
        model_id: "gpt-4o",
      },
    };

    const onInspect = vi.fn(async (_pk: string, mid: string) => detailsByModel[mid] ?? null);
    const root = document.createElement("div");

    render(
      <ModelSelectorModal
        selection={selection}
        loading={false}
        onSelect={() => {}}
        onInspect={onInspect}
        onClose={() => {}}
      />,
      root
    );
    await flushMicrotasks();

    // Left list renders enriched label & description
    const listText = root.querySelector(".model-list")?.textContent ?? "";
    expect(listText).toContain("Qwen4 35B A3B [UD_IQ3_XXS]");
    expect(listText).toContain("local · UD_IQ3_XXS · unsloth · uncensored");

    // Right Model Info pane renders Display Name, Family, canonically ordered Tags, and catalog-fallback Context Window
    const infoPane = root.querySelector(".model-info-pane");
    expect(infoPane?.textContent).toContain("Display Name");
    expect(infoPane?.textContent).toContain("Qwen4 35B A3B");
    expect(infoPane?.textContent).toContain("Family");
    expect(infoPane?.textContent).toContain("qwen4");
    expect(infoPane?.textContent).toContain("262,144 tokens");
    const chips = Array.from(root.querySelectorAll(".model-tag-chip")).map((el) => el.textContent);
    expect(chips).toEqual(["UD_IQ3_XXS", "unsloth", "uncensored", "tier=fast"]);

    // Search matches display name, tag, and raw model_id
    const input = root.querySelector('input[type="search"]') as HTMLInputElement;
    for (const q of ["Qwen4 35B", "uncensored", "GGUF:UD_IQ3"]) {
      input.value = q;
      input.dispatchEvent(new Event("input", { bubbles: true }));
      await flushMicrotasks();
      const opts = root.querySelectorAll('[role="option"]');
      expect(opts.length).toBe(1);
      expect(opts[0].textContent).toContain("Qwen4 35B A3B [UD_IQ3_XXS]");
    }
  });

  it("omits Display Name, Family, and Tags cleanly for unenriched ModelDetails", async () => {
    const selection: SelectionRequest = {
      name: "model",
      interaction: "single_select",
      command_id: "cmd-2",
      title: "Select model",
      cancellable: true,
      options: [
        {
          id: "opt-plain",
          label: "plain-model",
          description: "OpenAI",
          provider_key: "openai",
          model_id: "plain-model",
          selected: true,
        },
      ],
    };

    const onInspect = vi.fn(async () => ({
      provider_key: "openai",
      provider_name: "OpenAI",
      provider_type: "openai",
      model_id: "plain-model",
    }));
    const root = document.createElement("div");

    render(
      <ModelSelectorModal
        selection={selection}
        loading={false}
        onSelect={() => {}}
        onInspect={onInspect}
        onClose={() => {}}
      />,
      root
    );
    await flushMicrotasks();

    const infoText = root.querySelector(".model-info-pane")?.textContent ?? "";
    expect(infoText).toContain("plain-model");
    expect(infoText).not.toContain("Display Name");
    expect(infoText).not.toContain("Family");
    expect(infoText).not.toContain("Tags");
    expect(root.querySelectorAll(".model-tag-chip").length).toBe(0);
  });
});
