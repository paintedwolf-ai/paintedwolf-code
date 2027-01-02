import * as entry from "../presentation/transcript-entry.ts";
// @vitest-environment jsdom
import { createRoot, flush } from "solid-js";
import { stubClient } from "../../../test/client-fixture.ts";
import { describe, expect, it, vi } from "vitest";
import {
  createTranscriptHistoryView,
  ensureTranscriptRevealAnchorLoaded,
  loadTranscriptPage,
  createTranscriptPaging,
} from "./transcript-load-more.ts";
import {
  clearTranscriptEntryMemory,
} from "../presentation/transcript-entry.ts";
import { createAppStore } from "../../../store/app-state.ts";
import { transcriptReaderReach } from "../history/transcript-reader-reach.ts";
import { bindOverlayScrollbarInput } from "../../../platform/scrolling/overlay-scrollbar-input.ts";
import {
  bindScrollportMotion,
  unbindScrollportMotion,
} from "../../../platform/scrolling/scrollport-motion.ts";
import type { Elements } from "overlayscrollbars";
import type { Message } from "../../../api/types.ts";

function older(i: number): Message {
  return {
    id: `old-${i}`,
    role: "user", origin: "user" as const, authority: "user" as const, trust_tier: "trusted" as const,
    content: `older ${i}`,
    created_at: "2026-01-01T00:00:00Z",
    ord: i + 1,
  };
}

/** Stream host with controlled scroll geometry. */
function mockStreamHost(opts: {
  scrollTop: number;
  scrollHeight: () => number;
  clientHeight?: number;
}) {
  const el = document.createElement("div");
  el.className = "den-chat-stream";
  Object.defineProperty(el, "clientHeight", {
    value: opts.clientHeight ?? 0,
    configurable: true,
  });
  let scrollTop = opts.scrollTop;
  const writes: number[] = [];
  Object.defineProperty(el, "scrollTop", {
    get: () => scrollTop,
    set: (next: number) => {
      writes.push(next);
      scrollTop = next;
    },
    configurable: true,
  });
  Object.defineProperty(el, "scrollHeight", {
    get: opts.scrollHeight,
    configurable: true,
  });
  document.body.appendChild(el);
  return { el, writes };
}

