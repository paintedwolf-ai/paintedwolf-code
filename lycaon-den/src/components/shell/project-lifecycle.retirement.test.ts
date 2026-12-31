// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createProjectLifecycle, createWorkspaceProjectRemoval, formatForcedLifecycleMessage } from "./project-lifecycle.ts";
import { createLycaonClient } from "../../api/client-impl.ts";
import { wireProject } from "../../api/mocks/project-fixture.ts";
import { LycaonApiError } from "../../api/http.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { selectAppNotices } from "../../notices/notice-select.ts";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import type { ProjectEvent, ProjectRemovalProgress } from "../../api/types.ts";
import { createProjectsStore } from "../../store/projects-store.ts";
import { createShellStore } from "../../store/shell-store.ts";
const seams = vi.hoisted(() => ({
  client: null as ReturnType<typeof createLycaonClient> | null,
  prepare: vi.fn(async () => undefined), retire: vi.fn(), thumbnail: vi.fn(), invalidate: vi.fn(async () => undefined),
  report: vi.fn(), notify: vi.fn((_notice: import("../../notices/notice-model.ts").NoticeInput) => {}), assess: vi.fn(), remove: vi.fn(), lookup: vi.fn(),
  cancel: vi.fn(), detachRoot: vi.fn(), listBg: vi.fn(async (): Promise<{ processes: unknown[]; revision?: number }> => ({ processes: [], revision: 1 })), confirm: vi.fn(),
}));
vi.mock("../../files/documents/project-files-buffer-lifecycle.ts", () => ({ prepareFilesRootDetach: seams.prepare, dropFilesBuffersForRoot: vi.fn() }));
vi.mock("../../home/thumbnail-store.ts", () => ({ forgetProjectThumbnail: seams.thumbnail }));
vi.mock("../../contributions/contribution-store.ts", () => ({ invalidateContributionFrame: seams.invalidate }));
vi.mock("../../platform/interaction/confirm-dialog.ts", () => ({ confirmDestructive: (...args: unknown[]) => seams.confirm(...args) }));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getEntityRetire: () => ({ project: seams.retire }),
  getLycaonClient: () => seams.client ?? ({ assessProjectRemoval: seams.assess, createProjectRemoval: seams.remove, getProjectRemoval: seams.lookup, cancelProjectRemoval: seams.cancel, detachProjectRoot: seams.detachRoot, listProjectBackgroundProcesses: seams.listBg }),
  noticeReporterFor: () => ({ reportError: seams.report, publish: seams.notify }) }));

describe("workspace project retirement", () => {
  it("prepares every root and retires local identity only after durable deletion", async () => {
    const shell = createShellStore("connected"); shell.commitStageScope({ projectId: "project", sessionId: "session" });
    const drop = vi.fn(); const removeRecentsForProject = vi.fn(async () => undefined);
    seams.assess.mockResolvedValue({ assessment_token: "assessment", extensions: [] });
    seams.remove.mockResolvedValue({ project_state: "deleted", cleanup_state: "removed" });
    const controller = createRoot((dispose) => {
      onTestFinished(dispose);
      return createWorkspaceProjectRemoval({ shell, projects: { byId: () => ({ roots: [{ id: "root-one" }, { id: "root-two" }] }),
        summary: () => ({ displayName: "Garden" }), drop } as never, recents: { removeRecentsForProject } as never });
    });
    await controller.deleteProject("project", { confirmed: true });
    expect(seams.prepare).toHaveBeenCalledWith("project", "root-one"); expect(seams.prepare).toHaveBeenCalledWith("project", "root-two");
    expect(seams.remove).toHaveBeenCalledWith("project", expect.objectContaining({ assessment_token: "assessment", force: false, remove_extensions: [] }));
    expect(seams.retire).toHaveBeenCalledWith("project"); expect(drop).toHaveBeenCalledWith("project");
    expect(seams.thumbnail).toHaveBeenCalledWith("project"); expect(removeRecentsForProject).toHaveBeenCalledWith("project");
    expect(shell.state.activeProjectId).toBeNull(); expect(seams.invalidate).toHaveBeenCalledOnce();
  });
});

