// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("./client-identity.ts", () => ({
  clientIdentity: () => "recovery-test-client",
  prepareClientIdentity: async () => "recovery-test-client",
}));

import { createLycaonClient } from "../../api/client-impl.ts";
import { subscribeSourceInvalidation } from "../../files/source/source-invalidation.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createConnectionEvents } from "./connection-events.ts";
import { createConnectionReconcile } from "./connection-reconcile.ts";
import { resetHealthForTests } from "./health.ts";

function sseConnectedResponse(signal?: AbortSignal | null): Response {
  const encoder = new TextEncoder();
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(encoder.encode(": connected\n\n"));
      if (signal) {
        const onAbort = () => {
          try {
            controller.close();
          } catch {
            // already closed
          }
        };
        if (signal.aborted) onAbort();
        else signal.addEventListener("abort", onAbort, { once: true });
      }
    },
  });
  return new Response(stream, {
    status: 200,
    headers: { "Content-Type": "text/event-stream" },
  });
}

async function flushMicrotasks(turns = 16): Promise<void> {
  for (let i = 0; i < turns; i++) {
    await Promise.resolve();
  }
}

describe("connection events post-boundary source recovery", () => {
  const connection = { baseUrl: "http://127.0.0.1:8787", apiToken: "recovery-token" };

  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it("performs post-boundary source invalidation when a fallback was already in flight at a 409 boundary", async () => {
    const appStore = createAppStore();
    const client = createLycaonClient(connection);
    const projectId = "proj-recovery";

    let phase: "pre-boundary" | "post-boundary" | "opened" = "pre-boundary";
    const sourceInvalidations: string[] = [];
    const unsubSource = subscribeSourceInvalidation((scope) => {
      if (scope.projectId === projectId) sourceInvalidations.push(phase);
    });

    const projectsFetches: string[] = [];
    const eventsAfterParams: Array<string | null> = [];
    let resolvePreBoundaryProjects!: (res: Response) => void;
    let eventsAttempt = 0;

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.href : input.url);
      if (url.pathname === "/v1/events") {
        eventsAttempt += 1;
        eventsAfterParams.push(url.searchParams.get("after"));
        if (eventsAttempt <= 6) throw new Error("offline");
        if (eventsAttempt === 7) {
          phase = "post-boundary";
          return new Response(
            JSON.stringify({
              code: "event_replay_unavailable",
              error: "Replay cursor expired",
              details: { event_cursor: "c-boundary-post" },
            }),
            { status: 409, headers: { "Content-Type": "application/json" } },
          );
        }
        phase = "opened";
        return sseConnectedResponse(init?.signal);
      }
      if (url.pathname === "/v1/projects") {
        projectsFetches.push(phase);
        if (projectsFetches.length === 1) {
          return new Promise<Response>((resolve) => { resolvePreBoundaryProjects = resolve; });
        }
        return new Response(JSON.stringify({ projects: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({}), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });

    const events = createConnectionEvents({
      host: {
        connection,
        client,
        generation: 1,
        assertCurrent: () => {},
        getClient: () => client,
        handshake: async () => ({ compatible: true, hostChanged: false }),
      },
      invalidation: { bind: () => {}, cancel: () => {}, settingsEvent: () => {}, invalidate: () => {}, scheduleProgress: () => {} },
      reconcile: { reconcileActiveShellProject: async () => {}, handleSessionGone: () => {}, reconnect: async () => "compatible" },
      projects: () => null,
      recents: () => null,
      retire: () => null,
    });

    events.subscribeProjectEvents(appStore, projectId);
    // Fallback fires at 120s and holds GET /v1/projects open.
    await vi.advanceTimersByTimeAsync(120_000);
    await flushMicrotasks();
    expect(sourceInvalidations).toEqual(["pre-boundary"]);

    // At 122s, attempt 7 receives 409 event_replay_unavailable.
    await vi.advanceTimersByTimeAsync(2_000);
    await flushMicrotasks();
    expect(eventsAttempt).toBe(7);

    // Resolving pre-boundary fallback triggers a fresh post-boundary recovery before accepting c-boundary-post.
    resolvePreBoundaryProjects(
      new Response(JSON.stringify({ projects: [] }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    await events.waitForProjectEvents(projectId);
    await flushMicrotasks();

    expect(eventsAfterParams[eventsAfterParams.length - 1]).toBe("c-boundary-post");
    expect(projectsFetches).toEqual(["pre-boundary", "post-boundary"]);
    expect(sourceInvalidations).toEqual(["pre-boundary", "post-boundary"]);

    events.dispose();
    unsubSource();
  });

  it("still resyncs source projections on onOpen when pre-open recovery failed", async () => {
    const appStore = createAppStore();
    const client = createLycaonClient(connection);
    const projectId = "proj-recovery-fail";

    let phase: "failed-recovery" | "opened" = "failed-recovery";
    const sourceInvalidations: string[] = [];
    const unsubSource = subscribeSourceInvalidation((scope) => {
      if (scope.projectId === projectId) sourceInvalidations.push(phase);
    });

    let eventsAttempt = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.href : input.url);
      if (url.pathname === "/v1/events") {
        eventsAttempt += 1;
        if (eventsAttempt === 1) {
          return new Response(
            JSON.stringify({
              code: "event_replay_unavailable",
              error: "Replay cursor expired",
              details: { event_cursor: "c-boundary-failed" },
            }),
            { status: 409, headers: { "Content-Type": "application/json" } },
          );
        }
        phase = "opened";
        return sseConnectedResponse(init?.signal);
      }
      if (url.pathname === "/v1/projects") {
        return new Response(JSON.stringify({ error: "host busy" }), {
          status: 500,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({}), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });

    const events = createConnectionEvents({
      host: {
        connection,
        client,
        generation: 1,
        assertCurrent: () => {},
        getClient: () => client,
        handshake: async () => ({ compatible: true, hostChanged: false }),
      },
      invalidation: { bind: () => {}, cancel: () => {}, settingsEvent: () => {}, invalidate: () => {}, scheduleProgress: () => {} },
      reconcile: { reconcileActiveShellProject: async () => {}, handleSessionGone: () => {}, reconnect: async () => "compatible" },
      projects: () => null,
      recents: () => null,
      retire: () => null,
    });

    events.subscribeProjectEvents(appStore, projectId);
    await flushMicrotasks();
    expect(sourceInvalidations).toEqual(["failed-recovery"]);

    // After 2s backoff, attempt 2 connects cleanly -> onOpen must run source invalidation because recovery failed.
    await vi.advanceTimersByTimeAsync(2_000);
    await events.waitForProjectEvents(projectId);
    await flushMicrotasks();
    expect(sourceInvalidations).toEqual(["failed-recovery", "opened"]);

    events.dispose();
    unsubSource();
  });

  it("reaches disconnected and triggers fallback source invalidation on recurring apply failure through production connection-events onOpen", async () => {
    const appStore = createAppStore();
    const client = createLycaonClient(connection);
    const projectId = "proj-apply-fail";

    const sourceInvalidations: string[] = [];
    const unsubSource = subscribeSourceInvalidation((scope) => {
      if (scope.projectId === projectId) sourceInvalidations.push(appStore.state.sidecarStatus);
    });

    const seenAfter: Array<string | null> = [];
    const encoder = new TextEncoder();
    const failingEnvelope = JSON.stringify({
      v: 1,
      event_id: "ev-project-fail",
      cursor: "c-fail-1",
      published_at: "2026-12-28T00:00:00Z",
      topic: "project",
      scope: { kind: "project", project_id: projectId },
      data: { id: projectId, action: "updated" },
    });

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.href : input.url);
      if (url.pathname === "/v1/events") {
        seenAfter.push(url.searchParams.get("after"));
        const stream = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(encoder.encode(`: connected\n\ndata: ${failingEnvelope}\n\n`));
            init?.signal?.addEventListener("abort", () => {
              try { controller.close(); } catch { /* closed */ }
            }, { once: true });
          },
        });
        return new Response(stream, {
          status: 200,
          headers: { "Content-Type": "text/event-stream" },
        });
      }
      if (url.pathname === "/v1/projects") {
        return new Response(JSON.stringify({ projects: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({}), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });

    const events = createConnectionEvents({
      host: {
        connection,
        client,
        generation: 1,
        assertCurrent: () => {},
        getClient: () => client,
        handshake: async () => ({ compatible: true, hostChanged: false }),
      },
      invalidation: { bind: () => {}, cancel: () => {}, settingsEvent: () => {}, invalidate: () => {}, scheduleProgress: () => {} },
      reconcile: { reconcileActiveShellProject: async () => {}, handleSessionGone: () => {}, reconnect: async () => "compatible" },
      projects: () => null,
      recents: () => null,
      retire: () => null,
    });

    // Attach a deterministic throwing project listener so applyEnvelope fails on every replay.
    const unsubProject = events.onProjectEvent(() => {
      throw new Error("deterministic project listener error");
    });

    events.subscribeProjectEvents(appStore, projectId);
    // Advance past 4 backoff cycles (2+4+8+16=30s -> disconnected) and past 120s fallback interval.
    await vi.advanceTimersByTimeAsync(125_000);
    await flushMicrotasks();

    // Prefix preserved (cursor never advanced past failing envelope), status reached disconnected,
    // and fallback source invalidation fired while disconnected!
    expect(seenAfter.every((a) => a === null)).toBe(true);
    expect(appStore.state.sidecarStatus).toBe("disconnected");
    expect(sourceInvalidations.includes("disconnected")).toBe(true);

    unsubProject();
    events.dispose();
    unsubSource();
  });

  it("ignores a stale reconnect check that resolves after the stream errors again", async () => {
    const appStore = createAppStore();
    const client = createLycaonClient(connection);
    const projectId = "proj-stale-open-check";
    const encoder = new TextEncoder();

    let streamAttempt = 0;
    let closeSecondStream!: () => void;
    let resolveReconnect!: (result: "compatible" | "incompatible" | "unknown") => void;
    const reconnectSpy = vi.fn(
      () => new Promise<"compatible" | "incompatible" | "unknown">((resolve) => {
        resolveReconnect = resolve;
      }),
    );

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.href : input.url);
      if (url.pathname === "/v1/events") {
        streamAttempt++;
        if (streamAttempt === 1) {
          // Initial stream opens and immediately ends so attempt 2 opens as a reconnect.
          const stream = new ReadableStream<Uint8Array>({
            start(controller) {
              controller.enqueue(encoder.encode(": connected\n\n"));
              controller.close();
            },
          });
          return new Response(stream, { status: 200, headers: { "Content-Type": "text/event-stream" } });
        }
        if (streamAttempt === 2) {
          const stream = new ReadableStream<Uint8Array>({
            start(controller) {
              controller.enqueue(encoder.encode(": connected\n\n"));
              closeSecondStream = () => {
                try { controller.error(new Error("stream dropped")); } catch { /* closed */ }
              };
              init?.signal?.addEventListener("abort", () => {
                try { controller.close(); } catch { /* closed */ }
              }, { once: true });
            },
          });
          return new Response(stream, { status: 200, headers: { "Content-Type": "text/event-stream" } });
        }
        return new Promise<Response>(() => {});
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    const events = createConnectionEvents({
      host: {
        connection,
        client,
        generation: 1,
        assertCurrent: () => {},
        getClient: () => client,
        handshake: async () => ({ compatible: true, hostChanged: false }),
      },
      invalidation: { bind: () => {}, cancel: () => {}, settingsEvent: () => {}, invalidate: () => {}, scheduleProgress: () => {} },
      reconcile: { reconcileActiveShellProject: async () => {}, handleSessionGone: () => {}, reconnect: reconnectSpy },
      projects: () => null,
      recents: () => null,
      retire: () => null,
    });

    events.subscribeProjectEvents(appStore, projectId);
    await flushMicrotasks();
    // Advance past reconnect backoff so stream 2 opens with reason="reconnect".
    await vi.advanceTimersByTimeAsync(2_500);
    await flushMicrotasks();
    expect(reconnectSpy).toHaveBeenCalledTimes(1);

    // Stream 2 errors while reconnect() is still in flight; status is no longer connected.
    appStore.actions.setSidecarStatus("reconnecting");
    closeSecondStream();
    await flushMicrotasks();

    // Late compatible answer from stream 2's check must NOT mark connected.
    resolveReconnect("compatible");
    await flushMicrotasks();
    expect(appStore.state.sidecarStatus).toBe("reconnecting");

    events.dispose();
  });

  it("keeps a seen store revision open across a failed reconnect check until a check succeeds", async () => {
    resetHealthForTests();
    const appStore = createAppStore();
    const client = createLycaonClient(connection);
    const resetEvents = vi.fn();
    const resubscribeForeground = vi.fn();

    let healthCall = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.href : input.url);
      if (url.pathname === "/v1/health") {
        healthCall++;
        const rev = healthCall === 1 ? "rev-1" : "rev-2";
        return new Response(
          JSON.stringify({ status: "ok", store_revision: rev }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(JSON.stringify({}), { status: 200, headers: { "Content-Type": "application/json" } });
    });

    let handshakeAttempt = 0;
    const reconcile = createConnectionReconcile(
      {
        generation: 1,
        client,
        connection,
        assertCurrent: () => {},
        handshake: async () => {
          handshakeAttempt++;
          if (handshakeAttempt === 2) throw new Error("handshake failed");
          return { compatible: true, hostChanged: false };
        },
      },
      {
        shell: () => null,
        projects: () => null,
        recents: () => null,
        retire: () => null,
        notices: () => ({ publish: () => {}, withdraw: () => {}, reportError: () => {} }) as never,
        resetEvents,
        resubscribeForeground,
      },
    );

    // Seed initial revision rev-1.
    expect(await reconcile.reconnect(appStore)).toBe("compatible");
    expect(resetEvents).not.toHaveBeenCalled();

    // Second check sees rev-2 in health, then fails handshake -> unknown.
    expect(await reconcile.reconnect(appStore)).toBe("unknown");
    expect(resetEvents).not.toHaveBeenCalled();

    // Third check sees the same rev-2 and succeeds -> must still reconcile the open revision change.
    expect(await reconcile.reconnect(appStore)).toBe("compatible");
    expect(resetEvents).toHaveBeenCalledTimes(1);
    expect(resubscribeForeground).toHaveBeenCalledTimes(1);
  });
});
