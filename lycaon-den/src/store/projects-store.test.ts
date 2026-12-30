import { deferred } from "../chat/session/session-lifecycle-test-fixture.ts";
import { stubClient } from "../test/client-fixture.ts";
import type { LycaonClient } from "../api/client.ts";
import type { Project } from "../api/types.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createLycaonClient } from "../api/client-impl.ts";
import { errorOf, isLoaded, isResolved } from "./load-state.ts";
import { createProjectsStore, type SseBus } from "./projects-store.ts";
import { wireProject } from "../api/mocks/project-fixture.ts";
import { readFileBufferSource } from "../files/source/files-source-read.ts";
import { applySourceChangesEvent } from "../files/source/source-events.ts";
import { chatLocationsEpoch } from "../files/source/chat-locations.ts";

function createBus(): { bus: SseBus; emit: (ev: any) => void } {
  let cb: ((ev: any) => void) | undefined;
  return {
    bus: {
      onProjectEvent(next) {
        cb = next;
        return () => {
          cb = undefined;
        };
      },
    },
    emit(ev) {
      cb?.(ev);
    },
  };
}

describe("projects-store pending edits", () => {
  it("shows a star at once and keeps it over a stale host update until the host answers", async () => {
    const { bus, emit } = createBus();
    const store = createProjectsStore(() => null, bus);
    const host = { ...wireProject("/a", "p1"), starred: false };
    store.load([host]);
    let answer!: (project: typeof host) => void;
    const starring = store.applyPatch("p1", { starred: true }, () =>
      new Promise((resolve) => {
        answer = resolve;
      }),
    );
    expect(store.byId("p1")?.starred).toBe(true);

    emit({ action: "updated", id: "p1", project: host });
    expect(store.byId("p1")?.starred).toBe(true);

    answer({ ...host, starred: true });
    await starring;
    expect(store.byId("p1")?.starred).toBe(true);
    emit({ action: "updated", id: "p1", project: { ...host, starred: false } });
    expect(store.byId("p1")?.starred).toBe(false);
  });

  it("restores the host row and rethrows when the edit fails", async () => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    const host = { ...wireProject("/a", "p1"), name: "Original" };
    store.load([host]);

    const renaming = store.applyPatch("p1", { name: "Renamed" }, () =>
      Promise.reject(new Error("offline")),
    );
    expect(store.byId("p1")?.name).toBe("Renamed");
    await expect(renaming).rejects.toThrow("offline");
    expect(store.byId("p1")?.name).toBe("Original");
  });
});

