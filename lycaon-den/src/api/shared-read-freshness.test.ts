import { afterEach, describe, expect, it, vi } from "vitest";
import { createLycaonClient } from "./client-impl.ts";
import { subscribeEvents } from "./events.ts";
import { lycaonJson } from "./http.ts";
import { wireProject } from "./mocks/project-fixture.ts";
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
    releaseFirstGet(new Response(JSON.stringify(before), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await preDetachGet;

    expect(getCalls).toBe(2);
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
    releaseFirstGet(new Response(JSON.stringify(waiting), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    await preCancelGet;

    expect(getCalls).toBe(2);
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
        return new Promise<Response>((resolve) => { releaseReplacementGet = resolve; });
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
    releaseReplacementGet(new Response(JSON.stringify(after), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    const [res1, res2] = await Promise.all([postGet1, postGet2]);
    expect(getCalls).toBe(2);
    expect(res1.roots).toEqual([]);
    expect(res2.roots).toEqual([]);
  });

  it("preserves same-generation coalescing, narrow scope across unrelated writes, abort isolation, and connection isolation", async () => {
    const p1 = makeProject("p1", [], null, 1);
    const p1b = makeProject("p1", [], null, 1);
    let releaseP1A!: (res: Response) => void;
    let releaseP1B!: (res: Response) => void;
    let getP1ACalls = 0;
    let getP1BCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "http://127.0.0.1:8787/v1/projects/p1" && (init?.method ?? "GET") === "GET") {
        getP1ACalls++;
        return new Promise<Response>((resolve) => { releaseP1A = resolve; });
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

    // Start GET p1 on connA and connB.
    const readA1 = clientA.getProject("p1");
    const readB1 = clientB.getProject("p1");
    await vi.waitFor(() => expect(releaseP1A).toBeTypeOf("function"));
    await vi.waitFor(() => expect(releaseP1B).toBeTypeOf("function"));

    // Unrelated write to p2 on connA must NOT evict GET p1 on connA.
    await clientA.createProjectRemoval("p2", { operation_id: "op-2", root_id: "r2", assessment_token: "tok", remove_extensions: [], force: false });
    const readA2 = clientA.getProject("p1");
    expect(getP1ACalls).toBe(1);

    // Write to p1 on connA must NOT evict GET p1 on connB.
    await clientA.createProjectRemoval("p1", { operation_id: "op-1", root_id: "r1", assessment_token: "tok", remove_extensions: [], force: false });
    const readB2 = clientB.getProject("p1");
    expect(getP1BCalls).toBe(1);

    releaseP1A(new Response(JSON.stringify(p1), { status: 200, headers: { "Content-Type": "application/json" } }));
    releaseP1B(new Response(JSON.stringify(p1b), { status: 200, headers: { "Content-Type": "application/json" } }));
    const [a1, a2, b1, b2] = await Promise.all([readA1, readA2, readB1, readB2]);
    expect(a1.id).toBe("p1");
    expect(a2.id).toBe("p1");
    expect(a1).not.toBe(a2);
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
});
