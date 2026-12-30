// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { setProjectFilesRevealRequest } from "./project-files-reveal.ts";
import { filesControllerFixture } from "../../test/files-controller-fixture.ts";
import { createFilesTreeInteraction } from "./files-tree-interaction.ts";
import { applyFilesBufferDraft } from "../documents/project-files-buffer-io.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { chatLocation, chatLocationsStatus, recordChatLocations, refreshChatLocations } from "../source/chat-locations.ts";
import { recordOutsideRoot } from "../source/outside-namespace.ts";
import { beginSourceNavigation } from "../../platform/navigation/source-navigation-intent.ts";
import { createFilesTreeSource } from "./files-tree-source.ts";
import { TREE_ROOTS, treeViewFixture } from "../../test/source-tree-view-fixture.ts";
import type { FilesTreeHandle } from "./files-tree-context.ts";
const history = vi.hoisted(() => ({ noteLifecycleChange: vi.fn(), refreshSourceHistory: vi.fn().mockResolvedValue(undefined), runSourceHistory: vi.fn(), reportHistoryFailure: vi.fn() }));
vi.mock("../history/project-files-history.ts", () => ({ createSourceHistoryCommands: () => history }));
const disposers: Array<() => void> = [];
const projectId = "tree-interaction";
afterEach(() => {
  disposers.splice(0).forEach(dispose => dispose());
  resetProjectFilesForTests();
  recordChatLocations(projectId, []);
  vi.clearAllMocks();
});

function fixture(initialChatId = "chat") {
  const f = filesControllerFixture(projectId);
  const [chatId, setChatId] = createSignal<string | undefined>(initialChatId);
  const browse = vi.fn().mockResolvedValue({ entries: [] }); const create = vi.fn().mockImplementation(async (_project, request: { path: string }) => ({ path: request.path }));
  Object.assign(f.client, { browseProjectSource: browse, createProjectSourceEntry: create });
  const [settled, setSettled] = createSignal(false);
  const [workspaceId, setWorkspaceId] = createSignal("workspace");
  const stage = document.createElement("div");
  const options = {
    props: { projectId: f.projectId }, scope: { ...f.scope, sourceSessionId: chatId, lifecycleHooks: () => ({
      guardDirtyUnderPath: async () => "proceed" as const, confirmChange: vi.fn(), openFile: vi.fn(), rootLabelFor: () => "Root" }), copyAbsolutePathRef: vi.fn(), copyRelativePathRef: vi.fn() },
    directoryEntries: () => [], confirmDirectoryChange: vi.fn(), observeDirectory: vi.fn(() => vi.fn()),
    workspaceSettled: settled, filesWorkspaceId: workspaceId, mountedTreeWorkspace: workspaceId, scopeMarksVersion: () => 0,
    stageEl: () => stage, showFilesTree: vi.fn(), setDeleteGuard: vi.fn(), requestCloseTab: vi.fn(), requestCloseFamily: vi.fn(), openFilesList: vi.fn(),
    editorContextActions: () => ({ editorSymbol: { target: { kind: "missing" as const, reason: "range" as const }, rename: vi.fn(), goToDefinition: vi.fn() } }), openReviewRowFile: vi.fn(), runFileRevert: vi.fn().mockResolvedValue(undefined),
  } satisfies Parameters<typeof createFilesTreeInteraction>[0];
  const interaction = createRoot(dispose => { disposers.push(dispose); return createFilesTreeInteraction(options); });
  const tree = { startCreate: vi.fn(), confirmChange: vi.fn(), revealPath: vi.fn(), collapseAll: vi.fn(), expandAll: vi.fn() } satisfies FilesTreeHandle;
  interaction.setTreeHandle(tree);
  return { ...f, options, interaction, tree, setSettled, setWorkspaceId, setChatId, browse, create, stage };
}

it("resolves creation targets from folders, files, and the project root", () => {
  const f = fixture(); expect(f.interaction.createTargetDir()).toEqual({ rootId: "root", dir: "." });
  f.interaction.setSelectedEntry({ rootId: "root", path: "src", kind: "folder" });
  flush();
  expect(f.interaction.createTargetDir()).toEqual({ rootId: "root", dir: "src" });
  f.interaction.setSelectedEntry({ rootId: "root", path: "src/file.ts", kind: "file" });
  flush();
  expect(f.interaction.createTargetDir()).toEqual({ rootId: "root", dir: "src" });
  f.interaction.setSelectedEntry({ rootId: "root", path: "file.ts", kind: "file" });
  flush();
  expect(f.interaction.createTargetDir()).toEqual({ rootId: "root", dir: "." });
});

