import type { ActionContinuation, EventEnvelope, SessionBootstrap } from "../api/types.ts";
import { createEventDeliveryQueue } from "../api/event-delivery-queue.ts";
import { EVENT_SCOPE_KIND, EVENT_TOPIC } from "../api/vocab.generated.ts";
import { afterEach, expect, it, vi } from "vitest";
import {
  applyActionContinuation,
  applyContinuationNotice,
  beginContinuationSnapshotFetch,
  currentContinuationId,
  noteContinuationHostBoot,
  resetContinuationNotices,
} from "./continuation-notices.ts";
import { createAppStore } from "../store/app-state.ts";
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

function bootstrapWithContinuations(
  projectId: string,
  sessionId: string,
  continuations: ActionContinuation[],
): SessionBootstrap {
  return {
    event_cursor: "cursor-1",
    continuations,
    session: {
      id: sessionId,
      project_id: projectId,
      title: "Test",
      status: "idle",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
    },
    transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
    progress: { steps: [], revision: 0 },
    turn_clock: { session_id: sessionId, active_ms: 0, work_ms: 0, running: false },
    findings: { findings: [], revision: 0 },
    queue: { queue_items: [], hold: false, sending: false, revision: 0 },
    coordinator: {},
    workers: [],
    checkpoints: [],
    background_outputs: [],
    previews: [],
    activities: [],
  } as unknown as SessionBootstrap;
}

it("preserves an older live pending sibling after 4096+ resolutions while blocking a delayed in-flight stale snapshot", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const appStore = createAppStore();
  noteContinuationHostBoot("host-a", "boot-1");
  const t0 = "2026-01-01T00:00:00.000Z";
  const t1 = "2026-01-01T00:00:01.000Z";
  const base: ActionContinuation = {
    boot_id: "boot-1", continuation_id: "c-stale", session_id: "s-1",
    action: "feedback", state: "pending", opened_at: t0,
  };

  // Start an in-flight bootstrap fetch before c-stale and sibling B resolve.
  const delayedFetch = beginContinuationSnapshotFetch("s-1");
  const siblingA: ActionContinuation = { ...base, continuation_id: "c-sib-a", opened_at: t0 };
  const siblingB: ActionContinuation = { ...base, continuation_id: "c-sib-b", opened_at: t0 };

  // c-stale and sibling B resolve via SSE; sibling A remains live on the host.
  applyActionContinuation("p", { ...base, state: "continued" });
  applyActionContinuation("p", { ...siblingB, state: "continued" });

  // Churn 4096+ other resolutions so c-stale and sibling B age out of the replay FIFO.
  for (let i = 1; i <= 4100; i += 1) {
    applyActionContinuation("p", {
      ...base, continuation_id: `c-churn-${i}`, session_id: "s-churn", state: "continued", opened_at: t1,
    });
  }

  // Same-boot reconnect resets session notices, then the delayed old snapshot arrives
  // with stale c-stale:pending -> blocked by its own fetch fence.
  resetContinuationNotices();
  noteContinuationHostBoot("host-a", "boot-1");
  appStore.actions.installSessionBootstrap(
    bootstrapWithContinuations("p", "s-1", [base]),
    undefined,
    delayedFetch,
  );
  delayedFetch.finish();

  // A fresh bootstrap started AFTER the churn first observes genuinely live sibling A
  // (same millisecond t0 as resolved B) -> sibling A MUST be preserved!
  const freshFetch = beginContinuationSnapshotFetch("s-1");
  appStore.actions.installSessionBootstrap(
    bootstrapWithContinuations("p", "s-1", [siblingA]),
    undefined,
    freshFetch,
  );
  freshFetch.finish();

  noteContinuationHostBoot("host-a", "boot-2");
  expect(selectSessionNotices(store.index(), "s-1")).toHaveLength(1);
  expect(currentContinuationId("s-1")).toBe("c-sib-a");
});

