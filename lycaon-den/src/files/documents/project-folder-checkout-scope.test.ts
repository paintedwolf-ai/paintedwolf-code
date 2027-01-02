// @vitest-environment jsdom
import "../../test/document-outbox-fixture.ts";
import { createRoot, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { SourceWorkspace } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { renameSourcePath } from "../commands/project-files-lifecycle.ts";
import { retargetOpenFilesUnderPath } from "../commands/project-files-retarget.ts";
import {
  navigateProjectJumpBack,
  navigateProjectJumpForward,
  pushProjectJump,
  resetProjectJumpHistoryForTests,
} from "../components/project-files-jump-bridge.ts";
import { fileBufferKey } from "../components/project-files-model.ts";
import {
  applyBufferSourceChanged,
  setBufferLiveHandlers,
} from "./buffer-live.ts";
import { projectFilesState } from "./files-buffer-state.ts";
import {
  scheduleFilesDraftSync,
  resetFilesDraftSyncForTests,
} from "./files-draft-sync.ts";
import {
  flushFilesHotExitToDisk,
  restoreFilesHotExitForProject,
  scheduleFilesHotExitPersist,
  syncFilesHotExitFromSnapshot,
} from "./files-hot-exit.ts";
import { parseFilesHotExitState } from "./files-hot-exit-parse.ts";
import { getAppStateSnapshot, setAppStateSnapshot } from "../../store/app-state-snapshot.ts";
import { applyFilesBufferLoad } from "./project-files-buffer-io.ts";
import {
  openFilesBuffer,
  resetProjectFilesForTests,
} from "./project-files-buffer-lifecycle.ts";
import {
  beginFilesEditorAttach,
  completeFilesEditorAttach,
  getFilesEditorView,
  resetFilesEditorHostForTests,
} from "../editor/files-editor-host.ts";
import {
  popClosedBuffer,
  resetClosedBufferRingForTests,
} from "../tabs/closed-buffer-ring.ts";
import { createFilesTabCommands } from "../tabs/files-tab-commands.ts";
import { createFilesTabDrag } from "../tabs/files-tab-drag.ts";
import { createShellPeerWindows } from "../../components/shell/shell-peer-windows.ts";
import type { EditorView } from "@codemirror/view";

const openItemWindow = vi.hoisted(() => vi.fn(async () => undefined));

vi.mock("../../platform/windows/item-windows.ts", async (original) => ({
  ...(await original<typeof import("../../platform/windows/item-windows.ts")>()),
  openItemWindow,
  itemWindowViews: () => [],
  clearFileTabDropTarget: vi.fn(async () => undefined),
  updateFileTabDropTarget: vi.fn(async () => undefined),
  listenFileTabWindowDrag: vi.fn(async () => () => undefined),
  listenFileTabTransfer: vi.fn(async () => () => undefined),
}));

const PROJECT_ID = "proj-git";
const ROOT_ID = "root-main";
const PRIMARY_WT = "wt-primary-folder";
const LINKED_WT = "wt-linked-branch";
const PRIMARY_WS = "ws-primary";
const LINKED_WS = "ws-linked";

function makeWorkspaceResponse(args: {
  workspaceId: string;
  path: string;
  worktreeId: string;
  branchId: string;
}): SourceWorkspace {
  return {
    workspace_id: args.workspaceId,
    session_scoped: args.branchId !== "",
    roots: [
      {
        id: ROOT_ID,
        path: args.path,
        branch_id: args.branchId,
        repo_id: "repo-1",
        worktree_id: args.worktreeId,
        watch: { state: "live", recursive: true, unwatched_directories: 0 },
      },
    ],
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
  };
}

function adoptProjectFolderRoot() {
  adoptFilesWorkspaceRoots(
    PROJECT_ID,
    makeWorkspaceResponse({
      workspaceId: PRIMARY_WS,
      path: "/repos/project",
      worktreeId: PRIMARY_WT,
      branchId: "",
    }),
  );
}

function adoptLinkedWorktreeRoot() {
  adoptFilesWorkspaceRoots(
    PROJECT_ID,
    makeWorkspaceResponse({
      workspaceId: LINKED_WS,
      path: "/repos/wt-linked",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
    }),
  );
}

function loadedSource(path: string, content: string, workspaceId: string, sha256 = "sha-1") {
  return {
    workspace_id: workspaceId,
    workspace_kind: "project" as const,
    over_limit: false,
    binary: false,
    path,
    content,
    sha256,
    size_bytes: content.length,
    encoding: "utf-8" as const,
    writable: true,
  };
}

function attachFakeEditorHost(key: string, path: string): EditorView {
  const host = document.createElement("div");
  const view = {
    dom: document.createElement("div"),
    scrollDOM: { scrollTop: 0 },
    destroy: vi.fn(),
  } as unknown as EditorView;
  const plan = beginFilesEditorAttach({
    projectId: PROJECT_ID,
    key,
    path,
    draft: "hello",
    host,
  });
  expect(plan.kind).toBe("fresh");
  completeFilesEditorAttach({
    projectId: PROJECT_ID,
    key,
    path,
    host,
    view,
    handlers: plan.handlers,
  });
  return view;
}

describe("project folder checkout scope with host worktree_id", () => {
  beforeEach(() => {
    resetProjectFilesForTests();
    resetFilesEditorHostForTests();
    resetFilesDraftSyncForTests();
    resetClosedBufferRingForTests();
    resetProjectJumpHistoryForTests();
    vi.clearAllMocks();
  });

  afterEach(() => {
    setBufferLiveHandlers(PROJECT_ID, null);
    resetProjectFilesForTests();
    resetFilesEditorHostForTests();
    resetFilesDraftSyncForTests();
    resetClosedBufferRingForTests();
    resetProjectJumpHistoryForTests();
    document.body.innerHTML = "";
  });

  it("retargets project-folder tabs, flushes drafts, and rekeys attached editors on rename without disturbing same-path linked worktree tabs (both directions)", async () => {
    adoptProjectFolderRoot();
    const projectKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/app.ts",
      workspaceId: PRIMARY_WS,
      intent: "permanent",
    });
    const linkedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/app.ts",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
      workspaceId: LINKED_WS,
      intent: "permanent",
    });

    // Realistic host shape: project folder buffer carries the folder's worktreeId with empty branchId.
    expect(projectFilesState(PROJECT_ID).byKey[projectKey]?.worktreeId).toBe(PRIMARY_WT);
    expect(projectFilesState(PROJECT_ID).byKey[projectKey]?.branchId).toBe("");
    expect(projectFilesState(PROJECT_ID).byKey[linkedKey]?.worktreeId).toBe(LINKED_WT);
    expect(projectFilesState(PROJECT_ID).byKey[linkedKey]?.branchId).toBe(`worktree:${LINKED_WT}`);

    const projectView = attachFakeEditorHost(projectKey, "src/app.ts");
    const linkedView = attachFakeEditorHost(linkedKey, "src/app.ts");
    const flushProjectDraft = vi.fn();
    const flushLinkedDraft = vi.fn();
    scheduleFilesDraftSync(PROJECT_ID, projectKey, flushProjectDraft);
    scheduleFilesDraftSync(PROJECT_ID, linkedKey, flushLinkedDraft);

    // Direction 1: rename in the project folder.
    const client = stubClient({
      renameProjectSource: vi.fn(async () => ({ root_id: ROOT_ID, path: "src/renamed-project.ts" })),
    });
    await renameSourcePath(
      client,
      PROJECT_ID,
      { rootId: ROOT_ID, from: "src/app.ts", to: "src/renamed-project.ts", isDir: false },
      { guardDirtyUnderPath: async () => "proceed", confirmChange: vi.fn(), rootLabelFor: () => "repo" },
    );

    const renamedProjectKey = fileBufferKey(ROOT_ID, "src/renamed-project.ts", undefined, undefined, "");
    expect(flushProjectDraft).toHaveBeenCalledTimes(1);
    expect(flushLinkedDraft).not.toHaveBeenCalled();
    expect(projectFilesState(PROJECT_ID).byKey[projectKey]).toBeUndefined();
    expect(projectFilesState(PROJECT_ID).byKey[renamedProjectKey]?.path).toBe("src/renamed-project.ts");
    expect(projectFilesState(PROJECT_ID).byKey[linkedKey]?.path).toBe("src/app.ts");
    expect(getFilesEditorView(PROJECT_ID, renamedProjectKey)).toBe(projectView);
    expect(getFilesEditorView(PROJECT_ID, linkedKey)).toBe(linkedView);

    // Direction 2: open same path in both checkouts, switch root checkout to linked, and rename linked.
    const projectSharedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/shared.ts",
      workspaceId: PRIMARY_WS,
      intent: "permanent",
    });
    adoptLinkedWorktreeRoot();
    const linkedSharedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/shared.ts",
      workspaceId: LINKED_WS,
      intent: "permanent",
    });
    const projectSharedView = attachFakeEditorHost(projectSharedKey, "src/shared.ts");
    const linkedSharedView = attachFakeEditorHost(linkedSharedKey, "src/shared.ts");

    const linkedRenameClient = stubClient({
      renameProjectSource: vi.fn(async () => ({ root_id: ROOT_ID, path: "src/renamed-linked.ts" })),
    });
    await renameSourcePath(
      linkedRenameClient,
      PROJECT_ID,
      { rootId: ROOT_ID, from: "src/shared.ts", to: "src/renamed-linked.ts", isDir: false },
      { guardDirtyUnderPath: async () => "proceed", confirmChange: vi.fn(), rootLabelFor: () => "repo" },
    );

    const renamedLinkedKey = fileBufferKey(ROOT_ID, "src/renamed-linked.ts", undefined, undefined, `worktree:${LINKED_WT}`);
    expect(projectFilesState(PROJECT_ID).byKey[projectSharedKey]?.path).toBe("src/shared.ts");
    expect(projectFilesState(PROJECT_ID).byKey[linkedSharedKey]).toBeUndefined();
    expect(projectFilesState(PROJECT_ID).byKey[renamedLinkedKey]?.path).toBe("src/renamed-linked.ts");
    expect(projectFilesState(PROJECT_ID).byKey[renamedLinkedKey]?.branchId).toBe(`worktree:${LINKED_WT}`);
    expect(getFilesEditorView(PROJECT_ID, projectSharedKey)).toBe(projectSharedView);
    expect(getFilesEditorView(PROJECT_ID, renamedLinkedKey)).toBe(linkedSharedView);
  });

  it("remembers closed project-folder and linked-worktree tabs with their explicit checkout and preserves the remaining closed list", async () => {
    adoptProjectFolderRoot();
    const commands = createFilesTabCommands({
      projectId: () => PROJECT_ID,
      state: () => projectFilesState(PROJECT_ID),
      filesRoots: () => [{ id: ROOT_ID, label: "repo", path: "/repos/project", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
      rootLabelFor: () => "repo",
      aimedKey: () => null,
      stripOrder: () => projectFilesState(PROJECT_ID).order,
      tabsElement: () => undefined,
      setSaveError: () => undefined,
      dropFileVersionState: () => undefined,
      loadBuffer: () => undefined,
      setBulkClose: () => undefined,
      setConfirm: () => undefined,
    });

    const firstProjectKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/first.ts",
      intent: "permanent",
    });
    const secondProjectKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/second.ts",
      intent: "permanent",
    });
    const linkedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/second.ts",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
      intent: "permanent",
    });

    expect(projectFilesState(PROJECT_ID).byKey[firstProjectKey]?.worktreeId).toBe(PRIMARY_WT);
    expect(projectFilesState(PROJECT_ID).byKey[secondProjectKey]?.worktreeId).toBe(PRIMARY_WT);

    await commands.closeBuffer(firstProjectKey);
    await commands.closeBuffer(secondProjectKey);
    await commands.closeBuffer(linkedKey);
    expect(projectFilesState(PROJECT_ID).order).toEqual([]);

    // First reopen brings back the most recent closed tab (linked worktree) with its explicit checkout.
    commands.reopenClosedTab();
    expect(projectFilesState(PROJECT_ID).byKey[linkedKey]?.branchId).toBe(`worktree:${LINKED_WT}`);
    expect(projectFilesState(PROJECT_ID).byKey[linkedKey]?.worktreeId).toBe(LINKED_WT);

    // Next reopen brings back the project-folder tab for the same path with its empty branchId.
    commands.reopenClosedTab();
    expect(projectFilesState(PROJECT_ID).byKey[secondProjectKey]?.branchId).toBe("");
    expect(projectFilesState(PROJECT_ID).byKey[secondProjectKey]?.worktreeId).toBe(PRIMARY_WT);

    // Remaining closed list still contains the earlier project-folder tab and nothing else.
    commands.reopenClosedTab();
    expect(projectFilesState(PROJECT_ID).byKey[firstProjectKey]?.path).toBe("src/first.ts");
    expect(popClosedBuffer(PROJECT_ID)).toBeNull();
  });

  it("allows transferring and dragging project-folder and linked-worktree tabs with checkout identity while blocking worker tabs", async () => {
    adoptProjectFolderRoot();
    const projectKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/main.ts",
      intent: "permanent",
    });
    const linkedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/main.ts",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
      intent: "permanent",
    });
    const workerKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/main.ts",
      jobId: "job-1",
      workspaceKey: "worker-ws-1",
      intent: "permanent",
    });

    // 1. shell-peer-windows resolveTransferableBuffer
    let disposePeers!: () => void;
    const peers = createRoot((dispose) => {
      disposePeers = dispose;
      const project = (id: string) => ({ id, name: "Repo", roots: [{ id: ROOT_ID, path: "/repos/project", label: "repo" }] });
      return createShellPeerWindows({
        shell: { state: { activeProjectId: PROJECT_ID }, beginStageSwitch: vi.fn() },
        appStore: { state: { sidecarStatus: "connected", currentSession: null } },
        projects: { byId: (id: string) => project(id) },
        activeProjectId: () => PROJECT_ID,
        activeProject: () => project(PROJECT_ID),
        stageAvailable: () => true,
        projectSessions: { state: { rows: [] } },
        activeChat: () => null,
        itemSubject: null,
        stageColumnStageId: () => null,
        placeableStageId: () => null,
        splitLive: () => false,
        openStage: vi.fn(),
      } as unknown as Parameters<typeof createShellPeerWindows>[0]);
    });
    flush();

    try {
      await peers.openFileInNewWindow(projectKey);
      expect(openItemWindow).toHaveBeenCalledWith(expect.objectContaining({
        kind: "file",
        projectId: PROJECT_ID,
        rootId: ROOT_ID,
        path: "src/main.ts",
      }));

      openItemWindow.mockClear();
      await peers.openFileInNewWindow(linkedKey);
      expect(openItemWindow).toHaveBeenCalledWith(expect.objectContaining({
        kind: "file",
        projectId: PROJECT_ID,
        rootId: ROOT_ID,
        path: "src/main.ts",
        worktreeId: LINKED_WT,
        branchId: `worktree:${LINKED_WT}`,
      }));

      await expect(peers.openFileInNewWindow(workerKey)).rejects.toThrow("Worker overlay files cannot be moved to another window.");
    } finally {
      disposePeers();
    }

    // 2. files-tab-drag pull-off transfer eligibility
    const tabsEl = document.createElement("div");
    tabsEl.getBoundingClientRect = () => ({ left: 0, top: 0, right: 400, bottom: 40, width: 400, height: 40, x: 0, y: 0, toJSON: () => ({}) });
    document.body.append(tabsEl);
    const openInNewWindow = vi.fn();
    let disposeDrag!: () => void;
    const tabDrag = createRoot((dispose) => {
      disposeDrag = dispose;
      return createFilesTabDrag({
        projectId: () => PROJECT_ID,
        state: () => projectFilesState(PROJECT_ID),
        filesRoots: () => [{ id: ROOT_ID, label: "repo", path: "/repos/project", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
        tabsElement: () => tabsEl,
        scrollerElement: () => tabsEl,
        closeBuffer: () => Promise.resolve("released" as const),
        fileTabWindowDrag: () => undefined,
        openInNewWindow: () => openInNewWindow,
        onFileTabMovedOut: () => undefined,
      });
    });
    flush();

    const makePointer = (type: string, x: number, y: number) => {
      const ev = new MouseEvent(type, { bubbles: true, cancelable: true, clientX: x, clientY: y, button: 0 });
      Object.defineProperty(ev, "pointerId", { value: 1 });
      return ev as unknown as PointerEvent;
    };

    try {
      const target = document.createElement("div");
      target.setPointerCapture = vi.fn();
      target.hasPointerCapture = vi.fn(() => false);
      target.releasePointerCapture = vi.fn();
      // Pull off project-folder tab -> opens in new window.
      const downPrimary = makePointer("pointerdown", 20, 20);
      Object.defineProperty(downPrimary, "currentTarget", { value: target });
      tabDrag.onTabPointerDown(projectKey, downPrimary);
      window.dispatchEvent(makePointer("pointermove", 20, 120));
      window.dispatchEvent(makePointer("pointerup", 20, 120));
      await vi.waitFor(() => expect(openInNewWindow).toHaveBeenCalledTimes(1));
      expect(openInNewWindow).toHaveBeenCalledWith(projectKey, expect.anything());

      // Pull off linked-worktree tab -> opens in new window carrying its checkout identity.
      openInNewWindow.mockClear();
      const downLinked = makePointer("pointerdown", 20, 20);
      Object.defineProperty(downLinked, "currentTarget", { value: target });
      tabDrag.onTabPointerDown(linkedKey, downLinked);
      window.dispatchEvent(makePointer("pointermove", 20, 120));
      window.dispatchEvent(makePointer("pointerup", 20, 120));
      await vi.waitFor(() => expect(openInNewWindow).toHaveBeenCalledTimes(1));
      expect(openInNewWindow).toHaveBeenCalledWith(linkedKey, expect.anything());

      // Pull off worker overlay tab -> blocked.
      openInNewWindow.mockClear();
      const downWorker = makePointer("pointerdown", 20, 20);
      Object.defineProperty(downWorker, "currentTarget", { value: target });
      tabDrag.onTabPointerDown(workerKey, downWorker);
      window.dispatchEvent(makePointer("pointermove", 20, 120));
      window.dispatchEvent(makePointer("pointerup", 20, 120));
      // Allow the same clean-draft publication turn as the two allowed transfers.
      await Promise.resolve();
      expect(openInNewWindow).not.toHaveBeenCalled();
    } finally {
      disposeDrag();
    }

    // 3. Peer window opened with a linked-worktree file subject opens the linked checkout buffer.
    resetProjectFilesForTests();
    adoptProjectFolderRoot();
    let disposePeerBoot!: () => void;
    createRoot((dispose) => {
      disposePeerBoot = dispose;
      const project = (id: string) => ({ id, name: "Repo", roots: [{ id: ROOT_ID, path: "/repos/project", label: "repo" }] });
      return createShellPeerWindows({
        shell: { state: { activeProjectId: PROJECT_ID }, beginStageSwitch: vi.fn() },
        appStore: { state: { sidecarStatus: "connected", currentSession: null } },
        projects: { byId: (id: string) => project(id) },
        activeProjectId: () => PROJECT_ID,
        activeProject: () => project(PROJECT_ID),
        stageAvailable: () => true,
        projectSessions: { state: { rows: [] } },
        activeChat: () => null,
        itemSubject: {
          kind: "file",
          projectId: PROJECT_ID,
          rootId: ROOT_ID,
          path: "src/main.ts",
          worktreeId: LINKED_WT,
          branchId: `worktree:${LINKED_WT}`,
          viewId: "2",
        },
        stageColumnStageId: () => null,
        placeableStageId: () => null,
        splitLive: () => false,
        openStage: vi.fn(),
      } as unknown as Parameters<typeof createShellPeerWindows>[0]);
    });
    flush();
    await Promise.resolve();
    try {
      const opened = Object.values(projectFilesState(PROJECT_ID).byKey);
      expect(opened).toHaveLength(1);
      expect(opened[0]?.worktreeId).toBe(LINKED_WT);
      expect(opened[0]?.branchId).toBe(`worktree:${LINKED_WT}`);
    } finally {
      disposePeerBoot();
    }
  });

  it("scopes live rename events in buffer-live to the matched checkout and refreshes without retargeting when checkout is ambiguous", () => {
    adoptProjectFolderRoot();
    const projectKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/shared.ts",
      workspaceId: PRIMARY_WS,
      intent: "permanent",
    });
    applyFilesBufferLoad(PROJECT_ID, projectKey, loadedSource("src/shared.ts", "project body", PRIMARY_WS));

    const linkedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/shared.ts",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
      workspaceId: LINKED_WS,
      intent: "permanent",
    });
    applyFilesBufferLoad(PROJECT_ID, linkedKey, loadedSource("src/shared.ts", "linked body", LINKED_WS));

    const onCleanDiskChange = vi.fn();
    setBufferLiveHandlers(PROJECT_ID, {
      onCleanDiskChange,
      onDirtyDiskChange: vi.fn(),
      onForeignDeleteDirty: vi.fn(),
    });

    // Linked worktree rename event moves ONLY the linked file.
    applyBufferSourceChanged(
      PROJECT_ID,
      "project",
      {
        root_id: ROOT_ID,
        from_path: "src/shared.ts",
        path: "src/linked-moved.ts",
        op: "rename",
        origin: "external",
        is_dir: false,
        changed_at: "2026-12-29T00:00:00Z",
      },
      LINKED_WS,
    );

    const movedLinkedKey = fileBufferKey(ROOT_ID, "src/linked-moved.ts", undefined, undefined, `worktree:${LINKED_WT}`);
    expect(projectFilesState(PROJECT_ID).byKey[projectKey]?.path).toBe("src/shared.ts");
    expect(projectFilesState(PROJECT_ID).byKey[linkedKey]).toBeUndefined();
    expect(projectFilesState(PROJECT_ID).byKey[movedLinkedKey]?.path).toBe("src/linked-moved.ts");
    expect(projectFilesState(PROJECT_ID).byKey[movedLinkedKey]?.branchId).toBe(`worktree:${LINKED_WT}`);

    // Project folder rename event moves ONLY the project file.
    applyBufferSourceChanged(
      PROJECT_ID,
      "project",
      {
        root_id: ROOT_ID,
        from_path: "src/shared.ts",
        path: "src/project-moved.ts",
        op: "rename",
        origin: "external",
        is_dir: false,
        changed_at: "2026-12-29T00:00:01Z",
      },
      PRIMARY_WS,
    );
    const movedProjectKey = fileBufferKey(ROOT_ID, "src/project-moved.ts", undefined, undefined, "");
    expect(projectFilesState(PROJECT_ID).byKey[movedProjectKey]?.path).toBe("src/project-moved.ts");
    expect(projectFilesState(PROJECT_ID).byKey[movedLinkedKey]?.path).toBe("src/linked-moved.ts");

    // Ambiguous rename event (no workspaceId, both checkouts open at same path): change nothing and refresh.
    const ambigProjectKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/ambig.ts",
      workspaceId: PRIMARY_WS,
      intent: "permanent",
    });
    applyFilesBufferLoad(PROJECT_ID, ambigProjectKey, loadedSource("src/ambig.ts", "p", PRIMARY_WS));
    const ambigLinkedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/ambig.ts",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
      workspaceId: LINKED_WS,
      intent: "permanent",
    });
    applyFilesBufferLoad(PROJECT_ID, ambigLinkedKey, loadedSource("src/ambig.ts", "l", LINKED_WS));

    onCleanDiskChange.mockClear();
    applyBufferSourceChanged(PROJECT_ID, "project", {
      root_id: ROOT_ID,
      from_path: "src/ambig.ts",
      path: "src/ambig-renamed.ts",
      op: "rename",
      origin: "external",
      is_dir: false,
      changed_at: "2026-12-29T00:00:02Z",
    });

    expect(projectFilesState(PROJECT_ID).byKey[ambigProjectKey]?.path).toBe("src/ambig.ts");
    expect(projectFilesState(PROJECT_ID).byKey[ambigLinkedKey]?.path).toBe("src/ambig.ts");
    expect(onCleanDiskChange).toHaveBeenCalled();
  });

  it("retargets back and forward jump history entries only for the matching checkout and preserves branch identity", () => {
    adoptProjectFolderRoot();
    const projectKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/nav.ts",
      intent: "permanent",
    });
    const linkedKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/nav.ts",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
      intent: "permanent",
    });
    const anchorKey = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/anchor.ts",
      intent: "permanent",
    });

    // Stack: [project nav (back), linked nav (back), anchor (current), project nav (forward), linked nav (forward)]
    pushProjectJump(PROJECT_ID, { bufferKey: projectKey, rootId: ROOT_ID, path: "src/nav.ts", line: 10 }, 1_000);
    pushProjectJump(PROJECT_ID, { bufferKey: linkedKey, rootId: ROOT_ID, path: "src/nav.ts", line: 20 }, 2_000);
    pushProjectJump(PROJECT_ID, { bufferKey: anchorKey, rootId: ROOT_ID, path: "src/anchor.ts", line: 1 }, 3_000);
    pushProjectJump(PROJECT_ID, { bufferKey: projectKey, rootId: ROOT_ID, path: "src/nav.ts", line: 30 }, 4_000);
    pushProjectJump(PROJECT_ID, { bufferKey: linkedKey, rootId: ROOT_ID, path: "src/nav.ts", line: 40 }, 5_000);

    // Step back twice so current is anchor and forward has [project nav:30, linked nav:40].
    expect(navigateProjectJumpBack(PROJECT_ID)?.path).toBe("src/nav.ts");
    expect(navigateProjectJumpBack(PROJECT_ID)?.path).toBe("src/anchor.ts");

    // Rename in project folder: ONLY project-folder entries rewrite; linked entries stay untouched.
    retargetOpenFilesUnderPath(PROJECT_ID, ROOT_ID, "src/nav.ts", "src/nav-project.ts", ROOT_ID, undefined);

    // Rename in linked worktree: ONLY linked entries rewrite, keeping branchId and @worktree key.
    retargetOpenFilesUnderPath(PROJECT_ID, ROOT_ID, "src/nav.ts", "src/nav-linked.ts", ROOT_ID, LINKED_WT);

    const expectedLinkedKey = fileBufferKey(ROOT_ID, "src/nav-linked.ts", undefined, undefined, `worktree:${LINKED_WT}`);
    const expectedProjectKey = fileBufferKey(ROOT_ID, "src/nav-project.ts", undefined, undefined, "");

    // Check forward entries: project first, then linked.
    const fwd1 = navigateProjectJumpForward(PROJECT_ID);
    expect(fwd1?.path).toBe("src/nav-project.ts");
    expect(fwd1?.bufferKey).toBe(expectedProjectKey);
    expect(fwd1?.branchId).toBe("");

    const fwd2 = navigateProjectJumpForward(PROJECT_ID);
    expect(fwd2?.path).toBe("src/nav-linked.ts");
    expect(fwd2?.bufferKey).toBe(expectedLinkedKey);
    expect(fwd2?.branchId).toBe(`worktree:${LINKED_WT}`);

    // Step back to anchor, then check back entries: linked first, then project.
    navigateProjectJumpBack(PROJECT_ID);
    navigateProjectJumpBack(PROJECT_ID);
    const backLinked = navigateProjectJumpBack(PROJECT_ID);
    expect(backLinked?.path).toBe("src/nav-linked.ts");
    expect(backLinked?.bufferKey).toBe(expectedLinkedKey);
    expect(backLinked?.branchId).toBe(`worktree:${LINKED_WT}`);

    const backProject = navigateProjectJumpBack(PROJECT_ID);
    expect(backProject?.path).toBe("src/nav-project.ts");
    expect(backProject?.bufferKey).toBe(expectedProjectKey);
    expect(backProject?.branchId).toBe("");
  });

  it("preserves empty project-folder branchId across hot-exit save, parse, and restore when a linked root is showing without worktree inventory", async () => {
    setAppStateSnapshot({ version: 1, recents: [] });
    syncFilesHotExitFromSnapshot();
    adoptProjectFolderRoot();
    openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/hot.ts",
      intent: "permanent",
    });
    openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "src/hot.ts",
      worktreeId: LINKED_WT,
      branchId: `worktree:${LINKED_WT}`,
      intent: "permanent",
    });

    scheduleFilesHotExitPersist(PROJECT_ID);
    await flushFilesHotExitToDisk();

    const parsed = parseFilesHotExitState(getAppStateSnapshot().filesHotExit);
    const savedBuffers = parsed?.byProject[PROJECT_ID]?.buffers ?? [];
    expect(savedBuffers).toHaveLength(2);
    expect(savedBuffers[0]?.branchId).toBe("");
    expect(savedBuffers[0]?.checkoutId).toBe(PRIMARY_WT);
    expect(savedBuffers[1]?.branchId).toBe(`worktree:${LINKED_WT}`);
    expect(savedBuffers[1]?.checkoutId).toBe(LINKED_WT);

    setAppStateSnapshot({ version: 1, recents: [], filesHotExit: parsed });
    resetProjectFilesForTests();
    adoptLinkedWorktreeRoot();
    restoreFilesHotExitForProject(PROJECT_ID, [
      { id: ROOT_ID, label: "repo", path: "/repos/wt-linked", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" },
    ]);

    const expectedProjectKey = fileBufferKey(ROOT_ID, "src/hot.ts", undefined, undefined, "");
    const expectedLinkedKey = fileBufferKey(ROOT_ID, "src/hot.ts", undefined, undefined, `worktree:${LINKED_WT}`);
    const state = projectFilesState(PROJECT_ID);
    expect(state.byKey[expectedProjectKey]?.branchId).toBe("");
    expect(state.byKey[expectedProjectKey]?.key).toBe(expectedProjectKey);
    expect(state.byKey[expectedLinkedKey]?.branchId).toBe(`worktree:${LINKED_WT}`);
    expect(state.byKey[expectedLinkedKey]?.key).toBe(expectedLinkedKey);
  });
});
