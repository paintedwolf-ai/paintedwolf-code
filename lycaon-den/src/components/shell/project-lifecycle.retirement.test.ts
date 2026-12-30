// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createProjectLifecycle, createWorkspaceProjectRemoval } from "./project-lifecycle.ts";
import { LycaonApiError } from "../../api/http.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { selectAppNotices } from "../../notices/notice-select.ts";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import type { ProjectRemovalProgress, ProjectRemovalRequest, ProjectRemovalResult } from "../../api/types.ts";
import { createShellStore } from "../../store/shell-store.ts";
const seams = vi.hoisted(() => ({
  client: null as ReturnType<typeof createLycaonClient> | null,
  prepare: vi.fn(async () => undefined), retire: vi.fn(), thumbnail: vi.fn(), invalidate: vi.fn(async () => undefined),
  report: vi.fn(), notify: vi.fn((_notice: import("../../notices/notice-model.ts").NoticeInput) => {}), assess: vi.fn(), remove: vi.fn(), lookup: vi.fn(),
  readProject: vi.fn(), listBg: vi.fn(), confirm: vi.fn(),
}));
vi.mock("../../files/documents/project-files-buffer-lifecycle.ts", () => ({ prepareFilesRootDetach: seams.prepare, dropFilesBuffersForRoot: vi.fn() }));
vi.mock("../../home/thumbnail-store.ts", () => ({ forgetProjectThumbnail: seams.thumbnail }));
vi.mock("../../contributions/contribution-store.ts", () => ({ invalidateContributionFrame: seams.invalidate }));
vi.mock("../../platform/interaction/confirm-dialog.ts", () => ({ confirmDestructive: (...args: unknown[]) => seams.confirm(...args) }));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getEntityRetire: () => ({ project: seams.retire }),
  getLycaonClient: () => ({ assessProjectRemoval: seams.assess, createProjectRemoval: seams.remove, getProjectRemoval: seams.lookup, getProject: seams.readProject, listProjectBackgroundProcesses: seams.listBg }),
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

const folderRemoval = (result: Partial<ProjectRemovalResult> = {}): ProjectRemovalResult => ({
  operation_id: "op", project_id: "project", root_id: "root-2", project_state: "retained", root_state: "removed", cleanup_state: "not_requested",
  extensions: [], reason: "", failure_code: "", documents: 0, sessions: 0, workers: 0, overlays: 0, ...result,
});
const busyFolder = (left: Partial<ProjectRemovalResult>) =>
  folderRemoval({ root_state: "retained", failure_code: "root_busy", reason: "The folder has in-flight dependents.", ...left });
const command = (id: string, extra: Record<string, unknown> = {}) => ({
  process_id: id, project_id: "project", session_id: "s", session_title: "Chat", session_archived: false, command: "serve", working_dir: ".",
  started_at: "2026-10-30T12:00:00Z", root_id: "root-2", ports: [], running: true, ...extra,
});

