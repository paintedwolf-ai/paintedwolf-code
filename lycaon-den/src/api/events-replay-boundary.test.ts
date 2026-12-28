// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("../platform/connection/client-identity.ts", () => ({
  clientIdentity: () => "client-1",
  prepareClientIdentity: async () => "client-1",
}));

import { subscribeEvents } from "./events.ts";
import { LycaonApiError } from "./http.ts";

describe("post-boundary replay recovery", () => {
  const connection = { baseUrl: "http://127.0.0.1:8787", apiToken: "stream-token" };

  afterEach(() => {
    vi.useRealTimers();
  });

  it("runs a fresh post-boundary recovery after an in-flight fallback before advancing afterCursor, and handles repeated boundaries", async () => {
    vi.useFakeTimers();
    const reasons: string[] = [];
    const seenCursors: string[] = [];
    let resolveFallback!: () => void;
    let resolvePostBoundary!: () => void;
    let connectCount = 0;

    const sub = subscribeEvents(connection, "proj-1", {}, {
      fallbackRefetchMs: 1_000,
      onReconcile: (reason) => {
        reasons.push(reason);
        if (reasons.length === 1) {
          return new Promise<void>((resolve) => { resolveFallback = resolve; });
        }
        if (reasons.length === 2) {
          return new Promise<void>((resolve) => { resolvePostBoundary = resolve; });
        }
        return Promise.resolve();
      },
      connect: async function* (_conn, _pid, signal, after) {
        connectCount += 1;
        seenCursors.push(after ?? "");
        if (connectCount === 1) throw new Error("initial drop");
        if (connectCount === 2) {
          throw new LycaonApiError("expired-1", 409, "event_replay_unavailable", {
            details: { event_cursor: "c-boundary-1" },
          });
        }
        if (connectCount === 3) {
          throw new LycaonApiError("expired-2", 409, "event_replay_unavailable", {
            details: { event_cursor: "c-boundary-2" },
          });
        }
        yield { comment: "connected" };
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    for (let i = 0; i < 6; i++) await Promise.resolve();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(reasons).toEqual(["disconnected"]);

    await vi.advanceTimersByTimeAsync(1_000);
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(connectCount).toBe(2);

    resolveFallback();
    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(reasons).toEqual(["disconnected", "replay_unavailable"]);
    expect(connectCount).toBe(2);

    resolvePostBoundary();
    for (let i = 0; i < 12; i++) await Promise.resolve();
    expect(reasons).toEqual(["disconnected", "replay_unavailable", "replay_unavailable"]);
    expect(seenCursors).toEqual(["", "", "c-boundary-1", "c-boundary-2"]);

    await sub.close();
  });

  it("ignores stale replay-boundary recovery completion after restart or close", async () => {
    vi.useFakeTimers();
    const reasons: string[] = [];
    const seenCursors: string[] = [];
    let resolveRecovery!: () => void;
    let connectCount = 0;

    const sub = subscribeEvents(connection, "proj-1", {}, {
      fallbackRefetchMs: 120_000,
      onReconcile: (reason) => {
        reasons.push(reason);
        return new Promise<void>((resolve) => { resolveRecovery = resolve; });
      },
      connect: async function* (_conn, _pid, signal, after) {
        connectCount += 1;
        seenCursors.push(after ?? "");
        if (connectCount === 1) {
          throw new LycaonApiError("expired", 409, "event_replay_unavailable", {
            details: { event_cursor: "c-stale-boundary" },
          });
        }
        yield { comment: "connected" };
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      },
    });

    for (let i = 0; i < 6; i++) await Promise.resolve();
    expect(reasons).toEqual(["replay_unavailable"]);

    sub.resumeAfter("c-authoritative");
    for (let i = 0; i < 6; i++) await Promise.resolve();
    resolveRecovery();
    for (let i = 0; i < 10; i++) await Promise.resolve();

    expect(seenCursors).toEqual(["", "c-authoritative"]);
    await sub.close();
  });

  it.each(["close", "restart"] as const)(
    "guards replay-boundary recovery rejection after %s before onError or backoff and schedules no new timer",
    async (action) => {
      vi.useFakeTimers();
      let rejectRecovery!: (err: Error) => void;
      const errors: unknown[] = [];
      const reconnects: Array<{ attempt: number; delay: number }> = [];
      let connectCount = 0;

      const sub = subscribeEvents(connection, "proj-1", {}, {
        fallbackRefetchMs: 120_000,
        onError: (err) => errors.push(err),
        onReconnectAttempt: (attempt, delay) => reconnects.push({ attempt, delay }),
        onReconcile: () => new Promise<void>((_resolve, reject) => { rejectRecovery = reject; }),
        connect: async function* (_conn, _pid, signal) {
          connectCount += 1;
          if (connectCount === 1) {
            throw new LycaonApiError("expired", 409, "event_replay_unavailable", {
              details: { event_cursor: "c-expired-boundary" },
            });
          }
          yield { comment: "connected" };
          await new Promise<void>((resolve) => {
            if (signal.aborted) resolve();
            else signal.addEventListener("abort", () => resolve(), { once: true });
          });
        },
      });

      for (let i = 0; i < 6; i++) await Promise.resolve();
      expect(connectCount).toBe(1);

      let closing: Promise<void> | undefined;
      if (action === "close") {
        closing = sub.close();
      } else {
        sub.resumeAfter("c-newer");
      }
      for (let i = 0; i < 6; i++) await Promise.resolve();

      // Reject the superseded 409 recovery AFTER close/restart.
      rejectRecovery(new Error("stale recovery rejection"));
      for (let i = 0; i < 10; i++) await Promise.resolve();

      expect(errors).toEqual([]);
      expect(reconnects).toEqual([]);
      if (action === "close") {
        // close() settles promptly without waiting on any newly registered backoff timer.
        expect(vi.getTimerCount()).toBe(0);
        await closing;
      } else {
        await sub.close();
      }
    },
  );
});