describe("createTranscriptPaging", () => {
  it("reads from the end of gapped history back to the live tail", async () => {
    const row = (ord: number): Message => ({ ...older(ord - 1), seq: ord });
    const rows = (from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => row(from + i));
    const page = (messages: Message[], before: boolean, after: boolean) => ({
      messages,
      ...(before ? { before_cursor: "older" } : {}),
      ...(after ? { after_cursor: "newer" } : {}),
      watermark: 800, turn_clocks: {}, turn_loads: {},
    });
    const ordOf = (id?: string) => (id ? Number(id.slice("old-".length)) + 1 : 0);
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-gap", rows(701, 800), 800, { hasMoreBefore: true, hasMoreAfter: false });
    for (let from = 601; from >= 1; from -= 100) {
      appStore.actions.loadTranscriptPage({ edge: "older", beforeMessageId: row(from + 100).id }, page(rows(from, from + 99), from > 1, true));
    }
    expect(appStore.state.transcript.hasTailGap).toBe(true);
    const listSessionMessages = vi.fn(async (_id: string, opts?: { afterMessageId?: string }) => {
      const after = ordOf(opts?.afterMessageId);
      const messages = rows(after + 1, Math.min(after + 100, 800));
      return page(messages, true, (messages.at(-1)?.ord ?? 800) < 800);
    });
    // The reader sits at the bottom of presented history, far from its top.
    const { el } = mockStreamHost({ scrollTop: 5_000, scrollHeight: () => 5_500, clientHeight: 500 });
    const stop = createTranscriptPaging(el, {
      client: () => stubClient({ listSessionMessages }),
      appStore,
      sessionId: () => "s-gap",
    });
    try {
      await vi.waitFor(() => expect(appStore.state.transcript.hasTailGap).toBe(false));
      expect(listSessionMessages.mock.calls.map(([, opts]) => ordOf(opts?.afterMessageId))).toEqual([500, 600, 700]);
      const ords = appStore.state.messages.map((message) => message.ord ?? 0);
      for (let i = 1; i < ords.length; i++) expect(ords[i]).toBe((ords[i - 1] ?? 0) + 1);
      expect(ords.at(-1)).toBe(800);
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("leaves scroll anchoring across a prepend to the virtualizer", async () => {
    // The virtualizer controls prepend anchoring.
    const appStore = createAppStore();
    // Prepended rows grow the virtual scroll height.
    const { el, writes } = mockStreamHost({
      scrollTop: 0,
      scrollHeight: () => appStore.state.messages.length * 72,
    });
    appStore.actions.installTranscriptBaseline("s1", [older(50)], 51, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: Array.from({ length: 20 }, (_, i) => older(i)),
      turn_clocks: {},
      turn_loads: {},
    });
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s1",
    });
    try {
      el.dispatchEvent(new Event("scroll"));
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(1);
      });
      await Promise.resolve();
      await Promise.resolve();
      expect(appStore.state.messages.length).toBeGreaterThan(1);
      expect(writes).toEqual([]);
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("prefetches older history within two viewports of the loaded top", async () => {
    const appStore = createAppStore();
    const { el } = mockStreamHost({
      scrollTop: 780,
      clientHeight: 400,
      scrollHeight: () => 20_000,
    });
    appStore.actions.installTranscriptBaseline("s-prefetch", [older(50)], 51, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: [older(40)],
      turn_clocks: {},
      turn_loads: {},
    });
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-prefetch",
    });
    try {
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(1);
      });
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("leaves older history for later beyond two viewports of the loaded top", async () => {
    const appStore = createAppStore();
    const { el } = mockStreamHost({
      scrollTop: 820,
      clientHeight: 400,
      scrollHeight: () => 20_000,
    });
    appStore.actions.installTranscriptBaseline("s-far", [older(50)], 51, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    const listSessionMessages = vi.fn();
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-far",
    });
    try {
      el.dispatchEvent(new Event("scroll"));
      await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
      expect(listSessionMessages).not.toHaveBeenCalled();
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("loads on bind until an underfilled transcript exhausts older history", async () => {
    const appStore = createAppStore();
    const { el } = mockStreamHost({
      scrollTop: 0,
      scrollHeight: () => appStore.state.messages.length * 72,
    });
    appStore.actions.installTranscriptBaseline("s-fill", [older(50)], 51, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    const listSessionMessages = vi
      .fn()
      .mockResolvedValueOnce({
        messages: [older(40)],
        turn_clocks: {},
        turn_loads: {},
        before_cursor: "older",
      })
      .mockResolvedValueOnce({
        messages: [older(30)],
        turn_clocks: {},
        turn_loads: {},
      });
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-fill",
    });
    try {
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(2);
      });
      expect(appStore.state.transcript.hasMoreBefore).toBe(false);
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("does not spin when automatic backfill receives a stalled cursor", async () => {
    const appStore = createAppStore();
    const { el } = mockStreamHost({
      scrollTop: 0,
      scrollHeight: () => appStore.state.messages.length * 72,
    });
    appStore.actions.installTranscriptBaseline(
      "s-stalled-fill",
      [older(50)],
      51,
      {
        hasMoreBefore: true,
        hasMoreAfter: false,
      },
    );
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: [older(50)],
      turn_clocks: {},
      turn_loads: {},
      before_cursor: "older",
    });
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-stalled-fill",
    });
    try {
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(1);
      });
      await new Promise<void>((resolve) =>
        requestAnimationFrame(() => resolve()),
      );
      expect(listSessionMessages).toHaveBeenCalledTimes(1);
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("does not alternate page edges when compact history has both edges in reach", async () => {
    const rows = (from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => older(from + i - 1));
    const page = (from: number, to: number) => ({
      messages: rows(from, to), watermark: 1_000, before_cursor: from > 1 ? "older" : undefined,
      after_cursor: to < 1_000 ? "newer" : undefined, turn_clocks: {}, turn_loads: {},
    });
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("compact", rows(901, 1_000), 1_000, { hasMoreBefore: true });
    for (let from = 801; from >= 301; from -= 100) {
      appStore.actions.loadTranscriptPage({ edge: "older", beforeMessageId: older(from + 99).id }, page(from, from + 99));
    }
    expect(appStore.state.transcript.hasTailGap).toBe(true);
    const directions: string[] = [];
    const listSessionMessages = vi.fn(async (_id: string, options?: { beforeMessageId?: string; afterMessageId?: string }) => {
      const before = options?.beforeMessageId;
      const after = options?.afterMessageId;
      const boundary = Number((before ?? after ?? "").slice(4)) + 1;
      directions.push(before ? "older" : "newer");
      return before ? page(Math.max(1, boundary - 100), boundary - 1) : page(boundary + 1, Math.min(1_000, boundary + 100));
    });
    const { el } = mockStreamHost({ scrollTop: 500, scrollHeight: () => 2_000, clientHeight: 500 });
    const paging = createTranscriptPaging(el, { client: () => stubClient({ listSessionMessages }), appStore, sessionId: () => "compact" });
    try {
      await new Promise<void>(resolve => requestAnimationFrame(() => resolve()));
      expect(directions).toEqual([]);
      paging.readerInput("up");
      await vi.waitFor(() => expect(appStore.state.transcript.hasMoreBefore).toBe(false));
      expect(directions).toEqual(["older", "older", "older"]);
      paging.readerInput("down");
      await vi.waitFor(() => expect(appStore.state.transcript.hasTailGap).toBe(false));
      expect(directions.slice(3).every(edge => edge === "newer")).toBe(true);
      expect(Object.keys(appStore.state.transcript.pages).length).toBeLessThanOrEqual(5);
      expect(appStore.state.transcript.tail.at(-1)?.ord).toBe(1_000);
    } finally { paging.dispose(); el.remove(); }
  });

  it("rejects a page after the session view generation changes", async () => {
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-generation", [older(50)], 51, { hasMoreBefore: true });
    let resolve!: (value: { messages: Message[]; turn_clocks: Record<string, never>; turn_loads: Record<string, never> }) => void;
    const response = new Promise<{ messages: Message[]; turn_clocks: Record<string, never>; turn_loads: Record<string, never> }>(done => { resolve = done; });
    const pending = loadTranscriptPage(stubClient({ listSessionMessages: () => response }), appStore, "s-generation", "older");
    appStore.actions.invalidateSessionViewRequests();
    resolve({ messages: [older(40)], turn_clocks: {}, turn_loads: {} });
    expect(await pending).toBe(false);
    expect(appStore.state.messages.map(row => row.id)).toEqual(["old-50"]);
  });

  it("retries a transient failure after renewed reader input", async () => {
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-retry", [older(50)], 51, { hasMoreBefore: true });
    const { el } = mockStreamHost({ scrollTop: 0, scrollHeight: () => 10_000, clientHeight: 500 });
    const listSessionMessages = vi.fn().mockRejectedValueOnce(new Error("offline")).mockResolvedValue({
      messages: [older(40)], turn_clocks: {}, turn_loads: {},
    });
    const stop = createTranscriptPaging(el, {
      client: () => stubClient({ listSessionMessages }), appStore, sessionId: () => "s-retry",
    });
    try {
      await vi.waitFor(() => expect(listSessionMessages).toHaveBeenCalledTimes(1));
      stop.readerInput("up");
      await vi.waitFor(() => expect(listSessionMessages).toHaveBeenCalledTimes(2));
      expect(appStore.state.messages.map(row => row.id)).toEqual(["old-40", "old-50"]);
    } finally { stop.dispose(); el.remove(); }
  });

  it("retries after input received before an in-flight request fails", async () => {
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-flight", [older(50)], 51, { hasMoreBefore: true });
    const { el } = mockStreamHost({ scrollTop: 0, scrollHeight: () => 10_000, clientHeight: 500 });
    let reject!: (reason: Error) => void;
    const first = new Promise<never>((_resolve, fail) => { reject = fail; });
    const listSessionMessages = vi.fn().mockReturnValueOnce(first).mockResolvedValue({
      messages: [older(40)], turn_clocks: {}, turn_loads: {},
    });
    const paging = createTranscriptPaging(el, { client: () => stubClient({ listSessionMessages }), appStore, sessionId: () => "s-flight" });
    try {
      await vi.waitFor(() => expect(listSessionMessages).toHaveBeenCalledTimes(1));
      paging.readerInput("up");
      reject(new Error("offline"));
      await vi.waitFor(() => expect(listSessionMessages).toHaveBeenCalledTimes(2));
      expect(appStore.state.messages.map(row => row.id)).toEqual(["old-40", "old-50"]);
    } finally { paging.dispose(); el.remove(); }
  });

  it("walks through deep history until the anchor is resident", async () => {
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-deep", [older(100)], 101, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    let nextOrd = 99;
    const listSessionMessages = vi.fn().mockImplementation(async () => {
      const message = older(nextOrd);
      nextOrd -= 1;
      return {
        messages: [message],
        turn_clocks: {},
        turn_loads: {},
        before_cursor: nextOrd >= 60 ? "older" : undefined,
      };
    });
    const client = stubClient({ listSessionMessages });

    await expect(
      ensureTranscriptRevealAnchorLoaded(client, appStore, "s-deep", {
        chicklet: "message",
        anchorId: "old-65",
      }),
    ).resolves.toBe(true);
    expect(listSessionMessages.mock.calls.length).toBeGreaterThan(32);
  });

  it("continues loading from the advanced cursor when a concurrent jump already applied the same older page", async () => {
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-race", [older(30)], 31, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    let resolveA!: (page: { messages: ReturnType<typeof older>[]; turn_clocks: Record<string, never>; turn_loads: Record<string, never>; before_cursor?: string }) => void;
    let resolveB!: typeof resolveA;
    let callCount = 0;
    const listSessionMessages = vi.fn().mockImplementation(async (_sid: string, opts?: { beforeMessageId?: string }) => {
      callCount += 1;
      if (callCount === 1) return new Promise((resolve) => { resolveA = resolve; });
      if (callCount === 2) return new Promise((resolve) => { resolveB = resolve; });
      if (opts?.beforeMessageId === "old-20") {
        return {
          messages: [older(10)],
          turn_clocks: {},
          turn_loads: {},
        };
      }
      return { messages: [], turn_clocks: {}, turn_loads: {} };
    });
    const client = stubClient({ listSessionMessages });

    // Jump A wants old-20 on page 1; jump B wants old-10 on page 2. Both request before old-30.
    const jumpA = ensureTranscriptRevealAnchorLoaded(client, appStore, "s-race", {
      chicklet: "message",
      anchorId: "old-20",
    });
    const jumpB = ensureTranscriptRevealAnchorLoaded(client, appStore, "s-race", {
      chicklet: "message",
      anchorId: "old-10",
    });
    await vi.waitFor(() => expect(listSessionMessages).toHaveBeenCalledTimes(2));

    // A resolves first and advances the cursor from old-30 to old-20.
    const page1 = { messages: [older(20)], turn_clocks: {}, turn_loads: {}, before_cursor: "older" };
    resolveA(page1);
    await expect(jumpA).resolves.toBe(true);

    // B's duplicate page-1 response is rejected as already applied, so B must continue to old-20 -> old-10.
    resolveB(page1);
    await expect(jumpB).resolves.toBe(true);
    expect(appStore.state.messages.some((m) => m.id === "old-10")).toBe(true);
  });

  it("stops a reveal walk when the server does not advance the before cursor", async () => {
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-stalled", [older(50)], 51, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: [older(50)],
      turn_clocks: {},
      turn_loads: {},
      before_cursor: "older",
    });
    const client = stubClient({ listSessionMessages });

    await expect(
      ensureTranscriptRevealAnchorLoaded(client, appStore, "s-stalled", {
        chicklet: "message",
        anchorId: "missing",
      }),
    ).resolves.toBe(false);
    expect(listSessionMessages).toHaveBeenCalledTimes(1);
  });

  it("pages older history for a tool anchor until its assistant parent or tool call is resident", async () => {
    const appStore = createAppStore();
    const orphanResult: Message = {
      id: "res-1",
      role: "tool",
      origin: "tool",
      authority: "none",
      trust_tier: "untrusted",
      content: "patched",
      created_at: "2026-01-01T00:00:02Z",
      ord: 50,
      tool_result: {
        tool_call_id: "call_1",
        content: "patched",
        assistant_message_id: "asst-1",
      },
    };
    const unparentedResult: Message = {
      ...orphanResult,
      id: "res-2",
      ord: 51,
      tool_result: {
        tool_call_id: "call_unparented",
        content: "patched",
      },
    };
    appStore.actions.installTranscriptBaseline("s-tool-anchor", [orphanResult, unparentedResult], 52, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    const parentAssistant: Message = {
      id: "asst-1",
      role: "assistant",
      origin: "model",
      authority: "none",
      trust_tier: "trusted",
      content: "",
      created_at: "2026-01-01T00:00:01Z",
      ord: 49,
      tool_calls: [{ id: "call_1", name: "edit_file", args: { path: "a.ts" } }],
    };
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: [parentAssistant],
      turn_clocks: {},
      turn_loads: {},
    });
    const client = stubClient({ listSessionMessages });

    await expect(
      ensureTranscriptRevealAnchorLoaded(client, appStore, "s-tool-anchor", {
        chicklet: "tool",
        anchorId: "call_unparented",
      }),
    ).resolves.toBe(true);
    expect(listSessionMessages).not.toHaveBeenCalled();

    await expect(
      ensureTranscriptRevealAnchorLoaded(client, appStore, "s-tool-anchor", {
        chicklet: "tool",
        anchorId: "call_1",
      }),
    ).resolves.toBe(true);
    expect(listSessionMessages).toHaveBeenCalledTimes(1);

    await expect(
      ensureTranscriptRevealAnchorLoaded(client, appStore, "s-tool-anchor", {
        chicklet: "tool",
        anchorId: "call_1",
      }),
    ).resolves.toBe(true);
    expect(listSessionMessages).toHaveBeenCalledTimes(1);
  });

  it("loads older pages without retaining per-row entry fade keys", () => {
    clearTranscriptEntryMemory("s-older");
    const projectKeys = vi.spyOn(entry, "transcriptEntryKeysFromMessages");
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline("s-older", [older(50)], 51, {
      hasMoreBefore: true,
      hasMoreAfter: false,
    });
    expect(projectKeys).not.toHaveBeenCalled();

    appStore.actions.loadTranscriptPage({ edge: "older", beforeMessageId: "old-50" }, {
      messages: Array.from({ length: 5 }, (_, i) => older(i)),
      watermark: 51,
      turn_clocks: {},
      turn_loads: {},
    });

    expect(projectKeys).not.toHaveBeenCalled();
    projectKeys.mockRestore();
    clearTranscriptEntryMemory("s-older");
  });

  it("seeks by ordinal when the scrollport lands inside an unloaded runway", async () => {
    const appStore = createAppStore();
    const prepareLanding = vi.fn();
    const { el } = mockStreamHost({
      scrollTop: 5_000,
      clientHeight: 500,
      scrollHeight: () => 50_000,
    });
    appStore.actions.installTranscriptBaseline(
      "s-seek",
      Array.from({ length: 100 }, (_, i) => older(400 + i)),
      500,
      {
        hasMoreBefore: true,
        hasMoreAfter: false,
        bounds: { firstOrd: 1, lastOrd: 500 },
      },
    );
    expect(appStore.state.transcript.bounds).toEqual({ firstOrd: 1, lastOrd: 500 });
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: Array.from({ length: 100 }, (_, i) => older(i)),
      turn_clocks: {},
      turn_loads: {},
      before_cursor: undefined,
      after_cursor: "newer",
      ord_bounds: { first_ord: 1, last_ord: 500 },
    });
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-seek",
      geometry: () => ({
        residentStartPx: 40_000,
        residentEndPx: 50_000,
        residentSpan: { firstOrd: 401, lastOrd: 500 },
        unloaded: { before: 400, after: 0 },
        prepareLanding,
      }),
    });
    try {
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(1);
      });
      expect(prepareLanding).toHaveBeenCalledWith(5_000);
      expect(listSessionMessages).toHaveBeenCalledWith(
        "s-seek",
        expect.objectContaining({ afterOrd: 0 }),
      );
      expect(appStore.state.transcript.hasTailGap).toBe(true);
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("seeks by ordinal when the scrollport lands inside an unloaded after-runway", async () => {
    const appStore = createAppStore();
    const prepareLanding = vi.fn();
    const { el } = mockStreamHost({
      scrollTop: 45_000,
      clientHeight: 500,
      scrollHeight: () => 50_000,
    });
    appStore.actions.installTranscriptBaseline(
      "s-seek-after",
      Array.from({ length: 100 }, (_, i) => older(400 + i)),
      500,
      {
        hasMoreBefore: true,
        hasMoreAfter: false,
        bounds: { firstOrd: 1, lastOrd: 500 },
      },
    );
    appStore.actions.loadTranscriptPage(
      { edge: "seek", afterOrd: 0 },
      {
        messages: Array.from({ length: 100 }, (_, i) => older(i)),
        watermark: 500,
        turn_clocks: {},
        turn_loads: {},
        before_cursor: undefined,
        after_cursor: "newer",
        ord_bounds: { first_ord: 1, last_ord: 500 },
      },
    );
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: Array.from({ length: 100 }, (_, i) => older(350 + i)),
      turn_clocks: {},
      turn_loads: {},
      before_cursor: "older",
      after_cursor: "newer",
      ord_bounds: { first_ord: 1, last_ord: 500 },
    });
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-seek-after",
      geometry: () => ({
        residentStartPx: 0,
        residentEndPx: 10_000,
        afterPx: 40_000,
        residentSpan: { firstOrd: 1, lastOrd: 100 },
        unloaded: { before: 0, after: 400 },
        prepareLanding,
      }),
    });
    try {
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(1);
      });
      expect(prepareLanding).toHaveBeenCalledWith(45_000);
      expect(listSessionMessages).toHaveBeenCalledWith(
        "s-seek-after",
        expect.objectContaining({ afterOrd: 399 }),
      );
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("maps after-runway seeks through the geometry's measured densityPxPerOrd", async () => {
    const appStore = createAppStore();
    const prepareLanding = vi.fn();
    // Resident window ends at 2_000px; 400 unloaded after at 25px/ord = 10_000px after-runway (2_000..12_000).
    // Scroll offset 7_000px is halfway (50%) into the 10_000px after-runway -> ord ~300 -> afterOrd = 250.
    const { el } = mockStreamHost({
      scrollTop: 7_000,
      clientHeight: 500,
      scrollHeight: () => 5_000,
    });
    appStore.actions.installTranscriptBaseline(
      "s-seek-density",
      Array.from({ length: 100 }, (_, i) => older(i)),
      500,
      {
        hasMoreBefore: false,
        hasMoreAfter: true,
        bounds: { firstOrd: 1, lastOrd: 500 },
      },
    );
    appStore.actions.loadTranscriptPage(
      { edge: "seek", afterOrd: 0 },
      {
        messages: Array.from({ length: 100 }, (_, i) => older(i)),
        watermark: 500,
        turn_clocks: {},
        turn_loads: {},
        before_cursor: undefined,
        after_cursor: "newer",
        ord_bounds: { first_ord: 1, last_ord: 500 },
      },
    );
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: Array.from({ length: 100 }, (_, i) => older(250 + i)),
      turn_clocks: {},
      turn_loads: {},
      before_cursor: "older",
      after_cursor: "newer",
      ord_bounds: { first_ord: 1, last_ord: 500 },
    });
    const stop = createTranscriptPaging(el, {
      client: () => stubClient({ listSessionMessages }),
      appStore,
      sessionId: () => "s-seek-density",
      geometry: () => ({
        residentStartPx: 0,
        residentEndPx: 2_000,
        densityPxPerOrd: 25,
        residentSpan: { firstOrd: 1, lastOrd: 100 },
        unloaded: { before: 0, after: 400 },
        prepareLanding,
      }),
    });
    try {
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(1);
      });
      expect(prepareLanding).toHaveBeenCalledWith(7_000);
      expect(listSessionMessages).toHaveBeenCalledWith(
        "s-seek-density",
        expect.objectContaining({ afterOrd: 250 }),
      );
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("does not flip to a newer sweep after a before-runway seek lands at the top of history", async () => {
    const appStore = createAppStore();
    const prepareLanding = vi.fn();
    let scrollTop = 500;
    const { el } = mockStreamHost({
      scrollTop: 500,
      clientHeight: 500,
      scrollHeight: () => 50_000,
    });
    Object.defineProperty(el, "scrollTop", {
      get: () => scrollTop,
      set: (v: number) => {
        scrollTop = v;
      },
      configurable: true,
    });
    appStore.actions.installTranscriptBaseline(
      "s-seek-top",
      Array.from({ length: 100 }, (_, i) => older(400 + i)),
      500,
      {
        hasMoreBefore: true,
        hasMoreAfter: false,
        bounds: { firstOrd: 1, lastOrd: 500 },
      },
    );
    const listSessionMessages = vi.fn().mockImplementation(async () => {
      scrollTop = 0;
      return {
        messages: Array.from({ length: 100 }, (_, i) => older(i)),
        turn_clocks: {},
        turn_loads: {},
        before_cursor: undefined,
        after_cursor: "newer",
        ord_bounds: { first_ord: 1, last_ord: 500 },
      };
    });
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-seek-top",
      geometry: () => {
        const span =
          appStore.state.messages[0]?.ord === 1
            ? { firstOrd: 1, lastOrd: 100 }
            : { firstOrd: 401, lastOrd: 500 };
        return span.firstOrd === 1
          ? {
              residentStartPx: 0,
              residentEndPx: 800,
              afterPx: 40_000,
              residentSpan: span,
              unloaded: { before: 0, after: 400 },
              prepareLanding,
            }
          : {
              residentStartPx: 40_000,
              residentEndPx: 50_000,
              afterPx: 0,
              residentSpan: span,
              unloaded: { before: 400, after: 0 },
              prepareLanding,
            };
      },
    });
    try {
      await vi.waitFor(() => {
        expect(listSessionMessages).toHaveBeenCalledTimes(1);
      });
      await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
      await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
      expect(listSessionMessages).toHaveBeenCalledTimes(1);
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("protects older pages in the reader's reach during live appends and reclaims them after scrolling away", async () => {
    const appStore = createAppStore();
    const rows = (from: number, to: number) =>
      Array.from({ length: to - from + 1 }, (_, i) => older(from + i - 1));
    appStore.actions.installTranscriptBaseline("s-reach", rows(501, 700), 700, {
      hasMoreBefore: true,
      bounds: { firstOrd: 1, lastOrd: 700 },
    });
    for (let from = 401; from >= 1; from -= 100) {
      appStore.actions.loadTranscriptPage(
        { edge: "older", beforeMessageId: older(from + 99).id },
        {
          messages: rows(from, from + 99),
          ...(from > 1 ? { before_cursor: "older" } : {}),
          watermark: 700,
          turn_clocks: {},
          turn_loads: {},
        },
      );
    }
    let scrollTop = 0;
    const { el } = mockStreamHost({
      scrollTop: 0,
      clientHeight: 500,
      scrollHeight: () => 50_000,
    });
    Object.defineProperty(el, "scrollTop", {
      get: () => scrollTop,
      set: (v: number) => { scrollTop = v; },
      configurable: true,
    });
    const stop = createTranscriptPaging(el, {
      client: () => stubClient({ listSessionMessages: vi.fn() }),
      appStore,
      sessionId: () => "s-reach",
      geometry: () => ({
        residentStartPx: 0,
        residentEndPx: 50_000,
        residentSpan: { firstOrd: 1, lastOrd: 700 },
        unloaded: { before: 0, after: 0 },
        prepareLanding: () => {},
      }),
    });
    try {
      el.dispatchEvent(new Event("scroll"));
      await new Promise<void>((resolve) => queueMicrotask(resolve));
      appStore.actions.upsertMessage({
        ...older(700),
        id: "live-701",
        ord: 701,
        seq: 701,
      });
      expect(appStore.state.transcript.pages["1:100"]).toBeDefined();
      expect(Object.keys(appStore.state.transcript.pages).length).toBe(6);

      scrollTop = 45_000;
      el.dispatchEvent(new Event("scroll"));
      await vi.waitFor(() => {
        expect(appStore.state.transcript.pages["1:100"]).toBeUndefined();
      });
      expect(Object.keys(appStore.state.transcript.pages).length).toBe(4);
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("does not trigger an opposite-edge fetch when extent changes under a held thumb", async () => {
    vi.stubGlobal("requestAnimationFrame", undefined);
    const appStore = createAppStore();
    appStore.actions.installTranscriptBaseline(
      "s-thumb",
      Array.from({ length: 10 }, (_, i) => older(100 + i)),
      200,
      { hasMoreBefore: true, bounds: { firstOrd: 1, lastOrd: 200 } },
    );
    appStore.actions.loadTranscriptPage(
      { edge: "older", beforeMessageId: older(100).id },
      {
        messages: Array.from({ length: 10 }, (_, i) => older(90 + i)),
        before_cursor: "older",
        after_cursor: "newer",
        watermark: 200,
        turn_clocks: {},
        turn_loads: {},
      },
    );
    const listSessionMessages = vi.fn().mockResolvedValue({
      messages: [],
      watermark: 200,
      turn_clocks: {},
      turn_loads: {},
    });

    let scrollTop = 2_000;
    let extent = 10_000;
    const { el } = mockStreamHost({
      scrollTop,
      scrollHeight: () => extent,
      clientHeight: 500,
    });
    const track = document.createElement("div");
    const handle = document.createElement("div");
    track.appendChild(handle);
    Object.defineProperty(track, "clientHeight", { value: 500, configurable: true });
    Object.defineProperty(handle, "clientHeight", { value: 50, configurable: true });
    const elements = {
      host: el,
      scrollOffsetElement: el,
      scrollbarVertical: { scrollbar: document.createElement("div"), track, handle },
      scrollbarHorizontal: {
        scrollbar: document.createElement("div"),
        track: document.createElement("div"),
        handle: document.createElement("div"),
      },
    } as unknown as Elements;
    const motion = bindScrollportMotion(el, el, el);
    const input = bindOverlayScrollbarInput(elements, motion, {
      read: () => ({ offset: scrollTop, viewport: 500, extent }),
      scrollTo: (next, source) => {
        scrollTop = next;
        motion.commit(next, source, { axis: "y", measuredMaxOffset: extent - 500 });
      },
    });
    const paging = createTranscriptPaging(el, {
      client: () => stubClient({ listSessionMessages }),
      appStore,
      sessionId: () => "s-thumb",
      geometry: () => ({
        residentStartPx: 1_800,
        residentEndPx: 2_600,
        residentSpan: { firstOrd: 91, lastOrd: 110 },
        unloaded: { before: 90, after: 90 },
        prepareLanding: () => {},
      }),
    });
    try {
      const pointer = (type: string, clientY: number) =>
        Object.assign(new Event(type, { bubbles: true, cancelable: true }), {
          isPrimary: true,
          button: 0,
          pointerId: 1,
          clientY,
        });
      handle.dispatchEvent(pointer("pointerdown", 200));
      handle.dispatchEvent(pointer("pointermove", 190));
      await new Promise<void>((resolve) => queueMicrotask(resolve));
      const olderCalls = listSessionMessages.mock.calls.filter(
        (call) => call[1]?.beforeMessageId !== undefined,
      );
      expect(olderCalls.length).toBe(1);
      listSessionMessages.mockClear();

      // Prepending a page shrinks runway and changes extent while the thumb stays held.
      extent = 8_000;
      expect(input.refreshGeometry()).toBe(true);
      await new Promise<void>((resolve) => queueMicrotask(resolve));
      expect(listSessionMessages).not.toHaveBeenCalled();
      expect(motion.input.isThumbGestureActive()).toBe(true);

      handle.dispatchEvent(pointer("pointerup", 190));
    } finally {
      paging.dispose();
      input.dispose();
      unbindScrollportMotion(el);
      el.remove();
      vi.unstubAllGlobals();
    }
  });

  it("derives history view geometry from either an app store or resident message items", () => {
    const appStore = createAppStore();
    const msgs = [older(10), older(19)];
    appStore.actions.installTranscriptBaseline("s-view", msgs, 20, {
      hasMoreBefore: true,
      bounds: { firstOrd: 1, lastOrd: 20 },
    });
    flush();
    const items = msgs.map((m) => ({ kind: "user" as const, key: m.id, text: m.content }));
    const fallbackMessages = vi.fn(() => msgs);
    const prepareLanding = vi.fn();
    const fakeVirtualizer = {
      residentExtent: () => ({ startPx: 1_000, endPx: 2_000 }),
      prepareLanding,
    } as unknown as Parameters<ReturnType<typeof createTranscriptHistoryView>["geometry"]>[0];

    createRoot((dispose) => {
      const withStore = createTranscriptHistoryView({
        enabled: () => true,
        messages: fallbackMessages,
        items: () => items,
        appStore: () => appStore,
      });
      expect(withStore.unloadedOrds()).toEqual({ before: 10, after: 0 });
      const geo = withStore.geometry(fakeVirtualizer);
      expect(geo).toMatchObject({
        residentStartPx: 1_000,
        residentEndPx: 2_000,
        residentSpan: { firstOrd: 11, lastOrd: 20 },
        unloaded: { before: 10, after: 0 },
      });
      geo?.prepareLanding(300);
      expect(prepareLanding).toHaveBeenCalledWith(300);
      expect(fallbackMessages).not.toHaveBeenCalled();

      const fallback = createTranscriptHistoryView({
        enabled: () => true,
        messages: fallbackMessages,
        items: () => items,
        appStore: () => undefined,
      });
      expect(fallback.geometry(fakeVirtualizer)?.residentSpan).toEqual({ firstOrd: 11, lastOrd: 20 });
      expect(fallback.unloadedOrds()).toEqual({ before: 0, after: 0 });

      const withoutStore = createTranscriptHistoryView({
        enabled: () => false,
        messages: () => msgs,
        items: () => items,
        appStore: () => undefined,
      });
      expect(withoutStore.unloadedOrds()).toEqual({ before: 0, after: 0 });
      expect(withoutStore.geometry(fakeVirtualizer)).toBeNull();
      dispose();
    });
  });

  it("protects a newly admitted older page through settlement without duplicate cursor-324 fetches", async () => {
    const store = createAppStore();
    const sid = "lc03-cursor-324";
    const row = (ord: number): Message => ({
      id: `m-${ord}`,
      ord,
      seq: ord,
      role: "user",
      origin: "user",
      authority: "user",
      trust_tier: "trusted",
      content: `msg ${ord}`,
      created_at: "2026-01-01T00:00:00Z",
    });
    const page = (from: number, to: number) => ({
      messages: Array.from({ length: to - from + 1 }, (_, i) => row(from + i)),
      before_cursor: "older",
      after_cursor: "newer",
      turn_clocks: {},
      turn_loads: {},
      watermark: 866,
    });
    store.actions.installTranscriptBaseline(
      sid,
      Array.from({ length: 43 }, (_, i) => row(824 + i)),
      866,
      { hasMoreBefore: true, hasMoreAfter: false, bounds: { firstOrd: 1, lastOrd: 866 } },
    );
    for (let end = 823; end >= 373; end -= 50) {
      store.actions.loadTranscriptPage(
        { edge: "older", beforeMessageId: row(end + 1).id },
        page(end - 49, end),
      );
    }

    let top = 6395;
    const calls: string[] = [];
    let frame: FrameRequestCallback | undefined;
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
      frame = cb;
      return 1;
    });
    const host = document.createElement("div");
    Object.defineProperties(host, {
      clientHeight: { value: 824 },
      scrollHeight: { value: 8550 },
      scrollTop: { get: () => top },
    });
    const client = stubClient({
      listSessionMessages: vi.fn(async (_sid, q) => {
        calls.push(q!.beforeMessageId!);
        if (calls.length === 1) return page(293, 323);
        return new Promise(() => {});
      }),
    });

    const controller = createTranscriptPaging(host, {
      client: () => client,
      appStore: store,
      sessionId: () => sid,
      geometry: () => {
        const first = store.state.messages[0]?.ord ?? 324;
        return {
          residentStartPx: first === 293 ? 4696 : 5192,
          residentEndPx: first === 293 ? 8553 : 8550,
          residentSpan: { firstOrd: first, lastOrd: 866 },
          unloaded: { before: first - 1, after: 0 },
          prepareLanding: () => {},
        };
      },
    });

    try {
      controller.readerInput("up");
      for (let n = 0; n < 20; n++) await Promise.resolve();
      expect(store.state.messages[0]?.ord).toBe(293);
      // Admitted older page is protected in reader reach before settlement, even if direction reverses early.
      expect(transcriptReaderReach(sid)?.firstOrd).toBe(293);
      controller.readerInput("down");
      expect(transcriptReaderReach(sid)?.firstOrd).toBe(293);

      top = 6635;
      expect(frame).toBeTypeOf("function");
      frame!(0);
      expect(store.state.messages[0]?.ord).toBe(293);

      controller.readerInput("up");
      for (let n = 0; n < 10; n++) await Promise.resolve();
      expect(calls).toEqual(["m-324"]);

      // After settlement, reversing direction releases the admitted reach protection.
      controller.readerInput("down");
      expect(transcriptReaderReach(sid)?.firstOrd).toBeGreaterThan(293);
    } finally {
      controller.dispose();
      vi.unstubAllGlobals();
    }
  });

  it("clears prepared landing when a seek load fails or is disposed before landing", async () => {
    const appStore = createAppStore();
    const prepareLanding = vi.fn();
    const clearLanding = vi.fn();
    const { el } = mockStreamHost({
      scrollTop: 5_000,
      clientHeight: 500,
      scrollHeight: () => 50_000,
    });
    appStore.actions.installTranscriptBaseline(
      "s-seek-fail",
      Array.from({ length: 100 }, (_, i) => older(400 + i)),
      500,
      {
        hasMoreBefore: true,
        hasMoreAfter: false,
        bounds: { firstOrd: 1, lastOrd: 500 },
      },
    );
    const listSessionMessages = vi.fn().mockRejectedValueOnce(new Error("network down"));
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-seek-fail",
      geometry: () => ({
        residentStartPx: 40_000,
        residentEndPx: 50_000,
        residentSpan: { firstOrd: 401, lastOrd: 500 },
        unloaded: { before: 400, after: 0 },
        prepareLanding,
        clearLanding,
      }),
    });
    try {
      await vi.waitFor(() => {
        expect(prepareLanding).toHaveBeenCalledWith(5_000);
        expect(clearLanding).toHaveBeenCalled();
      });
    } finally {
      stop.dispose();
      el.remove();
    }
  });

  it("clears prepared landing once on dispose and does not clear again when a late failure settles", async () => {
    const appStore = createAppStore();
    const prepareLanding = vi.fn();
    const clearLanding = vi.fn();
    const { el } = mockStreamHost({
      scrollTop: 5_000,
      clientHeight: 500,
      scrollHeight: () => 50_000,
    });
    appStore.actions.installTranscriptBaseline(
      "s-seek-dispose",
      Array.from({ length: 100 }, (_, i) => older(400 + i)),
      500,
      {
        hasMoreBefore: true,
        hasMoreAfter: false,
        bounds: { firstOrd: 1, lastOrd: 500 },
      },
    );
    let rejectLoad!: (err: Error) => void;
    const listSessionMessages = vi.fn(
      () => new Promise<never>((_resolve, reject) => { rejectLoad = reject; }),
    );
    const client = stubClient({ listSessionMessages });

    const stop = createTranscriptPaging(el, {
      client: () => client,
      appStore,
      sessionId: () => "s-seek-dispose",
      geometry: () => ({
        residentStartPx: 40_000,
        residentEndPx: 50_000,
        residentSpan: { firstOrd: 401, lastOrd: 500 },
        unloaded: { before: 400, after: 0 },
        prepareLanding,
        clearLanding,
      }),
    });
    try {
      await vi.waitFor(() => {
        expect(prepareLanding).toHaveBeenCalledWith(5_000);
      });
      expect(clearLanding).not.toHaveBeenCalled();

      stop.dispose();
      expect(clearLanding).toHaveBeenCalledTimes(1);

      // A late failure arriving after dispose must not clear a subsequent paging's landing.
      rejectLoad(new Error("late failure"));
      for (let i = 0; i < 10; i++) await Promise.resolve();
      expect(clearLanding).toHaveBeenCalledTimes(1);
    } finally {
      el.remove();
    }
  });
});