it("updates one existing app notice with host progress and withdraws it at settlement", async () => {
  vi.clearAllMocks();
  vi.useFakeTimers();
  const notices = createNoticeStore();
  registerNoticePublisher(notices);
  onTestFinished(() => { registerNoticePublisher(null); vi.useRealTimers(); });
  seams.notify.mockImplementation((notice) => notices.publish(notice, APP_SCOPE));
  seams.assess.mockResolvedValue({ assessment_token: "assessment", extensions: [] });
  const phases: ProjectRemovalProgress["phase"][] = ["preparing", "chats", "project_data", "files", "extensions"];
  const messages = ["Preparing deletion", "Deleting chats: 2 of 5 complete", "Deleting project data", "Removing managed project files", "Removing selected extensions"];
  const running = (phase: ProjectRemovalProgress["phase"]) => ({ project_state: "unknown", progress: { phase, completed: 2, total: 5 } });
  seams.remove.mockResolvedValue(running("preparing"));
  for (const phase of phases.slice(1)) seams.lookup.mockResolvedValueOnce(running(phase));
  seams.lookup.mockResolvedValueOnce({ project_state: "deleted", cleanup_state: "removed" });
  const controller = createRoot((dispose) => {
    onTestFinished(dispose);
    return createWorkspaceProjectRemoval({ shell: createShellStore("connected"), projects: {
      byId: () => ({ roots: [] }), summary: () => ({ displayName: "Garden" }), drop: vi.fn(),
    } as never, recents: { removeRecentsForProject: vi.fn() } as never });
  });
  const done = controller.deleteProject("project", { confirmed: true });
  await vi.advanceTimersByTimeAsync(0);
  let noticeID: string | undefined;
  for (let i = 0; i < phases.length; i++) {
    if (i) await vi.advanceTimersByTimeAsync(1000);
    const rows = selectAppNotices(notices.index());
    expect(rows).toHaveLength(1);
    expect(rows[0]).toMatchObject({ code: "project_removal_running", title: "Deleting project", severity: "info", message: `Garden: ${messages[i]}. You can keep using other projects.` });
    if (noticeID) expect(rows[0]?.id).toBe(noticeID);
    noticeID = rows[0]?.id;
    expect(seams.retire).not.toHaveBeenCalled();
  }
  await vi.advanceTimersByTimeAsync(1000);
  await done;
  expect(selectAppNotices(notices.index())).toHaveLength(0);
  expect(seams.retire).toHaveBeenCalledWith("project");
  expect(seams.report).not.toHaveBeenCalled();
});

it("offers Cancel deletion during preparing, hides it once chats begin, and reports 409 reason", async () => {
  vi.clearAllMocks();
  vi.useFakeTimers();
  const notices = createNoticeStore();
  registerNoticePublisher(notices);
  onTestFinished(() => { registerNoticePublisher(null); vi.useRealTimers(); });
  seams.notify.mockImplementation((notice) => notices.publish(notice, APP_SCOPE));
  seams.cancel.mockRejectedValueOnce(
    new LycaonApiError("Project deletion has already started and can no longer be canceled.", 409, "project_busy"),
  );
  seams.assess.mockResolvedValue({ assessment_token: "assessment", extensions: [] });
  seams.remove.mockResolvedValue({
    operation_id: "op-cancel-1",
    project_state: "unknown",
    progress: { phase: "preparing", completed: 0, total: 0 },
  });
  seams.lookup
    .mockResolvedValueOnce({
      operation_id: "op-cancel-1",
      project_state: "unknown",
      progress: { phase: "chats", completed: 1, total: 2 },
    })
    .mockResolvedValueOnce({ project_state: "deleted", cleanup_state: "removed" });

  const controller = createRoot((dispose) => {
    onTestFinished(dispose);
    return createWorkspaceProjectRemoval({ shell: createShellStore("connected"), projects: {
      byId: () => ({ roots: [] }), summary: () => ({ displayName: "Garden" }), drop: vi.fn(),
    } as never, recents: { removeRecentsForProject: vi.fn() } as never });
  });
  const done = controller.deleteProject("project", { confirmed: true });
  await vi.advanceTimersByTimeAsync(0);

  const preparingRows = selectAppNotices(notices.index());
  expect(preparingRows).toHaveLength(1);
  const cancelAction = preparingRows[0]?.interaction?.actions?.find((a) => a.label === "Cancel deletion");
  expect(cancelAction).toBeDefined();
  cancelAction?.run?.();
  await vi.advanceTimersByTimeAsync(0);
  expect(seams.cancel).toHaveBeenCalledTimes(1);
  expect(seams.report).toHaveBeenCalledWith(
    expect.objectContaining({ status: 409, message: expect.stringContaining("already started") }),
  );

  await vi.advanceTimersByTimeAsync(1000);
  const chatsRows = selectAppNotices(notices.index());
  expect(chatsRows).toHaveLength(1);
  expect(chatsRows[0]?.interaction).toBeUndefined();

  await vi.advanceTimersByTimeAsync(1000);
  await done;
});