it("defers explicit reveal until the matching workspace settles", () => {
  const f = fixture(); f.interaction.revealInTree(" ", "src/file.ts");
  expect(f.options.showFilesTree).toHaveBeenCalledOnce();
  expect(f.tree.revealPath).not.toHaveBeenCalled(); f.setSettled(true);
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledWith("root", "src/file.ts", false);
  expect(f.interaction.explicitTreeReveal()?.path).toBe("src/file.ts");
  f.interaction.revealInTree("root", "src", true);
  flush();
  expect(f.interaction.explicitTreeReveal()).toBeNull();
});

it("observes selected directories only after settlement and releases them", () => {
  const f = fixture(); f.interaction.setSelectedEntry({ rootId: "root", path: "src", kind: "folder" });
  flush();
  expect(f.options.observeDirectory).not.toHaveBeenCalled(); f.setSettled(true);
  flush();
  expect(f.options.observeDirectory).toHaveBeenCalledWith("root", "src");
  const stop = f.options.observeDirectory.mock.results[0]!.value;
  f.interaction.setSelectedEntry({ rootId: "root", path: "file.ts", kind: "file" });
  flush(); expect(stop).toHaveBeenCalledOnce();
});

it("uses project and chat addresses for browse and create, then records lifecycle history", async () => {
  const f = fixture();
  adoptFilesWorkspaceRoots(f.projectId, {
    workspace_id: "workspace",
    session_scoped: false,
    roots: [{
      id: "root",
      path: "/repo",
      branch_id: "",
      watch: { state: "live", recursive: true, unwatched_directories: 0 },
    }],
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
  });
  await f.interaction.browse("root", "src");
  expect(f.browse).toHaveBeenCalledWith(f.projectId, { rootId: "root", dir: "src" }, "chat");
  expect(await f.interaction.createEntry("file", "root", "src/new.ts")).toBe("src/new.ts");
  expect(await f.interaction.createEntry("folder", "root", "src/new")).toBe("src/new");
  expect(f.create).toHaveBeenCalledWith(f.projectId, expect.objectContaining({ root_id: "root", path: "src/new.ts", kind: "file" }), "chat", { checkoutTarget: "project" });
  expect(history.noteLifecycleChange.mock.calls).toEqual([["Created file new.ts"], ["Created folder new"]]);
});

it("waits to reveal a checkout-bound file while checkout is unknown, then reveals once when it becomes known", () => {
  const f = fixture();
  f.setSettled(true);
  flush();
  setProjectFilesRevealRequest({
    projectId: f.projectId,
    rootId: "root",
    path: "src/linked.ts",
    isDir: false,
    worktreeId: "wt-linked",
  });
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  adoptFilesWorkspaceRoots(f.projectId, {
    workspace_id: "ws-linked",
    session_scoped: false,
    roots: [{
      id: "root",
      path: "/repo-linked",
      branch_id: "worktree:wt-linked",
      worktree_id: "wt-linked",
      watch: { state: "live", recursive: true, unwatched_directories: 0 },
    }],
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
  });
  f.setWorkspaceId("ws-linked");
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledExactlyOnceWith("root", "src/linked.ts", false);
  f.interaction.setTreeHandle(f.tree);
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledOnce();
});

it("guards dirty paths and projects confirmed changes into the tree", async () => {
  const f = fixture(); const key = f.open(); applyFilesBufferDraft(f.projectId, key, "draft");
  const hooks = f.interaction.lifecycleHooks(); expect(await hooks.guardDirtyUnderPath("root", "other.ts")).toBe("proceed");
  const pending = hooks.guardDirtyUnderPath("root", "file.ts"); const guard = f.options.setDeleteGuard.mock.calls[0]![0];
  expect(guard).toMatchObject({ rootId: "root", path: "file.ts" }); guard.resolve("cancel"); expect(await pending).toBe("cancel");
  const change = { root_id: "root", path: "file.ts", op: "write" as const, origin: "agent" as const, changed_at: "2026-10-11T00:00:00Z" };
  hooks.confirmChange(change); expect(f.tree.confirmChange).toHaveBeenCalledWith(change); expect(f.options.confirmDirectoryChange).toHaveBeenCalledWith(change);
  const opened = hooks.openFile({ rootId: "root", rootLabel: "Root", path: "new.ts" }); expect(f.state().byKey[opened]?.path).toBe("new.ts");
});

it("opens selected files and builds tab menus from current buffer identities", () => {
  const f = fixture(); f.interaction.openFile({ rootId: "root", rootLabel: "Root", path: "src/file.ts" }, "permanent");
  const key = f.state().activeKey!;
  flush();
  expect(f.interaction.selectedEntry()).toEqual({ rootId: "root", path: "src/file.ts", kind: "file" });
  f.interaction.openTabContextMenu(key, { x: 12, y: 20 });
  flush();
  expect(f.interaction.ctxMenu()?.items.length).toBeGreaterThan(0);
  f.interaction.setCtxMenu(null); f.interaction.openTabContextMenu("missing", { x: 12, y: 20 });
  flush();
  expect(f.interaction.ctxMenu()).toBeNull();
});

