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

it("clears resolved tracking on host change and bounds resolved retention in FIFO order", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  noteContinuationHostBoot("host-a", "boot-1");
  const base: ActionContinuation = {
    boot_id: "boot-1", continuation_id: "c-0", session_id: "s-evict",
    action: "feedback", state: "continued", opened_at: "2026-01-01T00:00:00Z",
  };

  // Fill beyond the 1024 resolved-ID bound so c-0 is evicted while c-1024 remains protected.
  for (let i = 0; i <= 1024; i += 1) {
    applyActionContinuation("p", { ...base, continuation_id: `c-${i}` });
  }
  applyActionContinuation("p", { ...base, continuation_id: "c-1024", session_id: "s-recent", state: "pending" });
  applyActionContinuation("p", { ...base, continuation_id: "c-0", session_id: "s-evict", state: "pending" });
  noteContinuationHostBoot("host-a", "boot-2");
  expect(selectSessionNotices(store.index(), "s-recent")).toHaveLength(0);
  expect(selectSessionNotices(store.index(), "s-evict")).toHaveLength(1);

  // Switching to a different host clears prior resolved state.
  noteContinuationHostBoot("host-b", "boot-1");
  applyActionContinuation("p", { ...base, continuation_id: "c-1024", session_id: "s-host-b", state: "pending" });
  noteContinuationHostBoot("host-b", "boot-2");
  expect(selectSessionNotices(store.index(), "s-host-b")).toHaveLength(1);
});
