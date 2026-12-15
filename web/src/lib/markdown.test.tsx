import { describe, expect, it } from "vitest";
import { render } from "preact";
import { SafeMarkdown, sanitizeHref } from "./markdown";

describe("SafeMarkdown XSS sanitization", () => {
  it("renders raw HTML tags as escaped text, never as DOM elements", () => {
    const root = document.createElement("div");
    const malicious =
      'Hello <script>window.__xss=1</script> and <img src=x onerror="window.__xss=2">';
    render(<SafeMarkdown content={malicious} />, root);

    expect(root.querySelector("script")).toBeNull();
    expect(root.querySelector("img")).toBeNull();
    expect(root.textContent).toContain("<script>window.__xss=1</script>");
    expect((window as unknown as Record<string, unknown>).__xss).toBeUndefined();
  });

  it("rejects javascript: and data: links while allowing https:", () => {
    expect(sanitizeHref("javascript:alert(1)")).toBeNull();
    expect(sanitizeHref("data:text/html,<script>alert(1)</script>")).toBeNull();
    expect(sanitizeHref("https://example.com/docs")).toBe("https://example.com/docs");

    const root = document.createElement("div");
    render(
      <SafeMarkdown content="[bad](javascript:alert(1)) and [good](https://example.com)" />,
      root
    );
    const links = root.querySelectorAll("a");
    expect(links).toHaveLength(1);
    expect(links[0].getAttribute("href")).toBe("https://example.com");
    expect(root.textContent).toContain("bad");
  });

  it("renders fenced code blocks and horizontal-scrolling tables", () => {
    const root = document.createElement("div");
    const md = [
      "```go",
      "fmt.Println(\"hi\")",
      "```",
      "",
      "| Col A | Col B |",
      "| --- | --- |",
      "| 1 | 2 |",
    ].join("\n");
    render(<SafeMarkdown content={md} />, root);

    expect(root.querySelector(".md-code-lang")?.textContent).toBe("go");
    expect(root.querySelector("pre code")?.textContent).toContain('fmt.Println("hi")');
    expect(root.querySelector(".md-table-wrap table")).not.toBeNull();
  });
});
