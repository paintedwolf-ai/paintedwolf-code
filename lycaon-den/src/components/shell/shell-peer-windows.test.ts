// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../../files/documents/project-files-buffer-lifecycle.ts";
import { adoptFilesWorkspaceRoots } from "../../files/source/adopt-files-workspace-roots.ts";
import * as runtime from "../../platform/runtime.ts";
import { openSourceInFilesStage } from "../../files/components/project-files-open.ts";
import { recordOutsideRoot } from "../../files/source/outside-namespace.ts";
import { createShellPeerWindows } from "./shell-peer-windows.ts";

const openItemWindow = vi.hoisted(() => vi.fn(async () => undefined));
vi.mock("../../platform/windows/item-windows.ts", async (original) => ({
  ...(await original<typeof import("../../platform/windows/item-windows.ts")>()),
  openItemWindow,
  itemWindowViews: () => [],
}));
vi.mock("../../files/components/project-files-open.ts", () => ({ openSourceInFilesStage: vi.fn() }));

type Dependencies = Parameters<typeof createShellPeerWindows>[0];

function mount(itemSubject: Dependencies["itemSubject"], initiallyRegistered = true, stage: "files" | null = null) {
  const [registered, setRegistered] = createSignal(initiallyRegistered);
  const shell = { state: { activeProjectId: "project" }, beginStageSwitch: vi.fn() };
  const openStage = vi.fn();
  const project = (id: string) => ({ id, name: "Garden", roots: [{ id: "root", path: "/repo", label: "repo" }], outside_root_id: "outside" });
  const peers = createRoot((dispose) => {
    onTestFinished(dispose);
    return createShellPeerWindows({
      shell, appStore: { state: { sidecarStatus: "connected", currentSession: null } },
      projects: { byId: (id: string) => registered() ? project(id) : undefined }, activeProjectId: () => "project", activeProject: () => project("project"),
      stageAvailable: () => true, projectSessions: { state: { rows: [] } }, activeChat: () => null,
      itemSubject, stageColumnStageId: () => stage, placeableStageId: () => null, splitLive: () => false, openStage,
    } as unknown as Dependencies);
  });
  flush();
  return { peers, shell, openStage, setRegistered };
}

