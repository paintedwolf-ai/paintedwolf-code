import { describe, expect, it, vi } from "vitest";
import type { EventScope, EventTopic, ProgressDigest, Session, SessionBootstrap } from "../../api/types.ts";
import { SESSION_PROJECTION_COALESCE_MS } from "../../chat/session/session-invalidation.ts";
import {
  createFixtureApp,
  createLycaonClient,
  installConnectionFixtureCleanup,
  lastSubscribeHandlers,
  lastSubscribeOptions,
  loadModule,
  reconcileActiveScope,
} from "./app-connection-test-fixture.ts";

installConnectionFixtureCleanup();

function mulberry32(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = Math.imul(state ^ (state >>> 15), 1 | state);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function makeSession(id: string, rootSessionId: string): Session {
  return {
    mode: "agent",
    started: true,
    root_session_id: rootSessionId,
    id,
    owner_person_id: "00000000-0000-4000-8000-000000000002",
    project_id: "proj-1",
    workspace_path: "/tmp/p",
    posture: "build",
    status: "idle",
    created_at: "2026-01-01T00:00:00Z",
    activity_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  };
}

function makeProgress(revision: number): ProgressDigest {
  return {
    revision,
    steps: [{ state: "done", label: `step-${revision}` }],
  };
}

function makeBootstrap(session: Session, progressRevision: number): SessionBootstrap {
  return {
    event_cursor: `cursor-${progressRevision}`,
    session,
    transcript: {
      messages: [],
      turn_clocks: {},
      turn_loads: {},
      watermark: 0,
    },
    progress: makeProgress(progressRevision),
    turn_clock: { session_id: session.id, active_ms: 0, work_ms: 0, running: false },
    findings: { findings: [], revision: 0 },
    queue: { revision: 0, hold: false, sending: false, queue_items: [] },
    coordinator: {},
    background_outputs: [],
    previews: [],
    workers: [],
    checkpoints: [],
  };
}

async function flushCoalesceWindow(): Promise<void> {
  await vi.advanceTimersByTimeAsync(SESSION_PROJECTION_COALESCE_MS + 10);
  await Promise.resolve();
  await Promise.resolve();
}

type ProgressHandler = (event: { revision: number }, scope: EventScope) => void;

function emitProgressHandler(revision: number, scope: EventScope): void {
  const handlers = lastSubscribeHandlers as { progress?: ProgressHandler } | undefined;
  handlers?.progress?.({ revision }, scope);
}

describe("TF04 refetch invariants (I9, I10)", () => {
  it("I9: progress reads follow revisions in root and child views with covering responses", async () => {
    vi.useFakeTimers();
    try {
      const { TOPIC_STORE_INVALIDATION } = await vi.importActual<typeof import("../../api/events.ts")>(
        "../../api/events.ts",
      );
      const nonProgressTopics: readonly EventTopic[] = [
        "session",
        "llm",
        "workflow",
        "grounding",
        "checkpoint",
        "message",
        "turn_clock",
        "activity",
      ];

      for (let seed = 1; seed <= 30; seed++) {
        const rand = mulberry32(seed * 7919);
        const isChild = seed % 2 === 0;
        const rootId = `root-${seed}`;
        const viewId = isChild ? `child-${seed}` : rootId;
        const otherRootId = `other-root-${seed}`;
        const initialRev = Math.floor(rand() * 4);

        let highestSeenRootRev = initialRev;
        let strictIncreases = 0;
        let readCalls = 0;
        const readSessionIds: string[] = [];

        const appStore = createFixtureApp();
        const getSessionProgress = vi.fn(async (sid: string) => {
          readCalls += 1;
          readSessionIds.push(sid);
          const appliedBefore = appStore.state.progress?.revision ?? 0;
          expect(appliedBefore).toBeLessThan(highestSeenRootRev);
          // Covering response may already be ahead of the event stream.
          const ahead = Math.floor(rand() * 3);
          return makeProgress(highestSeenRootRev + ahead);
        });
        createLycaonClient.mockReturnValue({
          listProjects: vi.fn(async () => []),
          getSessionProgress,
          listWorkflowRuns: vi.fn(async () => []),
          listWorkflowCatalog: vi.fn(async () => []),
        });

        const mod = await loadModule();
        await mod.connectAppBackend(appStore);
        mod.subscribeProjectEvents(appStore, "proj-1");
        appStore.actions.installSessionBootstrap(
          makeBootstrap(makeSession(viewId, rootId), initialRev),
        );

        let streamRev = initialRev;
        const eventCount = 24;
        for (let i = 0; i < eventCount; i++) {
          const roll = rand();
          if (roll < 0.35) {
            // Progress event for this session's root (duplicate, older, or newer).
            const delta = rand() < 0.65 ? 1 + Math.floor(rand() * 2) : rand() < 0.5 ? 0 : -1;
            const rev = Math.max(0, streamRev + delta);
            streamRev = Math.max(streamRev, rev);
            const appliedNow = appStore.state.progress?.revision ?? 0;
            if (rev > highestSeenRootRev) {
              highestSeenRootRev = rev;
              if (rev > appliedNow) strictIncreases += 1;
            }
            const scope: EventScope = { kind: "session", project_id: "proj-1", session_id: rootId };
            emitProgressHandler(rev, scope);
            lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], scope);
          } else if (roll < 0.5) {
            // Progress event for another tree must create no debt.
            const scope: EventScope = { kind: "session", project_id: "proj-1", session_id: otherRootId };
            emitProgressHandler(streamRev + 10, scope);
            lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], scope);
          } else {
            // Unrelated routed events (including session/llm/workflow/grounding/checkpoint).
            const topic = nonProgressTopics[Math.floor(rand() * nonProgressTopics.length)]!;
            const scope: EventScope = rand() < 0.2
              ? { kind: "device" }
              : { kind: "session", project_id: "proj-1", session_id: rand() < 0.5 ? viewId : otherRootId };
            lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION[topic]], scope);
          }

          if (rand() < 0.65) {
            await flushCoalesceWindow();
          }
        }

        await flushCoalesceWindow();

        expect(appStore.state.progress?.revision ?? 0).toBeGreaterThanOrEqual(highestSeenRootRev);
        expect(readCalls).toBeLessThanOrEqual(strictIncreases);
        for (const sid of readSessionIds) {
          expect(sid).toBe(viewId);
        }

        // Once covered, a burst of unrelated events causes zero further reads.
        const callsAfterCovered = readCalls;
        for (const topic of nonProgressTopics) {
          lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION[topic]], {
            kind: "session",
            project_id: "proj-1",
            session_id: viewId,
          });
        }
        emitProgressHandler(appStore.state.progress?.revision ?? 0, {
          kind: "session",
          project_id: "proj-1",
          session_id: rootId,
        });
        emitProgressHandler((appStore.state.progress?.revision ?? 0) + 5, {
          kind: "session",
          project_id: "proj-1",
          session_id: otherRootId,
        });
        await flushCoalesceWindow();
        expect(readCalls).toBe(callsAfterCovered);
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("I9: failed and stale reads leave debt for the next routed event; other-tree events create no debt", async () => {
    vi.useFakeTimers();
    try {
      const { TOPIC_STORE_INVALIDATION } = await vi.importActual<typeof import("../../api/events.ts")>(
        "../../api/events.ts",
      );

      for (let seed = 1; seed <= 30; seed++) {
        const rand = mulberry32(seed * 104729);
        const isChild = seed % 2 === 1;
        const rootId = `root-retry-${seed}`;
        const viewId = isChild ? `child-retry-${seed}` : rootId;
        const otherRootId = `other-tree-${seed}`;

        let highestSeenRootRev = 1;
        let nextBehavior: "fail" | "stale" | "cover" | "ahead" = "fail";

        const appStore = createFixtureApp();
        const getSessionProgress = vi.fn(async (sid: string) => {
          expect(sid).toBe(viewId);
          const appliedBefore = appStore.state.progress?.revision ?? 0;
          expect(appliedBefore).toBeLessThan(highestSeenRootRev);
          if (nextBehavior === "fail") {
            throw new Error("transient read failure");
          }
          if (nextBehavior === "stale") {
            return makeProgress(appliedBefore);
          }
          if (nextBehavior === "ahead") {
            return makeProgress(highestSeenRootRev + 2);
          }
          return makeProgress(highestSeenRootRev);
        });

        createLycaonClient.mockReturnValue({
          listProjects: vi.fn(async () => []),
          getSessionProgress,
        });

        const mod = await loadModule();
        await mod.connectAppBackend(appStore);
        mod.subscribeProjectEvents(appStore, "proj-1");
        appStore.actions.installSessionBootstrap(
          makeBootstrap(makeSession(viewId, rootId), 1),
        );

        // 1. Other-tree progress event with NO existing debt creates no debt and zero reads.
        emitProgressHandler(99, { kind: "session", project_id: "proj-1", session_id: otherRootId });
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
          kind: "session",
          project_id: "proj-1",
          session_id: otherRootId,
        });
        await flushCoalesceWindow();
        expect(getSessionProgress).toHaveBeenCalledTimes(0);

        // 2. Root progress event raises owed revision; first read fails.
        highestSeenRootRev = 2;
        nextBehavior = "fail";
        emitProgressHandler(2, { kind: "session", project_id: "proj-1", session_id: rootId });
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
          kind: "session",
          project_id: "proj-1",
          session_id: rootId,
        });
        await flushCoalesceWindow();
        expect(getSessionProgress).toHaveBeenCalledTimes(1);
        expect(appStore.state.progress?.revision).toBe(1);

        // 3. Next routed event (even an other-tree event) retries existing debt; read returns STALE rev 1.
        nextBehavior = "stale";
        emitProgressHandler(50, { kind: "session", project_id: "proj-1", session_id: otherRootId });
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
          kind: "session",
          project_id: "proj-1",
          session_id: otherRootId,
        });
        await flushCoalesceWindow();
        expect(getSessionProgress).toHaveBeenCalledTimes(2);
        expect(appStore.state.progress?.revision).toBe(1);

        // 4. Stale success still leaves debt; next routed event retries and gets an AHEAD covering response (rev 4).
        nextBehavior = rand() < 0.5 ? "ahead" : "cover";
        const expectedApplied = nextBehavior === "ahead" ? 4 : 2;
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.session], {
          kind: "session",
          project_id: "proj-1",
          session_id: viewId,
        });
        await flushCoalesceWindow();
        expect(getSessionProgress).toHaveBeenCalledTimes(3);
        expect(appStore.state.progress?.revision).toBe(expectedApplied);

        // 5. Covering response ahead of event stream: event at rev 3 (<= applied 4) causes ZERO reads.
        if (expectedApplied > 2) {
          emitProgressHandler(3, { kind: "session", project_id: "proj-1", session_id: rootId });
          lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
            kind: "session",
            project_id: "proj-1",
            session_id: rootId,
          });
          await flushCoalesceWindow();
          expect(getSessionProgress).toHaveBeenCalledTimes(3);
        }

        // 6. Another other-tree event now that debt is cleared causes ZERO reads.
        emitProgressHandler(100, { kind: "session", project_id: "proj-1", session_id: otherRootId });
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
          kind: "session",
          project_id: "proj-1",
          session_id: otherRootId,
        });
        await flushCoalesceWindow();
        expect(getSessionProgress).toHaveBeenCalledTimes(3);
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("I9: view changes with a read in flight reset debt and isolate the new view", async () => {
    vi.useFakeTimers();
    try {
      const { TOPIC_STORE_INVALIDATION } = await vi.importActual<typeof import("../../api/events.ts")>(
        "../../api/events.ts",
      );

      for (const nextViewHasDebt of [false, true]) {
        let resolveFirst!: (digest: ProgressDigest) => void;
        const getSessionProgress = vi
          .fn<(sid: string) => Promise<ProgressDigest>>()
          .mockImplementationOnce(() => new Promise((resolve) => { resolveFirst = resolve; }))
          .mockImplementation(async () => makeProgress(2));

        createLycaonClient.mockReturnValue({
          listProjects: vi.fn(async () => []),
          getSessionProgress,
        });

        const appStore = createFixtureApp();
        const mod = await loadModule();
        await mod.connectAppBackend(appStore);
        mod.subscribeProjectEvents(appStore, "proj-1");

        // View A starts a progress read.
        appStore.actions.installSessionBootstrap(makeBootstrap(makeSession("child-a", "root-a"), 1));
        emitProgressHandler(5, { kind: "session", project_id: "proj-1", session_id: "root-a" });
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
          kind: "session",
          project_id: "proj-1",
          session_id: "root-a",
        });
        await flushCoalesceWindow();
        expect(getSessionProgress).toHaveBeenCalledTimes(1);
        expect(getSessionProgress).toHaveBeenCalledWith("child-a");

        // Switch to View B while View A's read is still in flight.
        appStore.actions.installSessionBootstrap(makeBootstrap(makeSession("session-b", "session-b"), 1));

        if (nextViewHasDebt) {
          emitProgressHandler(2, { kind: "session", project_id: "proj-1", session_id: "session-b" });
          lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
            kind: "session",
            project_id: "proj-1",
            session_id: "session-b",
          });
        }

        // View A's late response arrives with rev 5.
        resolveFirst(makeProgress(5));
        await Promise.resolve();
        await Promise.resolve();

        // View B must not accept View A's progress.
        expect(appStore.state.progress?.revision).toBe(1);

        // Flush timers and send an unrelated event.
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.session], {
          kind: "session",
          project_id: "proj-1",
          session_id: "session-b",
        });
        await flushCoalesceWindow();

        if (nextViewHasDebt) {
          expect(getSessionProgress).toHaveBeenCalledTimes(2);
          expect(getSessionProgress).toHaveBeenLastCalledWith("session-b");
          expect(appStore.state.progress?.revision).toBe(2);
        } else {
          expect(getSessionProgress).toHaveBeenCalledTimes(1);
          expect(appStore.state.progress?.revision).toBe(1);
        }
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("I9: reconnect reconcile installs progress from bootstrap without a separate progress read", async () => {
    vi.useFakeTimers();
    try {
      const { TOPIC_STORE_INVALIDATION } = await vi.importActual<typeof import("../../api/events.ts")>(
        "../../api/events.ts",
      );
      const actualReconcile = await vi.importActual<typeof import("../../chat/session/session-reconcile.ts")>(
        "../../chat/session/session-reconcile.ts",
      );
      reconcileActiveScope.mockImplementation(actualReconcile.reconcileActiveScope);

      const getSessionProgress = vi.fn().mockRejectedValueOnce(new Error("offline"));
      const getSessionBootstrap = vi.fn(async () =>
        makeBootstrap(makeSession("child-1", "root-1"), 7),
      );
      createLycaonClient.mockReturnValue({
        listProjects: vi.fn(async () => []),
        getSessionProgress,
        getSessionBootstrap,
        getBoard: vi.fn(async () => ({ items: [] })),
        getActiveWorkflowRun: vi.fn(async () => null),
        listSessionWorkflowRuns: vi.fn(async () => ({ runs: [] })),
        listWorkflows: vi.fn(async () => []),
        listBlueprints: vi.fn(async () => []),
      });

      const appStore = createFixtureApp();
      const mod = await loadModule();
      await mod.connectAppBackend(appStore);
      mod.subscribeProjectEvents(appStore, "proj-1");
      appStore.actions.installSessionBootstrap(makeBootstrap(makeSession("child-1", "root-1"), 1));

      // Create debt that fails while disconnected.
      emitProgressHandler(4, { kind: "session", project_id: "proj-1", session_id: "root-1" });
      lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], {
        kind: "session",
        project_id: "proj-1",
        session_id: "root-1",
      });
      await flushCoalesceWindow();
      expect(getSessionProgress).toHaveBeenCalledTimes(1);

      // Reconnect reconcile installs bootstrap progress (rev 7) and clears prior debt.
      await lastSubscribeOptions?.onReconcile?.();
      expect(getSessionBootstrap).toHaveBeenCalledTimes(1);
      expect(appStore.state.progress?.revision).toBe(7);

      // Unrelated routed events after reconcile cause zero progress reads.
      lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.session], {
        kind: "session",
        project_id: "proj-1",
        session_id: "child-1",
      });
      await flushCoalesceWindow();
      expect(getSessionProgress).toHaveBeenCalledTimes(1);
    } finally {
      vi.useRealTimers();
    }
  });

  it("I9: newer progress arriving during an in-flight read reruns only when the response does not cover it", async () => {
    vi.useFakeTimers();
    try {
      const { TOPIC_STORE_INVALIDATION } = await vi.importActual<typeof import("../../api/events.ts")>(
        "../../api/events.ts",
      );

      for (const firstResponseCovers of [false, true]) {
        let resolveFirst!: (digest: ProgressDigest) => void;
        const getSessionProgress = vi
          .fn<(sid: string) => Promise<ProgressDigest>>()
          .mockImplementationOnce(() => new Promise((resolve) => { resolveFirst = resolve; }))
          .mockImplementation(async () => makeProgress(4));

        createLycaonClient.mockReturnValue({
          listProjects: vi.fn(async () => []),
          getSessionProgress,
        });

        const appStore = createFixtureApp();
        const mod = await loadModule();
        await mod.connectAppBackend(appStore);
        mod.subscribeProjectEvents(appStore, "proj-1");
        appStore.actions.installSessionBootstrap(makeBootstrap(makeSession("child-1", "root-1"), 1));

        // Start a coalesced read for rev 2.
        const rootScope: EventScope = { kind: "session", project_id: "proj-1", session_id: "root-1" };
        emitProgressHandler(2, rootScope);
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], rootScope);
        await flushCoalesceWindow();
        expect(getSessionProgress).toHaveBeenCalledTimes(1);

        // While rev 2's read is in flight, rev 4 arrives and arms a trailing coalesced run.
        emitProgressHandler(4, rootScope);
        lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.progress], rootScope);

        // First read resolves either with rev 2 (non-covering) or rev 4 (covering).
        resolveFirst(makeProgress(firstResponseCovers ? 4 : 2));
        await Promise.resolve();
        await Promise.resolve();

        await flushCoalesceWindow();
        if (firstResponseCovers) {
          expect(getSessionProgress).toHaveBeenCalledTimes(1);
          expect(appStore.state.progress?.revision).toBe(4);
        } else {
          expect(getSessionProgress).toHaveBeenCalledTimes(2);
          expect(appStore.state.progress?.revision).toBe(4);
        }
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("I10: generated scan event streams issue zero scan-summary reads outside reconcile", async () => {
    vi.useFakeTimers();
    try {
      const { TOPIC_STORE_INVALIDATION } = await vi.importActual<typeof import("../../api/events.ts")>(
        "../../api/events.ts",
      );

      for (let seed = 1; seed <= 20; seed++) {
        const rand = mulberry32(seed * 31337);
        const getCodeScan = vi.fn(async () => ({ id: "scan-1", status: "complete" }));
        createLycaonClient.mockReturnValue({
          listProjects: vi.fn(async () => []),
          getCodeScan,
        });

        const appStore = createFixtureApp();
        const mod = await loadModule();
        await mod.connectAppBackend(appStore);
        mod.subscribeProjectEvents(appStore, "proj-1");
        appStore.actions.installSessionBootstrap(makeBootstrap(makeSession("sess-1", "sess-1"), 1));
        appStore.actions.addCodeScan({
          scan_id: "scan-1",
          status: "running",
          categories: ["sast"],
          findings_count: 0,
          long_running: false,
        });

        const count = 10 + Math.floor(rand() * 20);
        for (let i = 0; i < count; i++) {
          const scope: EventScope = rand() < 0.8
            ? { kind: "session", project_id: "proj-1", session_id: "sess-1" }
            : { kind: "project", project_id: "proj-1" };
          appStore.actions.addCodeScan({
            scan_id: `scan-${i + 1}`,
            status: rand() < 0.5 ? "running" : "complete",
            categories: ["sast"],
            findings_count: i,
            long_running: false,
          });
          lastSubscribeOptions?.onInvalidate?.([...TOPIC_STORE_INVALIDATION.scan], scope);
        }

        await flushCoalesceWindow();
        expect(getCodeScan).toHaveBeenCalledTimes(0);
      }
    } finally {
      vi.useRealTimers();
    }
  });
});
