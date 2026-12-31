import { describe, expect, it, vi } from "vitest";
import type { PreviewEvent } from "../../api/types.ts";
import {
  acquirePreviewWatch,
  applyPreviewEvent,
  forgetLivePreviewSession,
  getLatestPreviewForHolder,
  getLivePreviewsForSession,
  getPreviewForInvocation,
  refreshLivePreviewSnapshots,
  resetLivePreviewStoreForTests,
} from "./preview-store.ts";

function event(overrides: Partial<PreviewEvent> = {}): PreviewEvent {
  return {
    op: "attach",
    session_id: "sess",
    page_id: "page-1",
    assistant_message_id: "assistant-1",
    tool_call_id: "call-1",
    seq: 1,
    ...overrides,
  };
}

describe("preview-store", () => {
  it("rehydrates invocation associations and mirrors worker pages to the parent", async () => {
    resetLivePreviewStoreForTests();
    const listSessionPreviews = vi.fn(async () => [
      {
        session_id: "child",
        parent_session_id: "parent",
        page_id: "page-1",
        assistant_message_id: "assistant-1",
        tool_call_id: "call-1",
        title: "Local app",
      },
    ]);

    await refreshLivePreviewSnapshots({ listSessionPreviews }, "parent");

    expect(getPreviewForInvocation("child", "assistant-1", "call-1")).toMatchObject({
      pageId: "page-1",
      live: true,
      title: "Local app",
      holderSessionId: "child",
    });
    expect(getLatestPreviewForHolder("parent", "child")).toMatchObject({
      holderSessionId: "child",
      assistantMessageId: "assistant-1",
    });
  });

  it("keeps the old invocation final and reanchors live to the next ordered call", () => {
    resetLivePreviewStoreForTests();
    applyPreviewEvent(event());
    applyPreviewEvent(event({
      op: "frame",
      seq: 2,
      jpeg_b64: "first-frame",
      mime: "image/jpeg",
    }));
    applyPreviewEvent(event({
      op: "state",
      seq: 3,
      assistant_message_id: "assistant-2",
      tool_call_id: "call-2",
      idle: false,
    }));

    expect(getPreviewForInvocation("sess", "assistant-1", "call-1")).toMatchObject({
      live: false,
      jpegB64: "first-frame",
    });
    expect(getPreviewForInvocation("sess", "assistant-2", "call-2")).toMatchObject({
      live: true,
      jpegB64: "first-frame",
      idle: false,
    });

    applyPreviewEvent(event({
      op: "detach",
      seq: 4,
      assistant_message_id: "assistant-2",
      tool_call_id: "call-2",
    }));
    expect(getPreviewForInvocation("sess", "assistant-2", "call-2")?.live).toBe(false);
  });

  it("tracks multiple held pages independently without moving frames between them", () => {
    resetLivePreviewStoreForTests();
    applyPreviewEvent(event({ op: "frame", jpeg_b64: "page-one" }));
    applyPreviewEvent(event({
      op: "frame",
      page_id: "page-2",
      assistant_message_id: "assistant-2",
      tool_call_id: "call-2",
      jpeg_b64: "page-two",
    }));

    expect(getPreviewForInvocation("sess", "assistant-1", "call-1")?.jpegB64).toBe("page-one");
    expect(getPreviewForInvocation("sess", "assistant-2", "call-2")?.jpegB64).toBe("page-two");
    expect(getLivePreviewsForSession("sess")).toHaveLength(2);
  });

  it("ignores stale events for one physical page", () => {
    resetLivePreviewStoreForTests();
    applyPreviewEvent(event({ op: "frame", seq: 4, jpeg_b64: "new" }));
    applyPreviewEvent(event({ op: "frame", seq: 3, jpeg_b64: "stale" }));
    expect(getPreviewForInvocation("sess", "assistant-1", "call-1")?.jpegB64).toBe("new");
  });

  it("refcounts watches per page", async () => {
    resetLivePreviewStoreForTests();
    const watchPreview = vi.fn(async (
      _sessionId: string,
      req: { watching: boolean; page_id: string },
    ) => req);
    const client = { watchPreview };
    const releaseA = acquirePreviewWatch(client, "sess", "page-1");
    const releaseB = acquirePreviewWatch(client, "sess", "page-1");
    const releaseOther = acquirePreviewWatch(client, "sess", "page-2");

    expect(watchPreview).toHaveBeenCalledTimes(2);
    releaseA();
    expect(watchPreview).toHaveBeenCalledTimes(2);
    releaseB();
    releaseOther();
    await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(4));
  });

  it("serializes delayed last release against immediate reacquisition on the same page", async () => {
    resetLivePreviewStoreForTests();
    const pending: Array<{ req: { watching: boolean; page_id: string }; resolve: () => void }> = [];
    const watchPreview = vi.fn(
      (_sessionId: string, req: { watching: boolean; page_id: string }) =>
        new Promise<{ watching: boolean; page_id: string }>((resolve) => {
          pending.push({ req, resolve: () => resolve(req) });
        }),
    );
    const client = { watchPreview };

    const release1 = acquirePreviewWatch(client, "sess", "page-1");
    expect(pending).toHaveLength(1);
    expect(pending[0]!.req).toEqual({ watching: true, page_id: "page-1" });
    pending.shift()!.resolve();
    await Promise.resolve();

    // Release last hold: watching=false starts in flight.
    release1();
    expect(pending).toHaveLength(1);
    expect(pending[0]!.req).toEqual({ watching: false, page_id: "page-1" });

    // Immediate reacquisition while watching=false is still pending must NOT send
    // watching=true concurrently.
    const release2 = acquirePreviewWatch(client, "sess", "page-1");
    expect(pending).toHaveLength(1);
    expect(watchPreview).toHaveBeenCalledTimes(2);

    // Once delayed watching=false settles, reconciler immediately sends watching=true.
    pending.shift()!.resolve();
    await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(3));
    expect(pending[0]!.req).toEqual({ watching: true, page_id: "page-1" });
    pending.shift()!.resolve();
    await Promise.resolve();

    release2();
    await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(4));
    expect(pending[0]!.req).toEqual({ watching: false, page_id: "page-1" });
    pending.shift()!.resolve();
  });

  it("converges on the held state when the first request fails after a release and a new hold", async () => {
    resetLivePreviewStoreForTests();
    let rejectFirst!: (err: Error) => void;
    const watchPreview = vi
      .fn()
      .mockImplementationOnce(() => new Promise<never>((_resolve, reject) => { rejectFirst = reject; }))
      .mockImplementation(async (_sid: string, req: { watching: boolean; page_id: string }) => req);
    const client = { watchPreview };
    const release1 = acquirePreviewWatch(client, "sess", "page-1");
    release1();
    const release2 = acquirePreviewWatch(client, "sess", "page-1");
    rejectFirst(new Error("transient network error"));
    await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(2));
    expect(watchPreview).toHaveBeenNthCalledWith(2, "sess", { watching: true, page_id: "page-1" });
    release2();
    await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(3));
  });

  it("keeps a page watched when a replaced client's off request lands after its successor's on", async () => {
    resetLivePreviewStoreForTests();
    let hostWatching = false;
    const pending: Array<{ from: string; watching: boolean; deliver: () => void }> = [];
    const clientNamed = (from: string) => ({
      watchPreview: vi.fn((_sid: string, req: { watching: boolean; page_id: string }) =>
        new Promise<{ watching: boolean; page_id: string }>((resolve) => {
          pending.push({ from, watching: req.watching, deliver: () => { hostWatching = req.watching; resolve(req); } });
        })),
    });
    const releaseOld = acquirePreviewWatch(clientNamed("old"), "sess", "page-1");
    pending.shift()!.deliver();
    await Promise.resolve();
    releaseOld();
    const oldOff = pending.shift()!;
    expect(oldOff).toMatchObject({ from: "old", watching: false });

    // The old client may never answer, so its successor does not wait for it.
    const releaseNew = acquirePreviewWatch(clientNamed("new"), "sess", "page-1");
    expect(pending).toHaveLength(1);
    pending.shift()!.deliver();
    await Promise.resolve();
    oldOff.deliver();
    expect(hostWatching).toBe(false);

    await vi.waitFor(() => expect(pending).toHaveLength(1));
    expect(pending[0]).toMatchObject({ from: "new", watching: true });
    pending.shift()!.deliver();
    await Promise.resolve();
    expect(hostWatching).toBe(true);
    expect(pending).toHaveLength(0);

    releaseNew();
    pending.shift()!.deliver();
    expect(hostWatching).toBe(false);
  });

  it("stops a page's watch only after the last client lets go", async () => {
    resetLivePreviewStoreForTests();
    const requests: boolean[] = [];
    const client = () => ({
      watchPreview: async (_sid: string, req: { watching: boolean; page_id: string }) => {
        requests.push(req.watching);
        return req;
      },
    });
    const releaseA = acquirePreviewWatch(client(), "sess", "page-1");
    await vi.waitFor(() => expect(requests).toEqual([true]));
    await Promise.resolve();
    const releaseB = acquirePreviewWatch(client(), "sess", "page-1");
    await Promise.resolve();
    releaseA();
    await Promise.resolve();
    expect(requests).not.toContain(false);
    releaseB();
    await vi.waitFor(() => expect(requests.at(-1)).toBe(false));
  });

  it("drains host watch state on retirement across delayed true, delayed false + re-entry, and cache trimming without disturbing other sessions", async () => {
    resetLivePreviewStoreForTests();
    const hostWatching = new Map<string, boolean>();
    const inflightByKey = new Map<string, number>();
    let maxConcurrentPerKey = 0;
    const pending: Array<{
      sid: string;
      req: { watching: boolean; page_id: string };
      deliver: () => void;
    }> = [];
    const watchPreview = vi.fn(
      (sid: string, req: { watching: boolean; page_id: string }) => {
        const key = `${sid}\u0000${req.page_id}`;
        const active = (inflightByKey.get(key) ?? 0) + 1;
        inflightByKey.set(key, active);
        maxConcurrentPerKey = Math.max(maxConcurrentPerKey, active);
        return new Promise<{ watching: boolean; page_id: string }>((resolve) => {
          pending.push({
            sid,
            req,
            deliver: () => {
              hostWatching.set(key, req.watching);
              inflightByKey.set(key, (inflightByKey.get(key) ?? 1) - 1);
              resolve(req);
            },
          });
        });
      },
    );
    const client = { watchPreview };

    // Keep an unrelated session watching throughout all scenarios.
    const releaseKept = acquirePreviewWatch(client, "sess-keep", "page-1");
    pending.shift()!.deliver();
    await Promise.resolve();
    expect(hostWatching.get("sess-keep\u0000page-1")).toBe(true);

    // Scenario 1: delayed true -> retire -> no re-entry.
    // Host watch must be drained back to false after delayed true lands.
    const releaseEvicted = acquirePreviewWatch(client, "sess-evict-1", "page-1");
    expect(pending).toHaveLength(1);
    forgetLivePreviewSession("sess-evict-1");
    // Deliver delayed watching=true; reconciler must immediately follow with watching=false.
    pending.shift()!.deliver();
    await vi.waitFor(() => expect(pending).toHaveLength(1));
    expect(pending[0]!.sid).toBe("sess-evict-1");
    expect(pending[0]!.req).toEqual({ watching: false, page_id: "page-1" });
    pending.shift()!.deliver();
    await Promise.resolve();
    releaseEvicted();
    await Promise.resolve();
    expect(hostWatching.get("sess-evict-1\u0000page-1")).toBe(false);

    // Scenario 2: delayed false -> retire -> immediate re-entry.
    // Must not overlap new watching=true with in-flight watching=false; final host state = true.
    const release2 = acquirePreviewWatch(client, "sess-evict-2", "page-1");
    pending.shift()!.deliver();
    await Promise.resolve();
    release2();
    expect(pending).toHaveLength(1);
    expect(pending[0]!.req).toEqual({ watching: false, page_id: "page-1" });
    forgetLivePreviewSession("sess-evict-2");
    const releaseReentered = acquirePreviewWatch(client, "sess-evict-2", "page-1");
    // No overlapping request while delayed false is still pending.
    expect(pending).toHaveLength(1);
    pending.shift()!.deliver();
    await vi.waitFor(() => expect(pending).toHaveLength(1));
    expect(pending[0]!.sid).toBe("sess-evict-2");
    expect(pending[0]!.req).toEqual({ watching: true, page_id: "page-1" });
    pending.shift()!.deliver();
    await Promise.resolve();
    expect(hostWatching.get("sess-evict-2\u0000page-1")).toBe(true);

    // Scenario 3: cache-pressure trimming (trimSessions) evicts old snapshots
    // without tearing down an active session's host watch.
    let seq = 0;
    applyPreviewEvent(event({ session_id: "sess-keep", op: "frame", seq: ++seq, jpeg_b64: "kept" }));
    for (let i = 0; i < 70; i++) {
      applyPreviewEvent(event({ session_id: `trim-${i}`, op: "frame", seq: ++seq, jpeg_b64: `f-${i}` }));
    }
    await Promise.resolve();
    expect(hostWatching.get("sess-keep\u0000page-1")).toBe(true);

    // Cleanly release remaining holds and assert strict per-key single-flight.
    releaseReentered();
    releaseKept();
    await vi.waitFor(() => expect(pending).toHaveLength(2));
    while (pending.length > 0) pending.shift()!.deliver();
    await Promise.resolve();
    expect(hostWatching.get("sess-evict-2\u0000page-1")).toBe(false);
    expect(hostWatching.get("sess-keep\u0000page-1")).toBe(false);
    expect(maxConcurrentPerKey).toBe(1);
  });

  it("sends best-effort compensating false when watching=true applied on host but reply was lost, without retrying failed false in a loop", async () => {
    resetLivePreviewStoreForTests();
    const hostWatching = new Map<string, boolean>();
    const pending: Array<{
      sid: string;
      req: { watching: boolean; page_id: string };
      resolve: () => void;
      rejectAfterApply: (err: Error) => void;
      rejectWithoutApply: (err: Error) => void;
    }> = [];
    const watchPreview = vi.fn(
      (sid: string, req: { watching: boolean; page_id: string }) =>
        new Promise<{ watching: boolean; page_id: string }>((resolve, reject) => {
          const key = `${sid}\u0000${req.page_id}`;
          pending.push({
            sid,
            req,
            resolve: () => {
              hostWatching.set(key, req.watching);
              resolve(req);
            },
            rejectAfterApply: (err: Error) => {
              // Simulate host applying state before response is lost in transit.
              hostWatching.set(key, req.watching);
              reject(err);
            },
            rejectWithoutApply: (err: Error) => reject(err),
          });
        }),
    );
    const client = { watchPreview };

    // Case A: release BEFORE lost-reply rejection.
    const releaseA = acquirePreviewWatch(client, "sess-before", "page-1");
    expect(pending).toHaveLength(1);
    releaseA();
    // Host applied watching=true, then client reply was lost.
    pending.shift()!.rejectAfterApply(new Error("connection reset"));
    await vi.waitFor(() => expect(pending).toHaveLength(1));
    expect(pending[0]!.sid).toBe("sess-before");
    expect(pending[0]!.req).toEqual({ watching: false, page_id: "page-1" });
    pending.shift()!.resolve();
    await Promise.resolve();
    expect(hostWatching.get("sess-before\u0000page-1")).toBe(false);

    // Case B: retire AFTER lost-reply rejection.
    acquirePreviewWatch(client, "sess-after", "page-1");
    expect(pending).toHaveLength(1);
    pending.shift()!.rejectAfterApply(new Error("connection reset"));
    await Promise.resolve();
    await Promise.resolve();
    expect(hostWatching.get("sess-after\u0000page-1")).toBe(true);
    expect(pending).toHaveLength(0);
    // Retiring (or releasing) after rejection must send compensating watching=false.
    forgetLivePreviewSession("sess-after");
    expect(pending).toHaveLength(1);
    expect(pending[0]!.sid).toBe("sess-after");
    expect(pending[0]!.req).toEqual({ watching: false, page_id: "page-1" });
    pending.shift()!.resolve();
    await Promise.resolve();
    expect(hostWatching.get("sess-after\u0000page-1")).toBe(false);

    // Case C: failed compensating false must not retry in an unbounded loop.
    const releaseC = acquirePreviewWatch(client, "sess-fail-false", "page-1");
    pending.shift()!.rejectAfterApply(new Error("reply lost"));
    await Promise.resolve();
    releaseC();
    expect(pending).toHaveLength(1);
    expect(pending[0]!.req).toEqual({ watching: false, page_id: "page-1" });
    pending.shift()!.rejectWithoutApply(new Error("host offline"));
    await Promise.resolve();
    await Promise.resolve();
    expect(pending).toHaveLength(0);
  });

  it("bounds finished invocations per session while keeping every live page", () => {
    resetLivePreviewStoreForTests();
    let seq = 0;
    // Each iteration attaches a fresh page invocation then detaches it,
    // leaving a finished snapshot carrying its last frame.
    for (let i = 0; i < 80; i++) {
      applyPreviewEvent(event({
        op: "frame",
        page_id: `page-${i}`,
        assistant_message_id: `assistant-${i}`,
        tool_call_id: `call-${i}`,
        seq: ++seq,
        jpeg_b64: `frame-${i}`,
      }));
      applyPreviewEvent(event({
        op: "detach",
        page_id: `page-${i}`,
        assistant_message_id: `assistant-${i}`,
        tool_call_id: `call-${i}`,
        seq: ++seq,
      }));
    }
    applyPreviewEvent(event({
      op: "frame",
      page_id: "page-live",
      assistant_message_id: "assistant-live",
      tool_call_id: "call-live",
      seq: ++seq,
      jpeg_b64: "live-frame",
    }));

    // The oldest finished snapshots (and their frames) are gone.
    expect(
      getPreviewForInvocation("sess", "assistant-0", "call-0"),
    ).toBeUndefined();
    // The live page always survives.
    expect(
      getPreviewForInvocation("sess", "assistant-live", "call-live")?.live,
    ).toBe(true);
    // The newest finished snapshot is retained for review.
    expect(
      getPreviewForInvocation("sess", "assistant-79", "call-79")?.jpegB64,
    ).toBe("frame-79");
  });

  it("evicts whole sessions past the session cap, oldest first", () => {
    resetLivePreviewStoreForTests();
    let seq = 0;
    for (let i = 0; i < 70; i++) {
      applyPreviewEvent(event({
        session_id: `sess-${i}`,
        op: "frame",
        seq: ++seq,
        jpeg_b64: `frame-${i}`,
      }));
    }
    expect(
      getPreviewForInvocation("sess-0", "assistant-1", "call-1"),
    ).toBeUndefined();
    expect(
      getPreviewForInvocation("sess-69", "assistant-1", "call-1")?.jpegB64,
    ).toBe("frame-69");
  });

  it("forgets holder projections mirrored into a parent session", () => {
    resetLivePreviewStoreForTests();
    applyPreviewEvent(event({
      session_id: "child",
      parent_session_id: "parent",
      op: "frame",
      jpeg_b64: "frame",
    }));
    forgetLivePreviewSession("child");
    expect(getLivePreviewsForSession("child")).toHaveLength(0);
    expect(getLatestPreviewForHolder("parent", "child")).toBeUndefined();
  });

  it("re-asserts held preview watches when snapshots refresh after reconnect or transient failure", async () => {
    resetLivePreviewStoreForTests();
    let failFirst = true;
    const watchPreview = vi.fn(async (_sid: string, req: { watching: boolean; page_id: string }) => {
      if (failFirst) {
        failFirst = false;
        throw new Error("transient disconnect");
      }
      return req;
    });
    const listSessionPreviews = vi.fn(async () => [
      {
        session_id: "sess",
        page_id: "page-held",
        assistant_message_id: "assistant-1",
        tool_call_id: "call-1",
        title: "Held pane",
      },
    ]);
    const release = acquirePreviewWatch({ watchPreview }, "sess", "page-held");
    try {
      await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(1));
      await refreshLivePreviewSnapshots({ listSessionPreviews }, "sess");
      await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(2));
      expect(watchPreview).toHaveBeenLastCalledWith("sess", {
        watching: true,
        page_id: "page-held",
      });
    } finally {
      release();
    }
  });
});
