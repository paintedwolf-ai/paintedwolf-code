import { createSignal, flush, untrack } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { clearNotificationsOnRead } from "../notifications/clear-on-read.ts";
import { createSeenMarker } from "./seen-marker.ts";

const settle = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

type Harness = {
  setReadable: (id: string | null) => void;
  setRevision: (rev: string) => void;
  mark: ReturnType<typeof vi.fn>;
  dispose: () => void;
};

function harness(
  readableAt: string | null = "s1",
  revisionAt = "idle:1",
): Harness {
  const [readable, setReadable] = createSignal<string | null>(readableAt);
  const [revision, setRevision] = createSignal(revisionAt);
  const mark = vi.fn(() => Promise.resolve());
  const dispose = createSeenMarker({
    readable,
    revision,
    mark,
  });
  flush();
  return { setReadable, setRevision, mark, dispose };
}

describe("createSeenMarker", () => {
  it("marks the readable session once", () => {
    const h = harness();
    expect(h.mark).toHaveBeenCalledExactlyOnceWith("s1");
    h.dispose();
  });

  it("does not re-mark while nothing has changed", () => {
    const h = harness();
    h.setRevision("idle:1");
    flush();
    expect(h.mark).toHaveBeenCalledOnce();
    h.dispose();
  });

  it("re-marks when a turn lands while the person is watching", async () => {
    const h = harness();
    await settle();
    // A finish observed on screen is marked read immediately.
    h.setRevision("idle:2");
    flush();
    expect(h.mark).toHaveBeenCalledTimes(2);
    h.dispose();
  });

  it("marks nothing while no conversation is readable", () => {
    const h = harness(null);
    expect(h.mark).not.toHaveBeenCalled();
    h.setRevision("idle:2");
    flush();
    expect(h.mark).not.toHaveBeenCalled();
    h.dispose();
  });

  it("stops marking when the conversation stops being readable", () => {
    const h = harness();
    h.setReadable(null);
    h.setRevision("idle:2");
    flush();
    expect(h.mark).toHaveBeenCalledOnce();
    h.dispose();
  });

  it("marks the new session after a switch", () => {
    const h = harness();
    h.setReadable("s2");
    flush();
    expect(h.mark).toHaveBeenLastCalledWith("s2");
    h.dispose();
  });

  it("survives a failed post and re-marks on the next change", async () => {
    const [readable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("idle:1");
    const mark = vi.fn(() => Promise.reject(new Error("offline")));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    await settle();
    setRevision("idle:2");
    flush();
    expect(mark).toHaveBeenCalledTimes(2);
    dispose();
  });

  it("reports each time a session becomes readable, before its stamp posts", async () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision] = createSignal("idle:1");
    const calls: string[] = [];
    const dispose = createSeenMarker({
      readable,
      revision,
      mark: (id) => {
        calls.push(`mark:${id}`);
        return Promise.resolve();
      },
      onReadable: (id) => calls.push(`readable:${id}`),
    });
    flush();
    await settle();
    setReadable(null);
    flush();
    // Back to the same chat marks again so turns that finished while unfocused clear unread state.
    setReadable("s1");
    flush();
    await settle();
    setReadable("s2");
    flush();
    expect(calls).toEqual(["readable:s1", "mark:s1", "readable:s1", "mark:s1", "readable:s2", "mark:s2"]);
    dispose();
  });

  it("re-marks on return when the revision returned to idle while unfocused or after a failed mark", async () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("idle");
    let failNext = true;
    const mark = vi.fn(() => (failNext ? Promise.reject(new Error("offline")) : Promise.resolve()));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(1);

    // Leave focus and return after a failed mark with unchanged revision: retries on return.
    failNext = false;
    setReadable(null);
    flush();
    setReadable("s1");
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(2);

    // Leave focus, run a turn (busy -> idle), then return: marks again even though revision is idle again.
    setReadable(null);
    flush();
    setRevision("busy");
    flush();
    setRevision("idle");
    flush();
    expect(mark).toHaveBeenCalledTimes(2);
    setReadable("s1");
    flush();
    await settle();
    expect(mark).toHaveBeenCalledTimes(3);
    dispose();
  });

  it("collapses changes during a post into one trailing post", async () => {
    const [readable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("busy:1");
    const posts: Array<() => void> = [];
    const mark = vi.fn(() => new Promise<void>((resolve) => posts.push(resolve)));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    for (let n = 2; n <= 20; n++) setRevision(`busy:${n}`);
    flush();
    expect(mark).toHaveBeenCalledOnce();
    posts.shift()?.();
    await settle();
    expect(mark).toHaveBeenCalledTimes(2);
    posts.shift()?.();
    await settle();
    expect(mark).toHaveBeenCalledTimes(2);
    dispose();
  });

  it("drops the trailing post when the session is no longer readable", async () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("busy:1");
    let finish = () => {};
    const mark = vi.fn(() => new Promise<void>((resolve) => { finish = resolve; }));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    setRevision("busy:2");
    flush();
    setReadable(null);
    flush();
    finish();
    await settle();
    expect(mark).toHaveBeenCalledOnce();
    dispose();
  });

  it("does not hold one session's stamp behind another's", () => {
    const [readable, setReadable] = createSignal<string | null>("s1");
    const [revision] = createSignal("idle:1");
    const mark = vi.fn(() => new Promise<void>(() => {}));
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    setReadable("s2");
    flush();
    expect(mark.mock.calls).toEqual([["s1"], ["s2"]]);
    dispose();
  });

  it("stops marking after dispose", () => {
    const h = harness();
    h.dispose();
    h.setRevision("idle:2");
    flush();
    expect(h.mark).toHaveBeenCalledOnce();
  });

  it("releases a synchronously failed stamp for the next revision", async () => {
    const [readable] = createSignal<string | null>("s1");
    const [revision, setRevision] = createSignal("idle:1");
    const mark = vi.fn((): Promise<void> => {
      throw new Error("gone");
    });
    const dispose = createSeenMarker({ readable, revision, mark });
    flush();
    await settle();
    setRevision("idle:2");
    flush();
    expect(mark).toHaveBeenCalledTimes(2);
    dispose();
  });

  it("satisfies I11 and I15 over generated timelines of messages, focus, switches, statuses, and slow/failing stamps", async () => {
    const sessions = ["s1", "s2", "s3"] as const;
    const statuses = ["idle", "working", "waiting"] as const;
    type Status = (typeof statuses)[number];

    function mulberry32(seed: number): () => number {
      let state = seed >>> 0;
      return () => {
        state = (state + 0x6d2b79f5) >>> 0;
        let t = Math.imul(state ^ (state >>> 15), 1 | state);
        t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
        return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
      };
    }

    for (let seed = 1; seed <= 60; seed++) {
      const rand = mulberry32(seed * 9973);
      let focusedVal = rand() < 0.5;
      let activeVal: string | null =
        rand() < 0.75 ? sessions[Math.floor(rand() * sessions.length)]! : null;
      const statusVal: Record<string, Status> = { s1: "idle", s2: "idle", s3: "idle" };

      const [focused, setFocused] = createSignal(focusedVal);
      const [active, setActive] = createSignal<string | null>(activeVal);
      const [statusMap, setStatusMap] = createSignal<Record<string, Status>>({ ...statusVal });
      const watermarks: Record<string, number> = { s1: 0, s2: 0, s3: 0 };

      const currentReadable = () => (focusedVal ? activeVal : null);
      const readable = () => (focused() ? active() : null);
      const revision = () => {
        const sid = active();
        return sid ? (statusMap()[sid] ?? "") : "";
      };

      let step = 0;
      const stampsBySession: Record<string, number> = { s1: 0, s2: 0, s3: 0 };
      const becameReadableBySession: Record<string, number> = { s1: 0, s2: 0, s3: 0 };
      const statusChangesWhileReadable: Record<string, number> = { s1: 0, s2: 0, s3: 0 };
      const lastStampStep: Record<string, number> = { s1: -1, s2: -1, s3: -1 };
      const inFlightBySession: Record<string, number> = { s1: 0, s2: 0, s3: 0 };
      const unreadableFinishActive: Record<string, boolean> = { s1: false, s2: false, s3: false };
      let pendingFinishWhileReadable: { session: string; step: number } | null = null;
      let totalIssuedMarks = 0;
      let totalSucceededMarks = 0;
      let totalCancels = 0;
      const issuedMarksPerSession: Record<string, number> = { s1: 0, s2: 0, s3: 0 };
      const cancelsPerSession: Record<string, number> = { s1: 0, s2: 0, s3: 0 };

      type Deferred = { sessionId: string; finish: (ok: boolean) => void };
      const pendingRequests: Deferred[] = [];

      const cancelImpl = async (sessionIds: readonly string[]) => {
        for (const sid of sessionIds) {
          totalCancels++;
          cancelsPerSession[sid] = (cancelsPerSession[sid] ?? 0) + 1;
          // I15: every notification cancel accompanies an issued readable stamp request.
          expect(cancelsPerSession[sid]).toBeLessThanOrEqual(issuedMarksPerSession[sid] ?? 0);
        }
      };

      const rawMark = (sessionId: string): Promise<void> => {
        // I15: every stamp request is issued while its session is readable.
        expect(untrack(readable)).toBe(sessionId);
        // I15: a finish after leaving is never followed by a stamp until readable again.
        expect(unreadableFinishActive[sessionId]).toBe(false);

        totalIssuedMarks++;
        stampsBySession[sessionId] = (stampsBySession[sessionId] ?? 0) + 1;
        issuedMarksPerSession[sessionId] = (issuedMarksPerSession[sessionId] ?? 0) + 1;
        lastStampStep[sessionId] = step;

        const mode = rand();
        if (mode < 0.1) {
          throw new Error("sync-fail");
        }
        if (mode < 0.25) {
          return Promise.reject(new Error("async-fail"));
        }
        if (mode < 0.65) {
          inFlightBySession[sessionId] = (inFlightBySession[sessionId] ?? 0) + 1;
          return new Promise<void>((resolve, reject) => {
            pendingRequests.push({
              sessionId,
              finish: (ok) => {
                inFlightBySession[sessionId] = Math.max(0, (inFlightBySession[sessionId] ?? 1) - 1);
                if (ok) {
                  totalSucceededMarks++;
                  resolve();
                } else {
                  reject(new Error("slow-fail"));
                }
              },
            });
          });
        }
        totalSucceededMarks++;
        return Promise.resolve();
      };

      let prevReadable = currentReadable();
      if (prevReadable) becameReadableBySession[prevReadable]!++;

      const dispose = createSeenMarker({
        readable,
        revision,
        mark: clearNotificationsOnRead(rawMark, cancelImpl),
      });
      flush();

      const syncReadableAccounting = () => {
        const cur = currentReadable();
        if (cur !== prevReadable) {
          if (cur) {
            becameReadableBySession[cur]!++;
            unreadableFinishActive[cur] = false;
          }
          if (pendingFinishWhileReadable && cur !== pendingFinishWhileReadable.session) {
            pendingFinishWhileReadable = null;
          }
          prevReadable = cur;
        }
      };

      for (step = 1; step <= 80; step++) {
        const roll = rand();
        if (roll < 0.3) {
          // Message arrival: watermark advances, status unchanged.
          const target = sessions[Math.floor(rand() * sessions.length)]!;
          const stampsBefore = totalIssuedMarks;
          watermarks[target]!++;
          flush();
          // I11: message arrivals alone cause zero stamps.
          expect(totalIssuedMarks).toBe(stampsBefore);
        } else if (roll < 0.45) {
          // Focus change.
          focusedVal = !focusedVal;
          setFocused(focusedVal);
          syncReadableAccounting();
          flush();
        } else if (roll < 0.6) {
          // Session switch.
          activeVal = rand() < 0.85 ? sessions[Math.floor(rand() * sessions.length)]! : null;
          setActive(activeVal);
          syncReadableAccounting();
          flush();
        } else if (roll < 0.8) {
          // Status change.
          const target = sessions[Math.floor(rand() * sessions.length)]!;
          const curStatus = statusVal[target]!;
          const nextStatus = statuses[Math.floor(rand() * statuses.length)]!;
          if (nextStatus !== curStatus) {
            const isReadableNow = currentReadable() === target;
            if (isReadableNow) {
              statusChangesWhileReadable[target]!++;
            }
            if (curStatus === "working" && nextStatus === "idle") {
              if (isReadableNow) {
                pendingFinishWhileReadable = { session: target, step };
              } else {
                unreadableFinishActive[target] = true;
              }
            }
            statusVal[target] = nextStatus;
            setStatusMap({ ...statusVal });
            flush();
          }
        } else if (pendingRequests.length > 0) {
          // Complete one slow request (either succeed or fail).
          const idx = Math.floor(rand() * pendingRequests.length);
          const [req] = pendingRequests.splice(idx, 1);
          req!.finish(rand() < 0.7);
          await settle();
        }

        // I11: if a finish occurred while readable and stayed readable until no stamp is in flight,
        // a stamp issued at or after that finish has been sent.
        if (
          pendingFinishWhileReadable &&
          currentReadable() === pendingFinishWhileReadable.session &&
          (inFlightBySession[pendingFinishWhileReadable.session] ?? 0) === 0
        ) {
          await settle();
          if (
            pendingFinishWhileReadable &&
            currentReadable() === pendingFinishWhileReadable.session &&
            (inFlightBySession[pendingFinishWhileReadable.session] ?? 0) === 0
          ) {
            expect(lastStampStep[pendingFinishWhileReadable.session]).toBeGreaterThanOrEqual(
              pendingFinishWhileReadable.step,
            );
            pendingFinishWhileReadable = null;
          }
        }
      }

      // Drain remaining slow requests so final cancel & finish assertions settle cleanly.
      while (pendingRequests.length > 0) {
        const req = pendingRequests.shift()!;
        req.finish(true);
        await settle();
      }
      await settle();
      if (pendingFinishWhileReadable && currentReadable() === pendingFinishWhileReadable.session) {
        expect(lastStampStep[pendingFinishWhileReadable.session]).toBeGreaterThanOrEqual(
          pendingFinishWhileReadable.step,
        );
      }

      // I11: stamps per session bounded by becoming readable + status changes while readable.
      for (const sid of sessions) {
        expect(stampsBySession[sid]).toBeLessThanOrEqual(
          becameReadableBySession[sid]! + statusChangesWhileReadable[sid]!,
        );
      }
      // I15: notification cancels only accompany successful readable stamps.
      expect(totalCancels).toBe(totalSucceededMarks);

      dispose();
    }
  });
});