describe("shell peer windows", () => {
  beforeEach(() => vi.clearAllMocks());

  it("opens a Context stage as its own addressed window", async () => {
    const { peers } = mount(null);
    await peers.detachStageToWindow("files");
    expect(openItemWindow).toHaveBeenCalledWith(expect.objectContaining({ kind: "context", projectId: "project", stageId: "files" }));
  });

  it("binds a pulled-off file's project before mounting its Files stage", async () => {
    const { shell, openStage } = mount({ kind: "file", projectId: "elsewhere", rootId: "root", path: "notes.md" } as Dependencies["itemSubject"]);
    await vi.waitFor(() => expect(openStage).toHaveBeenCalledWith("files"));
    expect(shell.beginStageSwitch).toHaveBeenCalledWith({ projectId: "elsewhere", kind: "cross-project" });
    expect(shell.beginStageSwitch.mock.invocationCallOrder[0]).toBeLessThan(openStage.mock.invocationCallOrder[0]!);
  });

  it("waits for the peer project before opening its Context once", () => {
    const { shell, openStage, setRegistered } = mount({
      kind: "context", projectId: "elsewhere", stageId: "running",
    } as Dependencies["itemSubject"], false);
    expect(openStage).not.toHaveBeenCalled();
    flush(() => setRegistered(true));
    expect(shell.beginStageSwitch).toHaveBeenCalledWith({ projectId: "elsewhere", kind: "cross-project" });
    expect(openStage).toHaveBeenCalledExactlyOnceWith("running");
    flush(() => setRegistered(false));
    flush(() => setRegistered(true));
    expect(openStage).toHaveBeenCalledTimes(1);
  });

  describe("resolving a Files tab's checkout for a new window", () => {
    beforeEach(() => {
      resetProjectFilesForTests();
      const desktop = vi.spyOn(runtime, "isTauriRuntime").mockReturnValue(true);
      return () => {
        desktop.mockRestore();
        resetProjectFilesForTests();
      };
    });

    function activeTab() {
      // A file already identified by the host keeps its own address on root adoption.
      const key = openFilesBuffer("project", {
        rootId: "root", rootLabel: "repo", path: "notes.md", fileId: "notes-id", intent: "permanent",
      });
      const { peers } = mount(null, true, "files");
      expect(projectFilesState("project").activeKey).toBe(key);
      expect(projectFilesState("project").byKey[key]!.branchId).toBeUndefined();
      return { peers, key };
    }

    it("refuses the focused file without detaching the Files stage when its checkout is unknown", async () => {
      const { peers } = activeTab();
      await peers.openFocusedSubjectInNewWindow();
      expect(openItemWindow).not.toHaveBeenCalled();
      expect(peers.focusedPeerSubject()).toBeNull();
    });

    it("rejects moving the tab by key when its checkout is unknown", async () => {
      const { peers, key } = activeTab();
      await expect(peers.openFileInNewWindow(key)).rejects.toBeInstanceOf(Error);
      expect(openItemWindow).not.toHaveBeenCalled();
    });

    it("keeps an explicitly selected main checkout in the focused file window", async () => {
      openFilesBuffer("project", {
        rootId: "root", rootLabel: "repo", path: "main.ts", branchId: "", intent: "permanent",
      });
      const { peers } = mount(null, true, "files");
      await peers.openFocusedSubjectInNewWindow();
      expect(openItemWindow).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
        kind: "file", projectId: "project", rootId: "root", path: "main.ts", branchId: "",
      }));
    });

    it.each(["focused", "by key"])("uses the root's linked checkout when moved %s", async (action) => {
      const { peers, key } = activeTab();
      adoptFilesWorkspaceRoots("project", {
        workspace_id: "ws-linked",
        session_scoped: true,
        roots: [{
          id: "root", path: "/repo-linked", branch_id: "worktree:wt-linked", worktree_id: "wt-linked",
          watch: { state: "live", recursive: true, unwatched_directories: 0 },
        }],
        outside_root_id: "outside",
        inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
      });
      const tab = projectFilesState("project").byKey[key]!;
      expect(tab.branchId).toBeUndefined();
      expect(tab.worktreeId).toBeUndefined();
      if (action === "focused") await peers.openFocusedSubjectInNewWindow();
      else await peers.openFileInNewWindow(key);
      expect(openItemWindow).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
        kind: "file", projectId: "project", rootId: "root", path: "notes.md",
        branchId: "worktree:wt-linked", worktreeId: "wt-linked",
      }));
    });
  });

  it("opens a file outside the project by its ID and restores it in its own window", async () => {
    resetProjectFilesForTests();
    const desktop = vi.spyOn(runtime, "isTauriRuntime").mockReturnValue(true);
    onTestFinished(() => { desktop.mockRestore(); resetProjectFilesForTests(); });
    recordOutsideRoot("project", "outside");
    const file = { rootId: "outside", path: "home/me/notes.md", fileId: "outside-file" };
    const key = openFilesBuffer("project", { ...file, rootLabel: "Outside", intent: "permanent" });
    const { peers } = mount(null, true, "files");
    await peers.openFileInNewWindow(key);
    await peers.openFocusedSubjectInNewWindow();
    await peers.openFileWindow({ ...file, title: "notes.md" });
    expect(openItemWindow).toHaveBeenCalledTimes(3);
    for (const call of [1, 2, 3]) {
      expect(openItemWindow).toHaveBeenNthCalledWith(call, expect.objectContaining({ kind: "file", projectId: "project", ...file }));
    }
    await expect(peers.openFileWindow({ rootId: "outside", path: file.path, title: "notes.md" })).rejects.toThrow();

    mount({ kind: "file", projectId: "project", ...file } as Dependencies["itemSubject"]);
    await vi.waitFor(() => expect(openSourceInFilesStage).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      request: expect.objectContaining(file),
    })));
  });

  it("refuses worker buffers and preserves main checkout branchId in peer file subjects", async () => {
    const { setFilesActiveBuffer } = await import("../../files/documents/project-files-buffers.ts");
    const { peers } = mount(null);
    const mainKey = openFilesBuffer("project", { rootId: "root", rootLabel: "repo", path: "main.ts", branchId: "", intent: "permanent" });
    setFilesActiveBuffer("project", mainKey);
    await expect(peers.openFileInNewWindow(mainKey)).resolves.toBeUndefined();
    expect(openItemWindow).toHaveBeenCalledWith(expect.objectContaining({
      kind: "file",
      projectId: "project",
      rootId: "root",
      path: "main.ts",
      branchId: "",
    }));
    const workerKey = openFilesBuffer("project", {
      rootId: "root",
      rootLabel: "repo",
      path: "main.ts",
      jobId: "job-1",
      workspaceKey: "ws-worker",
      intent: "permanent",
    });
    setFilesActiveBuffer("project", workerKey);
    await expect(peers.openFileInNewWindow(workerKey)).rejects.toThrow(/Worker overlay/);
  });
});