describe("projects-store", () => {
  it("hydrates projects from listProjects", async () => {
    const { bus } = createBus();
    const client = {
      listProjects: async () => [wireProject("/a", "p1"), wireProject("/b", "p2")],
    } as any;
    const store = createProjectsStore(() => client, bus);
    await store.hydrate();
    expect(isLoaded(store.state.registry)).toBe(true);
    expect(store.state.projects.map((p) => p.id)).toEqual(["p1", "p2"]);
  });

  it("load replaces registry from connect path", () => {
    const { bus } = createBus();
    const client = {
      listProjects: async () => [wireProject("/a", "p1"), wireProject("/b", "p2")],
    } as any;
    const store = createProjectsStore(() => client, bus);
    store.load([wireProject("/c", "p3")]);
    expect(isLoaded(store.state.registry)).toBe(true);
    expect(store.state.projects.map((p) => p.id)).toEqual(["p3"]);
  });

  it("seeds stale registry rows before server hydrate", () => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    store.seedFromSnapshot([
      {
        id: "p1",
        name: "Cached",
        roots: [
          {
            id: "r1",
            path: "/tmp/p",
            label: "p",
            is_primary: true,
            added_at: "2025-01-01T00:00:00Z",
            kind: "attached",
          },
        ],
        outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
        roots_generation: 0,
        session_count: 2,
        starred: false,
        is_draft: false,
        promotion: null,
        last_opened_at: "2025-01-02T00:00:00Z",
        created_at: "2025-01-01T00:00:00Z",
      },
    ]);
    expect(isLoaded(store.state.registry)).toBe(false);
    expect(store.summary("p1")?.displayName).toBe("Cached");
  });

  it("resolves a failed hydrate so the shell nav does not hang", async () => {
    const { bus } = createBus();
    const client = {
      listProjects: async () => {
        throw new Error("backend restarted");
      },
    } as any;
    const store = createProjectsStore(() => client, bus);
    store.seedFromSnapshot([
      {
        id: "p1",
        name: "Cached",
        roots: [],
        outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
        roots_generation: 0,
        session_count: 0,
        starred: false,
        is_draft: false,
        promotion: null,
        last_opened_at: "2025-01-02T00:00:00Z",
        created_at: "2025-01-01T00:00:00Z",
      },
    ]);
    await store.hydrate();
    // Cache rows can render; empty-state copy still waits for the registry.
    expect(isResolved(store.state.registry)).toBe(true);
    expect(isLoaded(store.state.registry)).toBe(false);
    expect(store.state.projects.map((p) => p.id)).toEqual(["p1"]);
  });

  it("resolves when no backend client is available", async () => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    store.seedFromSnapshot([
      {
        id: "p1",
        name: "Cached",
        roots: [],
        outside_root_id: "0e5f1c2a-6b7d-4e8f-9a0b-1c2d3e4f5a6b",
        roots_generation: 0,
        session_count: 0,
        starred: false,
        is_draft: false,
        promotion: null,
        last_opened_at: "2025-01-02T00:00:00Z",
        created_at: "2025-01-01T00:00:00Z",
      },
    ]);
    await store.hydrate();
    expect(isResolved(store.state.registry)).toBe(true);
    expect(isLoaded(store.state.registry)).toBe(false);
  });

  it("applies project.created and project.deleted SSE updates", async () => {
    const { bus, emit } = createBus();
    const client = { listProjects: async () => [] } as any;
    const store = createProjectsStore(() => client, bus);
    await store.hydrate();
    emit({ id: "p1", action: "created", project: wireProject("/a", "p1") });
    emit({ id: "p1", action: "deleted" });
    expect(store.state.projects).toEqual([]);
  });

  it("drop syncs cached projects to disk when loaded", async () => {
    const { bus } = createBus();
    const client = {
      listProjects: async () => [wireProject("/a", "p1"), wireProject("/b", "p2")],
    } as any;
    const store = createProjectsStore(() => client, bus);
    await store.hydrate();
    store.drop("p1");
    expect(store.state.projects.map((p) => p.id)).toEqual(["p2"]);
    const { getAppStateSnapshot } = await import("./app-state-snapshot.ts");
    expect(getAppStateSnapshot().cachedProjects?.map((p) => p.id)).toEqual(["p2"]);
  });

  it("reconciles outside root registration across cached, refreshed, and removed projects", async () => {
    const { outsideRootId } = await import("../files/source/outside-namespace.ts");
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    store.seedFromSnapshot([
      {
        id: "p-cached-drop",
        name: "Cached Drop",
        roots: [
          {
            id: "r-drop",
            path: "/drop",
            label: "drop",
            is_primary: true,
            added_at: "2025-01-01T00:00:00Z",
            kind: "attached",
          },
        ],
        outside_root_id: "out-cached-drop",
        roots_generation: 0,
        session_count: 0,
        starred: false,
        is_draft: false,
        promotion: null,
        last_opened_at: "2025-01-01T00:00:00Z",
        created_at: "2025-01-01T00:00:00Z",
      },
      {
        id: "p-refresh",
        name: "Refresh",
        roots: [
          {
            id: "r-refresh",
            path: "/refresh",
            label: "refresh",
            is_primary: true,
            added_at: "2025-01-01T00:00:00Z",
            kind: "attached",
          },
        ],
        outside_root_id: "out-cached-old",
        roots_generation: 0,
        session_count: 0,
        starred: false,
        is_draft: false,
        promotion: null,
        last_opened_at: "2025-01-02T00:00:00Z",
        created_at: "2025-01-01T00:00:00Z",
      },
    ]);
    expect(outsideRootId("p-cached-drop")).toBe("out-cached-drop");
    expect(outsideRootId("p-refresh")).toBe("out-cached-old");

    store.load([
      { ...wireProject("/refresh", "p-refresh"), outside_root_id: "out-host-new" },
    ]);
    expect(outsideRootId("p-cached-drop")).toBeUndefined();
    expect(outsideRootId("p-refresh")).toBe("out-host-new");

    store.drop("p-refresh");
    expect(outsideRootId("p-refresh")).toBeUndefined();
  });

  it("a failed hydrate records the error instead of settling an empty registry", async () => {
    const { bus } = createBus();
    const client = {
      listProjects: async () => {
        throw new Error("sidecar unreachable");
      },
    } as any;
    const store = createProjectsStore(() => client, bus);
    await store.hydrate();
    // First-run copy waits for a settled registry.
    expect(isLoaded(store.state.registry)).toBe(false);
    expect(errorOf(store.state.registry)).toBe("sidecar unreachable");
  });

  it("a missing client records a failure rather than a settled empty registry", async () => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    await store.hydrate();
    expect(store.state.registry.state).toBe("error");
  });

  it("seeds outsideRootId from loaded project metadata so outside reads and events work before workspace settles", async () => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    const projectId = "p-outside-seed-before-workspace";
    const outsideId = "outside-root-before-workspace";
    store.load([{ ...wireProject("/a", projectId), outside_root_id: outsideId }]);

    const getProjectSource = vi.fn().mockResolvedValue({
      file_id: "file-99", version_id: "v1", workspace_id: "ws-1", workspace_kind: "project",
      root_id: outsideId, path: "tmp/a.txt", content: "hi", over_limit: false, binary: false,
      size_bytes: 2, encoding: "utf-8", sha256: "abc", writable: true,
    });
    const client = stubClient({ getProjectSource });
    await readFileBufferSource(client, projectId, {
      rootId: outsideId, path: "tmp/a.txt", fileId: "file-99", encoding: "utf-8", jobId: undefined,
    });
    expect(getProjectSource).toHaveBeenCalledWith(projectId, "tmp/a.txt", expect.objectContaining({
      rootId: outsideId,
      fileId: "file-99",
    }));

    const beforeEpoch = chatLocationsEpoch(projectId);
    applySourceChangesEvent({
      project_id: projectId,
      workspace_id: "ws-1",
      workspace_kind: "project",
      resync: false,
      changes: [{ root_id: outsideId, path: "tmp/a.txt", op: "write", origin: "agent", changed_at: "2026-10-11T00:00:00Z" }],
    });
    expect(chatLocationsEpoch(projectId)).toBe(beforeEpoch + 1);
  });
});


