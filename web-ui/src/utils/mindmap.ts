import DOMPurify from "dompurify";

export interface MindmapNode {
  content: string;
  children?: MindmapNode[];
}

/** 递归清洗导图节点中的 HTML/脚本，防止通过 Markdown 注入恶意脚本。 */
export function sanitizeMindmapNode<T extends { content: string; children?: T[] }>(node: T): T {
  const cleanContent = DOMPurify.sanitize(node.content || "");
  const cleanChildren = Array.isArray(node.children)
    ? node.children.map((child) => sanitizeMindmapNode(child))
    : node.children;
  return {
    ...node,
    content: cleanContent,
    ...(cleanChildren !== undefined ? { children: cleanChildren } : {}),
  };
}

/** 过滤文件名中的危险路径与非法字符，保证 SVG 下载名安全。 */
export function sanitizeFilename(name: string | undefined, fallback = "mindmap"): string {
  const cleaned = (name || "")
    .replace(/[\\/:*?"<>|\u0000-\u001f]/g, "_")
    .trim()
    .replace(/^\.+/, "");
  return (cleaned || fallback).slice(0, 120);
}

/** 将导出 SVG 中的 CSS 变量替换为静态颜色，保证脱离页面后仍可正常渲染。 */
export function inlineSvgVars(svgText: string): string {
  return svgText
    .replace(/var\(--foreground\)/g, "#333")
    .replace(/var\(--background\)/g, "#fff")
    .replace(/var\(--muted\)/g, "#f5f5f5")
    .replace(/var\(--markmap-text-color[^)]*\)/g, "#333")
    .replace(/var\(--markmap-a-color[^)]*\)/g, "#0097e6")
    .replace(/var\(--markmap-code-bg[^)]*\)/g, "#f0f0f0")
    .replace(/var\(--markmap-code-color[^)]*\)/g, "#555")
    .replace(/var\(--markmap-circle-open-bg[^)]*\)/g, "#fff");
}
