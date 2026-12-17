import { afterEach, describe, expect, it, vi } from "vitest";
import { streamCompletion } from "../api/chat";

function sseResponse(chunks: string[], headers: Record<string, string> = {}) {
  const encoder = new TextEncoder();
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const c of chunks) controller.enqueue(encoder.encode(c));
      controller.close();
    },
  });
  return new Response(body, { status: 200, headers });
}

describe("streamCompletion", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("parses CRLF SSE frames and flushes trailing buffered lines", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      sseResponse(
        [
          'data: {"choices":[{"delta":{"content":"你好"}}]}\r\n\r\n',
          'data: {"tool_result":{"tool_name":"generate_mindmap","result_json":"{\\"title\\":\\"图\\",\\"markdown\\":\\"# A\\"}"}}\r\n',
          'data: {"citations":[{"chunk_id":"c1","chapter_id":"ch1","book_id":"b1","score":0.9,"content":"引文"}]}',
        ],
        { "X-Session-Id": "sess-123" },
      ),
    );
    vi.stubGlobal("fetch", fetchMock);

    let text = "";
    const citations: string[] = [];
    const tools: string[] = [];
    const result = await streamCompletion(
      null,
      [{ role: "user", content: "hi" }],
      ["b1"],
      (d) => {
        text += d;
      },
      (c) => {
        c.forEach((item) => citations.push(item.chunk_id));
      },
      (t) => {
        tools.push(t.tool_name);
      },
    );

    expect(result.sessionId).toBe("sess-123");
    expect(text).toBe("你好");
    expect(tools).toEqual(["generate_mindmap"]);
    expect(citations).toEqual(["c1"]);
  });

  it("forwards AbortSignal to fetch", async () => {
    const ac = new AbortController();
    const fetchMock = vi.fn().mockImplementation((_url: string, init?: RequestInit) => {
      expect(init?.signal).toBe(ac.signal);
      return Promise.reject(new DOMException("Aborted", "AbortError"));
    });
    vi.stubGlobal("fetch", fetchMock);

    await expect(
      streamCompletion("s1", [], [], () => {}, undefined, undefined, ac.signal),
    ).rejects.toThrow("Aborted");
  });
});