describe("project request ordering", () => {
  it.each(["older first", "newer first"])("keeps the latest edit when responses finish %s", async (order) => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    const host = wireProject("/a", "p1");
    store.load([host]);
    let answerOld!: (project: Project) => void;
    let answerNew!: (project: Project) => void;
    const old = store.applyPatch("p1", { name: "Old" }, () => new Promise((resolve) => { answerOld = resolve; }));
    const fresh = store.applyPatch("p1", { name: "New" }, () => new Promise((resolve) => { answerNew = resolve; }));
    if (order === "older first") {
      answerOld({ ...host, name: "Old" });
      await old;
      expect(store.byId("p1")?.name).toBe("New");
      answerNew({ ...host, name: "New" });
    } else {
      answerNew({ ...host, name: "New" });
      await fresh;
      answerOld({ ...host, name: "Old" });
    }
    await Promise.all([old, fresh]);
    expect(store.byId("p1")?.name).toBe("New");
  });

  it("rolls a failed latest edit back to the preceding confirmed response", async () => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    const host = wireProject("/a", "p1");
    store.load([host]);
    let answerOld!: (project: Project) => void;
    let rejectNew!: (error: Error) => void;
    const old = store.applyPatch("p1", { name: "Confirmed" }, () => new Promise((resolve) => { answerOld = resolve; }));
    const fresh = store.applyPatch("p1", { name: "Failed" }, () => new Promise((_resolve, reject) => { rejectNew = reject; }));
    answerOld({ ...host, name: "Confirmed" });
    await old;
    rejectNew(new Error("offline"));
    await expect(fresh).rejects.toThrow("offline");
    expect(store.byId("p1")?.name).toBe("Confirmed");
  });

  it("installs an earlier successful edit after the latest edit fails first", async () => {
    const { bus } = createBus();
    const store = createProjectsStore(() => null, bus);
    const host = wireProject("/a", "p1");
    store.load([host]);
    let answerOld!: (project: Project) => void;
    let rejectNew!: (error: Error) => void;
    const old = store.applyPatch("p1", { name: "Confirmed" }, () => new Promise((resolve) => { answerOld = resolve; }));
    const fresh = store.applyPatch("p1", { name: "Failed" }, () => new Promise((_resolve, reject) => { rejectNew = reject; }));
    rejectNew(new Error("offline"));
    await expect(fresh).rejects.toThrow("offline");
    answerOld({ ...host, name: "Confirmed" });
    await old;
    expect(store.byId("p1")?.name).toBe("Confirmed");
  });

  it("does not resurrect a deleted project when its mutation returns", async () => {
    const { bus, emit } = createBus();
    const store = createProjectsStore(() => null, bus);
    const host = wireProject("/a", "p1");
    store.load([host]);
    let answer!: (project: Project) => void;
    const changing = store.applyPatch("p1", { name: "Updated" }, () => new Promise((resolve) => { answer = resolve; }));
    emit({ id: "p1", action: "deleted" });
    answer({ ...host, name: "Updated" });
    await changing;
    expect(store.byId("p1")).toBeUndefined();
  });

  it("re-reads a list superseded by a project event", async () => {
    const { bus, emit } = createBus();
    const host = wireProject("/a", "p1");
    let answer!: (projects: Project[]) => void;
    const listProjects = vi.fn().mockImplementationOnce(() => new Promise<Project[]>((resolve) => { answer = resolve; })).mockResolvedValue([]);
    const client = stubClient({ listProjects });
    const store = createProjectsStore(() => client, bus);
    store.load([host]);
    const reading = store.hydrate();
    emit({ id: "p1", action: "deleted" });
    answer([host]);
    await reading;
    expect(store.state.projects).toEqual([]);
    expect(listProjects).toHaveBeenCalledTimes(2);
    expect(isLoaded(store.state.registry)).toBe(true);
  });

  it("keeps a new connection's rows when the old list finishes", async () => {
    const { bus } = createBus();
    let answer!: (projects: Project[]) => void;
    let client = stubClient({ listProjects: () => new Promise<Project[]>((resolve) => { answer = resolve; }) });
    const store = createProjectsStore(() => client, bus);
    const old = store.hydrate();
    client = stubClient({ listProjects: async () => [wireProject("/new", "new")] });
    await store.hydrate();
    answer([wireProject("/old", "old")]);
    await old;
    expect(store.state.projects.map((project) => project.id)).toEqual(["new"]);
  });

  it("drops a stale single-project read when an event deletes the project", async () => {
    const { bus, emit } = createBus();
    const host = { ...wireProject("/a", "p1"), leftover_draft_path: "/drafts/p1" };
    let answer!: (project: Project) => void;
    const getProject = vi.fn().mockImplementationOnce(() => new Promise<Project>((resolve) => { answer = resolve; }));
    const client = stubClient({ getProject });
    const store = createProjectsStore(() => client, bus);
    store.load([host]);
    const reading = store.refreshProject("p1");
    emit({ id: "p1", action: "deleted" });
    answer(host);
    await reading;
    expect(store.byId("p1")).toBeUndefined();
    expect(getProject).toHaveBeenCalledTimes(1);
  });

  it("re-reads a single project when an event ends cleanup before getProject returns", async () => {
    const { bus, emit } = createBus();
    const host = { ...wireProject("/a", "p1"), leftover_draft_path: "/drafts/p1" };
    const { leftover_draft_path: _, ...cleaned } = host;
    let answer!: (project: Project) => void;
    const getProject = vi.fn()
      .mockImplementationOnce(() => new Promise<Project>((resolve) => { answer = resolve; }))
      .mockResolvedValueOnce(cleaned);
    const client = stubClient({ getProject });
    const store = createProjectsStore(() => client, bus);
    store.load([host]);
    const reading = store.refreshProject("p1");
    emit({ id: "p1", action: "updated", project: cleaned });
    answer(host);
    await reading;
    expect(store.byId("p1")?.leftover_draft_path).toBeUndefined();
    expect(getProject).toHaveBeenCalledTimes(2);
  });

  it("completes refreshProject(A) without retrying when unrelated project B changes during every read", async () => {
    const { bus, emit } = createBus();
    const p1 = { ...wireProject("/a", "p1"), leftover_draft_path: "/drafts/p1" };
    const { leftover_draft_path: _, ...p1Cleaned } = p1;
    const p2 = wireProject("/b", "p2");
    let answer!: (project: Project) => void;
    const getProject = vi.fn()
      .mockImplementationOnce(() => new Promise<Project>((resolve) => { answer = resolve; }));
    const client = stubClient({ getProject });
    const store = createProjectsStore(() => client, bus);
    store.load([p1, p2]);
    const reading = store.refreshProject("p1");
    emit({ id: "p2", action: "updated", project: { ...p2, name: "Renamed-1" } });
    emit({ id: "p2", action: "updated", project: { ...p2, name: "Renamed-2" } });
    answer(p1Cleaned);
    await reading;
    expect(store.byId("p1")?.leftover_draft_path).toBeUndefined();
    expect(store.byId("p2")?.name).toBe("Renamed-2");
    expect(getProject).toHaveBeenCalledTimes(1);
  });

  it("drops superseded concurrent same-target refreshProject reads and cleans up read tokens", async () => {
    const { bus } = createBus();
    const initial = wireProject("/a", "p1");
    const stale = { ...initial, name: "Stale-1" };
    const fresh = { ...initial, name: "Fresh-2" };
    const next = { ...initial, name: "Next-3" };
    let resolveFirst!: (project: Project) => void;
    let resolveSecond!: (project: Project) => void;
    const getProject = vi.fn()
      .mockImplementationOnce(() => new Promise<Project>((resolve) => { resolveFirst = resolve; }))
      .mockImplementationOnce(() => new Promise<Project>((resolve) => { resolveSecond = resolve; }))
      .mockResolvedValueOnce(next);
    const client = stubClient({ getProject });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const first = store.refreshProject("p1");
    const second = store.refreshProject("p1");
    resolveSecond(fresh);
    await second;
    expect(store.byId("p1")?.name).toBe("Fresh-2");

    // First read resolves after second; must be dropped without overwriting or retrying.
    resolveFirst(stale);
    await first;
    expect(store.byId("p1")?.name).toBe("Fresh-2");
    expect(getProject).toHaveBeenCalledTimes(2);

    // Token cleanup allows subsequent refreshes to proceed cleanly.
    await store.refreshProject("p1");
    expect(store.byId("p1")?.name).toBe("Next-3");
    expect(getProject).toHaveBeenCalledTimes(3);
  });

  it("drops stale refreshProject results and errors across A -> B -> A client swaps with zero intervening registry reads", async () => {
    const { bus } = createBus();
    const initial = wireProject("/a", "p1");
    const staleFromFirstA = { ...initial, name: "Stale-A1" };
    let generation = 1;
    const clientA = stubClient({
      getProject: vi.fn().mockImplementationOnce(() => new Promise<Project>((resolve) => { resolveSuccess = resolve; }))
        .mockImplementationOnce(() => new Promise<Project>((_resolve, reject) => { rejectStale = reject; })),
    });
    let resolveSuccess!: (project: Project) => void;
    let rejectStale!: (err: Error) => void;
    let currentClient: LycaonClient | null = clientA;
    const store = createProjectsStore(
      () => currentClient,
      bus,
      {
        captureClientGuard(captured) {
          const gen = generation;
          return () => generation === gen && currentClient === captured;
        },
      },
    );
    store.load([initial]);

    // 1. Stale success after A -> B -> A with no intervening refresh().
    const reading1 = store.refreshProject("p1");
    currentClient = stubClient();
    generation++;
    currentClient = clientA;
    generation++;
    resolveSuccess(staleFromFirstA);
    await reading1;
    expect(store.byId("p1")?.name).toBe(initial.name);

    // 2. Stale error after A -> B -> A must not reject caller.
    const reading2 = store.refreshProject("p1");
    currentClient = stubClient();
    generation++;
    currentClient = clientA;
    generation++;
    rejectStale(new Error("stale disconnect error"));
    await expect(reading2).resolves.toBeDefined();
    expect(store.byId("p1")?.name).toBe(initial.name);
  });

  it("drops pre-removal refreshProject results even if the same project id is re-added while in flight", async () => {
    const { bus, emit } = createBus();
    const original = { ...wireProject("/a", "p1"), name: "Original" };
    const readded = { ...wireProject("/a", "p1"), name: "Readded" };
    let resolveOld!: (project: Project) => void;
    const getProject = vi.fn().mockImplementationOnce(() => new Promise<Project>((resolve) => { resolveOld = resolve; }));
    const client = stubClient({ getProject });
    const store = createProjectsStore(() => client, bus);
    store.load([original]);

    const reading = store.refreshProject("p1");
    emit({ id: "p1", action: "deleted" });
    emit({ id: "p1", action: "updated", project: readded });
    resolveOld({ ...original, name: "Stale-Pre-Delete" });
    await reading;
    expect(store.byId("p1")?.name).toBe("Readded");
    expect(getProject).toHaveBeenCalledTimes(1);
  });

  it("re-reads and preserves active same-target holds when applyPatch starts during refreshProject", async () => {
    const { bus } = createBus();
    const initial = { ...wireProject("/a", "p1"), name: "Initial", starred: false };
    const prePatchHost = { ...initial, name: "Pre-Patch-Host", starred: false };
    const postPatchHost = { ...initial, name: "Post-Patch-Host", starred: false };
    let resolveFirst!: (project: Project) => void;
    let resolvePatch!: (project: Project) => void;
    const getProject = vi.fn()
      .mockImplementationOnce(() => new Promise<Project>((resolve) => { resolveFirst = resolve; }))
      .mockResolvedValueOnce(postPatchHost);
    const client = stubClient({ getProject });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const reading = store.refreshProject("p1");
    const patching = store.applyPatch("p1", { starred: true }, () => new Promise<Project>((resolve) => { resolvePatch = resolve; }));
    resolveFirst(prePatchHost);
    await reading;
    // Re-read ran because applyPatch bumped p1's version; active hold keeps starred: true over postPatchHost.
    expect(getProject).toHaveBeenCalledTimes(2);
    expect(store.byId("p1")?.name).toBe("Post-Patch-Host");
    expect(store.byId("p1")?.starred).toBe(true);

    resolvePatch({ ...postPatchHost, starred: true });
    await patching;
    expect(store.byId("p1")?.starred).toBe(true);
  });

  it("skips refreshProject when disconnected or when the project is unknown", async () => {
    const { bus } = createBus();
    const host = wireProject("/a", "p1");
    const getProject = vi.fn();
    let client: ReturnType<typeof stubClient> | null = null;
    const store = createProjectsStore(() => client, bus);
    store.load([host]);

    expect(await store.refreshProject("p1")).toEqual(host);
    expect(getProject).not.toHaveBeenCalled();

    client = stubClient({ getProject });
    expect(await store.refreshProject("missing")).toBeUndefined();
    expect(getProject).not.toHaveBeenCalled();
  });

  it("drops a stale single-project read on client switch alone before a healthy refresh", async () => {
    const { bus } = createBus();
    const initial = { ...wireProject("/a", "p1"), name: "Initial" };
    const stale = { ...initial, name: "StaleOldConnection" };
    const current = { ...initial, name: "NewConnection" };
    let answerOld!: (project: Project) => void;
    const oldGetProject = vi.fn(() => new Promise<Project>((resolve) => { answerOld = resolve; }));
    const newGetProject = vi.fn().mockResolvedValue(current);
    let client: ReturnType<typeof stubClient> = stubClient({ getProject: oldGetProject });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const pending = store.refreshProject("p1");
    client = stubClient({ getProject: newGetProject });

    answerOld(stale);
    const settled = await pending;
    expect(settled).toEqual(initial);
    expect(store.byId("p1")).toEqual(initial);
    expect(oldGetProject).toHaveBeenCalledTimes(1);
    expect(newGetProject).not.toHaveBeenCalled();

    const refreshed = await store.refreshProject("p1");
    expect(refreshed?.name).toBe("NewConnection");
    expect(store.byId("p1")?.name).toBe("NewConnection");
    expect(newGetProject).toHaveBeenCalledTimes(1);
  });

  it("drops a stale single-project read on disconnect alone before a healthy refresh", async () => {
    const { bus } = createBus();
    const initial = { ...wireProject("/a", "p1"), name: "Initial" };
    const stale = { ...initial, name: "StaleDisconnectedRead" };
    const reconnected = { ...initial, name: "Reconnected" };
    let answerOld!: (project: Project) => void;
    const oldGetProject = vi.fn(() => new Promise<Project>((resolve) => { answerOld = resolve; }));
    const newGetProject = vi.fn().mockResolvedValue(reconnected);
    let client: ReturnType<typeof stubClient> | null = stubClient({ getProject: oldGetProject });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const pending = store.refreshProject("p1");
    client = null;

    answerOld(stale);
    const settled = await pending;
    expect(settled).toEqual(initial);
    expect(store.byId("p1")).toEqual(initial);
    expect(oldGetProject).toHaveBeenCalledTimes(1);

    client = stubClient({ getProject: newGetProject });
    const refreshed = await store.refreshProject("p1");
    expect(refreshed?.name).toBe("Reconnected");
    expect(store.byId("p1")?.name).toBe("Reconnected");
    expect(newGetProject).toHaveBeenCalledTimes(1);
  });

  it("clears a previous client's optimistic hold and pending edit on refreshProject after switch", async () => {
    const { bus } = createBus();
    const initial = { ...wireProject("/a", "p1"), name: "Initial" };
    const fresh = { ...initial, name: "FreshFromNewClient" };
    let answerOldEdit!: (project: Project) => void;
    const newGetProject = vi.fn().mockResolvedValue(fresh);
    let client = stubClient({});
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const pendingEdit = store.applyPatch(
      "p1",
      { name: "OldPendingEdit" },
      () => new Promise<Project>((resolve) => { answerOldEdit = resolve; }),
    );
    expect(store.byId("p1")?.name).toBe("OldPendingEdit");

    client = stubClient({ getProject: newGetProject });
    const refreshed = await store.refreshProject("p1");
    expect(refreshed?.name).toBe("FreshFromNewClient");
    expect(store.byId("p1")?.name).toBe("FreshFromNewClient");

    answerOldEdit({ ...initial, name: "StaleOldEditAnswer" });
    await pendingEdit;
    expect(store.byId("p1")?.name).toBe("FreshFromNewClient");
  });
});

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("projects-store shared-read freshness", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("bypasses a held shared read when refreshProject replaces an in-flight read and installs the newer answer", async () => {
    const { bus } = createBus();
    const initial = { ...wireProject("/a", "p1"), name: "Initial" };
    const stale = { ...initial, name: "Stale" };
    const fresh = { ...initial, name: "Fresh" };
    let resolveFirst!: (response: Response) => void;
    let resolveSecond!: (response: Response) => void;
    const fetchMock = vi.fn()
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveFirst = resolve; }))
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveSecond = resolve; }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const first = store.refreshProject("p1");
    expect(fetchMock).toHaveBeenCalledTimes(1);

    const second = store.refreshProject("p1");
    expect(fetchMock).toHaveBeenCalledTimes(2);

    resolveFirst(jsonResponse(stale));
    await first;
    expect(store.byId("p1")?.name).toBe("Initial");

    resolveSecond(jsonResponse(fresh));
    await second;
    expect(store.byId("p1")?.name).toBe("Fresh");
  });

  it("bypasses a held shared read when refreshProject follows a project event", async () => {
    const { bus, emit } = createBus();
    const initial = { ...wireProject("/a", "p1"), name: "Initial" };
    const eventRow = { ...initial, name: "FromEvent" };
    const stale = { ...initial, name: "StalePreEvent" };
    const fresh = { ...initial, name: "FreshPostEvent" };
    let resolveFirst!: (response: Response) => void;
    let resolveSecond!: (response: Response) => void;
    const fetchMock = vi.fn()
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveFirst = resolve; }))
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveSecond = resolve; }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const prior = client.getProject("p1");
    expect(fetchMock).toHaveBeenCalledTimes(1);

    emit({ id: "p1", action: "updated", project: eventRow });
    const refreshed = store.refreshProject("p1");
    expect(fetchMock).toHaveBeenCalledTimes(2);

    resolveFirst(jsonResponse(stale));
    await prior;
    expect(store.byId("p1")?.name).toBe("FromEvent");

    resolveSecond(jsonResponse(fresh));
    await refreshed;
    expect(store.byId("p1")?.name).toBe("FreshPostEvent");
  });

  it("bypasses a held shared read when refresh replaces an in-flight registry read", async () => {
    const { bus } = createBus();
    const stale = { ...wireProject("/a", "p1"), name: "StaleList" };
    const fresh = { ...wireProject("/a", "p1"), name: "FreshList" };
    let resolveFirst!: (response: Response) => void;
    let resolveSecond!: (response: Response) => void;
    const fetchMock = vi.fn()
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveFirst = resolve; }))
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { resolveSecond = resolve; }));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
    const store = createProjectsStore(() => client, bus);

    const first = store.refresh(client);
    expect(fetchMock).toHaveBeenCalledTimes(1);

    const second = store.refresh(client);
    expect(fetchMock).toHaveBeenCalledTimes(2);

    resolveFirst(jsonResponse({ projects: [stale] }));
    await first;
    expect(store.byId("p1")).toBeUndefined();

    resolveSecond(jsonResponse({ projects: [fresh] }));
    await second;
    expect(store.byId("p1")?.name).toBe("FreshList");
  });

  it("shares one in-flight request across two reads without an event", async () => {
    const { bus } = createBus();
    const initial = { ...wireProject("/a", "p1"), name: "Initial" };
    const shared = { ...initial, name: "SharedAnswer" };
    let resolveFetch!: (response: Response) => void;
    const fetchMock = vi.fn(
      () => new Promise<Response>((resolve) => { resolveFetch = resolve; }),
    );
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);

    const external = client.getProject("p1");
    const refreshed = store.refreshProject("p1");
    expect(fetchMock).toHaveBeenCalledTimes(1);

    resolveFetch(jsonResponse(shared));
    const [externalResult, storeResult] = await Promise.all([external, refreshed]);
    expect(externalResult.name).toBe("SharedAnswer");
    expect(storeResult?.name).toBe("SharedAnswer");
    expect(store.byId("p1")?.name).toBe("SharedAnswer");
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });
});

