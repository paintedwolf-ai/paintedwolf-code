import { afterEach, describe, expect, it, vi } from "vitest";
import { createLycaonClient } from "./client-impl.ts";
import { subscribeEvents } from "./events.ts";
import { lycaonFetch, lycaonJson } from "./http.ts";
import { wireProject } from "./mocks/project-fixture.ts";
import { observeSourceOperationCompletion } from "./source-operation-completion.ts";
import { createAppStore } from "../store/app-state.ts";
import { createNoticeStore, registerNoticePublisher } from "../notices/notice-store.ts";
import { noticeScopeKey } from "../notices/notice-scope.ts";
import { createProjectsStore } from "../store/projects-store.ts";
import { connectionServicesFixture } from "../test/connection-services-fixture.ts";
import {
  attachKnownBackend,
  bindAppConnection,
  disconnectAppBackend,
  onSessionEvent,
  subscribeProjectEvents,
  waitForKnownBackendHandshake,
  waitForProjectEvents,
} from "../platform/connection/app-connection.ts";
import { setBackendConnection } from "../platform/connection/backend.ts";
import { TEST_HOST_INFO } from "../platform/connection/host-identity-test.ts";
import { bindCreatedSession, enrichCreatedSession, resumeChatSession } from "../chat/session/session-lifecycle.ts";
import { applySessionBootstrapWithReplay } from "../chat/session/session-chrome.ts";
import { clearSessionChatCacheForTests } from "../chat/session/session-chat-cache.ts";
import type { FolderDetect, Project, ProjectEvent, Session, SessionBootstrap } from "./types.ts";

function makeRoot(id: string): Project["roots"][number] {
  return {
    id,
    path: `/site/${id}`,
    label: id,
    is_primary: true,
    added_at: "2026-12-26T00:00:00Z",
    kind: "attached",
  };
}

function makeProject(
  id: string,
  roots: Project["roots"],
  promotion: Project["promotion"] = null,
  rootsGeneration = 1,
): Project {
  return {
    ...wireProject("/site", id),
    roots,
    roots_generation: rootsGeneration,
    promotion,
  };
}

