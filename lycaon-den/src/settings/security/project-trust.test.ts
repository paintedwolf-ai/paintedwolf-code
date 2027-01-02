import { beforeEach, describe, expect, it, vi } from "vitest";
import type { ProjectTrust } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { loadProjectTrust, openProjectTrust, projectTrustView, resetProjectTrustForTests, saveProjectTrust } from "./project-trust.ts";

const trust: ProjectTrust = { project_id: "project", unread_count: 0, surfaces: [], review: { id: "review", project_id: "project", changes: [] } };
beforeEach(resetProjectTrustForTests);
describe("project trust publication", () => {
  it("does not let an older read undo an acknowledgement", async () => {
    let finish!: (value: ProjectTrust) => void;
    const client = stubClient({ getProjectTrust: vi.fn(() => new Promise<ProjectTrust>(resolve => { finish = resolve; })), openProjectTrustReview: vi.fn(async () => trust) });
    const pending = loadProjectTrust(client, "project");
    await openProjectTrust(client, "project");
    finish({ ...trust, unread_count: 1 });
    await pending;
    expect(projectTrustView("project").value).toBe(trust);
  });
  it("does not publish a late response into a different project", async () => {
    let finish!: (value: ProjectTrust) => void;
    const second = { ...trust, project_id: "second" };
    const client = stubClient({ getProjectTrust: vi.fn((id: string) => id === "project" ? new Promise<ProjectTrust>(resolve => { finish = resolve; }) : Promise.resolve(second)) });
    const pending = loadProjectTrust(client, "project");
    await loadProjectTrust(client, "second");
    finish(trust); await pending;
    expect(projectTrustView("second").value).toBe(second);
    expect(projectTrustView("project").value).toBeNull();
  });
  it("does not let a delayed opening replace a newer acknowledgement", async () => {
    let finish!: (value: ProjectTrust) => void;
    const latest = { ...trust, review: { ...trust.review, id: "newer" } };
    const open = vi.fn<() => Promise<ProjectTrust>>()
      .mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }))
      .mockResolvedValueOnce(latest);
    const client = stubClient({ openProjectTrustReview: open });
    const pending = openProjectTrust(client, "project");
    const newer = openProjectTrust(client, "project");
    finish(trust);
    await pending;
    await newer;
    expect(projectTrustView("project").value).toBe(latest);
  });

  it("publishes a successful save after a background read failed", async () => {
    let finish!: (value: ProjectTrust) => void;
    const client = stubClient({
      updateProjectTrust: vi.fn(() => new Promise<ProjectTrust>(resolve => { finish = resolve; })),
      getProjectTrust: vi.fn().mockRejectedValue(new Error("disconnected")),
    });
    const pending = saveProjectTrust(client, "project", { enabled: { agents_md: false } });
    await expect(loadProjectTrust(client, "project")).rejects.toThrow("disconnected");
    expect(projectTrustView("project").value).toBeNull();
    finish(trust);
    await pending;
    expect(projectTrustView("project")).toMatchObject({ value: trust, error: null });
  });

  it("serializes opening and saving on the same project in both orders without masking committed saves", async () => {
    let finishOpen!: (value: ProjectTrust) => void;
    const saved = { ...trust, review: { ...trust.review, id: "saved" } };
    const updateProjectTrust = vi.fn(async () => saved);
    const client = stubClient({
      openProjectTrustReview: vi.fn(() => new Promise<ProjectTrust>(resolve => { finishOpen = resolve; })),
      updateProjectTrust,
    });
    // Order 1: open -> save (save waits behind open and publishes last).
    const pendingOpen = openProjectTrust(client, "project");
    const pendingSave = saveProjectTrust(client, "project", { enabled: { agents_md: false } });
    await Promise.resolve();
    expect(updateProjectTrust).not.toHaveBeenCalled();
    finishOpen(trust);
    await pendingOpen;
    await pendingSave;
    expect(projectTrustView("project").value).toBe(saved);

    // Order 2: save -> open (both open success with post-save state and open rejection
    // after save commit, plus stale read started during save).
    resetProjectTrustForTests();
    const committed: ProjectTrust = { ...trust, review: { ...trust.review, id: "committed-save" } };
    const afterOpen: ProjectTrust = { ...committed, unread_count: 0 };
    const events: string[] = [];
    let resolveSave!: (value: ProjectTrust) => void;
    let resolveStaleRead!: (value: ProjectTrust) => void;
    let rejectOpen!: (error: Error) => void;
    const openMock = vi.fn()
      .mockImplementationOnce(async () => {
        events.push("open-after-save");
        return afterOpen;
      })
      .mockImplementationOnce(() => {
        events.push("open-reject");
        return new Promise<ProjectTrust>((_resolve, reject) => { rejectOpen = reject; });
      });
    const saveMock = vi.fn(() => {
      events.push("save-start");
      return new Promise<ProjectTrust>(resolve => { resolveSave = resolve; });
    });
    const getMock = vi.fn(() => new Promise<ProjectTrust>(resolve => { resolveStaleRead = resolve; }));
    const client2 = stubClient({
      openProjectTrustReview: openMock,
      updateProjectTrust: saveMock,
      getProjectTrust: getMock,
    });

    const staleRead = loadProjectTrust(client2, "project");
    const save1 = saveProjectTrust(client2, "project", { enabled: { agents_md: false } });
    const open1 = openProjectTrust(client2, "project");
    await Promise.resolve();
    expect(events).toEqual(["save-start"]);

    resolveSave(committed);
    await save1;
    await open1;
    expect(events).toEqual(["save-start", "open-after-save"]);
    expect(projectTrustView("project")).toMatchObject({ value: afterOpen, error: null });

    // Stale read resolving after save/open cannot overwrite newer committed state.
    resolveStaleRead(trust);
    await staleRead;
    expect(projectTrustView("project").value).toBe(afterOpen);

    // Open rejection followed by another save still lets the subsequent save commit and clear error.
    const failingOpen = openProjectTrust(client2, "project");
    const recoverySave = saveProjectTrust(client2, "project", { enabled: { agents_md: true } });
    rejectOpen(new Error("open failed"));
    await expect(failingOpen).rejects.toThrow("open failed");
    expect(projectTrustView("project")).toMatchObject({ value: afterOpen, error: null, mutationError: "open failed" });
    resolveSave(committed);
    await recoverySave;
    expect(projectTrustView("project")).toMatchObject({ value: committed, error: null, mutationError: null });

    // A third save waits on a pending second save even after the first save finishes and cleans up.
    const resolvers: Array<(value: ProjectTrust) => void> = [];
    const order: string[] = [];
    const queued = (id: string): ProjectTrust => ({
      ...trust, project_id: "project-queue", review: { ...trust.review, id, project_id: "project-queue" },
    });
    const lastSave = queued("third");
    const queuedClient = stubClient({
      updateProjectTrust: vi.fn((_projectId, body) => {
        const tag = body.enabled?.agents_md ? "on" : "off";
        order.push(`start-${order.length + 1}-${tag}`);
        return new Promise<ProjectTrust>((resolve) => { resolvers.push(resolve); });
      }),
    });
    const first = saveProjectTrust(queuedClient, "project-queue", { enabled: { agents_md: false } });
    const second = saveProjectTrust(queuedClient, "project-queue", { enabled: { agents_md: true } });
    const third = saveProjectTrust(queuedClient, "project-queue", { enabled: { agents_md: false } });
    await Promise.resolve();
    expect(order).toEqual(["start-1-off"]);

    resolvers[0]!(queued("first"));
    await first;
    await Promise.resolve();
    expect(order).toEqual(["start-1-off", "start-2-on"]);

    resolvers[1]!(queued("second"));
    await second;
    await Promise.resolve();
    expect(order).toEqual(["start-1-off", "start-2-on", "start-3-off"]);

    resolvers[2]!(lastSave);
    await third;
    expect(projectTrustView("project-queue")).toMatchObject({ value: lastSave, error: null });
  });

  it("does not let a save restore an abandoned project", async () => {
    let finish!: (value: ProjectTrust) => void;
    const second = { ...trust, project_id: "second" };
    const client = stubClient({
      updateProjectTrust: vi.fn(() => new Promise<ProjectTrust>(resolve => { finish = resolve; })),
      getProjectTrust: vi.fn(async () => second),
    });
    const pending = saveProjectTrust(client, "project", { enabled: { agents_md: false } });
    await loadProjectTrust(client, "second");
    finish(trust);
    await pending;
    expect(projectTrustView("second").value).toBe(second);
    expect(projectTrustView("project").value).toBeNull();
  });

  it("serializes concurrent saves within the same project and preserves committed state when a later save fails", async () => {
    const firstTrust: ProjectTrust = { ...trust, unread_count: 1, review: { ...trust.review, id: "after-first" } };
    let resolveFirst!: (value: ProjectTrust) => void;
    let rejectSecond!: (error: Error) => void;
    const order: string[] = [];
    const updateProjectTrust = vi.fn((_projectId: string, request: { enabled?: Record<string, boolean> }) => {
      if (request.enabled && "agents_md" in request.enabled) {
        order.push("first-start");
        return new Promise<ProjectTrust>(resolve => { resolveFirst = resolve; });
      }
      order.push("second-start");
      return new Promise<ProjectTrust>((_resolve, reject) => { rejectSecond = reject; });
    });
    const client = stubClient({ updateProjectTrust });

    const first = saveProjectTrust(client, "project", { enabled: { agents_md: false } });
    const second = saveProjectTrust(client, "project", { enabled: { extension_suggestions: false } });
    await Promise.resolve();
    expect(order).toEqual(["first-start"]);

    resolveFirst(firstTrust);
    await first;
    expect(projectTrustView("project")).toMatchObject({ value: firstTrust, error: null });
    await Promise.resolve();
    expect(order).toEqual(["first-start", "second-start"]);

    rejectSecond(new Error("suggestions save rejected"));
    await expect(second).rejects.toThrow("suggestions save rejected");
    expect(projectTrustView("project")).toMatchObject({ value: firstTrust, error: null, mutationError: "suggestions save rejected" });
  });

  it("recovers the per-project queue after a rejected save and publishes the next committed record", async () => {
    const recovered: ProjectTrust = { ...trust, review: { ...trust.review, id: "after-recovery" } };
    let rejectFirst!: (error: Error) => void;
    let resolveSecond!: (value: ProjectTrust) => void;
    const updateProjectTrust = vi.fn((_projectId: string, request: { enabled?: Record<string, boolean> }) => {
      if (request.enabled && "agents_md" in request.enabled) {
        return new Promise<ProjectTrust>((_resolve, reject) => { rejectFirst = reject; });
      }
      return new Promise<ProjectTrust>(resolve => { resolveSecond = resolve; });
    });
    const client = stubClient({ updateProjectTrust });

    const first = saveProjectTrust(client, "project", { enabled: { agents_md: false } });
    const second = saveProjectTrust(client, "project", { enabled: { extension_suggestions: false } });

    rejectFirst(new Error("agents save rejected"));
    await expect(first).rejects.toThrow("agents save rejected");
    expect(projectTrustView("project").error).toBeNull();
    expect(projectTrustView("project").mutationError).toBe("agents save rejected");

    resolveSecond(recovered);
    await second;
    expect(projectTrustView("project")).toMatchObject({ value: recovered, error: null, mutationError: null });
  });

  it("prevents queued saves from crossing a scope reset and keeps independent projects responsive", async () => {
    const secondProject: ProjectTrust = {
      ...trust,
      project_id: "project-b",
      review: { id: "review-b", project_id: "project-b", changes: [] },
    };
    let resolveFirstA!: (value: ProjectTrust) => void;
    const calls: string[] = [];
    const updateProjectTrust = vi.fn((projectId: string, request: { enabled?: Record<string, boolean> }) => {
      const key = Object.keys(request.enabled ?? {})[0] ?? "none";
      calls.push(`${projectId}:${key}`);
      if (projectId === "project-a" && key === "agents_md") {
        return new Promise<ProjectTrust>(resolve => { resolveFirstA = resolve; });
      }
      return Promise.resolve(secondProject);
    });
    const client = stubClient({ updateProjectTrust });

    const firstA = saveProjectTrust(client, "project-a", { enabled: { agents_md: false } });
    const queuedA = saveProjectTrust(client, "project-a", { enabled: { extension_suggestions: false } });

    // Switching to project-b saves immediately without waiting for project-a.
    await saveProjectTrust(client, "project-b", { enabled: { agents_md: true } });
    expect(projectTrustView("project-b")).toMatchObject({ value: secondProject, error: null });

    // Settling firstA must not dispatch queuedA across the scope reset or taint project-b.
    resolveFirstA({ ...trust, project_id: "project-a" });
    await firstA;
    await expect(queuedA).rejects.toThrow();
    expect(calls).toEqual(["project-a:agents_md", "project-b:agents_md"]);
    expect(projectTrustView("project-b")).toMatchObject({ value: secondProject, error: null });
  });

  it("preserves persisted write order across A->B->A return and fences replaced clients on the same project", async () => {
    const persistedOrder: string[] = [];
    let resolveA1!: (value: ProjectTrust) => void;
    let resolveA2!: (value: ProjectTrust) => void;
    const stateA1: ProjectTrust = { ...trust, project_id: "project-a", review: { id: "r-a1", project_id: "project-a", changes: [] } };
    const stateA2: ProjectTrust = { ...trust, project_id: "project-a", review: { id: "r-a2", project_id: "project-a", changes: [] } };
    const stateB: ProjectTrust = { ...trust, project_id: "project-b", review: { id: "r-b", project_id: "project-b", changes: [] } };

    const client1 = stubClient({
      updateProjectTrust: vi.fn((pid: string, req: { enabled?: Record<string, boolean> }) => {
        if (pid === "project-a" && req.enabled?.agents_md === false) {
          persistedOrder.push("A1-start");
          return new Promise<ProjectTrust>(resolve => { resolveA1 = resolve; });
        }
        if (pid === "project-a" && req.enabled?.agents_md === true) {
          persistedOrder.push("A2-start");
          return new Promise<ProjectTrust>(resolve => { resolveA2 = resolve; });
        }
        if (pid === "project-a") {
          persistedOrder.push("A1-queued-should-not-run");
          return Promise.resolve(stateA1);
        }
        persistedOrder.push("B-start");
        return Promise.resolve(stateB);
      }),
    });

    // Start A1 and enqueue A1b (unstarted); switch to B, then return to A and start A2.
    const a1 = saveProjectTrust(client1, "project-a", { enabled: { agents_md: false } });
    const a1b = saveProjectTrust(client1, "project-a", { enabled: { extension_suggestions: false } });
    await saveProjectTrust(client1, "project-b", { enabled: { agents_md: true } });
    const a2 = saveProjectTrust(client1, "project-a", { enabled: { agents_md: true } });
    await Promise.resolve();

    // A2 must wait behind started A1 on the same client/project so A1 cannot commit after A2.
    expect(persistedOrder).toEqual(["A1-start", "B-start"]);
    resolveA1(stateA1);
    await a1;
    await expect(a1b).rejects.toThrow(/scope changed/i);
    await vi.waitFor(() => expect(persistedOrder).toEqual(["A1-start", "B-start", "A2-start"]));
    resolveA2(stateA2);
    await a2;
    expect(projectTrustView("project-a")).toMatchObject({ value: stateA2, error: null });

    // Replacing client1 with client2 on the same project invalidates unstarted client1 writes
    // and lets client2 dispatch immediately without waiting on client1.
    let resolveOldClient!: (value: ProjectTrust) => void;
    const oldCalls: string[] = [];
    const oldClient = stubClient({
      updateProjectTrust: vi.fn((_pid: string, req: { enabled?: Record<string, boolean> }) => {
        const key = Object.keys(req.enabled ?? {})[0] ?? "none";
        oldCalls.push(key);
        return new Promise<ProjectTrust>(resolve => { resolveOldClient = resolve; });
      }),
    });
    const newClientResult: ProjectTrust = { ...stateA2, review: { id: "r-new-client", project_id: "project-a", changes: [] } };
    const newClient = stubClient({
      updateProjectTrust: vi.fn(async () => newClientResult),
    });

    const oldStarted = saveProjectTrust(oldClient, "project-a", { enabled: { agents_md: false } });
    const oldQueued = saveProjectTrust(oldClient, "project-a", { enabled: { extension_suggestions: false } });
    await saveProjectTrust(newClient, "project-a", { enabled: { agents_md: true } });
    expect(projectTrustView("project-a")).toMatchObject({ value: newClientResult, error: null });

    resolveOldClient(stateA1);
    await oldStarted;
    await expect(oldQueued).rejects.toThrow(/scope changed/i);
    expect(oldCalls).toEqual(["agents_md"]);
    expect(projectTrustView("project-a")).toMatchObject({ value: newClientResult, error: null });
  });

  it("keeps a third save queued behind a pending second save after the first cleans up while an independent project runs immediately", async () => {
    const dispatched: Array<{ projectId: string; enabled: Record<string, boolean> | undefined }> = [];
    let resolveFirst!: (value: ProjectTrust) => void;
    let resolveSecond!: (value: ProjectTrust) => void;
    let resolveThird!: (value: ProjectTrust) => void;
    const state1: ProjectTrust = { ...trust, project_id: "project-a", review: { id: "r1", project_id: "project-a", changes: [] } };
    const state2: ProjectTrust = { ...trust, project_id: "project-a", review: { id: "r2", project_id: "project-a", changes: [] } };
    const state3: ProjectTrust = { ...trust, project_id: "project-a", review: { id: "r3", project_id: "project-a", changes: [] } };
    const stateB: ProjectTrust = { ...trust, project_id: "project-b", review: { id: "rb", project_id: "project-b", changes: [] } };

    const client = stubClient({
      updateProjectTrust: vi.fn((projectId: string, request: { enabled?: Record<string, boolean> }) => {
        dispatched.push({ projectId, enabled: request.enabled });
        if (projectId === "project-b") return Promise.resolve(stateB);
        if (dispatched.filter(d => d.projectId === "project-a").length === 1) {
          return new Promise<ProjectTrust>(resolve => { resolveFirst = resolve; });
        }
        if (dispatched.filter(d => d.projectId === "project-a").length === 2) {
          return new Promise<ProjectTrust>(resolve => { resolveSecond = resolve; });
        }
        return new Promise<ProjectTrust>(resolve => { resolveThird = resolve; });
      }),
    });

    const first = saveProjectTrust(client, "project-a", { enabled: { agents_md: false } });
    const second = saveProjectTrust(client, "project-a", { enabled: { extension_suggestions: false } });

    // Settle first so its finally runs while second is still pending.
    resolveFirst(state1);
    await first;
    await vi.waitFor(() => expect(dispatched).toHaveLength(2));

    // Enqueue third on project-a: it MUST wait behind still-pending second.
    const third = saveProjectTrust(client, "project-a", { enabled: { agents_md: true } });
    await Promise.resolve();
    expect(dispatched).toEqual([
      { projectId: "project-a", enabled: { agents_md: false } },
      { projectId: "project-a", enabled: { extension_suggestions: false } },
    ]);

    // Independent project-b still dispatches immediately without waiting on project-a's queue.
    const otherClient = stubClient({ updateProjectTrust: vi.fn(async () => stateB) });
    const bSave = saveProjectTrust(otherClient, "project-b", { enabled: { agents_md: false } });
    await bSave;
    // Note: switching back to client/project-a verifies second & third ordering cleanly on a fresh scope too.
    resolveSecond(state2);
    await second;
    await expect(third).rejects.toThrow(/scope changed/i);

    // Also verify same-scope 3rd save completion without scope change.
    resetProjectTrustForTests();
    const sameScopeDispatched: Array<Record<string, boolean> | undefined> = [];
    let r1!: (v: ProjectTrust) => void;
    let r2!: (v: ProjectTrust) => void;
    let r3!: (v: ProjectTrust) => void;
    const sameClient = stubClient({
      updateProjectTrust: vi.fn((_pid: string, req: { enabled?: Record<string, boolean> }) => {
        sameScopeDispatched.push(req.enabled);
        if (sameScopeDispatched.length === 1) return new Promise<ProjectTrust>(res => { r1 = res; });
        if (sameScopeDispatched.length === 2) return new Promise<ProjectTrust>(res => { r2 = res; });
        return new Promise<ProjectTrust>(res => { r3 = res; });
      }),
    });
    const s1 = saveProjectTrust(sameClient, "project-a", { enabled: { agents_md: false } });
    const s2 = saveProjectTrust(sameClient, "project-a", { enabled: { extension_suggestions: false } });
    r1(state1);
    await s1;
    await vi.waitFor(() => expect(sameScopeDispatched).toHaveLength(2));
    const s3 = saveProjectTrust(sameClient, "project-a", { enabled: { agents_md: true } });
    await Promise.resolve();
    expect(sameScopeDispatched).toEqual([
      { agents_md: false },
      { extension_suggestions: false },
    ]);
    r2(state2);
    await s2;
    await vi.waitFor(() => expect(sameScopeDispatched).toHaveLength(3));
    expect(sameScopeDispatched[2]).toEqual({ agents_md: true });
    r3(state3);
    await s3;
    expect(projectTrustView("project-a")).toMatchObject({ value: state3, error: null });
    void resolveThird;
  });

});
