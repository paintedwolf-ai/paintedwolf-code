import type { ActionContinuation } from "../api/types.ts";
import { afterEach, expect, it, vi } from "vitest";
import { applyActionContinuation, applyContinuationNotice, currentContinuationId, noteContinuationHostBoot, resetContinuationNotices, restartedContinuation } from "./continuation-notices.ts";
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
  expect(restartedContinuation("s")).toMatchObject({
    continuation_id: "old", state: "not_continued", reason: "host_restarted",
  });
  expect(restartedContinuation("other")).toBeUndefined();
  expect(currentContinuationId("s")).toBe("old");
  expect(selectSessionNotices(store.index(), "s")).toHaveLength(1);
  const first = restartedContinuation("s")?.resolved_at;
  expect(first).toBeTruthy();

  applyActionContinuation("p", action);
  applyActionContinuation("p", { ...action, boot_id: "boot-two", continuation_id: "new" });
  noteContinuationHostBoot("install", "boot-two");
  expect(restartedContinuation("s")?.resolved_at).toBe(first);
  expect(selectSessionNotices(store.index(), "s")).toHaveLength(1);

  applyActionContinuation("p", { ...action, boot_id: "boot-two", continuation_id: "new", state: "continued" });
  expect(selectSessionNotices(store.index(), "s")).toHaveLength(0);
});