it("dismisses an open context menu when the active buffer changes", () => {
  const f = fixture();
  f.interaction.openFile({ rootId: "root", rootLabel: "Root", path: "src/a.ts" }, "permanent");
  const keyA = f.state().activeKey!;
  flush();
  f.interaction.openTabContextMenu(keyA, { x: 12, y: 20 });
  flush();
  expect(f.interaction.ctxMenu()?.items.length).toBeGreaterThan(0);

  // Switching to a different buffer dismisses the open menu.
  f.interaction.openFile({ rootId: "root", rootLabel: "Root", path: "src/b.ts" }, "permanent");
  flush();
  expect(f.interaction.ctxMenu()).toBeNull();
});

it("opens live rows through their location and retained deletions by their history address", async () => {
  const f = fixture();
  const rootId = "outside";
  const locationId = "location";
  const path = "home/me/notes/today.txt";
  recordOutsideRoot(f.projectId, rootId);
  recordChatLocations(f.projectId, [{
    id: locationId, root_id: rootId, session_id: "chat", kind: "folder",
    anchor: "home/me/notes", path: "/home/me/notes", label: "notes", hidden: false, available: true,
  }]);
  flush();
  const openChatLocationFile = vi.fn().mockResolvedValue({ root_id: rootId, path, file_id: "outside-file" });
  Object.assign(f.client, { openChatLocationFile });
  f.interaction.openFile({ rootId, locationId, path, rootLabel: "Outside project" }, "permanent");
  await vi.waitFor(() => expect(f.state().byKey[f.state().activeKey!]?.fileId).toBe("outside-file"));
  expect(openChatLocationFile).toHaveBeenCalledExactlyOnceWith(f.projectId, locationId, { path: "today.txt" });

  const deleted = "home/me/notes/old.txt";
  f.interaction.openFile({ rootId, locationId, path: deleted, rootLabel: "Outside project", deleted: true }, "permanent");
  expect(f.state().byKey[f.state().activeKey!]?.path).toBe(deleted);
  expect(openChatLocationFile).toHaveBeenCalledTimes(1);
});

it("waits for outside chat locations before applying a cold-start folder reveal", () => {
  const f = fixture();
  const rootId = "outside";
  const locationId = "loc-scratch";
  recordOutsideRoot(f.projectId, rootId);
  f.setSettled(true);
  flush();

  f.interaction.revealInTree(rootId, "home/me/scratch/prometheus", true);
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  // An initial empty list before select_chat completes must not drop the reveal.
  recordChatLocations(f.projectId, []);
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  recordChatLocations(f.projectId, [{
    id: locationId, root_id: rootId, session_id: "chat", kind: "folder",
    anchor: "home/me/scratch", path: "/home/me/scratch", label: "@scratch", hidden: false, available: true,
  }]);
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledExactlyOnceWith(locationId, "prometheus", true);

  // Revealing the chat location root itself targets "." under the location ID.
  f.tree.revealPath.mockClear();
  f.interaction.revealInTree(rootId, "home/me/scratch", true);
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledExactlyOnceWith(locationId, ".", true);
});

