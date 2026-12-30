import { afterEach, describe, expect, it, vi } from "vitest";
import { createLycaonClient } from "./client-impl.ts";
import { subscribeEvents } from "./events.ts";
import { lycaonJson } from "./http.ts";
import { wireProject } from "./mocks/project-fixture.ts";
import { createAppStore } from "../store/app-state.ts";
import { createNoticeStore, registerNoticePublisher } from "../notices/notice-store.ts";
import { noticeScopeKey } from "../notices/notice-scope.ts";
import { createProjectsStore } from "../store/projects-store.ts";
import type { FolderDetect, Project, ProjectEvent } from "./types.ts";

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
  afterEach(() => vi.unstubAllGlobals());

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
      if (url === "http://127.0.0.1:8787/v1/projects/p1/roots/r1" && init?.method === "DELETE") {
        return new Response(null, { status: 204 });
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
    await clientB.detachProjectRoot("p1", "r1");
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

  it("prevents stale pre-cancel GET from clobbering promotion (same roots_generation) under reverse layering (B reads, A mutates, B refreshes)", async () => {
    const r1 = makeRoot("r1");
    const waiting = makeProject("p1", [r1], {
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
      if (url === "http://127.0.0.1:8787/v1/projects/p1/roots/r1" && init?.method === "DELETE") {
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
    const deleting = client.detachProjectRoot("p1", "r1");
    await vi.waitFor(() => expect(releaseDelete).toBeTypeOf("function"));

    const midMutationGet = client.getProject("p1");
    await vi.waitFor(() => expect(releaseDuringGet).toBeTypeOf("function"));

    // Mutation finishes -> mid-mutation GET must be evicted.
    releaseDelete(new Response(null, { status: 204 }));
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
      if (url === "http://127.0.0.1:8787/v1/projects/p2/roots/r2" && init?.method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p1/roots/r1" && init?.method === "DELETE") {
        return new Response(null, { status: 204 });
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
    await clientA.detachProjectRoot("p2", "r2");
    const readA2 = clientA.getProject("p1");
    expect(getP1ACalls).toBe(2);

    // Writes on connA do not evict running reads on connB.
    await clientA.detachProjectRoot("p1", "r1");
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

    await client.deleteProjectSource("p1", "src/removed.ts", { operationId: "op-delete-1" });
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
      if (url === "http://127.0.0.1:8787/v1/projects/p1/roots/r1" && method === "DELETE") {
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

    await client.detachProjectRoot("p1", "r1");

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
      if (url === "http://127.0.0.1:8787/v1/projects/p2/roots/r1" && method === "DELETE") {
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected ${method} ${url}`);
    });

    const boundedRead = client.getProject("p2");
    for (let attempt = 1; attempt <= 3; attempt++) {
      await vi.waitFor(() => expect(boundedResolvers).toHaveLength(attempt));
      await client.detachProjectRoot("p2", "r1");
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
});
