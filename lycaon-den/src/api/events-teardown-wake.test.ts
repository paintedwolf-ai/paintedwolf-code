// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("../platform/connection/client-identity.ts", () => ({
  clientIdentity: () => "client-1",
  prepareClientIdentity: async () => "client-1",
}));

import { subscribeEvents } from "./events.ts";
import { createAppStore } from "../store/app-state.ts";
import { BOARD_COALESCE_MS } from "../store/board-sync.ts";

function eventEnvelope(value: Record<string, unknown>): string {
  return JSON.stringify({
    v: 1,
    event_id: "event-1",
    cursor: "cursor-1",
    published_at: "2026-12-28T00:00:00Z",
    ...value,
  });
}

describe("close teardown and backoff wakes", () => {
  const connection = { baseUrl: "http://127.0.0.1:8787", apiToken: "stream-token" };

  afterEach(() => {
    vi.useRealTimers();
  });

  it("flushes final non-board deliveries on close without scheduling late board updates", async () => {
    vi.useFakeTimers();
    const appStore = createAppStore();
    const setBoardSpy = vi.spyOn(appStore.actions, "setBoard");
    const setActivitySpy = vi.spyOn(appStore.actions, "setActivity");
    const queue: Array<{ comment?: string; data?: string }> = [];
    let wake: (() => void) | undefined;

    const sub = subscribeEvents(connection, "proj-1", {}, {
      appStore,
      storeActions: appStore.actions,
      connect: async function* (_conn, _pid, signal) {
        yield { comment: "connected" };
        while (!signal.aborted) {
          if (queue.length > 0) {
            yield queue.shift()!;
            continue;
          }
          await new Promise<void>((resolve) => {
            wake = resolve;
            signal.addEventListener("abort", () => resolve(), { once: true });
          });
        }
      },
    });
    const push = (data: string) => {
      queue.push({ data });
      wake?.();
      wake = undefined;
    };

    await sub.ready;
    push(eventEnvelope({
      event_id: "ev-board", cursor: "c-1", topic: "board",
      scope: { kind: "project", project_id: "proj-1" },
      data: { project_id: "proj-1", snapshot: { project_id: "proj-1", sessions: [], workflows: [], updated_at: "2026-12-28T00:00:00Z" } },
    }));
    push(eventEnvelope({
      event_id: "ev-act", cursor: "c-2", topic: "activity",
      scope: { kind: "project", project_id: "proj-1" },
      data: { project_id: "proj-1", active_turns: 1 },
    }));
    for (let i = 0; i < 6; i++) await Promise.resolve();

    await sub.close();
    expect(setActivitySpy).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(BOARD_COALESCE_MS * 2);
    expect(setBoardSpy).not.toHaveBeenCalled();
  });

  it("wakes superseded and detached backoff waiters on restart, wakeReconnect, and close", async () => {
    vi.useFakeTimers();
    let connectCount = 0;
    const sub = subscribeEvents(connection, "proj-1", {}, {
      fallbackRefetchMs: 120_000,
      connect: async function* () {
        connectCount += 1;
        throw new Error(`connect-failure-${connectCount}`);
      },
    });
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(connectCount).toBe(1);

    await vi.advanceTimersByTimeAsync(1_000);
    sub.resumeAfter("c-restart");
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(connectCount).toBe(2);

    await vi.advanceTimersByTimeAsync(1_000);
    sub.wakeReconnect();
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(connectCount).toBe(3);

    let closed = false;
    const closing = sub.close().then(() => { closed = true; });
    for (let i = 0; i < 6; i++) await Promise.resolve();
    await closing;
    expect(closed).toBe(true);
  });

  it("tracks apply-failure retry backoff in close() and exits immediately when closed", async () => {
    vi.useFakeTimers();
    let connectCount = 0;
    const sub = subscribeEvents(connection, "proj-1", {
      activity: () => { throw new Error("apply failed"); },
    }, {
      fallbackRefetchMs: 120_000,
      connect: async function* (_conn, _pid, signal) {
        connectCount += 1;
        yield { comment: "connected" };
        yield {
          data: eventEnvelope({
            event_id: "ev-fail", cursor: "c-1", topic: "activity",
            scope: { kind: "project", project_id: "proj-1" },
            data: { project_id: "proj-1", active_turns: 1 },
          }),
        };
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });
    await vi.advanceTimersByTimeAsync(50);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(connectCount).toBe(1);

    await sub.close();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(connectCount).toBe(1);
  });
});