it("reconciles buffered pending against terminal snapshot and vice versa via EventDeliveryQueue", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const appStore = createAppStore();
  noteContinuationHostBoot("host-a", "boot-1");
  const manualScheduler = { request: () => 1, cancel: () => {} };
  const makeEnvelope = (id: string, action: ActionContinuation): EventEnvelope => ({
    event_id: id,
    cursor: id,
    topic: EVENT_TOPIC.CONTINUATION,
    scope: { kind: EVENT_SCOPE_KIND.SESSION, project_id: "p", session_id: action.session_id },
    data: action,
  } as EventEnvelope);

  const action1: ActionContinuation = {
    boot_id: "boot-1", continuation_id: "c-buf-stale", session_id: "s-buf-1",
    action: "feedback", state: "pending", opened_at: "2026-01-01T00:00:00Z",
  };
  const queue1 = createEventDeliveryQueue((env) => {
    if (env.topic === EVENT_TOPIC.CONTINUATION && env.scope.kind === EVENT_SCOPE_KIND.SESSION) {
      applyActionContinuation(env.scope.project_id, env.data);
    }
  }, { scheduler: manualScheduler });

  // Buffered stale pending flushes AFTER terminal snapshot -> must not resurrect.
  queue1.enqueue(makeEnvelope("ev-1", action1), false);
  appStore.actions.installSessionBootstrap(
    bootstrapWithContinuations("p", "s-buf-1", [{ ...action1, state: "continued" }]),
  );
  queue1.flush();

  // Buffered newer terminal flushes AFTER stale pending snapshot -> clears pending.
  const action2: ActionContinuation = {
    ...action1, continuation_id: "c-buf-term", session_id: "s-buf-2",
  };
  const queue2 = createEventDeliveryQueue((env) => {
    if (env.topic === EVENT_TOPIC.CONTINUATION && env.scope.kind === EVENT_SCOPE_KIND.SESSION) {
      applyActionContinuation(env.scope.project_id, env.data);
    }
  }, { scheduler: manualScheduler });
  queue2.enqueue(makeEnvelope("ev-2", { ...action2, state: "continued" }), false);
  appStore.actions.installSessionBootstrap(
    bootstrapWithContinuations("p", "s-buf-2", [action2]),
  );
  queue2.flush();

  noteContinuationHostBoot("host-a", "boot-2");
  expect(selectSessionNotices(store.index(), "s-buf-1")).toHaveLength(0);
  expect(selectSessionNotices(store.index(), "s-buf-2")).toHaveLength(0);
});

it("invalidates in-flight fetches on boot/host switch and clears current and restarted on host switch", () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const appStore = createAppStore();
  noteContinuationHostBoot("host-a", "boot-1");
  const action: ActionContinuation = {
    boot_id: "boot-1", continuation_id: "c-host-a", session_id: "s-host",
    action: "feedback", state: "pending", opened_at: "2026-01-01T00:00:00Z",
  };

  // Populate current + restarted on host-a, plus an overlapping in-flight fetch.
  applyContinuationNotice("p", {
    session_id: "s-cur", revision: 5, continuation_id: "c-cur", boot_id: "boot-1",
    host_error: {
      code: "coordinator_not_continued", title: "T", message: "M", actions: ["prompt_keep_going"],
    },
  });
  applyActionContinuation("p", action);
  const staleInFlight = beginContinuationSnapshotFetch("s-host");
  const canceledFetch = beginContinuationSnapshotFetch("s-host");
  canceledFetch.finish();

  // Boot change on host-a creates a restarted notice AND invalidates staleInFlight.
  noteContinuationHostBoot("host-a", "boot-2");
  expect(currentContinuationId("s-host")).toBe("c-host-a");

  // Populate a live current notice on boot-2 so BOTH current and restarted are active on host-a.
  applyContinuationNotice("p", {
    session_id: "s-cur", revision: 6, continuation_id: "c-cur-2", boot_id: "boot-2",
    host_error: {
      code: "coordinator_not_continued", title: "T", message: "M", actions: ["prompt_keep_going"],
    },
  });
  expect(currentContinuationId("s-cur")).toBe("c-cur-2");
  expect(selectSessionNotices(store.index(), "s-cur")).toHaveLength(1);

  // Even if staleInFlight later arrives with a boot-2 payload, it was invalidated on boot change.
  appStore.actions.installSessionBootstrap(
    bootstrapWithContinuations("p", "s-host", [{ ...action, boot_id: "boot-2", continuation_id: "c-after" }]),
    undefined,
    staleInFlight,
  );
  staleInFlight.finish();
  expect(currentContinuationId("s-host")).toBe("c-host-a");
  expect(selectSessionNotices(store.index(), "s-host").some((n) => n.id.includes("c-after"))).toBe(false);

  // Switching hosts without manually calling resetContinuationNotices clears BOTH current and restarted.
  noteContinuationHostBoot("host-b", "boot-b1");
  expect(currentContinuationId("s-cur")).toBeUndefined();
  expect(currentContinuationId("s-host")).toBeUndefined();
  expect(selectSessionNotices(store.index(), "s-cur")).toHaveLength(0);
  expect(selectSessionNotices(store.index(), "s-host")).toHaveLength(0);
});
