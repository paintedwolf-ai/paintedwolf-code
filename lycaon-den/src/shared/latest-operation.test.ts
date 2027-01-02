import { describe, expect, it } from "vitest";
import {
  KeyedLatestOperation,
  KeyedOperationScope,
  LatestOperation,
  OperationScope,
  type OperationToken,
} from "./latest-operation.ts";

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (reason?: unknown) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

/** Deterministic PRNG so property runs are reproducible. */
function mulberry32(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

interface TargetState {
  clientId: string;
  projectId: string;
}

const sameTarget = (a: TargetState, b: TargetState): boolean =>
  a.clientId === b.clientId && a.projectId === b.projectId;

describe("latest-operation guards", () => {
  it("property: random interleavings never let a dead token mutate state and preserve live scope siblings", async () => {
    for (let seed = 1; seed <= 40; seed += 1) {
      const rand = mulberry32(seed);
      const targets: TargetState[] = [
        { clientId: "c1", projectId: "p1" },
        { clientId: "c1", projectId: "p2" },
        { clientId: "c2", projectId: "p1" },
      ];
      let liveTarget: TargetState = { ...targets[0]! };
      const targetBinding = {
        current: () => ({ ...liveTarget }),
        equals: sameTarget,
      };

      const scope = new OperationScope(targetBinding);
      const latest = new LatestOperation(targetBinding);
      const keyedScope = new KeyedOperationScope<string, TargetState>(() => targetBinding);
      const keyedLatest = new KeyedLatestOperation<string, TargetState>(() => targetBinding);

      interface TrackedEntry {
        id: number;
        kind: "scope" | "latest" | "keyedScope" | "keyedLatest";
        key?: string;
        token: OperationToken;
        capturedTarget: TargetState;
        epochAtStart: number;
        aliveInModel: boolean;
        settled: boolean;
        work: Deferred<number>;
        runPromise: Promise<number | undefined>;
        mutated: boolean;
      }

      const entries: TrackedEntry[] = [];
      let nextId = 1;
      let scopeEpoch = 0;
      let latestEpoch = 0;
      const keyedScopeEpoch = new Map<string, number>();
      const keyedLatestEpoch = new Map<string, number>();
      const keys = ["alpha", "beta", "gamma"];

      const modelExpectsLive = (entry: TrackedEntry): boolean => {
        if (!entry.aliveInModel) return false;
        if (!sameTarget(entry.capturedTarget, liveTarget)) return false;
        if (entry.kind === "scope") return entry.epochAtStart === scopeEpoch;
        if (entry.kind === "latest") return entry.epochAtStart === latestEpoch;
        if (entry.kind === "keyedScope") {
          return entry.epochAtStart === (keyedScopeEpoch.get(entry.key!) ?? 0);
        }
        return entry.epochAtStart === (keyedLatestEpoch.get(entry.key!) ?? 0);
      };

      const checkAllInvariants = () => {
        for (const entry of entries) {
          if (entry.aliveInModel) {
            expect(entry.token.isCurrent()).toBe(modelExpectsLive(entry));
          } else {
            expect(() => entry.token.isCurrent()).toThrow();
          }
        }
        const scopeAlive = entries.some(
          (e) => e.kind === "scope" && e.aliveInModel && e.epochAtStart === scopeEpoch,
        );
        expect(scope.inFlight()).toBe(scopeAlive);

        const latestAlive = entries.some(
          (e) => e.kind === "latest" && e.aliveInModel && e.epochAtStart === latestEpoch,
        );
        expect(latest.inFlight()).toBe(latestAlive);

        for (const key of keys) {
          const ksAlive = entries.some(
            (e) =>
              e.kind === "keyedScope" &&
              e.key === key &&
              e.aliveInModel &&
              e.epochAtStart === (keyedScopeEpoch.get(key) ?? 0),
          );
          expect(keyedScope.inFlight(key)).toBe(ksAlive);

          const klAlive = entries.some(
            (e) =>
              e.kind === "keyedLatest" &&
              e.key === key &&
              e.aliveInModel &&
              e.epochAtStart === (keyedLatestEpoch.get(key) ?? 0),
          );
          expect(keyedLatest.inFlight(key)).toBe(klAlive);
        }

        const liveKsKeys = keys.filter((k) => keyedScope.inFlight(k)).length;
        expect(keyedScope.size).toBe(liveKsKeys);
        const liveKlKeys = keys.filter((k) => keyedLatest.inFlight(k)).length;
        expect(keyedLatest.size).toBe(liveKlKeys);
      };

      for (let step = 0; step < 60; step += 1) {
        const roll = rand();
        if (roll < 0.35) {
          const kindRoll = rand();
          const id = nextId++;
          const capturedTarget = { ...liveTarget };
          const work = deferred<number>();
          let kind: TrackedEntry["kind"];
          let key: string | undefined;
          let token: OperationToken;
          let epochAtStart: number;

          if (kindRoll < 0.25) {
            kind = "scope";
            token = scope.capture();
            epochAtStart = scopeEpoch;
          } else if (kindRoll < 0.5) {
            kind = "latest";
            latestEpoch += 1;
            token = latest.begin();
            epochAtStart = latestEpoch;
          } else if (kindRoll < 0.75) {
            kind = "keyedScope";
            key = keys[Math.floor(rand() * keys.length)]!;
            token = keyedScope.capture(key);
            epochAtStart = keyedScopeEpoch.get(key) ?? 0;
          } else {
            kind = "keyedLatest";
            key = keys[Math.floor(rand() * keys.length)]!;
            const nextEpoch = (keyedLatestEpoch.get(key) ?? 0) + 1;
            keyedLatestEpoch.set(key, nextEpoch);
            token = keyedLatest.begin(key);
            epochAtStart = nextEpoch;
          }

          const entry: TrackedEntry = {
            id,
            kind,
            key,
            token,
            capturedTarget,
            epochAtStart,
            aliveInModel: true,
            settled: false,
            work,
            runPromise: Promise.resolve(undefined),
            mutated: false,
          };

          entry.runPromise = work.promise
            .then((value) => {
              if (!entry.token.isCurrent()) return undefined;
              expect(modelExpectsLive(entry)).toBe(true);
              entry.mutated = true;
              return value;
            })
            .catch(() => {
              if (entry.token.isCurrent()) {
                expect(modelExpectsLive(entry)).toBe(true);
                entry.mutated = true;
              }
              return undefined;
            })
            .finally(() => {
              const wasLive = modelExpectsLive(entry);
              const finishedCurrent = entry.token.finish();
              expect(finishedCurrent).toBe(wasLive);
              entry.aliveInModel = false;
            });

          entries.push(entry);
        } else if (roll < 0.65) {
          const pending = entries.filter((e) => !e.settled);
          if (pending.length > 0) {
            const pick = pending[Math.floor(rand() * pending.length)]!;
            pick.settled = true;
            const expectedMutate = modelExpectsLive(pick);
            if (rand() < 0.5) {
              pick.work.resolve(pick.id);
            } else {
              pick.work.reject(new Error(`fail-${pick.id}`));
            }
            await pick.runPromise;
            expect(pick.mutated).toBe(expectedMutate);
            // Finishing a dead or already-finished token is a no-op.
            expect(pick.token.finish()).toBe(false);
          }
        } else if (roll < 0.82) {
          // Mutate target: sometimes logical change, sometimes object clone with same logical target.
          if (rand() < 0.35) {
            liveTarget = { ...liveTarget };
          } else {
            liveTarget = { ...targets[Math.floor(rand() * targets.length)]! };
          }
        } else {
          const invRoll = rand();
          if (invRoll < 0.25) {
            scopeEpoch += 1;
            scope.invalidate();
          } else if (invRoll < 0.5) {
            latestEpoch += 1;
            latest.invalidate();
          } else if (invRoll < 0.75) {
            const key = keys[Math.floor(rand() * keys.length)]!;
            keyedScopeEpoch.set(key, (keyedScopeEpoch.get(key) ?? 0) + 1);
            keyedScope.invalidate(key);
          } else {
            const key = keys[Math.floor(rand() * keys.length)]!;
            keyedLatestEpoch.set(key, (keyedLatestEpoch.get(key) ?? 0) + 1);
            keyedLatest.invalidate(key);
          }
        }

        checkAllInvariants();
      }

      // Settle remaining pending operations and verify all maps drain cleanly.
      for (const entry of entries) {
        if (!entry.settled) {
          entry.settled = true;
          entry.work.resolve(entry.id);
          await entry.runPromise;
        }
      }
      checkAllInvariants();
      expect(scope.inFlight()).toBe(false);
      expect(latest.inFlight()).toBe(false);
      expect(keyedScope.size).toBe(0);
      expect(keyedLatest.size).toBe(0);
    }
  });

  it("runRead gates success, failure, and cleanup uniformly without clobbering a newer start", async () => {
    const ops = new LatestOperation();
    const first = deferred<string>();
    const second = deferred<string>();
    const events: string[] = [];

    const p1 = ops.runRead(() => first.promise, {
      onSuccess: (v) => events.push(`ok:${v}`),
      onError: () => events.push("err:first"),
      onFinally: () => events.push("fin:first"),
    });
    const p2 = ops.runRead(() => second.promise, {
      onSuccess: (v) => events.push(`ok:${v}`),
      onError: () => events.push("err:second"),
      onFinally: () => events.push("fin:second"),
    });

    first.reject(new Error("late failure"));
    await p1;
    expect(events).toEqual([]);
    expect(ops.inFlight()).toBe(true);

    second.resolve("fresh");
    await p2;
    expect(events).toEqual(["ok:fresh", "fin:second"]);
    expect(ops.inFlight()).toBe(false);
  });

  it("rejects isCurrent() after finish() and runs finish(onCurrent) only when still current", () => {
    let target = { clientId: "c1", projectId: "p1" };
    const op = new LatestOperation({
      current: () => target,
      equals: sameTarget,
    });

    const live = op.begin();
    let liveCleanup = 0;
    expect(live.finish(() => { liveCleanup += 1; })).toBe(true);
    expect(liveCleanup).toBe(1);
    expect(() => live.isCurrent()).toThrow();
    expect(live.finish(() => { liveCleanup += 1; })).toBe(false);
    expect(liveCleanup).toBe(1);

    const invalidated = op.begin();
    op.invalidate();
    let invalidatedCleanup = 0;
    expect(invalidated.finish(() => { invalidatedCleanup += 1; })).toBe(false);
    expect(invalidatedCleanup).toBe(0);
    expect(() => invalidated.isCurrent()).toThrow();

    const mismatched = op.begin();
    target = { clientId: "c1", projectId: "p2" };
    let mismatchedCleanup = 0;
    expect(mismatched.finish(() => { mismatchedCleanup += 1; })).toBe(false);
    expect(mismatchedCleanup).toBe(0);
    expect(() => mismatched.isCurrent()).toThrow();
  });
});
