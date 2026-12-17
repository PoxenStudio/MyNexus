import { describe, expect, it } from "vitest";
import { inlineSvgVars, sanitizeFilename, sanitizeMindmapNode, type MindmapNode } from "../utils/mindmap";

describe("mindmap sanitization", () => {
  it("strips dangerous script tags and event handlers recursively", () => {
    const node: MindmapNode = {
      content: 'Root <img src=x onerror="alert(1)" />',
      children: [
        {
          content: 'Child <script>alert(2)</script><b>safe</b>',
          children: [{ content: '<a href="javascript:alert(3)">click</a>' }],
        },
      ],
    };
    const clean = sanitizeMindmapNode(node);
    expect(clean.content).not.toContain("onerror");
    expect(clean.children?.[0].content).not.toContain("<script");
    expect(clean.children?.[0].content).toContain("<b>safe</b>");
    expect(clean.children?.[0].children?.[0].content).not.toContain("javascript:");
  });

  it("sanitizes svg filenames and inlines css vars", () => {
    expect(sanitizeFilename("../../evil:name?.txt")).toBe("_.._evil_name_.txt");
    expect(sanitizeFilename("...hidden")).toBe("hidden");
    expect(sanitizeFilename("   ")).toBe("mindmap");
    expect(inlineSvgVars("stroke: var(--foreground)")).toBe("stroke: #333");
  });
});
