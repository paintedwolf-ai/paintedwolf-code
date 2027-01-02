// @vitest-environment jsdom
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import type { ProjectRoot, SourceTreeFrame, SourceTreeRow, SourceTreeView } from "../../api/types.ts";
import type { SourceViewsClient } from "../../api/source-views-client.ts";
import { invokeCommand } from "../../shortcuts/dispatcher.ts";
import { createAppStore } from "../../store/app-state.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { stubClient } from "../../test/client-fixture.ts";
import { bindFilesCommands } from "./files-command-bindings.ts";
import { createFileDocumentCommands } from "../documents/file-document-commands.ts";
import { clearFilesStoresForTests, projectFilesState } from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { FilesTree } from "../tree/FilesTree.tsx";
import { assessFilesTreeDrop } from "../tree/files-tree-drag.ts";
import { clearWorkerWorkspacesForTests } from "../source/worker-workspaces.ts";

const ROOTS: ProjectRoot[] = [
  { id: "r1", label: "app", path: "/repo/app", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
];

describe("F4 worker action boundaries (keyboard, drag, and programmatic dispatch)", () => {
  beforeEach(() => {
    clearFilesStoresForTests();
    clearWorkerWorkspacesForTests();
    vi.clearAllMocks();
  });

  afterEach(() => {
    clearFilesStoresForTests();
    clearWorkerWorkspacesForTests();
  });

  it("refuses keyboard save and programmatic mutation commands on an active worker buffer", async () => {
    const replaceProjectSource = vi.fn();
    const makeProjectSourceEditable = vi.fn();
    const client = stubClient({ replaceProjectSource, makeProjectSourceEditable });

    const key = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
      workerLabel: "Audit imports",
    });
    applyFilesBufferLoad("p1", key, {
      file_id: "",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "worker",
      root_id: "r1",
      path: "src/config.ts",
      content: "export const x = 1;\n",
      over_limit: false,
      binary: false,
      size_bytes: 20,
      encoding: "utf-8",
      sha256: "sha-1",
      writable: false,
    });

    const performSave = vi.fn(async () => false);
    const toggleLineEndings = vi.fn();
    const runFileRevert = vi.fn(async () => undefined);
    const runEditorHunkReject = vi.fn(async () => undefined);
    const handoffSelectionToChat = vi.fn();
    const openMarkSecretDialog = vi.fn();
    const buildEditorActionContext = vi.fn(() => null);
    const appStore = createAppStore();

    const [activeKey, setActiveKey] = createSignal(key);
    const scope = {
      projectId: () => "p1",
      client: () => client,
      sourceSessionId: () => "chat-1",
      state: () => projectFilesState("p1"),
      activeBuffer: () => projectFilesState("p1").byKey[activeKey()] ?? null,
      aimedKey: activeKey,
      versionForBuffer: () => null,
      setSaveError: vi.fn(),
      refreshScopeMarks: vi.fn(async () => undefined),
    };
    let docCommands!: ReturnType<typeof createFileDocumentCommands>;
    function Probe() {
      docCommands = createFileDocumentCommands(scope);
      bindFilesCommands({
        scope,
        appStore,
        tree: () => undefined,
        createTargetDir: () => null,
        showFilesTree: vi.fn(),
        toggleFilesTree: vi.fn(),
        treeReveal: { unavailable: () => "unavailable" },
        revealInTree: vi.fn(),
        editorPaneEl: () => undefined,
        readerHandles: new Map(),
        tabs: {
          moveTab: vi.fn(),
          cycleTab: vi.fn(),
          restoreJumpEntry: vi.fn(),
          openFilesList: vi.fn(),
          reopenClosedTab: vi.fn(),
        },
        requestCloseTab: vi.fn(),
        documents: { performSave, toggleLineEndings },
        versions: { returnToCurrent: vi.fn(), stepVersion: vi.fn() },
        restoration: {
          runSelectedVersionRestore: vi.fn(async () => undefined),
          runFileRevert,
          runEditorHunkReject,
        },
        editorActions: {
          handoffSelectionToChat,
          secretScreenReport: () => "",
          openMarkSecretDialog,
          buildEditorActionContext,
          abortEditorAction: vi.fn(),
        },
        runSourceHistory: vi.fn(async () => undefined),
        runGoToDefinition: vi.fn(async () => undefined),
      });
      return null;
    }
    const { unmount: dispose } = render(() => (
      <ResidentPresenceProvider presence="active">
        <Probe />
      </ResidentPresenceProvider>
    ));

    flush();

    try {
      const buf = projectFilesState("p1").byKey[key];
      expect(buf).toBeDefined();
      if (!buf) return;

      // Document commands refuse editability, saveability, save, and makeBufferEditable.
      expect(docCommands.editable(buf)).toBe(false);
      expect(docCommands.saveable(buf)).toBe(false);
      expect(await docCommands.performSave(key)).toBe(false);
      docCommands.makeBufferEditable(buf);
      expect(replaceProjectSource).not.toHaveBeenCalled();
      expect(makeProjectSourceEditable).not.toHaveBeenCalled();

      // Programmatic & keyboard command dispatch refuses registered mutations & worker attachments.
      expect(invokeCommand("files.save")).toBe("ran");
      expect(invokeCommand("files.revertFileChanges")).toBe("ran");
      expect(invokeCommand("files.rejectHunk")).toBe("ran");
      expect(invokeCommand("files.markSecret")).toBe("ran");
      expect(invokeCommand("files.addSelectionToChat")).toBe("ran");
      expect(invokeCommand("files.saveAndClose")).toBe("ran");
      expect(invokeCommand("files.toggleLineEndings")).toBe("ran");
      expect(invokeCommand("editor.inlineEdit")).toBe("ran");
      expect(invokeCommand("editor.renameSymbol")).toBe("ran");

      expect(performSave).not.toHaveBeenCalled();
      expect(toggleLineEndings).not.toHaveBeenCalled();
      expect(runFileRevert).not.toHaveBeenCalled();
      expect(runEditorHunkReject).not.toHaveBeenCalled();
      expect(buildEditorActionContext).not.toHaveBeenCalled();
      expect(openMarkSecretDialog).not.toHaveBeenCalled();
      expect(handoffSelectionToChat).not.toHaveBeenCalled();
      expect(replaceProjectSource).not.toHaveBeenCalled();

      // Positive control: switching to an active project buffer executes the same commands.
      const projectKey = openFilesBuffer("p1", {
        rootId: "r1",
        rootLabel: "app",
        path: "src/project-live.ts",
        intent: "permanent",
      });
      applyFilesBufferLoad("p1", projectKey, {
        file_id: "pf-1",
        version_id: "pv-1",
        workspace_id: "ws-proj",
        workspace_kind: "project",
        path: "src/project-live.ts",
        content: "export const live = 1;\n",
        writable: true,
        size_bytes: 23,
        sha256: "sha-project-live",
        over_limit: false,
        binary: false,
      });
      setActiveKey("file:pf-1");
      flush();
      expect(invokeCommand("files.save")).toBe("ran");
      expect(invokeCommand("files.revertFileChanges")).toBe("ran");
      expect(invokeCommand("files.markSecret")).toBe("ran");
      expect(invokeCommand("files.addSelectionToChat")).toBe("ran");
      expect(invokeCommand("editor.inlineEdit")).toBe("ran");
      expect(invokeCommand("editor.renameSymbol")).toBe("ran");
      expect(performSave).toHaveBeenCalledExactlyOnceWith("file:pf-1");
      expect(runFileRevert).toHaveBeenCalledExactlyOnceWith("r1", "src/project-live.ts", scope.activeBuffer());
      expect(openMarkSecretDialog).toHaveBeenCalledOnce();
      expect(handoffSelectionToChat).toHaveBeenCalledOnce();
      expect(buildEditorActionContext).toHaveBeenCalledTimes(2);
    } finally {
      dispose();
    }
  });

  it("refuses keyboard rename/delete and drag out of or into the Workers section", async () => {
    // Drop assessment explicitly refuses both drag-out and drag-in for worker targets.
    expect(
      assessFilesTreeDrop(
        { rootId: "r1", path: "src/imports.ts", workspaceKey: "ws-1" },
        { rootId: "r1", dir: "." },
        "@app",
      )?.valid,
    ).toBe(false);
    expect(
      assessFilesTreeDrop(
        { rootId: "r1", path: "index.ts" },
        { rootId: "r1", dir: "src", workspaceKey: "ws-1" },
        "src",
      )?.valid,
    ).toBe(false);
    // Positive control: dragging a project file into a project directory is valid.
    expect(
      assessFilesTreeDrop(
        { rootId: "r1", path: "index.ts" },
        { rootId: "r1", dir: "src" },
        "src",
      )?.valid,
    ).toBe(true);

    const rows: SourceTreeRow[] = [
      { address: { root_id: "r1", path: "." }, name: "app", kind: "directory", depth: 0, expanded: true },
      { address: { root_id: "r1", path: "index.ts" }, name: "index.ts", kind: "file", depth: 1, expanded: false },
      {
        address: { workspace_key: "ws-1", root_id: "ws-1", path: "." },
        name: "Audit imports",
        kind: "workspace",
        depth: 0,
        expanded: true,
        workspace_key: "ws-1",
        workspace_state: "ready",
        incarnation: "inc-1",
      },
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src" },
        name: "src",
        kind: "directory",
        depth: 1,
        expanded: true,
      },
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src/imports.ts" },
        name: "imports.ts",
        kind: "file",
        depth: 2,
        expanded: false,
        worker_change: "changed",
      },
    ];
    const viewState: SourceTreeView = {
      kind: "tree",
      id: "view-f4",
      workspace_id: "w1",
      roots: ROOTS,
      outside_locations: [],
      worker_workspaces: [{
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "Audit imports",
        worker_name: "Audit imports",
        state: "ready",
        incarnation: "inc-1",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      }],
      intent: { include_workers: true },
      state: "ready",
      intent_revision: "ir-1",
      projection_revision: "pr-1",
      expires_at: new Date(Date.now() + 60_000).toISOString(),
      extent: { rows: rows.length, complete: true },
      loading_directories: 0,
    };
    const treeClient: SourceViewsClient = {
      createSourceView: vi.fn(async () => viewState),
      getSourceView: vi.fn(async () => viewState),
      releaseSourceView: vi.fn(async () => undefined),
      createSourcePresentation: vi.fn(async () => ({ id: "pres-f4", view: viewState })),
      releaseSourcePresentation: vi.fn(async () => undefined),
      getSourceViewRows: vi.fn(async (): Promise<SourceTreeFrame> => ({
        kind: "tree",
        view_id: "view-f4",
        intent_revision: "ir-1",
        projection_revision: "pr-1",
        sections: [
          { kind: "project", start: 0 },
          { kind: "workers", start: 2 },
        ],
        extent: viewState.extent,
        span: { start: 0, end: rows.length },
        anchor: { root_id: "r1", path: "." },
        rows,
        ancestors: [],
      })),
      applySourceViewIntent: vi.fn(async () => viewState),
      locateSourceView: vi.fn(async () => ({
        kind: "tree" as const,
        view_id: "view-f4",
        projection_revision: "pr-1",
        pending: false,
        visible: true,
        index: 0,
        address: { root_id: "r1", path: "." },
      })),
      replaceSourceViewportInterest: vi.fn(async () => undefined),
      releaseSourceViewportInterest: vi.fn(async () => undefined),
      searchSourceView: vi.fn(),
      digestSourceComparisons: vi.fn(),
    };

    const onCommitRename = vi.fn(async () => undefined);
    const onMovePath = vi.fn(async () => undefined);
    const onRevertFile = vi.fn();

    render(() => (
      <FilesTree
        projectId="p1"
        workspaceId="w1"
        roots={ROOTS}
        client={treeClient}
        chatId="chat-1"
        activeFile={null}
        selectedEntry={null}
        onSelectEntry={vi.fn()}
        onOpenFile={vi.fn()}
        onCommitRename={onCommitRename}
        onMovePath={onMovePath}
        onRevertFile={onRevertFile}
        createEntry={vi.fn(async () => "x")}
      />
    ));

    const fileButtons = await screen.findAllByTestId("files-tree-file");
    const projectFileBtn = fileButtons.find((btn) => !btn.dataset.workspaceKey);
    const workerFileBtn = fileButtons.find((btn) => btn.dataset.workspaceKey === "ws-1");
    expect(projectFileBtn).toBeDefined();
    expect(workerFileBtn).toBeDefined();
    if (!projectFileBtn || !workerFileBtn) return;

    // Keyboard rename (F2) and delete (Delete / Backspace) on a worker tree row perform zero mutations.
    workerFileBtn.focus();
    fireEvent.keyDown(workerFileBtn, { key: "F2" });
    fireEvent.keyDown(workerFileBtn, { key: "Delete" });
    fireEvent.keyDown(workerFileBtn, { key: "Backspace" });
    expect(screen.queryByTestId("files-tree-rename-input")).toBeNull();
    expect(onCommitRename).not.toHaveBeenCalled();
    expect(onRevertFile).not.toHaveBeenCalled();

    // Drag out of Workers section does not start a drag or move.
    const workerRow = workerFileBtn.closest<HTMLElement>("[data-files-ctx='tree-row']");
    expect(workerRow).toBeTruthy();
    if (workerRow) {
      fireEvent.pointerDown(workerRow, { button: 0, clientX: 10, clientY: 10 });
      fireEvent.pointerMove(window, { clientX: 40, clientY: 40 });
      fireEvent.pointerUp(window, { clientX: 40, clientY: 40 });
    }
    expect(onMovePath).not.toHaveBeenCalled();

    // Drag from project file INTO a worker folder is refused (dropTargetFromPoint returns null).
    const workerDirRow = screen
      .getAllByTestId("files-tree-dir")
      .find((el) => el.dataset.workspaceKey === "ws-1");
    expect(workerDirRow).toBeDefined();
    const projectRow = projectFileBtn.closest<HTMLElement>("[data-files-ctx='tree-row']");
    if (projectRow && workerDirRow) {
      const origElementFromPoint = document.elementFromPoint;
      document.elementFromPoint = vi.fn(() => workerDirRow);
      flush();

    try {
        fireEvent.pointerDown(projectRow, { button: 0, clientX: 10, clientY: 10 });
        fireEvent.pointerMove(window, { clientX: 25, clientY: 60 });
        fireEvent.pointerUp(window, { clientX: 25, clientY: 60 });
      } finally {
        document.elementFromPoint = origElementFromPoint;
      }
    }
    expect(onMovePath).not.toHaveBeenCalled();
  });
});