describe.each(["project", "registry"])("%s reads across project changes", (target) => {
  afterEach(() => vi.unstubAllGlobals());

  function fixture() {
    const { bus, emit } = createBus();
    const initial = wireProject("/a", "p1", "Initial");
    const latest = { ...initial, name: "Latest" };
    const response = (row: Project) => jsonResponse(target === "project" ? row : { projects: [row] });
    const fetchMock = vi.fn(async () => response(latest));
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://fixture.invalid", apiToken: "fixture" });
    const store = createProjectsStore(() => client, bus);
    store.load([initial]);
    const refresh = () => target === "project" ? store.refreshProject(initial.id) : store.refresh(client);
    function holdExternalRead() {
      const held = deferred<Response>();
      fetchMock.mockReturnValueOnce(held.promise);
      const external = target === "project" ? client.getProject(initial.id) : client.listProjects();
      return (row: Project) => {
        held.resolve(response(row));
        return external;
      };
    }
    return { store, emit, initial, latest, fetchMock, refresh, holdExternalRead, response };
  }

  it("does not restore an older row from a shared read started before upsert", async () => {
    const { store, initial, latest, refresh, holdExternalRead } = fixture();
    const finish = holdExternalRead();
    store.upsert({ ...initial, name: "Local" });
    const reading = refresh();
    await finish(initial);
    await reading;
    expect(store.byId(initial.id)).toEqual(latest);
  });

  it("requires a new answer when a patch settles after an interim refresh", async () => {
    const { store, initial, latest, refresh, holdExternalRead, fetchMock, response } = fixture();
    fetchMock.mockResolvedValueOnce(response(initial));
    const update = deferred<Project>();
    const editing = store.applyPatch(initial.id, { name: "Editing" }, () => update.promise);
    await refresh();
    expect(store.byId(initial.id)?.name).toBe("Editing");
    const finish = holdExternalRead();
    update.resolve({ ...initial, name: "Committed" });
    await editing;
    expect(store.byId(initial.id)?.name).toBe("Committed");
    const reading = refresh();
    await finish(initial);
    await reading;
    expect(store.byId(initial.id)).toEqual(latest);
    expect(fetchMock).toHaveBeenCalledTimes(3);
  });

  it("retries a pending read after an update event without a row", async () => {
    const { store, initial, latest, emit, refresh, holdExternalRead, fetchMock } = fixture();
    const finish = holdExternalRead();
    const reading = refresh();
    emit({ action: "updated", id: initial.id });
    await finish(initial);
    await reading;
    expect(store.byId(initial.id)).toEqual(latest);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("still shares the next external read after a refresh without changes", async () => {
    const { store, initial, latest, refresh, holdExternalRead, fetchMock, response } = fixture();
    fetchMock.mockResolvedValueOnce(response(initial));
    await refresh();
    const finish = holdExternalRead();
    const reading = refresh();
    const next = { ...latest, starred: true };
    await finish(next);
    await reading;
    expect(store.byId(initial.id)).toEqual(next);
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });
});

describe("registry removal", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("does not resurrect a dropped row from an external list already in flight", async () => {
    const { bus } = createBus();
    const before = wireProject("/a", "p1");
    const remaining = wireProject("/b", "p2");
    const held = deferred<Response>();
    const fetchMock = vi.fn(async () => jsonResponse({ projects: [remaining] }))
      .mockReturnValueOnce(held.promise);
    vi.stubGlobal("fetch", fetchMock);
    const client = createLycaonClient({ baseUrl: "http://fixture.invalid", apiToken: "fixture" });
    const store = createProjectsStore(() => client, bus);
    store.load([before, remaining]);
    const prior = client.listProjects();
    store.drop(before.id);
    const reading = store.refresh(client);
    held.resolve(jsonResponse({ projects: [before, remaining] }));
    expect(await prior).toEqual([before, remaining]);
    expect(await reading).toEqual([remaining]);
    expect(store.state.projects).toEqual([remaining]);
  });
});
