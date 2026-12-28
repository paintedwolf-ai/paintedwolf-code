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
      host: { connection, client, generation: 1, assertCurrent: () => {}, getClient: () => client },
      invalidation: { bind: () => {}, cancel: () => {}, settingsEvent: () => {}, invalidate: () => {}, scheduleProgress: () => {} },
      reconcile: { reconcileActiveShellProject: async () => {}, handleSessionGone: () => {}, reconnect: async () => {} },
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
      host: { connection, client, generation: 1, assertCurrent: () => {}, getClient: () => client },
      invalidation: { bind: () => {}, cancel: () => {}, settingsEvent: () => {}, invalidate: () => {}, scheduleProgress: () => {} },
      reconcile: { reconcileActiveShellProject: async () => {}, handleSessionGone: () => {}, reconnect: async () => {} },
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
});
