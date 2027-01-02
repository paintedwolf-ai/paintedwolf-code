// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { createRoot, createSignal, flush } from "solid-js";
import type {
  ProjectRoot,
  SourceTreeFrame,
  SourceTreeRow,
  SourceTreeSection,
  SourceTreeView,
  WorkerWorkspaceDescriptor,
} from "../../api/types.ts";
import { FilesTree } from "./FilesTree.tsx";
import { StickyElisionRow } from "./FilesTreeRowItem.tsx";
import { TreeContext } from "./files-tree-context.ts";
import { createFilesTreeDrag } from "./files-tree-drag.ts";
import { createFilesTreeKeyboard } from "./files-tree-keyboard.ts";
import { createFilesTreeEditing } from "./files-tree-editing.ts";
import { buildPagedTreeModel } from "./files-tree-paged-model.ts";
import { createFilesTreeInteraction } from "./files-tree-interaction.ts";
import { createAppStore } from "../../store/app-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import {
  clearFilesStoresForTests,
  projectFilesState,
} from "../documents/files-buffer-state.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { recordChatLocations } from "../source/chat-locations.ts";
import {
  clearWorkerWorkspacesForTests,
  recordWorkerWorkspaces,
} from "../source/worker-workspaces.ts";
import {
  createWorktreeChoiceScope,
  resetWorktreeInventoryForTests,
} from "../../components/git/worktree-inventory.ts";
import { installFilesTreeCleanup } from "./files-tree-test-fixture.tsx";

installFilesTreeCleanup();

afterEach(() => {
  cleanup();
  clearFilesStoresForTests();
  resetProjectFilesForTests();
  clearWorkerWorkspacesForTests();
  resetWorktreeInventoryForTests();
  recordChatLocations("p1", [], { chatId: "chat-1", settled: true, failed: false });
});

function pointerEvt(
  type: string,
  init: { button?: number; clientX?: number; clientY?: number; pointerId?: number },
): PointerEvent {
  const ev = new MouseEvent(type, {
    bubbles: true,
    cancelable: true,
    button: init.button ?? 0,
    clientX: init.clientX ?? 0,
    clientY: init.clientY ?? 0,
  });
  Object.defineProperty(ev, "pointerId", { value: init.pointerId ?? 1 });
  return ev as unknown as PointerEvent;
}

