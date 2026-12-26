import type { LycaonClient } from "../../api/client.ts";
import { parseSSEBuffer } from "../../api/events-sse.ts";
import { LycaonApiError, requireSuccessfulResponse } from "../../api/http.ts";
import { createReconnectBackoff } from "../../api/reconnect-backoff.ts";
import type { Message, PromptStreamChunk } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { createLiveChunkBatch } from "./live-chunk-batch.ts";
import { isSessionNotFoundError } from "../session/session-not-found.ts";
import { API_ERROR_CODE, MESSAGE_LIVE_STATUS, MESSAGE_ROLE } from "../../api/vocab.generated.ts";

export type LiveStreamChunk = Partial<PromptStreamChunk>;

export type PaintedLiveTarget = {
  sessionId: string;
  messageId: string;
  kind: "parent" | "worker";
};

/** Trailing assistant row with status=streaming, if any. */
export function streamingMessageId(
  messages: readonly Message[] | undefined,
): string | undefined {
  if (!messages?.length) return undefined;
  for (let i = messages.length - 1; i >= 0; i--) {
    const row = messages[i]!;
    if (row.role !== MESSAGE_ROLE.ASSISTANT) continue;
    if (row.status === MESSAGE_LIVE_STATUS.STREAMING) return row.id?.trim() || undefined;
  }
  return undefined;
}

export function parseLiveStreamChunk(raw: string): LiveStreamChunk | null {
  try {
    const parsed = JSON.parse(raw) as LiveStreamChunk;
    if (typeof parsed !== "object" || parsed === null) return null;
    return parsed;
  } catch {
    return null;
  }
}

export function applyLiveStreamChunkToMessage(
  existing: Message,
  chunk: LiveStreamChunk,
): Message {
  const next: Message = {
    ...existing,
    status: chunk.done ? "complete" : "streaming",
  };
  if (chunk.token != null) {
    next.content = chunk.reset ? chunk.token : existing.content + chunk.token;
  }
  if (chunk.tool_calls !== undefined) next.tool_calls = chunk.tool_calls;
  if (chunk.done || chunk.reset || chunk.composing_tokens !== undefined) {
    next.composing_tokens = chunk.done ? undefined : chunk.composing_tokens;
  }
  if (chunk.done) next.generating_tokens = undefined;
  return next;
}

type LiveStreamFollow = {
  client: LycaonClient;
  appStore: AppStore;
  target: PaintedLiveTarget;
  signal: AbortSignal;
};

/** Whether the host no longer has the message, so that no later read can succeed. */
function isMissingStream(error: unknown): boolean {
  return isSessionNotFoundError(error) || (error instanceof LycaonApiError && error.code === API_ERROR_CODE.MESSAGE_NOT_FOUND);
}

/** Follow a message until the host says it is done, no longer has it, or the signal aborts. */
export async function followSessionLiveStream(opts: LiveStreamFollow): Promise<void> {
  const { signal, target } = opts;
  if (!target.sessionId.trim() || !target.messageId.trim()) return;
  const backoff = createReconnectBackoff();
  signal.addEventListener("abort", backoff.wake, { once: true });
  try {
    while (!signal.aborted) {
      // An error and an end without `done` both interrupt the stream. The next one opens with the present state.
      const done = await readSessionLiveStream(opts, backoff.reset).catch(isMissingStream);
      if (done || signal.aborted) return;
      await backoff.wait(backoff.fail());
    }
  } finally {
    signal.removeEventListener("abort", backoff.wake);
  }
}

/** Read one connection into the store and report whether it reached `done`. */
async function readSessionLiveStream(opts: LiveStreamFollow, delivered: () => void): Promise<boolean> {
  const { client, appStore, target, signal } = opts;
  const sessionId = target.sessionId.trim();
  const messageId = target.messageId.trim();
  let res: Response;
  try {
    res = await requireSuccessfulResponse(
      await client.streamSession(sessionId, { messageId, signal }),
    );
  } catch (error) {
    if (signal.aborted) return false;
    throw error;
  }
  if (!res.body) return false;
  if (signal.aborted) {
    try {
      await res.body.cancel();
    } catch {
      /* ignore */
    }
    return false;
  }

  const reader = res.body.getReader();
  const chunks = createLiveChunkBatch((chunk) => applyPaintedLiveChunk(appStore, target, chunk));
  const cancelReader = () => {
    chunks.cancel();
    void reader.cancel(signal.reason).catch(() => undefined);
  };
  signal.addEventListener("abort", cancelReader, { once: true });
  const decoder = new TextDecoder();
  let buffer = "";
  try {
    while (!signal.aborted) {
      const { done, value } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });
      const parsed = parseSSEBuffer(buffer);
      buffer = parsed.rest;
      for (const msg of parsed.messages) {
        if (!msg.data) continue;
        const chunk = parseLiveStreamChunk(msg.data);
        if (!chunk) continue;
        delivered();
        chunks.push(chunk);
        if (chunk.done) return true;
      }
    }
  } catch (error) {
    if (!signal.aborted) throw error;
  } finally {
    if (signal.aborted) chunks.cancel();
    else chunks.flush();
    signal.removeEventListener("abort", cancelReader);
    try {
      await reader.cancel(signal.reason);
    } catch {
      /* ignore */
    }
  }
  return false;
}

// Settled rows ignore trailing live chunks.
function isSettled(message: Pick<Message, "status">): boolean {
  return message.status === MESSAGE_LIVE_STATUS.COMPLETE;
}

export function applyPaintedLiveChunk(
  appStore: AppStore,
  target: PaintedLiveTarget,
  chunk: LiveStreamChunk,
): void {
  if (target.kind === "worker") {
    const rows = appStore.state.workerTranscripts[target.sessionId]?.rows ?? [];
    const idx = rows.findIndex((m) => m.id === target.messageId);
    if (idx < 0) return;
    const existing = rows[idx]!;
    if (isSettled(existing)) return;
    const next = applyLiveStreamChunkToMessage(existing, chunk);
    appStore.actions.applyWorkerTranscriptRows(target.sessionId, [next]);
    return;
  }
  if (appStore.state.transcriptSessionId !== target.sessionId) return;
  const existing = appStore.state.messages.find((m) => m.id === target.messageId);
  if (!existing) return;
  if (isSettled(existing)) return;
  appStore.actions.upsertMessage(applyLiveStreamChunkToMessage(existing, chunk));
}