describe("removing a folder", () => {
  const updated = { id: "project", roots: [] };
  function folders() {
    vi.clearAllMocks();
    seams.remove.mockReset();
    seams.lookup.mockReset();
    seams.notify.mockReset();
    seams.readProject.mockReset().mockResolvedValue(updated);
    seams.listBg.mockReset().mockResolvedValue({ processes: [] });
    seams.confirm.mockReset().mockResolvedValue(true);
    const upsert = vi.fn();
    const lifecycle = createRoot((dispose) => {
      onTestFinished(dispose);
      return createProjectLifecycle({
        projects: { byId: () => undefined, upsert, applyPatch: vi.fn() },
        activeProjectId: () => "project",
        activeProject: () => null,
        report: seams.report,
      });
    });
    const requests = () => seams.remove.mock.calls.map(([, request]) => request as ProjectRemovalRequest);
    const questions = () => seams.confirm.mock.calls.map(([question]) => question.message as string);
    return { lifecycle, upsert, requests, questions, remove: () => lifecycle.detachProjectRoot("project", "root-2") };
  }

  it("lists the affected commands and asks again when they change before the forced removal", async () => {
    const f = folders();
    const first = command("bg_1", { command: "python3 -m http.server 8000", ports: ["127.0.0.1:8000"], session_title: "Idle server chat" });
    const second = command("bg_2", { command: "npm run watch", session_title: "Archived watcher", session_archived: true });
    seams.remove.mockResolvedValueOnce(busyFolder({ background_processes: [first] })).mockResolvedValueOnce(folderRemoval());
    seams.listBg.mockResolvedValue({ processes: [first, second] });
    await f.remove();
    expect(f.questions()).toHaveLength(2);
    expect(f.questions()[0]).toContain("• python3 -m http.server 8000 (127.0.0.1:8000) — Idle server chat");
    expect(f.questions()[0]).not.toContain("npm run watch");
    expect(f.questions()[1]).toContain("• npm run watch — Archived watcher (archived)");
    expect(f.requests().map(({ root_id, force }) => [root_id, force])).toEqual([["root-2", false], ["root-2", true]]);
    expect(f.requests()[0]?.operation_id).not.toBe(f.requests()[1]?.operation_id);
  });

  it("asks only about commands of the folder", async () => {
    const f = folders();
    // A command in a folder inside this one is listed under the inner folder.
    const inner = command("bg_1", { root_id: "inner" });
    for (const list of [
      () => seams.listBg.mockResolvedValue({ processes: [inner, command("bg_2", { root_id: "elsewhere" })] }),
      () => seams.listBg.mockRejectedValue(new Error("unreadable")),
    ]) {
      list();
      seams.confirm.mockClear();
      seams.remove.mockResolvedValueOnce(busyFolder({ background_processes: [inner] })).mockResolvedValueOnce(folderRemoval());
      await f.remove();
      expect(seams.confirm).toHaveBeenCalledOnce();
      expect(f.requests().at(-1)?.force).toBe(true);
    }
  });

  it("names what a forced removal left and lets the person try again or stop", async () => {
    const f = folders();
    seams.remove.mockResolvedValueOnce(busyFolder({ workers: 2 }))
      .mockResolvedValueOnce(busyFolder({ overlays: 1, merged_files: ["asked.txt"] }))
      .mockResolvedValueOnce(folderRemoval({ merged_files: ["asked.txt", "later.txt"] }));
    await f.remove();
    expect(f.requests().map(({ force }) => force)).toEqual([false, true, true]);
    expect(f.questions()[1]).toContain("1 unmerged worker result");
    expect(f.questions()[1]).toContain("asked.txt");
    expect(f.upsert).toHaveBeenCalledExactlyOnceWith(updated);
    // The notice adds only files that no question named.
    expect(seams.notify).toHaveBeenCalledOnce();
    expect(seams.notify.mock.calls[0]?.[0].message).toContain("later.txt");
    expect(seams.notify.mock.calls[0]?.[0].message).not.toContain("asked.txt");

    f.upsert.mockClear();
    seams.confirm.mockReset().mockResolvedValueOnce(true).mockResolvedValueOnce(false);
    seams.remove.mockReset().mockResolvedValue(busyFolder({ overlays: 1 }));
    await f.remove();
    expect(seams.remove).toHaveBeenCalledTimes(2);
    expect(f.upsert).not.toHaveBeenCalled();
  });

  it.each([
    [{ overlays: 1 }, "1 unmerged worker result will"],
    [{ overlays: 1, failed_overlays: 1 }, "1 unmerged result from failed work will"],
    [{ overlays: 2, canceled_overlays: 2 }, "2 unmerged results from stopped work will"],
    [{ overlays: 3, failed_overlays: 1, canceled_overlays: 1 }, "3 unmerged worker results (1 from failed work, 1 from stopped work) will"],
  ])("names the unmerged results of %o and follows the answer", async (left, named) => {
    for (const answer of [false, true]) {
      const f = folders();
      seams.confirm.mockReset().mockResolvedValue(answer);
      seams.remove.mockResolvedValueOnce(busyFolder(left)).mockResolvedValueOnce(folderRemoval());
      await f.remove();
      expect(f.questions()).toHaveLength(1);
      expect(f.questions()[0]).toContain(named);
      expect(f.requests().map(({ force }) => force)).toEqual(answer ? [false, true] : [false]);
      expect(f.upsert).toHaveBeenCalledTimes(answer ? 1 : 0);
    }
  });

  it("reads a running removal until it settles, also after the project cannot be read", async () => {
    vi.useFakeTimers();
    onTestFinished(() => { vi.useRealTimers(); });
    const f = folders();
    const running = folderRemoval({ root_state: "unknown", progress: { phase: "preparing", completed: 0, total: 0 } });
    seams.remove.mockResolvedValueOnce(running);
    seams.lookup.mockResolvedValueOnce(running).mockResolvedValueOnce(folderRemoval());
    seams.readProject.mockRejectedValueOnce(new Error("offline"));
    const done = f.remove();
    await vi.runAllTimersAsync();
    await done;
    expect(seams.lookup).toHaveBeenCalledTimes(2);
    expect(seams.lookup).toHaveBeenLastCalledWith("project", running.operation_id);
    expect(f.upsert).not.toHaveBeenCalled();
  });

  it("shows the outcome of an earlier removal instead of sending it again", async () => {
    const f = folders();
    seams.remove.mockRejectedValueOnce(new Error("offline"));
    seams.lookup.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(folderRemoval());
    await expect(f.remove()).rejects.toMatchObject({ kind: "folder_removal_unconfirmed" });
    await f.remove();
    expect(f.requests()).toHaveLength(1);
    expect(seams.lookup).toHaveBeenLastCalledWith("project", f.requests()[0]?.operation_id);
    expect(f.upsert).toHaveBeenCalledOnce();
  });

  it("asks anew when the host never got a forced removal", async () => {
    const f = folders();
    const unknown = new LycaonApiError("Project removal operation not found.", 404, "project_removal_not_found");
    seams.remove.mockResolvedValueOnce(busyFolder({ workers: 1 })).mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce(busyFolder({ workers: 2 })).mockResolvedValueOnce(folderRemoval());
    seams.lookup.mockRejectedValue(unknown);
    await expect(f.remove()).rejects.toMatchObject({ kind: "folder_removal_unconfirmed" });
    await f.remove();
    expect(f.requests().map(({ force }) => force)).toEqual([false, true, false, true]);
    expect(new Set(f.requests().map(({ operation_id }) => operation_id)).size).toBe(4);
    expect(f.questions()).toHaveLength(2);
    expect(f.questions()[1]).not.toBe(f.questions()[0]);
    expect(f.upsert).toHaveBeenCalledOnce();
  });

  it("sends a folder without an id as one, never as the project", async () => {
    const f = folders();
    seams.remove.mockResolvedValueOnce(folderRemoval());
    await f.lifecycle.detachProjectRoot("project", "");
    expect(f.requests()[0]).toHaveProperty("root_id", "");
  });

  it("reports a refusal and a recorded failure with their own text", async () => {
    const f = folders();
    const refusal = new LycaonApiError("Project not found", 404, "project_not_found");
    seams.remove.mockRejectedValueOnce(refusal)
      .mockResolvedValueOnce(folderRemoval({ root_state: "retained", failure_code: "project_busy", reason: "The project has work in progress." }))
      .mockResolvedValueOnce(folderRemoval({ root_state: "unknown", failure_code: "project_removal_failed", reason: "Unknown." }));
    for (let i = 0; i < 3; i++) await f.lifecycle.detachFolderFromActiveProject("root-2");
    expect(seams.confirm).toHaveBeenCalledTimes(3);
    expect(seams.report.mock.calls.map(([, error]) => error)).toEqual([
      refusal,
      expect.objectContaining({ message: "The project has work in progress.", code: "project_busy" }),
      expect.objectContaining({ kind: "folder_removal_unconfirmed" }),
    ]);
    expect(f.upsert).not.toHaveBeenCalled();
  });

  it("fails closed without forcing detach when relisting background processes fails", async () => {
    vi.clearAllMocks();
    seams.detachRoot.mockRejectedValueOnce(
      new LycaonApiError("Folder is in use", 409, "root_busy", {
        details: {
          background_processes: [{ process_id: "bg_1", handle: "bg_1", command: "npm run dev", root_id: "root-2" }],
          dependents_digest: "digest-1",
        },
      }),
    );
    seams.confirm.mockResolvedValueOnce(true);
    seams.listBg.mockRejectedValueOnce(new Error("host unreachable"));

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

    await expect(lifecycle.detachProjectRoot("project", "root-2")).rejects.toThrow("host unreachable");
    expect(seams.detachRoot).toHaveBeenCalledTimes(1);
    expect(seams.detachRoot).toHaveBeenCalledWith("project", "root-2");
    expect(refreshProject).not.toHaveBeenCalled();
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