it("hides Cancel deletion and shows Cancelling after accepted cancel, and shows canceled result as info", async () => {
  vi.clearAllMocks();
  vi.useFakeTimers();
  const notices = createNoticeStore();
  registerNoticePublisher(notices);
  onTestFinished(() => { registerNoticePublisher(null); vi.useRealTimers(); });
  seams.notify.mockImplementation((notice) => notices.publish(notice, APP_SCOPE));
  seams.cancel.mockResolvedValueOnce({
    operation_id: "op-cancel-ok",
    project_state: "unknown",
    progress: { phase: "preparing", completed: 0, total: 0 },
  });
  seams.assess.mockResolvedValue({ assessment_token: "assessment", extensions: [] });
  seams.remove.mockResolvedValue({
    operation_id: "op-cancel-ok",
    project_state: "unknown",
    progress: { phase: "preparing", completed: 0, total: 0 },
  });
  seams.lookup
    .mockResolvedValueOnce({
      operation_id: "op-cancel-ok",
      project_state: "unknown",
      progress: { phase: "preparing", completed: 0, total: 0 },
    })
    .mockResolvedValueOnce({
      operation_id: "op-cancel-ok",
      project_state: "retained",
      cleanup_state: "retained",
      failure_code: "project_removal_canceled",
      reason: "Project deletion was canceled. In-flight work may already have been stopped.",
    });

  const controller = createRoot((dispose) => {
    onTestFinished(dispose);
    return createWorkspaceProjectRemoval({
      shell: createShellStore("connected"),
      projects: { byId: () => ({ roots: [] }), summary: () => ({ displayName: "Garden" }), drop: vi.fn() } as never,
      recents: { removeRecentsForProject: vi.fn(async () => undefined) } as never,
    });
  });
  const done = controller.deleteProject("project", { confirmed: true });
  await vi.advanceTimersByTimeAsync(0);

  const preparingRows = selectAppNotices(notices.index());
  const cancelAction = preparingRows[0]?.interaction?.actions?.find((a) => a.label === "Cancel deletion");
  expect(cancelAction).toBeDefined();
  cancelAction?.run?.();
  await vi.advanceTimersByTimeAsync(0);

  const cancelingRows = selectAppNotices(notices.index());
  expect(cancelingRows).toHaveLength(1);
  expect(cancelingRows[0]?.interaction).toBeUndefined();
  expect(cancelingRows[0]?.message).toContain("Cancelling");

  await vi.advanceTimersByTimeAsync(2000);
  await done;

  const finalRows = selectAppNotices(notices.index());
  expect(finalRows).toHaveLength(1);
  expect(finalRows[0]?.code).toBe("project_removal_canceled");
  expect(finalRows[0]?.severity).toBe("info");
  expect(finalRows[0]?.message).toContain("may already have been stopped");
});