it("waits for chat-owned outside locations, ignores stale/other-chat responses, and terminates on absence or cancellation", () => {
  const f = fixture("chat-A");
  const rootId = "outside";
  const path = "home/me/notes/today.txt";
  const locA = {
    id: "loc-A", root_id: rootId, session_id: "chat-A", kind: "folder" as const,
    anchor: "home/me/notes", path: "/home/me/notes", label: "notes", hidden: false, available: true,
  };
  const locB = { ...locA, id: "loc-B", session_id: "chat-B" };
  recordOutsideRoot(f.projectId, rootId);
  f.setSettled(true);
  flush();

  // Chat A's matching location is cached; switching to chat B must NOT reveal A's location.
  recordChatLocations(f.projectId, [locA], { chatId: "chat-A", settled: true });
  f.setChatId("chat-B");
  flush();
  f.interaction.revealInTree(rootId, path, false);
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  // A late chat-A response must NOT trigger chat B's reveal.
  recordChatLocations(f.projectId, [locA], { chatId: "chat-A", settled: true });
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  // Chat B's locations settle -> reveal executes against loc-B.
  recordChatLocations(f.projectId, [locB], { chatId: "chat-B", settled: true });
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledExactlyOnceWith("loc-B", "today.txt", false);

  // Same-chat refresh in flight: old list does not cover newPath, refreshChatLocations bumps epoch.
  f.tree.revealPath.mockClear();
  const newPath = "home/me/other/fresh.txt";
  const locBNew = { ...locB, id: "loc-B-new", anchor: "home/me/other", path: "/home/me/other", label: "other" };
  refreshChatLocations(f.projectId);
  f.interaction.revealInTree(rootId, newPath, false);
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  // Refresh completes with the new location -> reveal executes.
  recordChatLocations(f.projectId, [locB, locBNew], { chatId: "chat-B", settled: true });
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledExactlyOnceWith("loc-B-new", "fresh.txt", false);

  // Supersession by a newer navigation drops the pending reveal cleanly.
  f.tree.revealPath.mockClear();
  refreshChatLocations(f.projectId);
  f.interaction.revealInTree(rootId, newPath, false);
  flush();
  beginSourceNavigation();
  recordChatLocations(f.projectId, [locB, locBNew], { chatId: "chat-B", settled: true });
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  // Settled absence/failure terminates pending reveal so later arrivals do not fire a stale reveal.
  refreshChatLocations(f.projectId);
  f.interaction.revealInTree(rootId, "home/me/missing/gone.txt", false);
  flush();
  recordChatLocations(f.projectId, [], { chatId: "chat-B", settled: true });
  flush();
  recordChatLocations(f.projectId, [{ ...locB, id: "loc-late", anchor: "home/me/missing", path: "/home/me/missing" }], { chatId: "chat-B", settled: true });
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  // Chat switch terminates pending reveal cleanly.
  refreshChatLocations(f.projectId);
  f.interaction.revealInTree(rootId, path, false);
  flush();
  f.setChatId("chat-A");
  flush();
  recordChatLocations(f.projectId, [locA], { chatId: "chat-A", settled: true });
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();
});

it("cancels a pending outside reveal when a select_chat refresh fails without replaying on recovery or clearing unrelated tree state", async () => {
  const f = fixture("chat-A");
  const rootId = "outside";
  const path = "home/me/notes/today.txt";
  const locA = {
    id: "loc-A", root_id: rootId, session_id: "chat-A", kind: "folder" as const,
    anchor: "home/me/notes", path: "/home/me/notes", label: "notes", hidden: false, available: true,
  };
  recordOutsideRoot(f.projectId, rootId);
  f.setSettled(true);

  const treeFixture = treeViewFixture();
  treeFixture.outside([locA]);
  let failSelectChat = false;
  treeFixture.update((command) => {
    if (command.kind === "select_chat" && failSelectChat) {
      throw new Error("select_chat refresh failed");
    }
  });

  createRoot((dispose) => {
    disposers.push(dispose);
    const source = createFilesTreeSource(
      {
        projectId: f.projectId,
        workspaceId: "ws-failed-refresh",
        roots: TREE_ROOTS,
        client: treeFixture.client,
        chatId: "chat-A",
        activeFile: null,
        onSelectEntry: vi.fn(),
      },
      {
        navElement: () => undefined,
        surfaceLive: () => true,
        restoration: { pendingScroll: undefined, activeReveal: null },
        virtualViewportHeight: () => 300,
        virtualScrollTop: () => 0,
        setVirtualScrollTop: vi.fn(),
        setDirStates: vi.fn(),
        presentedTree: () => ({ workspace: "ws-failed-refresh", presentation: undefined }),
        navigationAim: () => null,
        hasNewReaderNavigation: () => false,
        cancelFocusNavigation: vi.fn(),
        revealTreePath: vi.fn().mockResolvedValue(true),
      },
    );
    source.observeSession();
  });
  flush();

  await vi.waitFor(() => {
    expect(chatLocationsStatus(f.projectId, "chat-A")).toBe("ready");
    expect(chatLocation(f.projectId, "loc-A")?.id).toBe("loc-A");
  });

  // Invalidate locations and fail select_chat while a reveal for the
  // previously matching path is pending.
  failSelectChat = true;
  refreshChatLocations(f.projectId);
  f.interaction.revealInTree(rootId, path, false);
  flush();

  await vi.waitFor(() => expect(chatLocationsStatus(f.projectId, "chat-A")).toBe("failed"));
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();
  // Unrelated tree state remains intact.
  expect(chatLocation(f.projectId, "loc-A")?.id).toBe("loc-A");

  // Later recovery succeeds: the cancelled reveal must NOT replay.
  failSelectChat = false;
  refreshChatLocations(f.projectId);
  await vi.waitFor(() => expect(chatLocationsStatus(f.projectId, "chat-A")).toBe("ready"));
  flush();
  expect(f.tree.revealPath).not.toHaveBeenCalled();

  // A fresh reveal after recovery works normally.
  f.interaction.revealInTree(rootId, path, false);
  flush();
  expect(f.tree.revealPath).toHaveBeenCalledExactlyOnceWith("loc-A", "today.txt", false);
});
