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
    await openProjectTrust(client, "project");
    finish(trust); await pending;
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

  it("does not let an older opening undo a saved switch", async () => {
    let finish!: (value: ProjectTrust) => void;
    const saved = { ...trust, review: { ...trust.review, id: "saved" } };
    const client = stubClient({
      openProjectTrustReview: vi.fn(() => new Promise<ProjectTrust>(resolve => { finish = resolve; })),
      updateProjectTrust: vi.fn(async () => saved),
    });
    const pending = openProjectTrust(client, "project");
    await saveProjectTrust(client, "project", { enabled: { agents_md: false } });
    finish(trust);
    await pending;
    expect(projectTrustView("project").value).toBe(saved);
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
    expect(projectTrustView("project")).toMatchObject({ value: firstTrust, error: "suggestions save rejected" });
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
    expect(projectTrustView("project").error).toBe("agents save rejected");

    resolveSecond(recovered);
    await second;
    expect(projectTrustView("project")).toMatchObject({ value: recovered, error: null });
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

});