describe("workspace root detach running commands", () => {
  it("lists exact affected dependents across categories and binds confirmation to the reviewed digest", async () => {
    vi.clearAllMocks();
    const bg1 = {
      process_id: "bg_1",
      handle: "bg_1",
      session_id: "s-idle",
      session_title: "Idle server chat",
      session_archived: false,
      command: "python3 -m http.server 8000",
      root_id: "root-2",
      ports: ["127.0.0.1:8000"],
      running: true,
    };
    const bg2 = {
      process_id: "bg_2",
      handle: "bg_2",
      session_id: "s-archived",
      session_title: "Archived watcher",
      session_archived: true,
      command: "npm run watch",
      root_id: "root-2",
      ports: [],
      running: true,
    };
    const formatted = formatForcedLifecycleMessage({
      documents: [{ document_id: "doc-1", path: "src/app.ts" }],
      sessions: [{ session_id: "sess-1", status: "running" }],
      workers: [{ job_id: "job-1", session_id: "sess-1", status: "running" }],
      overlays: [
        { overlay_id: "ov-1", job_id: "job-1", session_id: "sess-1" },
        { overlay_id: "ov-2", job_id: "job-2", session_id: "sess-1", unreadable: true, worker: "Fixer" },
      ],
      background_processes: [bg1, bg2],
    });
    expect(formatted).toContain("• src/app.ts");
    expect(formatted).toContain("• sess-1");
    expect(formatted).toContain("• job-1");
    expect(formatted).toContain("• ov-1");
    expect(formatted).toContain("• Fixer");
    expect(formatted).toContain("• python3 -m http.server 8000 (127.0.0.1:8000) — Idle server chat");
    expect(formatted).toContain("• npm run watch — Archived watcher (archived)");

    seams.detachRoot
      .mockRejectedValueOnce(
        new LycaonApiError("Folder is in use", 409, "root_busy", {
          details: { background_processes: [bg1], dependents_digest: "digest-bg1" },
        }),
      )
      .mockRejectedValueOnce(
        new LycaonApiError("Folder is in use", 409, "root_busy", {
          details: { background_processes: [bg1, bg2], dependents_digest: "digest-bg1-bg2" },
        }),
      )
      .mockResolvedValueOnce(undefined);
    seams.confirm.mockResolvedValue(true);

    const refreshProject = vi.fn(async () => undefined);
    const lifecycle = createRoot((dispose) => {
      onTestFinished(dispose);
      return createProjectLifecycle({
        projects: { byId: () => undefined, upsert: vi.fn(), applyPatch: vi.fn(), refreshProject },
        activeProjectId: () => "project",
        activeProject: () => null,
        report: seams.report,
      });
    });
    await lifecycle.detachProjectRoot("project", "root-2");
    expect(refreshProject).toHaveBeenCalledWith("project");
    expect(seams.listBg).not.toHaveBeenCalled();
    expect(seams.confirm).toHaveBeenCalledTimes(2);
    expect(seams.confirm.mock.calls[0]?.[0]?.message).toContain(
      "1 background command bound to this folder will stop:",
    );
    expect(seams.confirm.mock.calls[1]?.[0]?.message).toContain(
      "2 background commands bound to this folder will stop:",
    );
    expect(seams.detachRoot).toHaveBeenNthCalledWith(1, "project", "root-2");
    expect(seams.detachRoot).toHaveBeenNthCalledWith(2, "project", "root-2", {
      force: true,
      dependentsDigest: "digest-bg1",
    });
    expect(seams.detachRoot).toHaveBeenNthCalledWith(3, "project", "root-2", {
      force: true,
      dependentsDigest: "digest-bg1-bg2",
    });

    // Cancel stops nothing
    seams.detachRoot.mockReset().mockRejectedValueOnce(
      new LycaonApiError("Folder is in use", 409, "root_busy", {
        details: { background_processes: [bg1], dependents_digest: "digest-bg1" },
      }),
    );
    seams.confirm.mockReset().mockResolvedValueOnce(false);
    await lifecycle.detachProjectRoot("project", "root-2");
    expect(seams.detachRoot).toHaveBeenCalledTimes(1);
  });

  it("relies on host dependents_digest admission without calling listProjectBackgroundProcesses", async () => {
    vi.clearAllMocks();
    seams.detachRoot
      .mockRejectedValueOnce(
        new LycaonApiError("Folder is in use", 409, "root_busy", {
          details: {
            background_processes: [{ process_id: "bg_1", handle: "bg_1", command: "npm run dev", root_id: "root-2" }],
            dependents_digest: "digest-1",
          },
        }),
      )
      .mockResolvedValueOnce(undefined);
    seams.confirm.mockResolvedValueOnce(true);
    seams.listBg.mockRejectedValueOnce(new Error("should not be called"));

    const refreshProject = vi.fn(async () => undefined);
    const lifecycle = createRoot((dispose) => {
      onTestFinished(dispose);
      return createProjectLifecycle({
        projects: { byId: () => undefined, upsert: vi.fn(), applyPatch: vi.fn(), refreshProject },
        activeProjectId: () => "project",
        activeProject: () => null,
        report: seams.report,
      });
    });

    await lifecycle.detachProjectRoot("project", "root-2");
    expect(seams.listBg).not.toHaveBeenCalled();
    expect(seams.detachRoot).toHaveBeenNthCalledWith(2, "project", "root-2", {
      force: true,
      dependentsDigest: "digest-1",
    });
    expect(refreshProject).toHaveBeenCalledWith("project");
  });

  it("requires fresh consent when host admission rejects a stale digest for changed non-process dependents", async () => {
    vi.clearAllMocks();
    seams.detachRoot
      .mockRejectedValueOnce(
        new LycaonApiError("Folder is in use", 409, "root_busy", {
          details: {
            documents: [{ document_id: "doc-1", path: "src/a.ts" }],
            workers: [{ job_id: "job-1", session_id: "sess-1", status: "running" }],
            dependents_digest: "digest-initial",
          },
        }),
      )
      .mockRejectedValueOnce(
        new LycaonApiError("Folder is in use", 409, "root_busy", {
          details: {
            documents: [
              { document_id: "doc-1", path: "src/a.ts" },
              { document_id: "doc-2", path: "src/b.ts" },
            ],
            sessions: [{ session_id: "sess-2", status: "running" }],
            workers: [{ job_id: "job-1", session_id: "sess-1", status: "running" }],
            overlays: [{ overlay_id: "ov-1", job_id: "job-1", session_id: "sess-1" }],
            dependents_digest: "digest-refreshed",
          },
        }),
      )
      .mockResolvedValueOnce(undefined);
    seams.listBg.mockResolvedValue({ processes: [] });
    seams.confirm.mockResolvedValue(true);

    const refreshProject = vi.fn(async () => undefined);
    const lifecycle = createRoot((dispose) => {
      onTestFinished(dispose);
      return createProjectLifecycle({
        projects: { byId: () => undefined, upsert: vi.fn(), applyPatch: vi.fn(), refreshProject },
        activeProjectId: () => "project",
        activeProject: () => null,
        report: seams.report,
      });
    });

    await lifecycle.detachProjectRoot("project", "root-2");
    expect(refreshProject).toHaveBeenCalledWith("project");
    expect(seams.confirm).toHaveBeenCalledTimes(2);
    expect(seams.confirm.mock.calls[0]?.[0]?.message).toContain("• src/a.ts");
    expect(seams.confirm.mock.calls[1]?.[0]?.message).toContain("• src/b.ts");
    expect(seams.confirm.mock.calls[1]?.[0]?.message).toContain("• ov-1");
    expect(seams.confirm.mock.calls[1]?.[0]?.message).toContain("• sess-2");
    expect(seams.detachRoot).toHaveBeenNthCalledWith(2, "project", "root-2", {
      force: true,
      dependentsDigest: "digest-initial",
    });
    expect(seams.detachRoot).toHaveBeenNthCalledWith(3, "project", "root-2", {
      force: true,
      dependentsDigest: "digest-refreshed",
    });
  });

  it("fails closed without forcing detach when root_busy omits dependents_digest", async () => {
    vi.clearAllMocks();
    seams.detachRoot.mockRejectedValueOnce(
      new LycaonApiError("Folder is in use", 409, "root_busy", {
        details: { documents: [{ document_id: "doc-1", path: "src/a.ts" }] },
      }),
    );
    seams.listBg.mockResolvedValueOnce({ processes: [] });
    seams.confirm.mockResolvedValueOnce(true);

    const refreshProject = vi.fn(async () => undefined);
    const lifecycle = createRoot((dispose) => {
      onTestFinished(dispose);
      return createProjectLifecycle({
        projects: { byId: () => undefined, upsert: vi.fn(), applyPatch: vi.fn(), refreshProject },
        activeProjectId: () => "project",
        activeProject: () => null,
        report: seams.report,
      });
    });

    await expect(lifecycle.detachProjectRoot("project", "root-2")).rejects.toThrow("Folder is in use");
    expect(seams.detachRoot).toHaveBeenCalledTimes(1);
    expect(refreshProject).not.toHaveBeenCalled();
  });

  it.each(["before", "after", "none"] as const)(
    "cancels a waiting project promotion through a real 204 response with SSE event %s",
    async (eventTiming) => {
      vi.clearAllMocks();
      const base = wireProject("/site", "p1");
      const waiting = {
        ...base,
        promotion: {
          destination_path: "/target",
          init_git: false,
          phase: "queued" as const,
          waiting_for: "chat" as const,
          updated_at: "2026-12-26T00:00:00Z",
        },
      };
      const canceled = { ...base, promotion: null };
      let onEvent: ((ev: ProjectEvent) => void) | undefined;
      let finishGet!: (res: Response) => void;
      let getCalls = 0;
      const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith("/v1/projects/p1/promotion") && init?.method === "DELETE") {
          return new Response(null, { status: 204 });
        }
        if (url.endsWith("/v1/projects/p1")) {
          getCalls++;
          if (eventTiming === "before" && getCalls === 1) {
            return new Promise<Response>((resolve) => { finishGet = resolve; });
          }
          return new Response(JSON.stringify(canceled), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }
        throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
      });
      vi.stubGlobal("fetch", fetchMock);
      onTestFinished(() => {
        seams.client = null;
        vi.unstubAllGlobals();
      });

      const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
      seams.client = client;
      const projects = createProjectsStore(() => client, {
        onProjectEvent(cb) {
          onEvent = cb;
          return () => { onEvent = undefined; };
        },
      });
      projects.load([waiting]);

      const lifecycle = createRoot((dispose) => {
        onTestFinished(dispose);
        return createProjectLifecycle({
          projects,
          activeProjectId: () => "p1",
          activeProject: () => projects.byId("p1"),
          report: seams.report,
        });
      });

      const canceling = lifecycle.cancelActiveProjectPromotion();
      if (eventTiming === "before") {
        await vi.waitFor(() => expect(finishGet).toBeTypeOf("function"));
        onEvent?.({ id: "p1", action: "updated", project: canceled });
        finishGet(new Response(JSON.stringify(waiting), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }));
      }
      await canceling;
      if (eventTiming === "after") {
        onEvent?.({ id: "p1", action: "updated", project: canceled });
      }

      expect(seams.report).not.toHaveBeenCalled();
      expect(projects.byId("p1")?.promotion).toBeNull();
    },
  );

  it("routes cancel promotion and root detach to their exact DELETE endpoints with distinct IDs and tolerates refreshProject failure", async () => {
    vi.clearAllMocks();
    const cancelBase = wireProject("/site-cancel", "p-cancel");
    const cancelWaiting = {
      ...cancelBase,
      promotion: {
        destination_path: "/target-cancel",
        init_git: false,
        phase: "queued" as const,
        waiting_for: "chat" as const,
        updated_at: "2026-12-26T00:00:00Z",
      },
    };
    const detachBase = wireProject("/site-detach", "p-detach");
    let expectedDeletePath = "/v1/projects/p-cancel/promotion";
    const deleteCalls: Array<[string, string | undefined]> = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (init?.method === "DELETE") {
        deleteCalls.push([url, init.method]);
        if (url === `http://127.0.0.1:8787${expectedDeletePath}`) {
          return new Response(null, { status: 204 });
        }
        throw new Error(`unexpected DELETE ${url} (expected ${expectedDeletePath})`);
      }
      if (url === "http://127.0.0.1:8787/v1/projects/p-cancel" || url === "http://127.0.0.1:8787/v1/projects/p-detach") {
        return new Response("unavailable", { status: 503 });
      }
      throw new Error(`unexpected fetch ${init?.method ?? "GET"} ${url}`);
    });
    vi.stubGlobal("fetch", fetchMock);
    onTestFinished(() => {
      seams.client = null;
      vi.unstubAllGlobals();
    });

    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "token" });
    seams.client = client;
    const projects = createProjectsStore(() => client, {
      onProjectEvent: () => () => undefined,
    });
    projects.load([cancelWaiting, detachBase]);

    const lifecycle = createRoot((dispose) => {
      onTestFinished(dispose);
      return createProjectLifecycle({
        projects,
        activeProjectId: () => "p-cancel",
        activeProject: () => projects.byId("p-cancel"),
        report: seams.report,
      });
    });

    await expect(lifecycle.cancelActiveProjectPromotion()).resolves.toBeUndefined();
    expectedDeletePath = "/v1/projects/p-detach/roots/r-detach";
    await expect(lifecycle.detachProjectRoot("p-detach", "r-detach")).resolves.toBeUndefined();
    expect(deleteCalls).toEqual([
      ["http://127.0.0.1:8787/v1/projects/p-cancel/promotion", "DELETE"],
      ["http://127.0.0.1:8787/v1/projects/p-detach/roots/r-detach", "DELETE"],
    ]);
    expect(seams.report).not.toHaveBeenCalled();
  });
});
