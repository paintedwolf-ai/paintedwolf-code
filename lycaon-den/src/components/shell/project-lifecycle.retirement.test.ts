// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createProjectLifecycle, createWorkspaceProjectRemoval, formatForcedLifecycleMessage } from "./project-lifecycle.ts";
import { LycaonApiError } from "../../api/http.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { selectAppNotices } from "../../notices/notice-select.ts";
import { APP_SCOPE } from "../../notices/notice-scope.ts";
import type { ProjectRemovalProgress } from "../../api/types.ts";
import { createShellStore } from "../../store/shell-store.ts";
const seams = vi.hoisted(() => ({
  prepare: vi.fn(async () => undefined), retire: vi.fn(), thumbnail: vi.fn(), invalidate: vi.fn(async () => undefined),
  report: vi.fn(), notify: vi.fn((_notice: import("../../notices/notice-model.ts").NoticeInput) => {}), assess: vi.fn(), remove: vi.fn(), lookup: vi.fn(),
  detachRoot: vi.fn(), listBg: vi.fn(), confirm: vi.fn(),
}));
vi.mock("../../files/documents/project-files-buffer-lifecycle.ts", () => ({ prepareFilesRootDetach: seams.prepare, dropFilesBuffersForRoot: vi.fn() }));
vi.mock("../../home/thumbnail-store.ts", () => ({ forgetProjectThumbnail: seams.thumbnail }));
vi.mock("../../contributions/contribution-store.ts", () => ({ invalidateContributionFrame: seams.invalidate }));
vi.mock("../../platform/interaction/confirm-dialog.ts", () => ({ confirmDestructive: (...args: unknown[]) => seams.confirm(...args) }));
vi.mock("../../platform/connection/app-connection.ts", () => ({ getEntityRetire: () => ({ project: seams.retire }),
  getLycaonClient: () => ({ assessProjectRemoval: seams.assess, createProjectRemoval: seams.remove, getProjectRemoval: seams.lookup, detachProjectRoot: seams.detachRoot, listProjectBackgroundProcesses: seams.listBg }),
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

describe("workspace root detach running commands", () => {
  it("lists exact affected background commands (including archived chats) and refreshes if the set changes before force admission", async () => {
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
    expect(
      formatForcedLifecycleMessage({ background_processes: [bg1, bg2] }),
    ).toContain("• python3 -m http.server 8000 (127.0.0.1:8000) — Idle server chat");
    expect(
      formatForcedLifecycleMessage({ background_processes: [bg1, bg2] }),
    ).toContain("• npm run watch — Archived watcher (archived)");

    seams.detachRoot
      .mockRejectedValueOnce(
        new LycaonApiError("Folder is in use", 409, "root_busy", {
          details: { background_processes: [bg1] },
        }),
      )
      .mockResolvedValueOnce({ project: { id: "project", roots: [] }, merged_files: [] });
    seams.listBg
      .mockResolvedValueOnce({ processes: [bg1, bg2] })
      .mockResolvedValueOnce({ processes: [bg1, bg2] });
    seams.confirm.mockResolvedValue(true);

    const lifecycle = createRoot((dispose) => {
      onTestFinished(dispose);
      return createProjectLifecycle({
        projects: { byId: () => undefined, upsert: vi.fn(), applyPatch: vi.fn() },
        activeProjectId: () => "project",
        activeProject: () => null,
        report: seams.report,
      });
    });
    await lifecycle.detachProjectRoot("project", "root-2");
    expect(seams.confirm).toHaveBeenCalledTimes(2);
    expect(seams.confirm.mock.calls[0]?.[0]?.message).toContain(
      "1 background command bound to this folder will stop:",
    );
    expect(seams.confirm.mock.calls[1]?.[0]?.message).toContain(
      "2 background commands bound to this folder will stop:",
    );
    expect(seams.detachRoot).toHaveBeenLastCalledWith("project", "root-2", { force: true });

    // Cancel stops nothing
    seams.detachRoot.mockReset().mockRejectedValueOnce(
      new LycaonApiError("Folder is in use", 409, "root_busy", {
        details: { background_processes: [bg1] },
      }),
    );
    seams.confirm.mockReset().mockResolvedValueOnce(false);
    await lifecycle.detachProjectRoot("project", "root-2");
    expect(seams.detachRoot).toHaveBeenCalledTimes(1);
  });

  it("names what a forced removal left and lets the person try again or stop", async () => {
    vi.clearAllMocks();
    const busy = (details: Record<string, unknown>) => new LycaonApiError("Folder is in use", 409, "root_busy", { details });
    seams.listBg.mockReset().mockResolvedValue({ processes: [] });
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
    const attempts = () => seams.detachRoot.mock.calls.map(([, , opts]) => Boolean(opts?.force));

    seams.confirm.mockReset().mockResolvedValue(true);
    seams.detachRoot.mockReset()
      .mockRejectedValueOnce(busy({ workers: [{}, {}] }))
      .mockRejectedValueOnce(busy({ overlays: [{}] }))
      .mockResolvedValueOnce({ project: { id: "project", roots: [] }, merged_files: [] });
    await lifecycle.detachProjectRoot("project", "root-2");
    expect(attempts()).toEqual([false, true, true]);
    expect(seams.confirm).toHaveBeenCalledTimes(2);
    expect(seams.confirm.mock.calls[1]?.[0]?.message).toContain("1 unmerged worker result");
    expect(upsert).toHaveBeenCalledOnce();

    // A question names the files of an interrupted merge; the notice adds only new ones.
    seams.detachRoot.mockReset()
      .mockRejectedValueOnce(busy({ overlays: [{}], merged_files: ["asked.txt"] }))
      .mockResolvedValueOnce({ project: { id: "project", roots: [] }, merged_files: ["asked.txt", "later.txt"] });
    seams.confirm.mockReset().mockResolvedValue(true);
    await lifecycle.detachProjectRoot("project", "root-2");
    expect(upsert).toHaveBeenLastCalledWith({ id: "project", roots: [] });
    expect(seams.confirm.mock.calls[0]?.[0]?.message).toContain("asked.txt");
    expect(seams.notify).toHaveBeenCalledOnce();
    expect(seams.notify.mock.calls[0]?.[0].message).toContain("later.txt");
    expect(seams.notify.mock.calls[0]?.[0].message).not.toContain("asked.txt");

    upsert.mockClear();
    seams.confirm.mockReset().mockResolvedValueOnce(true).mockResolvedValueOnce(false);
    seams.detachRoot.mockReset().mockRejectedValue(busy({ overlays: [{}] }));
    await lifecycle.detachProjectRoot("project", "root-2");
    expect(attempts()).toEqual([false, true]);
    expect(upsert).not.toHaveBeenCalled();
  });

  it("forces a removal only for a folder in use, by the commands that were confirmed", async () => {
    vi.clearAllMocks();
    // A command in a folder inside this one is listed under the inner folder.
    const inner = { process_id: "bg_1", handle: "bg_1", session_id: "s", command: "serve", root_id: "inner", running: true };
    const other = { ...inner, process_id: "bg_2", handle: "bg_2", root_id: "elsewhere" };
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
    const lists = [
      () => seams.listBg.mockReset().mockResolvedValue({ processes: [inner, other] }),
      () => seams.listBg.mockReset().mockRejectedValue(new Error("unreadable")),
    ];
    for (const list of lists) {
      list();
      seams.confirm.mockReset().mockResolvedValue(true);
      seams.detachRoot.mockReset()
        .mockRejectedValueOnce(new LycaonApiError("Folder is in use", 409, "root_busy", { details: { background_processes: [inner] } }))
        .mockResolvedValueOnce({ project: { id: "project", roots: [] }, merged_files: [] });
      await lifecycle.detachProjectRoot("project", "root-2");
      expect(seams.confirm).toHaveBeenCalledOnce();
      expect(seams.detachRoot).toHaveBeenLastCalledWith("project", "root-2", { force: true });
    }

    upsert.mockClear();
    seams.confirm.mockReset().mockResolvedValue(true);
    const failure = new LycaonApiError("Project not found", 404, "project_not_found");
    seams.detachRoot.mockReset().mockRejectedValue(failure);
    await lifecycle.detachFolderFromActiveProject("root-2");
    expect(seams.detachRoot).toHaveBeenCalledOnce();
    expect(seams.report).toHaveBeenCalledWith("project", failure);
    expect(upsert).not.toHaveBeenCalled();
  });
});
