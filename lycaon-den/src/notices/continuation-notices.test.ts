import type { ActionContinuation } from "../api/types.ts";
import { afterEach, expect, it, vi } from "vitest";
import { applyActionContinuation, applyContinuationNotice, currentContinuationId, noteContinuationHostBoot, resetContinuationNotices } from "./continuation-notices.ts";
import { noticeAction, registerSessionPromptActions, resetNoticeActionSinksForTest } from "./notice-actions.ts";
import { selectSessionNotices } from "./notice-select.ts";
import { createNoticeStore, registerNoticePublisher } from "./notice-store.ts";

afterEach(() => {
  resetContinuationNotices();
  noteContinuationHostBoot("cleanup");
  resetNoticeActionSinksForTest();
  registerNoticePublisher(null);
});

it("reconciles recovery actions across event delivery and snapshot reload", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const keepGoing = vi.fn();
  registerSessionPromptActions("s", { keepGoing, retry: vi.fn(), rewindAndRetry: vi.fn() });
  const failure = {
    code: "coordinator_not_continued",
    title: "Coordinator did not continue",
    message: "The coordinator needs a request.",
    actions: ["prompt_keep_going"],
  } as const;
  function publish(revision: number, id: string) {
    applyContinuationNotice("p", {
      session_id: "s", revision, continuation_id: id,
      host_error: { ...failure, actions: [...failure.actions], message: id },
    });
  }
  publish(1, "a");
  publish(2, "b");
  applyContinuationNotice("p", { session_id: "s", revision: 1 });
  publish(2, "b");
  const notices = selectSessionNotices(store.index(), "s");
  expect(notices).toHaveLength(1);
  noticeAction(notices[0]!)?.run();
  expect(keepGoing).toHaveBeenCalledWith("b");
  store.clearSessionHostErrors("s");
  expect(selectSessionNotices(store.index(), "s")).toHaveLength(1);
  applyContinuationNotice("p", { session_id: "s", revision: 3 });
  publish(2, "b");
  expect(selectSessionNotices(store.index(), "s")).toHaveLength(0);
});

it("settles pending work exactly once when the same host reconnects with a new boot", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  noteContinuationHostBoot("install", "boot-one");
  const action: ActionContinuation = {
    boot_id: "boot-one", continuation_id: "old", session_id: "s",
    action: "feedback", state: "pending", opened_at: "2026-01-01T00:00:00Z",
  };
  applyActionContinuation("p", action);
  applyActionContinuation("p", { ...action, continuation_id: "already-resolved", session_id: "other" });
  applyActionContinuation("p", { ...action, continuation_id: "already-resolved", session_id: "other", state: "continued" });
  noteContinuationHostBoot("install", "boot-one");
  expect(selectSessionNotices(store.index(), "s")).toHaveLength(0);

  noteContinuationHostBoot("install", "boot-two");
  expect(currentContinuationId("other")).toBeUndefined();
  expect(currentContinuationId("s")).toBe("old");
  const first = selectSessionNotices(store.index(), "s");
  expect(first).toHaveLength(1);
  expect(first[0]).toMatchObject({
    code: "coordinator_not_continued",
    message: "The host restarted before the coordinator could continue.",
  });

  applyActionContinuation("p", action);
  applyActionContinuation("p", { ...action, boot_id: "boot-two", continuation_id: "new" });
  noteContinuationHostBoot("install", "boot-two");
  expect(currentContinuationId("s")).toBe("old");
  expect(selectSessionNotices(store.index(), "s")).toEqual(first);

  applyActionContinuation("p", { ...action, boot_id: "boot-two", continuation_id: "new", state: "continued" });
  expect(selectSessionNotices(store.index(), "s")).toHaveLength(0);
});

it("ignores stale pending arrivals after resolution across same-boot reconnects while tracking genuine next pending", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  noteContinuationHostBoot("install", "boot-one");
  const resolvedAction: ActionContinuation = {
    boot_id: "boot-one", continuation_id: "c-resolved", session_id: "s-1",
    action: "feedback", state: "pending", opened_at: "2026-01-01T00:00:00Z",
  };

  // Terminal arrives first, then a same-boot reconnect resets session notices,
  // and a stale pending snapshot or buffered pending event arrives afterwards.
  applyActionContinuation("p", { ...resolvedAction, state: "continued" });
  resetContinuationNotices();
  noteContinuationHostBoot("install", "boot-one");
  applyActionContinuation("p", { ...resolvedAction, state: "pending" });

  // A genuine newer pending continuation on another session must still settle on restart.
  applyActionContinuation("p", {
    ...resolvedAction, continuation_id: "c-live", session_id: "s-2", state: "pending",
  });

  noteContinuationHostBoot("install", "boot-two");
  expect(selectSessionNotices(store.index(), "s-1")).toHaveLength(0);
  expect(selectSessionNotices(store.index(), "s-2")).toHaveLength(1);
});

it("blocks stale snapshots delayed beyond the 4096 replay FIFO via per-session watermark while allowing newer pending and concurrent siblings", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  noteContinuationHostBoot("host-a", "boot-1");
  const t0 = "2026-01-01T00:00:00.000Z";
  const t1 = "2026-01-01T00:00:01.000Z";
  const t2 = "2026-01-01T00:00:02.000Z";
  const base: ActionContinuation = {
    boot_id: "boot-1", continuation_id: "c-old", session_id: "s-delayed",
    action: "feedback", state: "continued", opened_at: t0,
  };

  // Concurrent sibling control within the FIFO: a newer sibling resolving first
  // must not suppress an older concurrent sibling that is still pending.
  applyActionContinuation("p", {
    ...base, continuation_id: "c-sib-new", session_id: "s-sib", state: "continued", opened_at: t1,
  });
  applyActionContinuation("p", {
    ...base, continuation_id: "c-sib-old", session_id: "s-sib", state: "pending", opened_at: t0,
  });

  // Resolve c-old on s-delayed at t0, then churn 4096 newer resolutions on another
  // session so c-old is evicted from the 4096-entry exact-ID FIFO.
  applyActionContinuation("p", base);
  for (let i = 1; i <= 4096; i += 1) {
    applyActionContinuation("p", {
      ...base, continuation_id: `c-churn-${i}`, session_id: "s-churn", opened_at: t1,
    });
  }

  // Even after same-boot reconnect and FIFO eviction, the delayed snapshot for
  // c-old (opened_at === t0) cannot resurrect pending.
  resetContinuationNotices();
  noteContinuationHostBoot("host-a", "boot-1");
  applyActionContinuation("p", { ...base, state: "pending" });

  // A genuinely newer continuation on s-delayed (opened_at === t2 > t0) IS tracked.
  applyActionContinuation("p", {
    ...base, continuation_id: "c-fresh", session_id: "s-delayed", state: "pending", opened_at: t2,
  });

  noteContinuationHostBoot("host-a", "boot-2");
  expect(selectSessionNotices(store.index(), "s-sib")).toHaveLength(1);
  expect(currentContinuationId("s-sib")).toBe("c-sib-old");
  expect(selectSessionNotices(store.index(), "s-delayed")).toHaveLength(1);
  expect(currentContinuationId("s-delayed")).toBe("c-fresh");

  // Switching to a different host clears prior resolved IDs and watermarks.
  noteContinuationHostBoot("host-b", "boot-1");
  applyActionContinuation("p", {
    ...base, continuation_id: "c-old", session_id: "s-delayed", state: "pending", opened_at: t0,
  });
  noteContinuationHostBoot("host-b", "boot-2");
  expect(currentContinuationId("s-delayed")).toBe("c-old");
});
