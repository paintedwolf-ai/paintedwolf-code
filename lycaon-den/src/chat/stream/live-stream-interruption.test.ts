// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createReconnectBackoff } from "../../api/reconnect-backoff.ts";
import type { Message, Session } from "../../api/types.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { bindPaintInterestLiveStreams } from "./paint-interest-live.ts";
import type { LiveStreamChunk } from "./session-live-stream.ts";

const SESSION = "session-1";
const MESSAGE = "message-1";
const FIRST_DELAY = createReconnectBackoff().fail();
const PAST_EVERY_DELAY = 120_000;

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => { vi.useRealTimers(); });

const row = (content: string, status: Message["status"]): Message => ({
  id: MESSAGE, role: "assistant", origin: "model", authority: "none", trust_tier: "trusted",
  content, status, created_at: "t", seq: 1,
});

function streamOf(chunks: LiveStreamChunk[], end: "close" | "error" | "open"): Response {
  const encoder = new TextEncoder();
  const pending = chunks.map((chunk) => encoder.encode(`data: ${JSON.stringify(chunk)}\n\n`));
  return new Response(new ReadableStream<Uint8Array>({
    pull(controller) {
      const next = pending.shift();
      if (next) controller.enqueue(next);
      else if (end === "close") controller.close();
      else if (end === "error") controller.error(new TypeError("connection lost"));
      else return new Promise(() => undefined);
    },
  }));
}

/** Each way a stream can stop without the host saying the message is done. */
const INTERRUPTIONS: Record<string, () => Promise<Response>> = {
  "request fails": () => Promise.reject(new TypeError("connection refused")),
  "host refuses": () => Promise.resolve(new Response("{}", { status: 503 })),
  "no body": () => Promise.resolve(new Response(null, { status: 204 })),
  "ends before any text": () => Promise.resolve(streamOf([], "close")),
  "ends after some text": () => Promise.resolve(streamOf([{ token: "one", reset: true }], "close")),
  "read fails after some text": () => Promise.resolve(streamOf([{ token: "one", reset: true }], "error")),
};

function openChat(answers: (() => Promise<Response>)[]) {
  const appStore = createAppStore();
  appStore.actions.setCurrentSession({ id: SESSION, status: "busy" } as Session);
  appStore.actions.installTranscriptBaseline(SESSION, [row("", "streaming")], 1);
  const requests: AbortSignal[] = [];
  const client = stubClient({
    streamSession: (_id: string, options?: { signal?: AbortSignal }) => {
      if (options?.signal) requests.push(options.signal);
      return (answers.shift() ?? (() => Promise.resolve(streamOf([], "open"))))();
    },
  });
  const [active, setActive] = createSignal(true);
  const dispose = createRoot((end) => {
    bindPaintInterestLiveStreams({ appStore, client: () => client, sessionId: () => SESSION, active });
    return end;
  });
  flush();
  return { appStore, requests, setActive, dispose, message: () => appStore.state.messages[0] };
}

const settle = () => vi.advanceTimersByTimeAsync(100);

describe.each(Object.entries(INTERRUPTIONS))("a visible answer whose stream stops: %s", (_name, interruption) => {
  it("reads on to the end, with the text once", async () => {
    const chat = openChat([
      interruption,
      () => Promise.resolve(streamOf([{ token: "one two", reset: true }, { token: "one two three", reset: true }, { done: true }], "close")),
    ]);
    await settle();
    expect(chat.requests).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(FIRST_DELAY);
    expect(chat.message()).toMatchObject({ content: "one two three", status: "complete" });
    await vi.advanceTimersByTimeAsync(PAST_EVERY_DELAY);
    expect(chat.requests).toHaveLength(2);
    chat.dispose();
  });

  it("does not read again when the message completes in between", async () => {
    const chat = openChat([interruption]);
    await settle();
    chat.appStore.actions.upsertMessage(row("one two three", "complete"));
    await vi.advanceTimersByTimeAsync(PAST_EVERY_DELAY);
    expect(chat.requests).toHaveLength(1);
    expect(chat.message()).toMatchObject({ content: "one two three", status: "complete" });
    chat.dispose();
  });

  it("stops when the chat is left and follows again when it returns", async () => {
    const chat = openChat([interruption]);
    await settle();
    chat.setActive(false);
    await vi.advanceTimersByTimeAsync(PAST_EVERY_DELAY);
    expect(chat.requests).toHaveLength(1);
    chat.setActive(true);
    await settle();
    expect(chat.requests).toHaveLength(2);
    chat.dispose();
  });

  it("does not wait on once the app's connection is back", async () => {
    const chat = openChat([interruption]);
    chat.appStore.actions.setSidecarStatus("reconnecting");
    await settle();
    chat.appStore.actions.setSidecarStatus("connected");
    await settle();
    expect(chat.requests).toHaveLength(2);
    chat.dispose();
  });
});