describe("connection-scoped shared read freshness", () => {
  afterEach(() => {
    clearSessionChatCacheForTests();
    vi.unstubAllGlobals();
  });

  it("prevents stale pre-detach GET from clobbering roots when client A reads, client B mutates, and client A refreshes", async () => {
    const r1 = makeRoot("r1");
    const before = makeProject("p1", [r1], null, 1);
    const afterDetach = makeProject("p1", [], null, 2);

    let releaseFirstGet!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && (init?.method ?? "GET") === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstGet = resolve; });
        }
        return new Response(JSON.stringify(afterDetach), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1/removals" && init?.method === "POST") {
        return new Response(JSON.stringify({ operation_id: "op-1", outcome: "completed", root_id: "r1" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const sharedConnection = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const clientA = createLycaonClient(sharedConnection);
    const clientB = createLycaonClient(sharedConnection);
    let onEvent: ((ev: ProjectEvent) => void) | undefined;
    const store = createProjectsStore(() => clientA, {
      onProjectEvent(cb) { onEvent = cb; return () => { onEvent = undefined; }; },
    });
    store.load([before]);

    const preDetachGet = clientA.getProject("p1");
    await vi.waitFor(() => expect(releaseFirstGet).toBeTypeOf("function"));

    onEvent?.({ id: "p1", action: "updated", project: afterDetach });
    await clientB.createProjectRemoval("p1", { operation_id: "op-1", root_id: "r1", assessment_token: "tok", remove_extensions: [], force: false });
    const refreshing = store.refreshProject("p1");

    await refreshing;
    expect(getCalls).toBe(2);
    releaseFirstGet(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await preDetachGet;

    expect(store.byId("p1")?.roots).toEqual([]);
  });

  it("reads the chat list anew after an event on an attached connection", async () => {
    const encoder = new TextEncoder();
    const json = (value: unknown) => new Response(JSON.stringify(value), {
      status: 200, headers: { "Content-Type": "application/json" },
    });
    let stream: ReadableStreamDefaultController<Uint8Array> | undefined;
    const lists: ((response: Response) => void)[] = [];
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      if (url.pathname === "/v1/host") return json(TEST_HOST_INFO);
      if (url.pathname === "/v1/projects/p1/sessions") {
        return new Promise<Response>((resolve) => { lists.push(resolve); });
      }
      if (url.pathname !== "/v1/events") return json([]);
      return new Response(new ReadableStream<Uint8Array>({
        start(controller) {
          stream = controller;
          controller.enqueue(encoder.encode(": connected\n\n"));
          init?.signal?.addEventListener("abort", () => {
            try { controller.close(); } catch { /* closed */ }
          }, { once: true });
        },
      }), { status: 200, headers: { "Content-Type": "text/event-stream" } });
    }));

    const appStore = createAppStore();
    const binding = bindAppConnection(connectionServicesFixture({ app: appStore }));
    const applied = vi.fn();
    const stopListening = onSessionEvent(applied);
    try {
      const client = attachKnownBackend(appStore, { baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
      expect(await waitForKnownBackendHandshake(client)).toBe(true);
      subscribeProjectEvents(appStore, "p1");
      expect(await waitForProjectEvents("p1")).toBe(true);

      const before = client.listProjectSessions("p1");
      await vi.waitFor(() => expect(lists).toHaveLength(1));
      stream!.enqueue(encoder.encode(`data: ${JSON.stringify({
        v: 1, event_id: "evt-1", cursor: "cur-1", entity_revision: 2, topic: "session",
        published_at: "2026-12-26T00:00:02Z",
        scope: { kind: "session", project_id: "p1", session_id: "s1" },
        data: { id: "s1", project_id: "p1", action: "updated", status: "busy" },
      })}\n\n`));
      await vi.waitFor(() => expect(applied).toHaveBeenCalled());

      const after = client.listProjectSessions("p1");
      await vi.waitFor(() => expect(lists).toHaveLength(2));
      for (const answer of lists) answer(json([]));
      await Promise.all([before, after]);
    } finally {
      stopListening();
      disconnectAppBackend();
      binding.dispose();
    }
  });

  it("prevents stale pre-cancel GET from clobbering promotion (same roots_generation) under reverse layering (B reads, A mutates, B refreshes)", async () => {
    const r1 = makeRoot("r1");
    const waiting = makeProject("p1", [r1], {
      promotion_id: "00000000-0000-0000-0000-000000000001",
      destination_path: "/target",
      init_git: false,
      phase: "queued",
      waiting_for: "chat",
      updated_at: "2026-12-26T00:00:00Z",
    }, 1);
    const canceled = makeProject("p1", [r1], null, 1);

    let releaseFirstGet!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && (init?.method ?? "GET") === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstGet = resolve; });
        }
        return new Response(JSON.stringify(canceled), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1/promotion" && init?.method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const sharedConnection = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const clientA = createLycaonClient(sharedConnection);
    const clientB = createLycaonClient(sharedConnection);
    let onEvent: ((ev: ProjectEvent) => void) | undefined;
    const store = createProjectsStore(() => clientB, {
      onProjectEvent(cb) { onEvent = cb; return () => { onEvent = undefined; }; },
    });
    store.load([waiting]);

    const preCancelGet = clientB.getProject("p1");
    await vi.waitFor(() => expect(releaseFirstGet).toBeTypeOf("function"));

    onEvent?.({ id: "p1", action: "updated", project: canceled });
    await clientA.cancelProjectPromotion("p1");
    const refreshing = store.refreshProject("p1");

    await refreshing;
    expect(getCalls).toBe(2);
    releaseFirstGet(new Response(JSON.stringify(waiting), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await preCancelGet;

    expect(store.byId("p1")?.promotion).toBeNull();
  });

  it("evicts reads started during a mutation and prevents late old completion from evicting the replacement flight", async () => {
    const r1 = makeRoot("r1");
    const during = makeProject("p1", [r1], null, 1);
    const after = makeProject("p1", [], null, 2);

    let releaseDelete!: (res: Response) => void;
    let releaseDuringGet!: (res: Response) => void;
    let releaseReplacementGet!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "http://127.0.0.1:8787/v1/projects/p1/removals" && init?.method === "POST") {
        return new Promise<Response>((resolve) => { releaseDelete = resolve; });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && (init?.method ?? "GET") === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseDuringGet = resolve; });
        }
        if (getCalls === 2) {
          return new Promise<Response>((resolve) => { releaseReplacementGet = resolve; });
        }
        return new Response(JSON.stringify(after), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);

    // Start mutation, then start a GET while the mutation is in flight.
    const deleting = client.createProjectRemoval("p1", { operation_id: "op-1", root_id: "r1", assessment_token: "tok", remove_extensions: [], force: false });
    await vi.waitFor(() => expect(releaseDelete).toBeTypeOf("function"));

    const midMutationGet = client.getProject("p1");
    await vi.waitFor(() => expect(releaseDuringGet).toBeTypeOf("function"));

    // Mutation finishes -> mid-mutation GET must be evicted.
    releaseDelete(new Response(JSON.stringify({ operation_id: "op-1", outcome: "completed", root_id: "r1" }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await deleting;

    // Post-mutation GET starts replacement flight #2.
    const postGet1 = client.getProject("p1");
    await vi.waitFor(() => expect(releaseReplacementGet).toBeTypeOf("function"));

    // Late completion of mid-mutation GET #1 must NOT evict replacement flight #2.
    releaseDuringGet(new Response(JSON.stringify(during), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await midMutationGet;

    // A second concurrent post-mutation GET must still coalesce onto replacement flight #2!
    const postGet2 = client.getProject("p1");
    expect(getCalls).toBe(3);
    releaseReplacementGet(new Response(JSON.stringify(after), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    const [res1, res2] = await Promise.all([postGet1, postGet2]);
    expect(res1.roots).toEqual([]);
    expect(res2.roots).toEqual([]);
  });

  it("preserves same-generation coalescing and connection isolation while evicting all running reads on any write on the same connection", async () => {
    const p1 = makeProject("p1", [], null, 1);
    const p1Fresh = makeProject("p1", [makeRoot("r1")], null, 2);
    const p1b = makeProject("p1", [], null, 1);
    let releaseP1AFirst!: (res: Response) => void;
    let releaseP1B!: (res: Response) => void;
    let getP1ACalls = 0;
    let getP1BCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && (init?.method ?? "GET") === "GET") {
        getP1ACalls++;
        if (getP1ACalls === 1) {
          return new Promise<Response>((resolve) => { releaseP1AFirst = resolve; });
        }
        return new Response(JSON.stringify(p1Fresh), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url === "http://127.0.0.1:8788/v1/projects/p1" && (init?.method ?? "GET") === "GET") {
        getP1BCalls++;
        return new Promise<Response>((resolve) => { releaseP1B = resolve; });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p2/removals" && init?.method === "POST") {
        return new Response(JSON.stringify({ operation_id: "op-2", outcome: "completed", root_id: "r2" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1/removals" && init?.method === "POST") {
        return new Response(JSON.stringify({ operation_id: "op-1", outcome: "completed", root_id: "r1" }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const connA = { baseUrl: "http://127.0.0.1:8787", apiToken: "token-a" };
    const connB = { baseUrl: "http://127.0.0.1:8788", apiToken: "token-b" };
    const clientA = createLycaonClient(connA);
    const clientB = createLycaonClient(connB);

    // Concurrent reads without an intervening write share one request.
    const readA1 = clientA.getProject("p1");
    const readA1Coalesced = clientA.getProject("p1");
    const readB1 = clientB.getProject("p1");
    await vi.waitFor(() => expect(releaseP1AFirst).toBeTypeOf("function"));
    await vi.waitFor(() => expect(releaseP1B).toBeTypeOf("function"));
    expect(getP1ACalls).toBe(1);

    // Any write on connA evicts all running reads on connA, even across resources.
    await clientA.createProjectRemoval("p2", { operation_id: "op-2", root_id: "r2", assessment_token: "tok", remove_extensions: [], force: false });
    const readA2 = clientA.getProject("p1");
    expect(getP1ACalls).toBe(2);

    // Writes on connA do not evict running reads on connB.
    await clientA.createProjectRemoval("p1", { operation_id: "op-1", root_id: "r1", assessment_token: "tok", remove_extensions: [], force: false });
    const readB2 = clientB.getProject("p1");
    expect(getP1BCalls).toBe(1);

    releaseP1AFirst(new Response(JSON.stringify(p1), { status: 200, headers: { "Content-Type": "application/json" } }));
    releaseP1B(new Response(JSON.stringify(p1b), { status: 200, headers: { "Content-Type": "application/json" } }));
    const [a1, a1c, a2, b1, b2] = await Promise.all([readA1, readA1Coalesced, readA2, readB1, readB2]);
    expect(a1.id).toBe("p1");
    expect(a1c.id).toBe("p1");
    expect(a1).not.toBe(a1c);
    expect(a2.roots).toHaveLength(1);
    expect(b1.id).toBe("p1");
    expect(b2.id).toBe("p1");
  });

  it("isolates caller abort from shared in-flight GET and re-reads when an SSE event arrives during refresh", async () => {
    const initial = makeProject("p1", [], null, 1);
    const updated = { ...initial, name: "After-SSE" };
    let releaseGet1!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && (init?.method ?? "GET") === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseGet1 = resolve; });
        }
        return new Response(JSON.stringify(updated), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);
    let onEvent: ((ev: ProjectEvent) => void) | undefined;
    const store = createProjectsStore(() => client, {
      onProjectEvent(cb) { onEvent = cb; return () => { onEvent = undefined; }; },
    });
    store.load([initial]);

    // Start shared refresh, join with an abortable caller, abort only the second caller.
    const refreshing = store.refreshProject("p1");
    await vi.waitFor(() => expect(releaseGet1).toBeTypeOf("function"));
    const ac = new AbortController();
    const abortedCaller = lycaonJson<Project>(conn, "/v1/projects/p1", { signal: ac.signal });
    ac.abort(new Error("caller-canceled"));
    await expect(abortedCaller).rejects.toThrow("caller-canceled");

    // SSE event arrives while the first GET is still in flight; store must re-read and settle to updated.
    onEvent?.({ id: "p1", action: "updated", project: updated });
    releaseGet1(new Response(JSON.stringify(initial), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await refreshing;

    expect(getCalls).toBe(2);
    expect(store.byId("p1")?.name).toBe("After-SSE");
  });

  it("evicts in-flight folder detect reads when a project root is attached or detached", async () => {
    const beforeDetect: FolderDetect = {
      path: "/site/new-folder",
      project_id: undefined,
    };
    const afterDetect: FolderDetect = {
      ...beforeDetect,
      project_id: "p1",
    };

    let releaseFirstDetect!: (res: Response) => void;
    let detectCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url.startsWith("http://127.0.0.1:8787/v1/projects/detect?") && method === "GET") {
        detectCalls++;
        if (detectCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstDetect = resolve; });
        }
        return new Response(JSON.stringify(afterDetect), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1/roots" && method === "POST") {
        return new Response(JSON.stringify(makeProject("p1", [makeRoot("r1")], null, 2)), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);

    const staleDetect = client.detectFolder("/site/new-folder");
    await vi.waitFor(() => expect(releaseFirstDetect).toBeTypeOf("function"));

    await client.attachProjectRoot("p1", { path: "/site/new-folder" });
    const freshDetectPromise = client.detectFolder("/site/new-folder");
    expect(detectCalls).toBe(2);
    const freshDetect = await freshDetectPromise;
    expect(freshDetect.project_id).toBe("p1");

    releaseFirstDetect(new Response(JSON.stringify(beforeDetect), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await staleDetect;
  });

  it("drops running shared project and detect reads when a live project event arrives", async () => {
    const before = makeProject("p1", [makeRoot("r1")], null, 1);
    const after = makeProject("p1", [], null, 2);
    const beforeDetect: FolderDetect = {
      path: "/site/r1",
      project_id: "p1",
    };
    const afterDetect: FolderDetect = {
      ...beforeDetect,
      project_id: undefined,
    };

    let releaseProjectGet!: (res: Response) => void;
    let releaseDetectGet!: (res: Response) => void;
    let projectCalls = 0;
    let detectCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && method === "GET") {
        projectCalls++;
        if (projectCalls === 1) {
          return new Promise<Response>((resolve) => { releaseProjectGet = resolve; });
        }
        return new Response(JSON.stringify(after), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.startsWith("http://127.0.0.1:8787/v1/projects/detect?") && method === "GET") {
        detectCalls++;
        if (detectCalls === 1) {
          return new Promise<Response>((resolve) => { releaseDetectGet = resolve; });
        }
        return new Response(JSON.stringify(afterDetect), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);

    const staleProject = client.getProject("p1");
    const staleDetect = client.detectFolder("/site/r1");
    await vi.waitFor(() => {
      expect(releaseProjectGet).toBeTypeOf("function");
      expect(releaseDetectGet).toBeTypeOf("function");
    });

    const eventEnvelope = {
      v: 1,
      event_id: "evt-project-1",
      cursor: "cur-project-1",
      topic: "project",
      published_at: "2026-12-26T00:00:01Z",
      scope: { kind: "project", project_id: "p1" },
      data: { id: "p1", action: "updated", project: after },
    };
    let received = false;
    const sub = subscribeEvents(
      conn,
      "p1",
      {
        project: () => {
          received = true;
        },
      },
      {
        connect: async function* (_c, _p, signal) {
          yield { comment: "connected" };
          yield { data: JSON.stringify(eventEnvelope) };
          await new Promise<void>((resolve) => {
            if (signal.aborted) resolve();
            else signal.addEventListener("abort", () => resolve(), { once: true });
          });
        },
      },
    );
    await vi.waitFor(() => expect(received).toBe(true));

    const freshProjectPromise = client.getProject("p1");
    const freshDetectPromise = client.detectFolder("/site/r1");
    expect(projectCalls).toBe(2);
    expect(detectCalls).toBe(2);
    const [freshProject, freshDetect] = await Promise.all([
      freshProjectPromise,
      freshDetectPromise,
    ]);
    expect(freshProject.roots).toHaveLength(0);
    expect(freshDetect.project_id).toBeUndefined();

    releaseProjectGet(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    releaseDetectGet(new Response(JSON.stringify(beforeDetect), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await Promise.all([staleProject, staleDetect]);
    void sub.close();
  });

  it("evicts running shared reads on non-JSON writes through lycaonFetch", async () => {
    const before = makeProject("p1", [makeRoot("r1")], null, 1);
    const after = makeProject("p1", [], null, 2);
    let releaseFirstGet!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && method === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstGet = resolve; });
        }
        return new Response(JSON.stringify(after), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.startsWith("http://127.0.0.1:8787/v1/projects/p1/source?") && method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);

    const stale = client.getProject("p1");
    await vi.waitFor(() => expect(releaseFirstGet).toBeTypeOf("function"));

    await client.deleteProjectSource("p1", "src/removed.ts", { operationId: "op-delete-1", checkoutTarget: "project" });
    const freshPromise = client.getProject("p1");
    expect(getCalls).toBe(2);
    const fresh = await freshPromise;
    expect(fresh.roots).toEqual([]);

    releaseFirstGet(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await stale;
  });

  it("evicts running shared reads on any changed-data event topic", async () => {
    const before = makeProject("p1", [makeRoot("r1")], null, 1);
    const after = makeProject("p1", [], null, 2);
    let releaseFirstGet!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && method === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstGet = resolve; });
        }
        return new Response(JSON.stringify(after), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);

    const stale = client.getProject("p1");
    await vi.waitFor(() => expect(releaseFirstGet).toBeTypeOf("function"));

    const providerEvent = {
      v: 1,
      event_id: "evt-providers-1",
      cursor: "cur-providers-1",
      topic: "providers",
      published_at: "2026-12-26T00:00:01Z",
      scope: { kind: "device" },
      data: { provider_id: "prov-1", action: "updated" },
    };
    let received = false;
    const sub = subscribeEvents(
      conn,
      "p1",
      {
        providers: () => { received = true; },
      },
      {
        connect: async function* (_c, _p, signal) {
          yield { comment: "connected" };
          yield { data: JSON.stringify(providerEvent) };
          await new Promise<void>((resolve) => {
            if (signal.aborted) resolve();
            else signal.addEventListener("abort", () => resolve(), { once: true });
          });
        },
      },
    );
    await vi.waitFor(() => expect(received).toBe(true));

    const freshPromise = client.getProject("p1");
    expect(getCalls).toBe(2);
    const fresh = await freshPromise;
    expect(fresh.roots).toEqual([]);

    releaseFirstGet(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await stale;
    void sub.close();
  });

  it("evicts running shared reads before onOpen reconnect fires", async () => {
    const before = makeProject("p1", [makeRoot("r1")], null, 1);
    const after = makeProject("p1", [], null, 2);
    let releaseFirstGet!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && method === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstGet = resolve; });
        }
        return new Response(JSON.stringify(after), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);

    const stale = client.getProject("p1");
    await vi.waitFor(() => expect(releaseFirstGet).toBeTypeOf("function"));

    let reconnectResult: Promise<Project> | undefined;
    let streamCount = 0;
    const sub = subscribeEvents(
      conn,
      "p1",
      {},
      {
        onOpen: (reason) => {
          if (reason === "reconnect") {
            reconnectResult = client.getProject("p1");
          }
        },
        connect: async function* (_c, _p, signal) {
          streamCount++;
          yield { comment: "connected" };
          if (streamCount === 1) {
            return;
          }
          await new Promise<void>((resolve) => {
            if (signal.aborted) resolve();
            else signal.addEventListener("abort", () => resolve(), { once: true });
          });
        },
      },
    );
    await vi.waitFor(() => expect(reconnectResult).toBeDefined(), { timeout: 5_000 });
    expect(getCalls).toBe(2);
    const fresh = await reconnectResult!;
    expect(fresh.roots).toEqual([]);

    releaseFirstGet(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await stale;
    void sub.close();
  });

  it("registers a fresh read in the shared table so later readers join it", async () => {
    const staleProject = makeProject("p1", [makeRoot("r1")], null, 1);
    const freshProject = makeProject("p1", [], null, 2);
    let releaseFirst!: (res: Response) => void;
    let releaseFresh!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && method === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirst = resolve; });
        }
        return new Promise<Response>((resolve) => { releaseFresh = resolve; });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const stale = lycaonJson<Project>(conn, "/v1/projects/p1");
    await vi.waitFor(() => expect(releaseFirst).toBeTypeOf("function"));

    const fresh1 = lycaonJson<Project>(conn, "/v1/projects/p1", { bypassSharedRead: true });
    await vi.waitFor(() => expect(releaseFresh).toBeTypeOf("function"));
    const fresh2 = lycaonJson<Project>(conn, "/v1/projects/p1");
    expect(getCalls).toBe(2);

    releaseFirst(new Response(JSON.stringify(staleProject), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    releaseFresh(new Response(JSON.stringify(freshProject), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    const [rStale, rFresh1, rFresh2] = await Promise.all([stale, fresh1, fresh2]);
    expect(rStale.roots).toHaveLength(1);
    expect(rFresh1.roots).toEqual([]);
    expect(rFresh2.roots).toEqual([]);
    expect(rFresh1).not.toBe(rFresh2);
  });

  it("repeats a waiting shared read overtaken by a write of this page so waiting callers observe fresh state, bounded to at most two retries", async () => {
    const before = makeProject("p1", [makeRoot("r1")], null, 1);
    const after = makeProject("p1", [], null, 2);
    let releaseFirstGet!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && method === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirstGet = resolve; });
        }
        return new Response(JSON.stringify(after), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1/promotion" && method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);

    // Starter and joiner are already waiting before the write runs.
    const waiter1 = client.getProject("p1");
    const waiter2 = client.getProject("p1");
    await vi.waitFor(() => expect(releaseFirstGet).toBeTypeOf("function"));
    expect(getCalls).toBe(1);

    await client.cancelProjectPromotion("p1");

    // Pre-write response arrives; lycaonJson repeats the read before answering waiters.
    releaseFirstGet(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    const [res1, res2] = await Promise.all([waiter1, waiter2]);
    expect(getCalls).toBe(2);
    expect(res1.roots).toEqual([]);
    expect(res2.roots).toEqual([]);

    // Bounded to at most 2 retries even if writes overtake every attempt.
    let boundedCalls = 0;
    const boundedResolvers: Array<(res: Response) => void> = [];
    fetchMock.mockImplementation(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p2" && method === "GET") {
        boundedCalls++;
        return new Promise<Response>((resolve) => { boundedResolvers.push(resolve); });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p2/promotion" && method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });

    const boundedRead = client.getProject("p2");
    for (let attempt = 1; attempt <= 3; attempt++) {
      await vi.waitFor(() => expect(boundedResolvers).toHaveLength(attempt));
      await client.cancelProjectPromotion("p2");
      boundedResolvers[attempt - 1]!(new Response(
        JSON.stringify(makeProject("p2", [], null, attempt)),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ));
    }
    const finalResult = await boundedRead;
    expect(boundedCalls).toBe(3);
    expect(finalResult.roots_generation).toBe(3);
  });

  it("re-applies replayed events after resumeAfter(cursor) while firing notices only once", async () => {
    const appStore = createAppStore();
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    try {
      const sessionId = "sess-replay-1";
      appStore.actions.setCurrentSession({
        mode: "agent",
        started: true,
        root_session_id: sessionId,
        id: sessionId,
        owner_person_id: "00000000-0000-4000-8000-000000000002",
        project_id: "p1",
        posture: "build",
        status: "busy",
        created_at: "2026-12-26T00:00:00Z",
        activity_at: "2026-12-26T00:00:00Z",
        updated_at: "2026-12-26T00:00:00Z",
      });

      const sessionEvent = {
        v: 1,
        event_id: "evt-sess-idle-err-1",
        cursor: "cur-2",
        entity_revision: 5,
        topic: "session",
        published_at: "2026-12-26T00:00:02Z",
        scope: { kind: "session", project_id: "p1", session_id: sessionId },
        data: {
          id: sessionId,
          project_id: "p1",
          action: "updated",
          status: "idle",
          host_error: {
            code: "provider_error",
            message: "Upstream timeout",
            retryable: true,
          },
        },
      };

      let connectCalls = 0;
      const cursorsSeen: Array<string | undefined> = [];
      const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
      const sub = subscribeEvents(
        conn,
        "p1",
        {},
        {
          appStore,
          storeActions: appStore.actions,
          connect: async function* (_c, _p, signal, after) {
            connectCalls++;
            cursorsSeen.push(after);
            yield { comment: "connected" };
            yield { data: JSON.stringify(sessionEvent) };
            await new Promise<void>((resolve) => {
              if (signal.aborted) resolve();
              else signal.addEventListener("abort", () => resolve(), { once: true });
            });
          },
        },
      );

      // First delivery sets status to idle and publishes the host error notice once.
      await vi.waitFor(() => expect(appStore.state.currentSession?.status).toBe("idle"));
      const noticeKey = noticeScopeKey({ kind: "session", projectId: "p1", sessionId });
      expect(notices.index().get(noticeKey)).toHaveLength(1);
      expect(notices.index().get(noticeKey)?.[0]?.repeats ?? 1).toBe(1);

      // Simulate an older bootstrap overwriting status back to busy, then resuming at cur-1.
      appStore.actions.mergeSession({
        ...appStore.state.currentSession!,
        status: "busy",
      });
      expect(appStore.state.currentSession?.status).toBe("busy");

      sub.resumeAfter("cur-1");
      await vi.waitFor(() => expect(connectCalls).toBe(2));
      await vi.waitFor(() => expect(appStore.state.currentSession?.status).toBe("idle"));

      expect(cursorsSeen[1]).toBe("cur-1");
      expect(notices.index().get(noticeKey)).toHaveLength(1);
      expect(notices.index().get(noticeKey)?.[0]?.repeats ?? 1).toBe(1);
      await sub.close();
    } finally {
      registerNoticePublisher(null);
    }
  });

  it("repeats a signaled unshared read when overtaken by a write and stops repeating if aborted", async () => {
    const before = makeProject("p1", [makeRoot("r1")], null, 1);
    const after = makeProject("p1", [], null, 2);
    let releaseFirst!: (res: Response) => void;
    let getCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = (init?.method ?? "GET").toUpperCase();
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && method === "GET") {
        getCalls++;
        if (getCalls === 1) {
          return new Promise<Response>((resolve) => { releaseFirst = resolve; });
        }
        return new Response(JSON.stringify(after), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1/promotion" && method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);

    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const client = createLycaonClient(conn);
    const ac = new AbortController();
    const signaledRead = lycaonJson<Project>(conn, "/v1/projects/p1", { signal: ac.signal });
    await vi.waitFor(() => expect(releaseFirst).toBeTypeOf("function"));

    await client.cancelProjectPromotion("p1");
    releaseFirst(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));

    const result = await signaledRead;
    expect(getCalls).toBe(2);
    expect(result.roots).toEqual([]);
  });

  it.each([
    { during: "a query sent as POST", read: "/v1/projects/p1", method: "POST", path: "/v1/projects/p1/findings/query", reads: 1 },
    { during: "the release of a reading lease", read: "/v1/projects/p1", method: "DELETE", path: "/v1/projects/p1/source/views/v1/interests/i1", reads: 1 },
    { during: "a write", read: "/v1/projects/p1", method: "DELETE", path: "/v1/projects/p1/promotion", reads: 2 },
    { during: "a write, when it reads an immutable presentation", read: "/v1/projects/p1/source/views/v1/presentations/r1/rows?offset=0&limit=200", method: "DELETE", path: "/v1/projects/p1/promotion", reads: 1 },
  ])("sends a read $reads time(s) during $during", async ({ read, method, path, reads }) => {
    let releaseFirst!: (res: Response) => void;
    let getCalls = 0;
    vi.stubGlobal("fetch", vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if ((init?.method ?? "GET") !== "GET") return new Response(null, { status: 204 });
      getCalls++;
      if (getCalls === 1) return new Promise<Response>((resolve) => { releaseFirst = resolve; });
      return Response.json({ answer: getCalls });
    }));
    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
    const pending = lycaonJson<{ answer: number }>(conn, read, { signal: new AbortController().signal });
    await vi.waitFor(() => expect(releaseFirst).toBeTypeOf("function"));
    await lycaonFetch(conn, path, { method, body: method === "POST" ? "{}" : undefined });
    releaseFirst(Response.json({ answer: 1 }));
    expect(await pending).toEqual({ answer: reads });
    expect(getCalls).toBe(reads);
  });

  it("fires one-time effects only once per connection across two subscriptions", async () => {
    const appStore = createAppStore();
    const notices = createNoticeStore();
    registerNoticePublisher(notices);
    const scanListener = vi.fn();
    const unsubScan = appStore.subscribeCodeScans(scanListener);
    try {
      const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: "token" };
      const sessionId = "sess-two-subs";
      const errEvent = {
        v: 1,
        event_id: "evt-err-conn-1",
        cursor: "cur-1",
        entity_revision: 1,
        topic: "session",
        published_at: "2026-12-26T00:00:01Z",
        scope: { kind: "session", project_id: "p1", session_id: sessionId },
        data: {
          id: sessionId,
          project_id: "p1",
          action: "updated",
          status: "idle",
          host_error: { code: "provider_error", message: "Upstream error", retryable: true },
        },
      };
      const scanEvent = {
        v: 1,
        event_id: "evt-scan-conn-1",
        cursor: "cur-2",
        topic: "scan",
        published_at: "2026-12-26T00:00:02Z",
        scope: { kind: "project", project_id: "p1" },
        data: {
          scan_id: "scan-1",
          project_id: "p1",
          status: "completed",
          summary: "done",
        },
      };
      const opEvent = {
        v: 1,
        event_id: "evt-op-conn-1",
        cursor: "cur-3",
        topic: "source_operation",
        published_at: "2026-12-26T00:00:03Z",
        scope: { kind: "project", project_id: "p1" },
        data: {
          project_id: "p1",
          operation: {
            operation_id: "op-once-1",
            kind: "delete",
            state: "completed",
            complete: true,
          },
        },
      };
      const makeConnect = () => async function* (_c: unknown, _p: string, signal: AbortSignal) {
        yield { comment: "connected" };
        yield { data: JSON.stringify(errEvent) };
        yield { data: JSON.stringify(scanEvent) };
        yield { data: JSON.stringify(opEvent) };
        await new Promise<void>((resolve) => {
          if (signal.aborted) resolve();
          else signal.addEventListener("abort", () => resolve(), { once: true });
        });
      };

      const obs1 = observeSourceOperationCompletion(conn, "p1", "op-once-1");
      const sub1 = subscribeEvents(conn, "p1", {}, {
        appStore,
        storeActions: appStore.actions,
        connect: makeConnect(),
      });
      await obs1.result;
      await vi.waitFor(() => expect(scanListener).toHaveBeenCalledTimes(1));
      const noticeKey = noticeScopeKey({ kind: "session", projectId: "p1", sessionId });
      expect(notices.index().get(noticeKey)?.[0]?.repeats ?? 1).toBe(1);
      await sub1.close();

      // Second subscription on the same BackendConnection replays the same event IDs.
      let obs2Settled = false;
      const obs2 = observeSourceOperationCompletion(conn, "p1", "op-once-1");
      void obs2.result.then(() => { obs2Settled = true; });
      let replayDone = false;
      const sentinelEvent = {
        v: 1,
        event_id: "evt-sentinel-conn-2",
        cursor: "cur-4",
        topic: "providers",
        published_at: "2026-12-26T00:00:04Z",
        scope: { kind: "device" },
        data: { provider_id: "prov-1", action: "updated" },
      };
      const sub2 = subscribeEvents(conn, "p1", {
        providers: () => { replayDone = true; },
      }, {
        appStore,
        storeActions: appStore.actions,
        connect: async function* (_c, _p, signal) {
          yield { comment: "connected" };
          yield { data: JSON.stringify(errEvent) };
          yield { data: JSON.stringify(scanEvent) };
          yield { data: JSON.stringify(opEvent) };
          yield { data: JSON.stringify(sentinelEvent) };
          await new Promise<void>((resolve) => {
            if (signal.aborted) resolve();
            else signal.addEventListener("abort", () => resolve(), { once: true });
          });
        },
      });
      await vi.waitFor(() => expect(replayDone).toBe(true));
      expect(notices.index().get(noticeKey)?.[0]?.repeats ?? 1).toBe(1);
      expect(scanListener).toHaveBeenCalledTimes(1);
      expect(obs2Settled).toBe(false);
      obs2.close();
      await sub2.close();
    } finally {
      unsubScan();
      registerNoticePublisher(null);
    }
  });

  const runRealBootstrapReplayScenario = async (mode: "normal" | "transcript-throws" | "switch-away") => {
    clearSessionChatCacheForTests();
    const encoder = new TextEncoder();
    const sessionA: Session = {
      mode: "agent",
      started: true,
      root_session_id: "sess-a",
      id: "sess-a",
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "p1",
      posture: "build",
      status: "idle",
      workspace_path: "/tmp/p1",
      created_at: "2026-12-26T00:00:00Z",
      activity_at: "2026-12-26T00:00:00Z",
      updated_at: "2026-12-26T00:00:00Z",
    };
    const sessionB: Session = { ...sessionA, id: "sess-b", root_session_id: "sess-b" };
    const liveWorkerEvent = {
      v: 1,
      event_id: `evt-worker-live-${mode}`,
      cursor: "cur-2",
      topic: "worker",
      published_at: "2026-12-26T00:00:02Z",
      scope: { kind: "session", project_id: "p1", session_id: "sess-a" },
      data: {
        worker_id: "w-live",
        parent_session_id: "sess-a",
        project_id: "p1",
        label: "Live worker",
        status: "running",
        round: 1,
      },
    };
    const bootstrapPayload = {
      event_cursor: "cur-1",
      session: sessionA,
      transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
      progress: { steps: [], revision: 0 },
      turn_clock: { session_id: "sess-a", active_ms: 0, work_ms: 0, running: false },
      findings: { findings: [], revision: 0 },
      queue: { queue_items: [], hold: false, sending: false, revision: 0 },
      coordinator: {},
      background_outputs: [],
      previews: [],
      workers: [],
      checkpoints: [],
    };

    const appStore = createAppStore();
    const conn = { baseUrl: "http://127.0.0.1:8787", apiToken: `tok-${mode}` };

    const sseAfterCursors: Array<string | null> = [];
    let releaseBootstrap: ((res: Response) => void) | undefined;
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(String(input));
      if (url.pathname === "/v1/events") {
        const after = url.searchParams.get("after");
        sseAfterCursors.push(after);
        const stream = new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(encoder.encode(": connected\n\n"));
            controller.enqueue(encoder.encode(`data: ${JSON.stringify(liveWorkerEvent)}\n\n`));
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
      if (url.pathname === "/v1/sessions/sess-a/bootstrap") {
        return new Promise<Response>((resolve) => { releaseBootstrap = resolve; });
      }
      if (url.pathname === "/v1/sessions/sess-a/workflow-runs") {
        if (mode === "transcript-throws") {
          return new Response(JSON.stringify({ code: "internal_error", message: "boom" }), { status: 500 });
        }
        if (mode === "switch-away") {
          appStore.actions.setCurrentSession(sessionB);
        }
        return new Response(JSON.stringify({ runs: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.pathname === "/v1/sessions/sess-a/workflow/active") {
        return new Response(JSON.stringify({ code: "not_found", message: "none" }), { status: 404 });
      }
      return new Response(JSON.stringify([]), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }));

    const binding = bindAppConnection(connectionServicesFixture({ app: appStore }));
    setBackendConnection(conn);
    const client = createLycaonClient(conn);
    bindCreatedSession(appStore, sessionA);
    subscribeProjectEvents(appStore, "p1");

    try {
      // Wait for live worker event to arrive BEFORE the older bootstrap resolves.
      await vi.waitFor(() => expect(appStore.state.workers.map((w) => w.id)).toEqual(["w-live"]));

      const startPromise = mode === "normal"
        ? enrichCreatedSession(appStore, client, "sess-a", [], { projectId: "p1" })
        : resumeChatSession(appStore, client, "sess-a", [], undefined, { projectId: "p1" });
      await vi.waitFor(() => expect(releaseBootstrap).toBeTypeOf("function"));

      releaseBootstrap!(new Response(JSON.stringify(bootstrapPayload), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }));

      if (mode === "transcript-throws") {
        await expect(startPromise).rejects.toThrow();
      } else {
        await startPromise;
      }

      if (mode === "switch-away") {
        // Switch back to chat A after the superseded hydrate exited.
        appStore.actions.setCurrentSession(sessionA);
      }

      // Real replay from cur-1 must run on EVERY exit and restore w-live.
      await vi.waitFor(() => expect(sseAfterCursors).toContain("cur-1"));
      await vi.waitFor(() => expect(appStore.state.workers.map((w) => w.id)).toEqual(["w-live"]));
    } finally {
      disconnectAppBackend();
      binding.dispose();
    }
  };

  it("replays newer worker state after real bootstrap install on normal completion", async () => {
    await runRealBootstrapReplayScenario("normal");
  });

  it("replays newer worker state after real bootstrap install when transcript hydration fails", async () => {
    await runRealBootstrapReplayScenario("transcript-throws");
  });

  it("replays newer worker state after real bootstrap install when switching to another chat and back", async () => {
    await runRealBootstrapReplayScenario("switch-away");
  });

  it("replays slow chat X even when chat Y installs and finishes first on the same store", async () => {
    const appStore = createAppStore();
    const makeSession = (id: string): Session => ({
      mode: "agent",
      started: true,
      root_session_id: id,
      id,
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      project_id: "p1",
      posture: "build",
      status: "idle",
      workspace_path: "/tmp/p1",
      created_at: "2026-12-26T00:00:00Z",
      activity_at: "2026-12-26T00:00:00Z",
      updated_at: "2026-12-26T00:00:00Z",
    });
    const makeBootstrap = (id: string, cursor: string): SessionBootstrap => ({
      event_cursor: cursor,
      session: makeSession(id),
      transcript: { messages: [], watermark: 0, turn_clocks: {}, turn_loads: {} },
      progress: { steps: [], revision: 0 },
      turn_clock: { session_id: id, active_ms: 0, work_ms: 0, running: false },
      findings: { findings: [], revision: 0 },
      queue: { queue_items: [], hold: false, sending: false, revision: 0 },
      coordinator: {},
      background_outputs: [],
      previews: [],
      workers: [],
      checkpoints: [],
    });

    const replayedCursors: string[] = [];
    let releaseX!: () => void;
    const xHydrate = new Promise<void>((resolve) => {
      releaseX = resolve;
    });

    const chatX = applySessionBootstrapWithReplay(appStore, makeBootstrap("sess-x", "cur-x-1"), {
      resumeAfter: (cursor) => replayedCursors.push(cursor),
      hydrate: async () => {
        await xHydrate;
      },
    });

    await applySessionBootstrapWithReplay(appStore, makeBootstrap("sess-y", "cur-y-1"), {
      resumeAfter: (cursor) => replayedCursors.push(cursor),
      hydrate: async () => undefined,
    });
    expect(replayedCursors).toEqual(["cur-y-1"]);

    releaseX();
    await chatX;
    expect(replayedCursors).toEqual(["cur-y-1", "cur-x-1"]);
  });
});
