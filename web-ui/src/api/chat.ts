import { apiClient } from "./client";

const API_BASE = import.meta.env.VITE_API_BASE_URL || "/api/v1";

export interface ChatSession {
  id: string;
  title: string;
  book_ids: string[];
  created_at: string;
  updated_at: string;
}

// Citation mirrors the shape Worker's QAPipeline emits per retrieved chunk
// (core-api/internal/api/dto/chat_dto.go CitationResponse) — book_id/chapter_id
// are raw ids, not titles; resolve those via the books API for display.
export interface Citation {
  chunk_id: string;
  chapter_id: string;
  book_id: string;
  score: number;
  content: string;
  start_offset?: number;
  end_offset?: number;
}

export interface ToolResult {
  tool_name: string;
  result_json: string;
}

export interface ChatMessage {
  id: string;
  role: string;
  content: string;
  citations: Citation[];
  tool_result?: ToolResult;
  created_at: string;
}

export async function listSessions(): Promise<ChatSession[]> {
  const { data } = await apiClient.get<{ items: ChatSession[] }>("/chat/sessions");
  return data.items;
}

export async function getSession(id: string): Promise<{ messages: ChatMessage[] } & ChatSession> {
  const { data } = await apiClient.get<{ messages: ChatMessage[] } & ChatSession>(`/chat/sessions/${id}`);
  return data;
}

export async function deleteSession(id: string): Promise<void> {
  await apiClient.delete(`/chat/sessions/${id}`);
}

export async function renameSession(id: string, title: string): Promise<void> {
  await apiClient.put(`/chat/sessions/${id}`, { title });
}

function handleSseLine(
  rawLine: string,
  onDelta: (text: string) => void,
  onCitations?: (citations: Citation[]) => void,
  onToolResult?: (toolResult: ToolResult) => void,
) {
  const line = rawLine.replace(/\r$/, "");
  const data = line.startsWith("data: ") ? line.slice(6) : null;
  if (!data || data === "[DONE]") return;
  try {
    const event = JSON.parse(data) as {
      choices?: { delta?: { content?: string } }[];
      citations?: Citation[];
      tool_result?: ToolResult;
    };
    const delta = event?.choices?.[0]?.delta?.content;
    if (delta) onDelta(delta);
    if (event?.citations) onCitations?.(event.citations);
    if (event?.tool_result) onToolResult?.(event.tool_result);
  } catch {
    // ignore malformed/partial SSE frames
  }
}

// streamCompletion posts the message history and reads the SSE response as it
// arrives, invoking onDelta for each answer fragment. Uses raw fetch (not
// axios) since axios doesn't expose a streamed-chunk callback in the browser.
export async function streamCompletion(
  sessionId: string | null,
  messages: { role: string; content: string }[],
  bookIds: string[],
  onDelta: (text: string) => void,
  onCitations?: (citations: Citation[]) => void,
  onToolResult?: (toolResult: ToolResult) => void,
  signal?: AbortSignal,
): Promise<{ sessionId: string }> {
  const res = await fetch(`${API_BASE}/chat/completions`, {
    method: "POST",
    credentials: "include",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ session_id: sessionId || "", messages, book_ids: bookIds }),
    signal,
  });
  if (!res.ok || !res.body) {
    throw new Error(`chat completion failed: ${res.status}`);
  }
  const returnedSessionId = res.headers.get("X-Session-Id") || sessionId || "";

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";

  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });

      const lines = buffer.split("\n");
      buffer = lines.pop() ?? "";
      for (const line of lines) {
        handleSseLine(line, onDelta, onCitations, onToolResult);
      }
    }
    buffer += decoder.decode();
    if (buffer.trim()) {
      for (const line of buffer.split("\n")) {
        handleSseLine(line, onDelta, onCitations, onToolResult);
      }
    }
  } finally {
    reader.releaseLock();
  }

  return { sessionId: returnedSessionId };
}
