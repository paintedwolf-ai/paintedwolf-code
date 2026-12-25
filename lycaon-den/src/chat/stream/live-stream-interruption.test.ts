// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { subscribeEvents } from "../../api/events.ts";
import { SSE_IDLE_TIMEOUT_MS } from "../../api/events-sse.ts";
import { createReconnectBackoff } from "../../api/reconnect-backoff.ts";
import type { Message, Session } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { bindPaintInterestLiveStreams } from "./paint-interest-live.ts";
import type { LiveStreamChunk } from "./session-live-stream.ts";

vi.mock("../../platform/connection/client-identity.ts", () => ({
  clientIdentity: () => "client-1",
  prepareClientIdentity: async () => "client-1",
}));

const SESSION = "session-1";
const MESSAGE = "message-1";
const FIRST_DELAY = createReconnectBackoff().fail();
const PAST_EVERY_DELAY = 120_000;

beforeEach(() => { vi.useFakeTimers(); });
afterEach(() => { vi.unstubAllGlobals(); vi.useRealTimers(); });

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

const count = (tokens: number): LiveStreamChunk => ({ composing_tokens: tokens, token: "", reset: true });
/** The host replays a finished message as its whole text, then the end. */
const FINISHED: LiveStreamChunk[] = [{ token: "one two three", reset: true }, { token: "", done: true }];

/** Each way a stream can stop without the host saying the message is done. */
const INTERRUPTIONS: Record<string, () => Promise<Response>> = {
  "request fails": () => Promise.reject(new TypeError("connection refused")),
  "host refuses": () => Promise.resolve(new Response("{}", { status: 503 })),
  "no body": () => Promise.resolve(new Response(null, { status: 204 })),
  "ends before any count": () => Promise.resolve(streamOf([], "close")),
  "ends after a count": () => Promise.resolve(streamOf([count(16)], "close")),
  "read fails after a count": () => Promise.resolve(streamOf([count(16)], "error")),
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
  it("goes on counting", async () => {
    const chat = openChat([interruption, () => Promise.resolve(streamOf([count(48), count(64)], "open"))]);
    await settle();
    await vi.advanceTimersByTimeAsync(FIRST_DELAY);
    await settle();
    expect(chat.message()).toMatchObject({ composing_tokens: 64, status: "streaming" });
    chat.dispose();
  });

  it("reads on to the end, with the text once", async () => {
    const chat = openChat([interruption, () => Promise.resolve(streamOf(FINISHED, "close"))]);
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

it("reads the answer again when both streams died without an end", async () => {
  let eventStreams = 0;
  vi.stubGlobal("fetch", vi.fn((_url: string, init: RequestInit) => {
    eventStreams += 1;
    return Promise.resolve(new Response(new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode(": connected\n\n"));
        init.signal?.addEventListener("abort", () => controller.error(init.signal?.reason), { once: true });
      },
    })));
  }));
  let sendLate!: (text: string) => void;
  const dead = new Response(new ReadableStream<Uint8Array>({
    start(controller) {
      sendLate = (text) => {
        try { controller.enqueue(new TextEncoder().encode(`data: ${text}\n\n`)); } catch { /* the read was given up */ }
      };
    },
  }));
  const chat = openChat([
    () => Promise.resolve(streamOf([], "open")),
    () => Promise.resolve(dead),
    () => Promise.resolve(streamOf([count(48)], "open")),
  ]);
  const events = subscribeEvents({ baseUrl: "http://127.0.0.1:8787", apiToken: "fixture" }, "project-1", {}, {
    appStore: chat.appStore, storeActions: chat.appStore.actions,
  });
  await settle();
  sendLate(JSON.stringify(count(16)));
  await settle();
  const readsBefore = chat.requests.length;
  expect(chat.message()).toMatchObject({ composing_tokens: 16, status: "streaming" });

  await vi.advanceTimersByTimeAsync(SSE_IDLE_TIMEOUT_MS + FIRST_DELAY);
  await settle();
  expect(eventStreams).toBe(2);
  expect(chat.requests).toHaveLength(readsBefore + 1);
  expect(chat.requests[readsBefore - 1]?.aborted).toBe(true);
  sendLate(JSON.stringify(count(32)));
  await settle();
  expect(chat.message()).toMatchObject({ composing_tokens: 48, status: "streaming" });

  chat.dispose();
  await events.close();
});

it.each([API_ERROR_CODE.MESSAGE_NOT_FOUND, API_ERROR_CODE.SESSION_NOT_FOUND])("stops when the host answers %s", async (code) => {
  const chat = openChat([() => Promise.resolve(new Response(JSON.stringify({ code, message: "gone" }), { status: 404 }))]);
  await vi.advanceTimersByTimeAsync(PAST_EVERY_DELAY);
  expect(chat.requests).toHaveLength(1);
  chat.dispose();
});

it("leaves a quiet read alone while the app stays connected", async () => {
  const chat = openChat([]);
  chat.appStore.actions.setSidecarStatus("connected");
  await settle();
  const reads = chat.requests.length;
  await vi.advanceTimersByTimeAsync(30 * 60_000);
  expect(chat.requests).toHaveLength(reads);
  expect(chat.requests.at(-1)?.aborted).toBe(false);
  chat.dispose();
});