const ROOTS: ProjectRoot[] = [
  { id: "r1", label: "app", path: "/repo/app", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
];

function createWorkerTreeClient(args: {
  roots: ProjectRoot[];
  rows: SourceTreeRow[];
  sections: SourceTreeSection[];
  worker_workspaces: WorkerWorkspaceDescriptor[];
}) {
  const viewState: SourceTreeView = {
    kind: "tree",
    id: "view-ownership",
    workspace_id: "w1",
    roots: args.roots,
    outside_locations: [],
    worker_workspaces: args.worker_workspaces,
    intent: { include_workers: true },
    state: "ready",
    intent_revision: "ir-1",
    projection_revision: "pr-1",
    expires_at: new Date(Date.now() + 60_000).toISOString(),
    extent: { rows: args.rows.length, complete: true },
    loading_directories: 0,
  };
  return stubClient({
    createSourceView: vi.fn(async () => viewState),
    getSourceView: vi.fn(async () => viewState),
    releaseSourceView: vi.fn(async () => undefined),
    createSourcePresentation: vi.fn(async () => ({ id: "pres-1", view: viewState })),
    releaseSourcePresentation: vi.fn(async () => undefined),
    getSourceViewRows: vi.fn(async (_project, id, query) => {
      const start = query.offset ?? 0;
      const end = Math.min(args.rows.length, start + (query.limit ?? 200));
      const frame: SourceTreeFrame = {
        kind: "tree",
        view_id: id,
        intent_revision: viewState.intent_revision,
        projection_revision: viewState.projection_revision,
        sections: args.sections,
        extent: viewState.extent,
        span: { start, end },
        anchor: args.rows[start]?.address ?? { root_id: "r1", path: "." },
        rows: args.rows.slice(start, end),
        ancestors: [],
      };
      return frame;
    }),
    applySourceViewIntent: vi.fn(async () => viewState),
    locateSourceView: vi.fn(async () => ({
      kind: "tree" as const,
      view_id: "view-ownership",
      projection_revision: "pr-1",
      pending: false,
      visible: true,
      index: 0,
      address: { root_id: "r1", path: "." },
    })),
    replaceSourceViewportInterest: vi.fn(async () => undefined),
    releaseSourceViewportInterest: vi.fn(async () => undefined),
  });
}

function workerDescriptor(): WorkerWorkspaceDescriptor {
  return {
    workspace_key: "ws-1",
    worker_record_id: "rec-1",
    preparation: 1,
    binding_job_id: "job-1",
    label: "Audit worker",
    worker_name: "Audit worker",
    state: "ready",
    incarnation: "inc-1",
    roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
  };
}

function sharedPathRows(): { rows: SourceTreeRow[]; sections: SourceTreeSection[] } {
  const rows: SourceTreeRow[] = [
    { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
    { address: { root_id: "r1", path: "src" }, name: "src", kind: "directory", depth: 1, expanded: true },
    { address: { root_id: "r1", path: "src/a.ts" }, name: "a.ts", kind: "file", depth: 2, expanded: false },
    { address: { root_id: "r1", path: "other.ts" }, name: "other.ts", kind: "file", depth: 1, expanded: false },
    {
      address: { workspace_key: "ws-1", root_id: "ws-1", path: "." },
      name: "Audit worker",
      kind: "workspace",
      depth: 0,
      expanded: true,
      workspace_key: "ws-1",
      workspace_state: "ready",
      incarnation: "inc-1",
    },
    {
      address: { workspace_key: "ws-1", root_id: "r1", path: "." },
      name: "app",
      kind: "directory",
      depth: 1,
      expanded: true,
    },
    {
      address: { workspace_key: "ws-1", root_id: "r1", path: "src" },
      name: "src",
      kind: "directory",
      depth: 2,
      expanded: true,
    },
    {
      address: { workspace_key: "ws-1", root_id: "r1", path: "src/a.ts" },
      name: "a.ts",
      kind: "file",
      depth: 3,
      expanded: false,
    },
  ];
  const sections: SourceTreeSection[] = [
    { kind: "project", start: 0 },
    { kind: "workers", start: 4 },
  ];
  return { rows, sections };
}

describe("FilesTree directory ownership", () => {
  it("scopes directory rename inputs and commits strictly to project rows, never worker rows", async () => {
    const { rows, sections } = sharedPathRows();
    const ws = workerDescriptor();
    recordWorkerWorkspaces("p1", [ws]);
    const client = createWorkerTreeClient({ roots: ROOTS, rows, sections, worker_workspaces: [ws] });
    const onCommitRename = vi.fn(async () => undefined);
    const onCancelRename = vi.fn();

    render(() => (
      <div style={{ height: "400px" }}>
        <FilesTree
          projectId="p1"
          workspaceId="w1"
          client={client}
          roots={ROOTS}
          selectedEntry={null}
          activeFile={null}
          renaming={{ rootId: "r1", path: "src" }}
          onSelectEntry={vi.fn()}
          onOpenFile={vi.fn()}
          createEntry={vi.fn(async () => "x")}
          onCommitRename={onCommitRename}
          onCancelRename={onCancelRename}
        />
      </div>
    ));

    await waitFor(() => {
      expect(document.querySelector('[data-testid="files-tree-dir"][data-root="r1"][data-path="src"][data-workspace-key="ws-1"]')).not.toBeNull();
    });
    const inputs = [...document.querySelectorAll<HTMLInputElement>('[data-testid="files-tree-rename-input"]')];
    expect(inputs).toHaveLength(1);
    const workerSrc = document.querySelector<HTMLElement>('[data-testid="files-tree-dir"][data-root="r1"][data-path="src"][data-workspace-key="ws-1"]')!;
    expect(workerSrc.querySelector('[data-testid="files-tree-rename-input"]')).toBeNull();
    expect(onCommitRename).not.toHaveBeenCalled();

    // Positive control: submitting the project row's rename input commits project rename.
    fireEvent.input(inputs[0]!, { target: { value: "src-next" } });
    fireEvent.keyDown(inputs[0]!, { key: "Enter" });
    await waitFor(() => expect(onCommitRename).toHaveBeenCalledWith("r1", "src", "src-next", true));
  });

  it("keeps drop-target and move-pending indicators off worker directory rows", async () => {
    const { rows, sections } = sharedPathRows();
    const ws = workerDescriptor();
    recordWorkerWorkspaces("p1", [ws]);
    const client = createWorkerTreeClient({ roots: ROOTS, rows, sections, worker_workspaces: [ws] });
    let releaseMove!: () => void;
    const onMovePath = vi.fn(() => new Promise<void>((resolve) => { releaseMove = resolve; }));

    render(() => (
      <div style={{ height: "400px" }}>
        <FilesTree
          projectId="p1"
          workspaceId="w1"
          client={client}
          roots={ROOTS}
          selectedEntry={null}
          activeFile={null}
          onSelectEntry={vi.fn()}
          onOpenFile={vi.fn()}
          createEntry={vi.fn(async () => "x")}
          onMovePath={onMovePath}
        />
      </div>
    ));

    await waitFor(() => {
      expect(document.querySelectorAll('[data-testid="files-tree-dir"][data-root="r1"][data-path="src"]')).toHaveLength(2);
    });
    const projectFile = document.querySelector<HTMLElement>('[data-files-ctx="tree-row"][data-path="other.ts"]:not([data-workspace-key])')!;
    const projectSrc = document.querySelector<HTMLElement>('[data-testid="files-tree-dir"][data-root="r1"][data-path="src"]:not([data-workspace-key])')!;
    const workerSrc = document.querySelector<HTMLElement>('[data-testid="files-tree-dir"][data-root="r1"][data-path="src"][data-workspace-key="ws-1"]')!;

    const origElementFromPoint = document.elementFromPoint;
    document.elementFromPoint = vi.fn(() => projectSrc);
    try {
      projectFile.dispatchEvent(pointerEvt("pointerdown", { button: 0, clientX: 10, clientY: 10, pointerId: 1 }));
      window.dispatchEvent(pointerEvt("pointermove", { clientX: 25, clientY: 25, pointerId: 1 }));
      flush();

      expect(projectSrc.classList.contains("den-files-tree__row--drop-target")).toBe(true);
      expect(workerSrc.classList.contains("den-files-tree__row--drop-target")).toBe(false);

      window.dispatchEvent(pointerEvt("pointerup", { clientX: 25, clientY: 25, pointerId: 1 }));
      flush();
      await waitFor(() => expect(onMovePath).toHaveBeenCalledWith("r1", "other.ts", "src", false));

      expect(projectSrc.classList.contains("den-files-tree__row--move-pending")).toBe(true);
      expect(workerSrc.classList.contains("den-files-tree__row--move-pending")).toBe(false);
      releaseMove();
      await waitFor(() => expect(projectSrc.classList.contains("den-files-tree__row--move-pending")).toBe(false));
    } finally {
      document.elementFromPoint = origElementFromPoint;
    }
  });

  it("renders root worktree tags only on project roots, never on worker root folder rows", async () => {
    const { rows, sections } = sharedPathRows();
    const ws = workerDescriptor();
    recordWorkerWorkspaces("p1", [ws]);
    const appStore = createAppStore();
    const scope = createWorktreeChoiceScope({ appStore, activeProjectId: () => "p1", client: () => null, loadRepos: async () => [] });
    try {
      adoptFilesWorkspaceRoots("p1", {
        workspace_id: "w1",
        session_scoped: true,
        outside_root_id: "outside",
        inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
        roots: [
          {
            id: "r1",
            path: "/repo/wt-1",
            branch_id: "worktree:wt-1",
            repo_id: "repo-1",
            worktree_id: "wt-1",
            watch: { state: "live", recursive: true, unwatched_directories: 0 },
          },
        ],
      });
      flush();
      const client = createWorkerTreeClient({ roots: ROOTS, rows, sections, worker_workspaces: [ws] });

      render(() => (
        <div style={{ height: "400px" }}>
          <FilesTree
            projectId="p1"
            workspaceId="w1"
            client={client}
            roots={ROOTS}
            selectedEntry={null}
            activeFile={null}
            onSelectEntry={vi.fn()}
            onOpenFile={vi.fn()}
            createEntry={vi.fn(async () => "x")}
          />
        </div>
      ));

      await waitFor(() => {
        expect(document.querySelector('[data-testid="files-tree-dir"][data-root="r1"][data-path="."][data-workspace-key="ws-1"]')).not.toBeNull();
      });
      const projectRootRow = document.querySelector<HTMLElement>(
        '[data-testid="files-tree-dir"][data-root="r1"][data-path="."]:not([data-workspace-key])',
      )!;
      const workerRootRow = document.querySelector<HTMLElement>(
        '[data-testid="files-tree-dir"][data-root="r1"][data-path="."][data-workspace-key="ws-1"]',
      )!;
      expect(projectRootRow.querySelector('[data-testid="files-root-worktree-tag"]')).not.toBeNull();
      expect(workerRootRow.querySelector('[data-testid="files-root-worktree-tag"]')).toBeNull();
    } finally {
      scope.dispose();
      resetWorktreeInventoryForTests();
    }
  });

  it("forwards workspaceKey when activating a hidden worker ancestor from sticky elision", async () => {
    const activateStickyFolder = vi.fn();
    render(() => (
      <TreeContext
        value={{
          fold: () => ({ floor: 0, depthOffset: 0 }),
          activateStickyFolder,
        } as never}
      >
        <StickyElisionRow
          hidden={[
            {
              displayIndex: 6,
              entry: {
                key: "ws-1:r1:src",
                rootId: "r1",
                rootLabel: "app",
                path: "src",
                name: "src",
                depth: 2,
                isDir: true,
                isRoot: false,
                expanded: true,
                workspaceKey: "ws-1",
              },
            },
          ]}
        />
      </TreeContext>
    ));

    fireEvent.click(screen.getByRole("button", { name: /1 folders hidden/i }));
    const item = await screen.findByTestId("files-tree-sticky-elision-folder");
    fireEvent.click(item);
    expect(activateStickyFolder).toHaveBeenCalledWith(6, "r1", "src", "ws-1");
  });
});

describe("FilesTree pointer, location, keyboard, and editing ownership", () => {
  it("guards pointer drag against second pointers, release outside valid target, and teardown", () => {
    const navEl = document.createElement("div");
    const targetRow = document.createElement("div");
    targetRow.dataset.filesCtx = "tree-row";
    targetRow.dataset.root = "r1";
    targetRow.dataset.path = "dest";
    targetRow.dataset.isdir = "true";
    navEl.appendChild(targetRow);
    document.body.appendChild(navEl);

    const onMovePath = vi.fn(async () => undefined);
    const origElementFromPoint = document.elementFromPoint;
    try {
      let dispose!: () => void;
      const drag = createRoot((d) => {
        dispose = d;
        return createFilesTreeDrag({
          projectId: () => "p1",
          roots: () => ROOTS,
          navEl: () => navEl,
          movePath: () => onMovePath,
          dirState: () => ({ expanded: true, naming: null, namingDraft: "", createError: null, creating: false }),
          expandDir: async () => undefined,
          reportTreeError: vi.fn(),
        });
      });

      // Same-pointer release outside valid target does not commit stale dropTarget.
      document.elementFromPoint = vi.fn((x: number) => (x < 100 ? targetRow : document.body));
      drag.onRowPointerDown("r1", "a.ts", "a.ts", false, pointerEvt("pointerdown", { button: 0, clientX: 10, clientY: 10, pointerId: 1 }));
      window.dispatchEvent(pointerEvt("pointermove", { clientX: 30, clientY: 30, pointerId: 1 }));
      flush();
      window.dispatchEvent(pointerEvt("pointerup", { clientX: 500, clientY: 500, pointerId: 1 }));
      flush();
      expect(onMovePath).not.toHaveBeenCalled();

      // Second pointer cannot interfere with or commit active pointerId 1 drag.
      document.elementFromPoint = vi.fn(() => targetRow);
      drag.onRowPointerDown("r1", "a.ts", "a.ts", false, pointerEvt("pointerdown", { button: 0, clientX: 10, clientY: 10, pointerId: 1 }));
      window.dispatchEvent(pointerEvt("pointermove", { clientX: 30, clientY: 30, pointerId: 1 }));
      flush();
      window.dispatchEvent(pointerEvt("pointerup", { clientX: 30, clientY: 30, pointerId: 2 }));
      flush();
      expect(onMovePath).not.toHaveBeenCalled();
      expect(drag.dragSource()).not.toBeNull();

      // Same-pointer release on valid target commits.
      window.dispatchEvent(pointerEvt("pointerup", { clientX: 30, clientY: 30, pointerId: 1 }));
      flush();
      expect(onMovePath).toHaveBeenCalledTimes(1);

      // Teardown detaches window listeners while a drag is active.
      onMovePath.mockClear();
      drag.onRowPointerDown("r1", "a.ts", "a.ts", false, pointerEvt("pointerdown", { button: 0, clientX: 10, clientY: 10, pointerId: 3 }));
      window.dispatchEvent(pointerEvt("pointermove", { clientX: 30, clientY: 30, pointerId: 3 }));
      flush();
      drag.cancelDrag();
      dispose();
      window.dispatchEvent(pointerEvt("pointermove", { clientX: 40, clientY: 40, pointerId: 3 }));
      window.dispatchEvent(pointerEvt("pointerup", { clientX: 40, clientY: 40, pointerId: 3 }));
      flush();
      expect(drag.dragGhost()).toBeNull();
      expect(onMovePath).not.toHaveBeenCalled();
    } finally {
      document.elementFromPoint = origElementFromPoint;
      navEl.remove();
    }
  });

  it("drops stale outside-location opens after a newer tab activation or unmount", async () => {
    let resolveOpen!: (v: { root_id: string; path: string; file_id: string }) => void;
    const openChatLocationFile = vi.fn(
      () => new Promise<{ root_id: string; path: string; file_id: string }>((r) => { resolveOpen = r; }),
    );
    const client = stubClient({ openChatLocationFile });
    recordChatLocations("p1", [{ id: "loc-1", kind: "directory", anchor: "loc-1", path: "/outside/loc", label: "loc", available: true } as never], {
      chatId: "chat-1",
      settled: true,
      failed: false,
    });

    const mountInteraction = () => {
      let dispose!: () => void;
      const interaction = createRoot((d) => {
        dispose = d;
        return createFilesTreeInteraction({
          props: { projectId: "p1" } as never,
          scope: {
            projectId: () => "p1",
            client: () => client,
            sourceSessionId: () => "chat-1",
            state: () => projectFilesState("p1"),
            activeBuffer: () => null,
            filesRoots: () => ROOTS,
            rootLabelFor: () => "app",
            lifecycleHooks: () => ({} as never),
            copyAbsolutePathRef: vi.fn(),
            copyRelativePathRef: vi.fn(),
          } as never,
          directoryEntries: vi.fn() as never,
          confirmDirectoryChange: vi.fn(),
          observeDirectory: vi.fn(),
          workspaceSettled: () => true,
          filesWorkspaceId: () => "w1",
          mountedTreeWorkspace: () => "w1",
          scopeMarksVersion: () => 0,
          stageEl: () => undefined,
          showFilesTree: vi.fn(),
          setDeleteGuard: vi.fn(),
          requestCloseTab: vi.fn(),
          requestCloseFamily: vi.fn(),
          openFilesList: vi.fn(),
          editorContextActions: vi.fn() as never,
          openReviewRowFile: vi.fn(),
          runFileRevert: vi.fn(),
        });
      });
      return { interaction, dispose };
    };

    // 1) Newer tab activation supersedes pending location open.
    const first = mountInteraction();
    first.interaction.openFile({ rootId: "loc-1", rootLabel: "loc", path: "loc-1/secret.ts", locationId: "loc-1" }, "permanent");
    expect(openChatLocationFile).toHaveBeenCalledTimes(1);
    const newerKey = openFilesBuffer("p1", { rootId: "r1", rootLabel: "app", path: "newer.ts", intent: "permanent" });
    resolveOpen({ root_id: "loc-1", path: "loc-1/secret.ts", file_id: "f-outside" });
    await Promise.resolve();
    await Promise.resolve();
    expect(projectFilesState("p1").activeKey).toBe(newerKey);
    first.dispose();

    // 2) Unmount suppresses pending location open.
    openChatLocationFile.mockClear();
    const second = mountInteraction();
    second.interaction.openFile({ rootId: "loc-1", rootLabel: "loc", path: "loc-1/unmounted.ts", locationId: "loc-1" }, "permanent");
    second.dispose();
    resolveOpen({ root_id: "loc-1", path: "loc-1/unmounted.ts", file_id: "f-outside-2" });
    await Promise.resolve();
    await Promise.resolve();
    expect(projectFilesState("p1").activeKey).toBe(newerKey);
  });

  it("maps async ArrowLeft through displayIndex and ignores superseding navigation", async () => {
    const { rows, sections } = sharedPathRows();
    const frame: SourceTreeFrame = {
      kind: "tree",
      view_id: "v1",
      intent_revision: "ir-1",
      projection_revision: "pr-1",
      sections,
      extent: { rows: rows.length, complete: true },
      span: { start: 0, end: rows.length },
      anchor: rows[0]!.address,
      rows,
      ancestors: [],
    };
    const model = buildPagedTreeModel(ROOTS, rows.length, [frame], []);
    const workerSrcSourceIndex = 6;
    const workerSrcDisplayIndex = model.displayIndex(workerSrcSourceIndex);
    expect(workerSrcDisplayIndex).toBeGreaterThan(workerSrcSourceIndex);

    const navEl = document.createElement("div");
    const fileBtn = document.createElement("button");
    fileBtn.className = "den-files-tree__label den-files-tree__label--file";
    fileBtn.dataset.root = "r1";
    fileBtn.dataset.path = "src/a.ts";
    fileBtn.dataset.workspaceKey = "ws-1";
    navEl.appendChild(fileBtn);
    document.body.appendChild(navEl);
    fileBtn.focus();

    let resolveLocate!: (idx: number) => void;
    const locate = vi.fn(() => new Promise<number>((r) => { resolveLocate = r; }));
    const fakeView = {
      locate,
      presentation: () => ({ state: { extent: { rows: rows.length } } }),
      range: async () => undefined,
    } as never;
    const scrolledIndices: number[] = [];
    let navGen = 0;
    let dispose!: () => void;
    const kb = createRoot((d) => {
      dispose = d;
      return createFilesTreeKeyboard({
        navElement: () => navEl,
        roots: () => ROOTS,
        surfaceLive: () => true,
        displayModel: () => model,
        sourceView: () => fakeView,
        virtualViewportHeight: () => 400,
        advanceNavigation: () => ++navGen,
        navigationGeneration: () => navGen,
        cancelTreeReveal: vi.fn(),
        cancelScrollbarNavigation: vi.fn(),
        setNavigatingViewport: vi.fn(),
        cancelRebase: vi.fn(),
        clearViewport: vi.fn(),
        scrollToDisplayIndex: (index) => { scrolledIndices.push(index); return true; },
        reportTreeError: vi.fn(),
        collapseFolder: vi.fn(),
        openRowMenuAt: vi.fn(),
        restoreWorkspace: vi.fn(),
      });
    });

    // 1) Superseded ArrowLeft does not move focus.
    const ev1 = new KeyboardEvent("keydown", { key: "ArrowLeft", bubbles: true, cancelable: true });
    Object.defineProperty(ev1, "target", { value: fileBtn });
    kb.onKeyDown(ev1);
    navGen++;
    resolveLocate(workerSrcSourceIndex);
    await Promise.resolve();
    await Promise.resolve();
    expect(scrolledIndices).toEqual([]);

    // 2) Current ArrowLeft scrolls to displayIndex (accounting for synthetic workers section rows).
    const ev2 = new KeyboardEvent("keydown", { key: "ArrowLeft", bubbles: true, cancelable: true });
    Object.defineProperty(ev2, "target", { value: fileBtn });
    kb.onKeyDown(ev2);
    resolveLocate(workerSrcSourceIndex);
    await waitFor(() => expect(scrolledIndices).toEqual([workerSrcDisplayIndex]));

    dispose();
    navEl.remove();
  });

  it("guards delayed create and rename settlements by owner, project, disposal, and generation", async () => {
    let resolveCreate!: (path: string) => void;
    let rejectRename!: (err: Error) => void;
    const createEntry = vi.fn(() => new Promise<string>((r) => { resolveCreate = r; }));
    const openFile = vi.fn();
    const confirmSourceChange = vi.fn();
    const onCommitRename = vi.fn(
      (_rootId: string, fromPath: string) =>
        fromPath === "old.ts"
          ? new Promise<void>((_, rej) => { rejectRename = rej; })
          : Promise.resolve(),
    );
    const onCancelRename = vi.fn();
    const [projectId, setProjectId] = createSignal("p1");
    const [renaming, setRenaming] = createSignal<{ rootId: string; path: string; isDir: boolean } | null>({
      rootId: "r1",
      path: "old.ts",
      isDir: false,
    });

    let dispose!: () => void;
    const editing = createRoot((d) => {
      dispose = d;
      const e = createFilesTreeEditing({
        projectId,
        displayModel: () => ({ indexOfEntry: () => -1, rowAt: () => undefined } as never),
        disclose: async () => undefined,
        createEntry,
        confirmSourceChange,
        openFile,
        renaming,
        commitRename: () => onCommitRename,
        cancelRename: () => onCancelRename,
      });
      e.observeRename();
      return e;
    });

    // 1) Delayed create on same project reflects creation without clearing the newer draft or opening the stale file.
    await editing.startNaming("r1", "src", "file");
    const createPromise = editing.submitName("r1", "app", "src", "first.ts");
    editing.cancelNaming("r1", "src");
    await editing.startNaming("r1", "src", "folder");
    resolveCreate("src/first.ts");
    await createPromise;
    expect(editing.dirState("r1", "src").naming).toBe("folder");
    expect(openFile).not.toHaveBeenCalled();
    expect(confirmSourceChange).toHaveBeenCalledTimes(1);

    // 2) Delayed create after switching projects does not notify the new project or open a stale file.
    confirmSourceChange.mockClear();
    await editing.startNaming("r1", "src", "file");
    const switchedCreate = editing.submitName("r1", "app", "src", "second.ts");
    setProjectId("p2");
    flush();
    resolveCreate("src/second.ts");
    await switchedCreate;
    expect(confirmSourceChange).not.toHaveBeenCalled();
    expect(openFile).not.toHaveBeenCalled();
    setProjectId("p1");
    flush();

    // 3) Stale/mismatched rename handler cannot commit the wrong owner or strand busy state.
    const mismatched = await editing.submitRename("r1", "wrong.ts", "bad.ts", false);
    expect(mismatched).toBe(false);
    expect(onCommitRename).not.toHaveBeenCalled();
    expect(editing.renamingBusy()).toBe(false);

    // 4) Delayed rename failure cannot leak onto a retargeted owner, and retrying on the new owner succeeds cleanly.
    const renamePromise = editing.submitRename("r1", "old.ts", "renamed.ts", false);
    setRenaming({ rootId: "r1", path: "other.ts", isDir: false });
    flush();
    expect(editing.renamingBusy()).toBe(false);
    rejectRename(new Error("old rename failed"));
    await renamePromise;
    expect(editing.renameError()).toBeNull();
    expect(onCancelRename).not.toHaveBeenCalled();

    const retried = await editing.submitRename("r1", "other.ts", "other-renamed.ts", false);
    expect(retried).toBe(true);
    expect(onCommitRename).toHaveBeenCalledWith("r1", "other.ts", "other-renamed.ts", false);
    expect(editing.renamingBusy()).toBe(false);
    expect(onCancelRename).toHaveBeenCalledTimes(1);

    dispose();
  });

  it("drops late create success and error after switching workspace checkout in the same project", async () => {
    let resolveCreate!: (path: string) => void;
    let rejectCreate!: (err: Error) => void;
    const createEntry = vi.fn()
      .mockImplementationOnce(() => new Promise<string>((r) => { resolveCreate = r; }))
      .mockImplementationOnce(() => new Promise<string>((_, rej) => { rejectCreate = rej; }));
    const confirmSourceChange = vi.fn();
    const openFile = vi.fn();
    const [workspaceId, setWorkspaceId] = createSignal("ws-primary");

    let dispose!: () => void;
    const editing = createRoot((d) => {
      dispose = d;
      return createFilesTreeEditing({
        projectId: () => "p1",
        workspaceId,
        displayModel: () => ({ indexOfEntry: () => -1, rowAt: () => undefined } as never),
        disclose: async () => undefined,
        createEntry,
        confirmSourceChange,
        openFile,
        renaming: () => null,
        commitRename: () => undefined,
        cancelRename: () => undefined,
      });
    });

    try {
      await editing.startNaming("r1", ".", "file");
      const okFlight = editing.submitName("r1", "repo", ".", "created.ts");
      setWorkspaceId("ws-sibling");
      resolveCreate("created.ts");
      await okFlight;

      expect(confirmSourceChange).not.toHaveBeenCalled();
      expect(openFile).not.toHaveBeenCalled();

      await editing.startNaming("r1", ".", "file");
      const errFlight = editing.submitName("r1", "repo", ".", "broken.ts");
      setWorkspaceId("ws-other");
      rejectCreate(new Error("permission denied"));
      await errFlight;

      expect(editing.dirState("r1", ".").createError).toBeNull();
    } finally {
      dispose();
    }
  });
});
