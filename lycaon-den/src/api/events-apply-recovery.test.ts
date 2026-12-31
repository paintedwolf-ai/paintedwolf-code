// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("../platform/connection/client-identity.ts", () => ({
  clientIdentity: () => "client-1",
  prepareClientIdentity: async () => "client-1",
}));

import { subscribeEvents } from "./events.ts";
import { LycaonApiError } from "./http.ts";
import { createAppStore } from "../store/app-state.ts";

function activityData(eventId: string, cursor: string, activeTurns: number): string {
  return JSON.stringify({
    v: 1,
    event_id: eventId,
    cursor,
    published_at: "2026-12-28T00:00:00Z",
    topic: "activity",
    scope: { kind: "project", project_id: "proj-1" },
    data: { project_id: "proj-1", active_turns: activeTurns },
  });
}

describe("bounded apply-failure recovery", () => {
  const connection = { baseUrl: "http://127.0.0.1:8787", apiToken: "stream-token" };

  afterEach(() => {
    vi.useRealTimers();
  });

  it("backs off exponentially, reaches disconnected, fires fallback, and preserves prefix across recurring apply failures", async () => {
    vi.useFakeTimers();
    const appStore = createAppStore();
    const reconnects: Array<{ attempt: number; delay: number }> = [];
    const openReasons: string[] = [];
    const reconcileReasons: string[] = [];
    const seenCursors: string[] = [];
    const applied: number[] = [];

    const sub = subscribeEvents(connection, "proj-1", {
      activity: (ev) => {
        const turns = (ev as unknown as { active_turns: number }).active_turns;
        if (turns === 2) throw new Error("persistent apply error");
        applied.push(turns);
      },
    }, {
      appStore,
      storeActions: appStore.actions,
      fallbackRefetchMs: 10_000,
      onReconnectAttempt: (attempt, delay) => reconnects.push({ attempt, delay }),
      onOpen: (reason) => openReasons.push(reason),
      onReconcile: async (reason) => { reconcileReasons.push(reason); },
      connect: async function* (_conn, _pid, signal, after) {
        seenCursors.push(after ?? "");
        yield { comment: "connected" };
        if (!after) yield { data: activityData("ev-1", "c-1", 1) };
        yield { data: activityData("ev-2", "c-2", 2) };
        yield { data: activityData("ev-3", "c-3", 3) };
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    await vi.advanceTimersByTimeAsync(65_000);
    for (let i = 0; i < 8; i++) await Promise.resolve();

    expect(applied).toEqual([1]);
    expect(seenCursors[0]).toBe("");
    expect(seenCursors.slice(1).every((c) => c === "c-1")).toBe(true);
    expect(reconnects.slice(0, 5)).toEqual([
      { attempt: 1, delay: 2_000 },
      { attempt: 2, delay: 4_000 },
      { attempt: 3, delay: 8_000 },
      { attempt: 4, delay: 16_000 },
      { attempt: 5, delay: 32_000 },
    ]);
    expect(appStore.state.sidecarStatus).toBe("disconnected");
    expect(openReasons).toEqual(["initial", "reconnect"]);
    expect(reconcileReasons.filter((r) => r === "disconnected").length).toBeGreaterThanOrEqual(1);

    await sub.close();
  });

  it("delivers onOpen(reconnect) after a failed transport attempt before the first reconnect handshake so repair does not deadlock", async () => {
    vi.useFakeTimers();
    const appStore = createAppStore();
    const applied: number[] = [];
    const reconnects: Array<{ attempt: number; delay: number }> = [];
    let repaired = false;
    let connectCount = 0;

    const sub = subscribeEvents(connection, "proj-1", {
      activity: (ev) => {
        const turns = (ev as unknown as { active_turns: number }).active_turns;
        if (turns === 2 && !repaired) throw new Error("needs reconnect repair");
        applied.push(turns);
      },
    }, {
      appStore,
      storeActions: appStore.actions,
      onReconnectAttempt: (attempt, delay) => reconnects.push({ attempt, delay }),
      onOpen: (reason) => {
        if (reason === "reconnect") repaired = true;
      },
      connect: async function* (_conn, _pid, signal, after) {
        connectCount += 1;
        // Attempt 2 fails at transport before `: connected`, pushing backoff to attempt 2 (4000ms).
        if (connectCount === 2) throw new Error("transient transport drop");
        yield { comment: "connected" };
        if (!after) yield { data: activityData("ev-1", "c-1", 1) };
        if (!after || after === "c-1") {
          yield { data: activityData("ev-2", "c-2", 2) };
          yield { data: activityData("ev-3", "c-3", 3) };
        }
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    // 2000ms (attempt 1 -> transport drop) + 4000ms (attempt 2 -> first reconnect handshake).
    await vi.advanceTimersByTimeAsync(6_100);
    for (let i = 0; i < 8; i++) await Promise.resolve();

    expect(reconnects).toEqual([
      { attempt: 1, delay: 2_000 },
      { attempt: 2, delay: 4_000 },
    ]);
    expect(repaired).toBe(true);
    expect(applied).toEqual([1, 2, 3]);
    expect(appStore.state.sidecarStatus).toBe("connected");
    await sub.close();
  });

  it("restores liveness after recurring apply failures when replay_unavailable authoritatively replaces the cursor", async () => {
    vi.useFakeTimers();
    const appStore = createAppStore();
    const reconcileReasons: string[] = [];
    let connectCount = 0;

    const sub = subscribeEvents(connection, "proj-1", {
      activity: (ev) => {
        const turns = (ev as unknown as { active_turns: number }).active_turns;
        if (turns === 2) throw new Error("persistent apply error");
      },
    }, {
      appStore,
      storeActions: appStore.actions,
      fallbackRefetchMs: 120_000,
      onReconcile: async (reason) => { reconcileReasons.push(reason); },
      connect: async function* (_conn, _pid, signal, after) {
        connectCount += 1;
        if (connectCount <= 4) {
          yield { comment: "connected" };
          yield { data: activityData("ev-2", "c-2", 2) };
          await new Promise<void>((resolve) => {
            if (signal.aborted) resolve();
            else signal.addEventListener("abort", () => resolve(), { once: true });
          });
          return;
        }
        if (connectCount === 5) {
          throw new LycaonApiError("expired", 409, "event_replay_unavailable", {
            details: { event_cursor: "c-replaced" },
          });
        }
        expect(after).toBe("c-replaced");
        yield { comment: "connected" };
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    await vi.advanceTimersByTimeAsync(31_000);
    for (let i = 0; i < 12; i++) await Promise.resolve();

    expect(reconcileReasons).toContain("replay_unavailable");
    expect(appStore.state.sidecarStatus).toBe("connected");
    await sub.close();
  });

  it("does not mark a dead stream healthy when a delayed apply completes after EOF during recovery", async () => {
    vi.useFakeTimers();
    const appStore = createAppStore();
    const applied: number[] = [];
    const seenCursors: string[] = [];
    const reconcileReasons: string[] = [];
    let e2Throws = true;
    let connectCount = 0;

    const sub = subscribeEvents(connection, "proj-1", {
      activity: (ev) => {
        const turns = (ev as unknown as { active_turns: number }).active_turns;
        if (turns === 2 && e2Throws) {
          e2Throws = false;
          throw new Error("transient apply failure");
        }
        applied.push(turns);
      },
    }, {
      appStore,
      storeActions: appStore.actions,
      fallbackRefetchMs: 1_500,
      onReconcile: async (reason) => { reconcileReasons.push(reason); },
      connect: async function* (_conn, _pid, signal, after) {
        connectCount += 1;
        seenCursors.push(after ?? "");
        yield { comment: "connected" };
        if (connectCount === 1) {
          yield { data: activityData("ev-1", "c-1", 1) };
          yield { data: activityData("ev-2", "c-2", 2) };
          await new Promise<void>((resolve) => {
            if (signal.aborted) resolve();
            else signal.addEventListener("abort", () => resolve(), { once: true });
          });
          return;
        }
        if (connectCount === 2) {
          // Deliver E2 (which will now succeed on delayed drain) and immediately hit EOF before paint!
          yield { data: activityData("ev-2", "c-2", 2) };
          return;
        }
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    // Stream 1: E1 applies ("c-1"), E2 throws -> 2000ms backoff.
    await vi.advanceTimersByTimeAsync(50);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(applied).toEqual([1]);

    // Advance 2000ms -> Stream 2 connects, enqueues E2, and immediately hits EOF (arms 4000ms backoff + 1500ms fallback).
    await vi.advanceTimersByTimeAsync(2_000);
    for (let i = 0; i < 6; i++) await Promise.resolve();

    // Advance 50ms -> delayed deliveryQueue drains E2 (succeeds, advancing prefix to "c-2"),
    // while Stream 2 is ALREADY dead (EOF)! Status MUST stay "reconnecting" (NOT "connected") and fallback stays armed!
    const fallbacksBeforeDrain = reconcileReasons.length;
    await vi.advanceTimersByTimeAsync(50);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(applied).toEqual([1, 2]);
    expect(appStore.state.sidecarStatus).toBe("reconnecting");

    // Advance 1500ms (still inside 4000ms backoff) -> fallback fires again because dead stream was NOT marked healthy.
    await vi.advanceTimersByTimeAsync(1_500);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(reconcileReasons.length).toBeGreaterThan(fallbacksBeforeDrain);

    // Advance remaining backoff -> Stream 3 connects from preserved prefix "c-2" and becomes "connected".
    await vi.advanceTimersByTimeAsync(3_000);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(seenCursors).toEqual(["", "c-1", "c-2"]);
    expect(appStore.state.sidecarStatus).toBe("connected");

    await sub.close();
  });

  it("preserves healthy idle connections past fallback interval and starts cleanly at attempt 1 on later EOF", async () => {
    vi.useFakeTimers();
    const appStore = createAppStore();
    const reconnects: Array<{ attempt: number; delay: number }> = [];
    const reconcileReasons: string[] = [];
    let dropFirst!: () => void;
    let connectCount = 0;

    const sub = subscribeEvents(connection, "proj-1", {}, {
      appStore,
      storeActions: appStore.actions,
      onReconnectAttempt: (attempt, delay) => reconnects.push({ attempt, delay }),
      onReconcile: async (reason) => { reconcileReasons.push(reason); },
      connect: async function* (_conn, _pid, signal) {
        connectCount += 1;
        yield { comment: "connected" };
        if (connectCount === 1) {
          await new Promise<void>((resolve) => { dropFirst = resolve; });
          return;
        }
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    await sub.ready;
    await vi.advanceTimersByTimeAsync(200_000);
    expect(appStore.state.sidecarStatus).toBe("connected");
    expect(reconnects).toEqual([]);
    expect(reconcileReasons).toEqual([]);

    dropFirst();
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(reconnects).toEqual([{ attempt: 1, delay: 2_000 }]);
    await vi.advanceTimersByTimeAsync(2_000);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(appStore.state.sidecarStatus).toBe("connected");

    await sub.close();
  });

  it("ignores resumeAfter while replaying a failed apply from a committed cursor, then allows it after recovery", async () => {
    vi.useFakeTimers();
    const appStore = createAppStore();
    const seenCursors: string[] = [];
    const applied: number[] = [];
    let e2Throws = true;

    const sub = subscribeEvents(connection, "proj-1", {
      activity: (ev) => {
        const turns = (ev as unknown as { active_turns: number }).active_turns;
        if (turns === 2 && e2Throws) {
          e2Throws = false;
          throw new Error("transient apply failure");
        }
        applied.push(turns);
      },
    }, {
      appStore,
      storeActions: appStore.actions,
      fallbackRefetchMs: 120_000,
      connect: async function* (_conn, _pid, signal, after) {
        seenCursors.push(after ?? "");
        yield { comment: "connected" };
        if (!after) {
          yield { data: activityData("ev-1", "c1", 1) };
          yield { data: activityData("ev-2", "c2", 2) };
        } else if (after === "c1") {
          yield { data: activityData("ev-2", "c2", 2) };
        }
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    // Stream 1 applies E1 (cursor c1), then E2 throws and arms the 2000ms retry backoff.
    await vi.advanceTimersByTimeAsync(50);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(applied).toEqual([1]);
    expect(seenCursors).toEqual([""]);
    expect(appStore.state.sidecarStatus).not.toBe("connected");

    // Incidental resumeAfter during the backoff wait must not start a new stream or advance past c1.
    sub.resumeAfter("c-newer");
    await vi.advanceTimersByTimeAsync(100);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(seenCursors).toEqual([""]);
    expect(appStore.state.sidecarStatus).not.toBe("connected");

    // When the backoff finishes, the retry connects from c1 and applies E2.
    await vi.advanceTimersByTimeAsync(2_000);
    for (let i = 0; i < 8; i++) await Promise.resolve();
    expect(seenCursors).toEqual(["", "c1"]);
    expect(applied).toEqual([1, 2]);
    expect(appStore.state.sidecarStatus).toBe("connected");

    // After E2 is applied and recovery has settled, resumeAfter opens a new stream from c-newer.
    sub.resumeAfter("c-newer");
    await vi.advanceTimersByTimeAsync(50);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(seenCursors).toEqual(["", "c1", "c-newer"]);

    await sub.close();
  });
});
