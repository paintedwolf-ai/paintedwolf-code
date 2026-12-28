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

  it("retains progress across rejection and release/reacquire while pending, scoped to client lifetime", async () => {
    resetLivePreviewStoreForTests();
    let rejectFirst!: (err: Error) => void;
    const watchPreviewA = vi
      .fn()
      .mockImplementationOnce(
        () =>
          new Promise<never>((_resolve, reject) => {
            rejectFirst = reject;
          }),
      )
      .mockImplementation(async (_sid: string, req: { watching: boolean; page_id: string }) => req);
    const watchPreviewB = vi.fn(
      async (_sid: string, req: { watching: boolean; page_id: string }) => req,
    );
    const clientA = { watchPreview: watchPreviewA };
    const clientB = { watchPreview: watchPreviewB };

    const releaseA1 = acquirePreviewWatch(clientA, "sess", "page-1");
    // Independent client B can watch the same page without waiting on client A.
    const releaseB = acquirePreviewWatch(clientB, "sess", "page-1");
    expect(watchPreviewB).toHaveBeenCalledTimes(1);

    // Release and reacquire on client A while its initial watching=true is pending,
    // then reject the initial request: reconciler must converge to watching=true.
    releaseA1();
    const releaseA2 = acquirePreviewWatch(clientA, "sess", "page-1");
    rejectFirst(new Error("transient network error"));
    await vi.waitFor(() => expect(watchPreviewA).toHaveBeenCalledTimes(2));
    expect(watchPreviewA).toHaveBeenNthCalledWith(2, "sess", { watching: true, page_id: "page-1" });

    releaseA2();
    releaseB();
    await vi.waitFor(() => expect(watchPreviewA).toHaveBeenCalledTimes(3));
    await vi.waitFor(() => expect(watchPreviewB).toHaveBeenCalledTimes(2));
  });

  it("evicts session watches without disturbing other sessions and blocks late completion on re-entry", async () => {
    resetLivePreviewStoreForTests();
    const pending: Array<{
      sid: string;
      req: { watching: boolean; page_id: string };
      resolve: () => void;
    }> = [];
    const watchPreview = vi.fn(
      (sid: string, req: { watching: boolean; page_id: string }) =>
        new Promise<{ watching: boolean; page_id: string }>((resolve) => {
          pending.push({ sid, req, resolve: () => resolve(req) });
        }),
    );
    const client = { watchPreview };

    const releaseEvicted = acquirePreviewWatch(client, "sess-evict", "page-1");
    const releaseKept = acquirePreviewWatch(client, "sess-keep", "page-1");
    expect(pending).toHaveLength(2);
    const evictedPending = pending[0]!;
    const keptPending = pending[1]!;

    // Evict sess-evict while its initial watch request is still pending.
    forgetLivePreviewSession("sess-evict");

    // Re-enter sess-evict immediately while the evicted request is still pending;
    // it must start a fresh watch rather than being blocked by the evicted state.
    const releaseReentered = acquirePreviewWatch(client, "sess-evict", "page-1");
    expect(pending).toHaveLength(3);
    const reenteredPending = pending[2]!;
    expect(reenteredPending.req).toEqual({ watching: true, page_id: "page-1" });

    // Late completion of the evicted request and stale release callback must not
    // restore evicted state or emit a spurious stop for the re-entered hold.
    evictedPending.resolve();
    releaseEvicted();
    await Promise.resolve();
    await Promise.resolve();
    expect(watchPreview).toHaveBeenCalledTimes(3);

    // Finish the re-entered watch and release it cleanly.
    reenteredPending.resolve();
    await Promise.resolve();
    releaseReentered();
    await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(4));
    expect(pending[3]!.sid).toBe("sess-evict");
    expect(pending[3]!.req).toEqual({ watching: false, page_id: "page-1" });
    pending[3]!.resolve();

    // Unrelated session sess-keep remained intact across eviction.
    keptPending.resolve();
    await Promise.resolve();
    releaseKept();
    await vi.waitFor(() => expect(watchPreview).toHaveBeenCalledTimes(5));
    expect(pending[4]!.sid).toBe("sess-keep");
    expect(pending[4]!.req).toEqual({ watching: false, page_id: "page-1" });
    pending[4]!.resolve();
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
});
