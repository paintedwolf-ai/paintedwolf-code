import { describe, expect, it, vi, beforeEach } from "vitest";
import { createRoot, createSignal, flush } from "solid-js";
import { render, fireEvent, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../api/http.ts";
import type { ProjectRoot, RestoreWorkerWorkspaceResponse } from "../../api/types.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { WorkerDocumentBanner } from "./WorkerDocumentBanner.tsx";
import { createEditorToolbarMenus } from "./FilesEditorChrome.tsx";
import { FilesPaneDeck } from "../components/FilesPaneDeck.tsx";
import { filesPaneKey } from "../components/files-pane-key.ts";
import { createPreparation } from "../../ui/presentation.ts";
import {
  clearFilesStoresForTests,
  projectFilesState,
  type FileBuffer,
} from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { applyProjectSourceLoadFailure } from "../components/project-files-load-error.ts";
import { fileOpenTarget } from "../source/file-open-target.ts";
import { filesContextMenuItems, type FilesContextMenuActions } from "../commands/project-files-context-menu.ts";
import {
  clearWorkerWorkspacesForTests,
  notifyWorkerRoundCompleted,
  notifyWorkerSourceChanges,
  recordWorkerTreeRows,
  recordWorkerWorkspaces,
  restoreWorkerWorkspace,
  workerRestoreState,
} from "../source/worker-workspaces.ts";
import { openSourceInFilesStage } from "../components/project-files-open.ts";

const copyToClipboard = vi.hoisted(() => vi.fn(async (_text: string) => undefined));
const writeClipboardText = vi.hoisted(() => vi.fn(async (text: string) => copyToClipboard(text)));
vi.mock("../../utils/clipboard.ts", async (original) => {
  const actual = await original<typeof import("../../utils/clipboard.ts")>();
  return {
    ...actual,
    copyToClipboard,
    writeClipboardText,
    createCopyFeedback: (durationMs?: number) =>
      actual.createCopyFeedback(durationMs, async (text, options) => {
        try {
          await writeClipboardText(text);
          options?.onCopied?.();
          return true;
        } catch (error) {
          options?.onFailed?.(error);
          return false;
        }
      }),
  };
});

const addToChat = vi.hoisted(() => vi.fn(async () => undefined));
vi.mock("../../chat/composer/add-to-chat.ts", () => ({ addToChat }));

const ROOTS: ProjectRoot[] = [
  { id: "r1", label: "app", path: "/repo/app", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
];

function openWorkerBuffer(overrides: Partial<Parameters<typeof openFilesBuffer>[1]> = {}): FileBuffer {
  const key = openFilesBuffer("p1", {
    rootId: "r1",
    rootLabel: "app",
    path: "src/config.ts",
    intent: "permanent",
    workspaceKey: "ws-1",
    incarnation: "inc-1",
    workerLabel: "Audit imports",
    workerDisplayPrefix: "",
    jobId: "job-1",
    ...overrides,
  });
  return projectFilesState("p1").byKey[key]!;
}

describe("WorkerDocumentBanner & read-only worker chrome", () => {
  beforeEach(() => {
    clearFilesStoresForTests();
    clearWorkerWorkspacesForTests();
    copyToClipboard.mockClear();
    addToChat.mockClear();
  });

  it("removes the previous job action when an idle folder takes its place", async () => {
    const previous = {
      workspace_key: "ws-1", worker_record_id: "rec-1", label: "Audit imports",
      preparation: 1,
      binding_job_id: "job-1", state: "ready" as const, incarnation: "inc-1", roots: [],
    };
    recordWorkerWorkspaces("p1", [previous]);
    const buffer = openWorkerBuffer();
    const onOpenWorker = vi.fn();
    render(() => (
      <WorkerDocumentBanner projectId="p1" sessionId="chat-1" buffer={buffer} roots={ROOTS} onOpenWorker={onOpenWorker} />
    ));
    fireEvent.click(screen.getByTestId("files-editor-worker-open-worker"));
    expect(onOpenWorker).toHaveBeenCalledWith("job-1");
    const client = stubClient({
      restoreWorkerWorkspace: async () => ({
        descriptor: previous, restored: true, incarnation: "inc-1",
        unavailable_files: ["old.bin"], substituted_files: [],
      }),
    });
    const stale = restoreWorkerWorkspace(client, "p1", "chat-1", "ws-1");
    recordWorkerWorkspaces("p1", [{
      workspace_key: "ws-1", worker_record_id: "rec-1", label: "Audit imports",
      preparation: 2, state: "ready", incarnation: "inc-2", roots: [],
    }]);
    await expect(stale).rejects.toMatchObject({ name: "AbortError" });
    flush();
    expect(workerRestoreState("p1", "ws-1").report).toBeNull();
    expect(screen.queryByTestId("files-editor-worker-open-worker")).toBeNull();
    expect(screen.getByTestId("files-editor-worker-copy-path")).toBeTruthy();
  });

  it("renders '<label> · read-only', change statuses, and worker Copy path format", () => {
    const buf = openWorkerBuffer({
      workerLabel: "Audit imports",
      workerDisplayPrefix: "@R2/",
      workerChange: "renamed",
      workerRenamedFrom: "src/legacy.ts",
    });
    const onOpenProjectFile = vi.fn();
    const onOpenWorker = vi.fn();

    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={buf}
        roots={ROOTS}
        onOpenProjectFile={onOpenProjectFile}
        onOpenWorker={onOpenWorker}
      />
    ));

    expect(screen.getByTestId("files-editor-worker-label").textContent).toBe("Audit imports · read-only");
    expect(screen.getByTestId("files-editor-worker-change-status").textContent).toBe("Renamed from src/legacy.ts");

    fireEvent.click(screen.getByTestId("files-editor-worker-copy-path"));
    expect(copyToClipboard).toHaveBeenCalledWith("Audit imports: @R2/src/config.ts");

    fireEvent.click(screen.getByTestId("files-editor-worker-open-worker"));
    expect(onOpenWorker).toHaveBeenCalledWith("job-1");

    fireEvent.click(screen.getByTestId("files-editor-worker-open-project"));
    expect(onOpenProjectFile).toHaveBeenCalledOnce();

    fireEvent.click(screen.getByTestId("files-editor-worker-add-project"));
    expect(addToChat).toHaveBeenCalledWith(
      expect.objectContaining({
        kind: "path-file",
        projectId: "p1",
        rootId: "r1",
        path: "src/config.ts",
      }),
    );
  });

  it("preserves last bytes on 409 replaced and 410 cleared, and restores cleanly to new incarnation", async () => {
    const buf = openWorkerBuffer();
    applyFilesBufferLoad("p1", buf.key, {
      file_id: "",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "worker",
      root_id: "r1",
      path: "src/config.ts",
      content: "export const v = 1;\n",
      over_limit: false,
      binary: false,
      size_bytes: 20,
      encoding: "utf-8",
      sha256: "abc",
      writable: false,
    });

    // 409 worker_workspace_replaced keeps last bytes and marks fault = "replaced".
    applyProjectSourceLoadFailure(
      "p1",
      buf.key,
      new LycaonApiError("incarnation changed", 409, "worker_workspace_replaced"),
    );
    const stale = projectFilesState("p1").byKey[buf.key]!;
    expect(stale.workerFault).toBe("replaced");
    expect(stale.loadError).toBeNull();
    expect(stale.content).toEqual({ state: "source", text: "export const v = 1;\n", base: "export const v = 1;\n" });
    expect(stale.writable).toBe(false);

    // 410 worker_workspace_cleared marks fault = "cleared", preserves last bytes, and shows Restore.
    applyProjectSourceLoadFailure(
      "p1",
      buf.key,
      new LycaonApiError("cleared", 410, "worker_workspace_cleared", { details: { restorable: true } }),
    );
    const cleared = projectFilesState("p1").byKey[buf.key]!;
    expect(cleared.workerFault).toBe("cleared");
    expect(cleared.loadError).toBeNull();
    expect(cleared.content).toEqual({ state: "source", text: "export const v = 1;\n", base: "export const v = 1;\n" });

    const restoreWorkerWorkspace = vi.fn(async (): Promise<RestoreWorkerWorkspaceResponse> => ({
      descriptor: {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "Audit imports",
        worker_name: "Audit imports",
        state: "ready",
        incarnation: "inc-2",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
      restored: true,
      incarnation: "inc-2",
      unavailable_files: [],
      substituted_files: [],
    }));
    const onReload = vi.fn();

    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        client={stubClient({ restoreWorkerWorkspace })}
        buffer={projectFilesState("p1").byKey[buf.key]!}
        roots={ROOTS}
        onReload={onReload}
      />
    ));

    expect(screen.getByTestId("files-editor-worker-cleared").textContent).toContain("Cleared to save space");
    fireEvent.click(screen.getByTestId("files-editor-worker-restore"));
    await waitFor(() => expect(restoreWorkerWorkspace).toHaveBeenCalledWith("chat-1", "ws-1"));
    await waitFor(() => expect(projectFilesState("p1").byKey[buf.key]!.incarnation).toBe("inc-2"));
    expect(projectFilesState("p1").byKey[buf.key]!.workerFault).toBeNull();
    expect(onReload).toHaveBeenCalledOnce();
  });

  it("handles 410 worker_workspace_gone without falling back to project", () => {
    const buf = openWorkerBuffer();
    applyProjectSourceLoadFailure(
      "p1",
      buf.key,
      new LycaonApiError("gone", 410, "worker_workspace_gone"),
    );
    const gone = projectFilesState("p1").byKey[buf.key]!;
    expect(gone.workerFault).toBe("gone");

    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={gone}
        roots={ROOTS}
        onOpenProjectFile={vi.fn()}
      />
    ));
    expect(screen.getByTestId("files-editor-worker-gone").textContent).toContain("No longer available");
  });

  it("enforces worker action boundaries: no external openIn and no mutation menu items on worker targets", () => {
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "Audit imports",
        worker_name: "Audit imports",
        state: "ready",
        incarnation: "inc-1",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);
    const buf = openWorkerBuffer();
    expect(fileOpenTarget(buf, ROOTS)).toBeNull();

    const actions = {
      newFile: vi.fn(),
      newFolder: vi.fn(),
      rename: vi.fn(),
      moveTo: vi.fn(),
      duplicate: vi.fn(),
      moveToTrash: vi.fn(),
      copyPath: vi.fn(),
      copyRelativePath: vi.fn(),
      copyWorkerPath: vi.fn(),
      hasProjectRoot: (rootId: string) => rootId === "r1",
      isWorkerTab: () => true,
      addToChat: vi.fn(),
      openFile: vi.fn(),
      collapseAllFolders: vi.fn(),
      expandAllFolders: vi.fn(),
      closeTab: vi.fn(),
      closeOtherTabs: vi.fn(),
      closeToTheRight: vi.fn(),
      closeSavedTabs: vi.fn(),
      closeAllTabs: vi.fn(),
      keepOpenTab: vi.fn(),
      tabIsPreview: () => false,
      togglePinTab: vi.fn(),
      tabIsPinned: () => false,
      openFilesList: vi.fn(),
      renameTab: vi.fn(),
      trashTab: vi.fn(),
      copyTabPath: vi.fn(),
      copyTabRelativePath: vi.fn(),
      addTabToChat: vi.fn(),
      copyPathLine: vi.fn(),
      copyRelativePathLine: vi.fn(),
      addPathLineToChat: vi.fn(),
      revealInTree: vi.fn(),
      tabRevealInTree: () => ({ onSelect: vi.fn() }),
      editorSymbol: { target: { kind: "missing", reason: "whitespace" }, rename: vi.fn(), goToDefinition: vi.fn() },
    } as unknown as FilesContextMenuActions;

    const treeItems = filesContextMenuItems(
      { surface: "tree-row", rootId: "r1", path: "src/config.ts", name: "config.ts", isDir: false, isRoot: false, workspaceKey: "ws-1" },
      actions,
    )!;
    expect(treeItems.map((item) => item.testId)).toEqual([
      "files-ctx-worker-copy-path",
      "files-ctx-worker-open-project",
      "files-ctx-worker-add-project",
    ]);
    // Invoke each worker tree-row menu action callback.
    treeItems.find((item) => item.testId === "files-ctx-worker-copy-path")?.onSelect?.();
    expect(actions.copyWorkerPath).toHaveBeenCalledWith("ws-1", "r1", "src/config.ts");
    treeItems.find((item) => item.testId === "files-ctx-worker-open-project")?.onSelect?.();
    expect(actions.openFile).toHaveBeenCalledWith("r1", "src/config.ts");
    treeItems.find((item) => item.testId === "files-ctx-worker-add-project")?.onSelect?.();
    expect(actions.addToChat).toHaveBeenCalledWith("r1", "src/config.ts", false);

    // Fallback to copyPath when copyWorkerPath is omitted.
    const fallbackItems = filesContextMenuItems(
      { surface: "tree-row", rootId: "r1", path: "src/config.ts", name: "config.ts", isDir: false, isRoot: false, workspaceKey: "ws-1" },
      { ...actions, copyWorkerPath: undefined },
    )!;
    fallbackItems.find((item) => item.testId === "files-ctx-worker-copy-path")?.onSelect?.();
    expect(actions.copyPath).toHaveBeenCalledWith("r1", "src/config.ts");

    const tabItems = filesContextMenuItems(
      { surface: "tab", bufferKey: buf.key, rootId: "r1", path: "src/config.ts", name: "config.ts" },
      actions,
    )!;
    const tabTestIds = tabItems.map((item) => item.testId);
    expect(tabTestIds).not.toContain("files-ctx-tab-rename");
    expect(tabTestIds).not.toContain("files-ctx-tab-trash");
    expect(tabTestIds).not.toContain("files-ctx-tab-show-changes");
    expect(tabTestIds).toContain("files-ctx-tab-open-project");
    expect(tabTestIds).toContain("files-ctx-tab-add-project-to-chat");
    tabItems.find((item) => item.testId === "files-ctx-tab-open-project")?.onSelect?.();
    tabItems.find((item) => item.testId === "files-ctx-tab-add-project-to-chat")?.onSelect?.();
    expect(actions.openFile).toHaveBeenCalledTimes(2);
    expect(actions.addToChat).toHaveBeenCalledTimes(2);

    // Non-worker tab retains rename, trash, copyRelativePath, addToChat, showChanges, openInNewWindow.
    const projectActions = {
      ...actions,
      isWorkerTab: () => false,
      showTabChanges: vi.fn(),
      openInNewWindow: vi.fn(),
    };
    const projectTabItems = filesContextMenuItems(
      { surface: "tab", bufferKey: "proj-key", rootId: "r1", path: "src/config.ts", name: "config.ts" },
      projectActions,
    )!;
    projectTabItems.find((item) => item.testId === "files-ctx-tab-rename")?.onSelect?.();
    projectTabItems.find((item) => item.testId === "files-ctx-tab-trash")?.onSelect?.();
    projectTabItems.find((item) => item.testId === "files-ctx-tab-copy-relative-path")?.onSelect?.();
    projectTabItems.find((item) => item.testId === "files-ctx-tab-add-to-chat")?.onSelect?.();
    projectTabItems.find((item) => item.testId === "files-ctx-tab-show-changes")?.onSelect?.();
    projectTabItems.find((item) => item.testId === "files-ctx-tab-open-window")?.onSelect?.();
    expect(projectActions.renameTab).toHaveBeenCalledWith("proj-key");
    expect(projectActions.trashTab).toHaveBeenCalledWith("proj-key");
    expect(projectActions.copyTabRelativePath).toHaveBeenCalledWith("proj-key");
    expect(projectActions.addTabToChat).toHaveBeenCalledWith("proj-key");
    expect(projectActions.showTabChanges).toHaveBeenCalledWith("proj-key");
    expect(projectActions.openInNewWindow).toHaveBeenCalledWith("proj-key");
  });

  it("formats worker Copy path and omits Replace in file in createEditorToolbarMenus", () => {
    const buf = openWorkerBuffer({ workerLabel: "Audit imports", workerDisplayPrefix: "@R2/" });
    let dispose = () => {};
    const menus = createRoot((d) => {
      dispose = d;
      return createEditorToolbarMenus({
        setToolbarMenu: vi.fn(),
        roots: () => ROOTS,
        buffer: () => buf,
        activeReaderHandle: () => undefined,
        activeEditorView: () => undefined,
      });
    });
    try {
      menus.onCopy();
      expect(copyToClipboard).toHaveBeenCalledWith("Audit imports: @R2/src/config.ts");
      const findItems = menus.toolbarMenuItems("find");
      expect(findItems.map((i) => i.testId)).not.toContain("files-editor-find-replace");
    } finally {
      dispose();
    }
  });

  it("wires worker image and info callbacks through FilesPaneDeck", () => {
    const imgBuf = openWorkerBuffer({ kind: "image", path: "logo.png" });
    applyFilesBufferLoad("p1", imgBuf.key, {
      file_id: "",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "worker",
      root_id: "r1",
      path: "logo.png",
      content: "",
      over_limit: false,
      binary: true,
      mime: "image/png",
      size_bytes: 12,
      writable: false,
    });
    applyProjectSourceLoadFailure(
      "p1",
      imgBuf.key,
      new LycaonApiError("replaced", 409, "worker_workspace_replaced"),
    );

    const infoBuf = openWorkerBuffer({ kind: "info", path: "data.bin" });
    applyFilesBufferLoad("p1", infoBuf.key, {
      file_id: "",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "worker",
      root_id: "r1",
      path: "data.bin",
      content: "",
      over_limit: false,
      binary: true,
      mime: "application/octet-stream",
      size_bytes: 12,
      writable: false,
    });

    const openCurrentProjectFile = vi.fn();
    const reloadBuffer = vi.fn();
    const onOpenWorker = vi.fn();
    const [activePane, setActivePane] = createSignal<string | null>(filesPaneKey(imgBuf.key, "image"));

    render(() => (
      <FilesPaneDeck
        projectId="p1"
        sessionId="chat-1"
        client={stubClient({ getProjectSourceRaw: async () => new Blob(["png"]) })}
        roots={ROOTS}
        scanUpdate={undefined}
        activePane={activePane()}
        onDisplayedChange={vi.fn()}
        onPublishingChange={vi.fn()}
        pending={false}
        retainedWait={false}
        preparation={createPreparation()}
        walking={false}
        walkReady={true}
        readerHandles={new Map()}
        onDockMount={vi.fn()}
        saveError={null}
        updatedNote={false}
        restoringVersion={false}
        cursor={{ line: 1, col: 1 }}
        onCursor={vi.fn()}
        onInnerLayerChange={vi.fn()}
        observationNoticeFor={() => null}
        revealInTree={vi.fn()}
        retryEditorOpening={vi.fn()}
        scrollActiveTabIntoView={vi.fn()}
        openWalkStepFile={vi.fn()}
        reopenBufferAs={vi.fn()}
        confirmations={{ requestDiscard: vi.fn(), requestReload: vi.fn() } as unknown as Parameters<typeof FilesPaneDeck>[0]["confirmations"]}
        documents={{
          saving: () => false,
          savedFlash: () => false,
          changingEditorState: () => false,
          editable: () => false,
          reloadBuffer,
          openCurrentProjectFile,
          makeBufferEditable: vi.fn(),
          chooseLineEndings: vi.fn(),
          performSave: vi.fn(async () => false),
          saveToActiveCheckout: vi.fn(async () => null),
        } as unknown as Parameters<typeof FilesPaneDeck>[0]["documents"]}
        versions={{
          versionForBuffer: () => null,
          selectStoredVersion: vi.fn(),
          selectCommitPreview: vi.fn(),
          returnToCurrent: vi.fn(),
        } as unknown as Parameters<typeof FilesPaneDeck>[0]["versions"]}
        history={{
          versionHistoryForBuffer: () => ({ loading: false, versions: [], commits: [], hasMore: false }),
          loadVersionHistory: vi.fn(),
          loadEarlierVersions: vi.fn(),
        } as unknown as Parameters<typeof FilesPaneDeck>[0]["history"]}
        restoration={{
          runSelectedVersionRestore: vi.fn(async () => undefined),
          runListedRestore: vi.fn(async () => undefined),
          runEditorHunkReject: vi.fn(async () => undefined),
          runFileRevert: vi.fn(async () => undefined),
          runDeletedFileRestore: vi.fn(async () => undefined),
        } as unknown as Parameters<typeof FilesPaneDeck>[0]["restoration"]}
        definitions={{
          definitionNotice: () => null,
          definitionPicker: () => null,
          setDefinitionPicker: vi.fn(),
          runGoToDefinition: vi.fn(async () => undefined),
          jumpToDefinitionCandidate: vi.fn(),
        } as unknown as Parameters<typeof FilesPaneDeck>[0]["definitions"]}
        merge={{
          mergeModel: () => null,
          mergeApplying: () => false,
          mergeNote: () => null,
          openMergeForBuffer: vi.fn(async () => undefined),
          applyMerge: vi.fn(async () => undefined),
          setMergeModel: vi.fn(),
          setMergeNote: vi.fn(),
        } as unknown as Parameters<typeof FilesPaneDeck>[0]["merge"]}
        editorActions={{
          buildEditorActionContext: () => null,
        } as unknown as Parameters<typeof FilesPaneDeck>[0]["editorActions"]}
        onOpenWorker={onOpenWorker}
      />
    ));

    // Image pane callbacks: openCurrentProjectFile, onOpenWorker, reloadBuffer.
    // Breadcrumb prefixes the worker label ahead of @root / path.
    expect(screen.getByTestId("files-editor-crumb-worker").textContent).toBe("Audit imports");
    fireEvent.click(screen.getByTestId("files-editor-worker-open-project"));
    fireEvent.click(screen.getByTestId("files-editor-worker-open-worker"));
    fireEvent.click(screen.getByTestId("files-editor-worker-reopen"));
    expect(openCurrentProjectFile).toHaveBeenCalledTimes(1);
    expect(onOpenWorker).toHaveBeenCalledTimes(1);
    expect(reloadBuffer).toHaveBeenCalledWith(imgBuf.key);

    // Switch to info pane and trigger its callbacks.
    setActivePane(filesPaneKey(infoBuf.key, "info"));
    const infoProject = screen.getAllByTestId("files-editor-worker-open-project").at(-1);
    const infoWorker = screen.getAllByTestId("files-editor-worker-open-worker").at(-1);
    expect(infoProject).toBeDefined();
    expect(infoWorker).toBeDefined();
    if (infoProject) fireEvent.click(infoProject);
    if (infoWorker) fireEvent.click(infoWorker);
    expect(openCurrentProjectFile).toHaveBeenCalledTimes(2);
    expect(onOpenWorker).toHaveBeenCalledTimes(2);
  });

  it("shows 'Changed in this workspace' when opened from a transcript place on a changed file, and never defaults to 'Not changed'", () => {
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "worker-a",
        state: "ready",
        incarnation: "inc-1",
        worker_name: "worker-a",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);
    recordWorkerTreeRows("p1", [
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src/config.ts" },
        name: "config.ts",
        depth: 2,
        kind: "file",
        expanded: false,
        worker_change: "changed",
      },
    ]);

    openSourceInFilesStage({
      request: {
        projectId: "p1",
        rootId: "r1",
        path: "src/config.ts",
        absolutePath: "/repo/app/src/config.ts",
        workspaceKey: "ws-1",
        intent: "permanent",
        line: 2,
        endLine: 3,
      },
      rootLabelFor: () => "app",
      navigate: () => {},
    });
    const opened = Object.values(projectFilesState("p1").byKey)[0]!;
    expect(opened.workerLabel).toBe("worker-a");
    expect(opened.workerChange).toBe("changed");

    const { unmount } = render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={opened}
        roots={ROOTS}
      />
    ));
    expect(screen.getByTestId("files-editor-worker-label").textContent).toBe("worker-a · read-only");
    expect(screen.getByTestId("files-editor-worker-change-status").textContent).toBe("Changed in this workspace");
    unmount();

    // When the workspace is cleared, change status is omitted rather than showing "Not changed".
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "worker-a",
        state: "cleared",
        worker_name: "worker-a",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);
    const clearedBuf = openWorkerBuffer({
      path: "src/unknown.ts",
      workerLabel: undefined,
      workerChange: undefined,
      workerChangesUnavailable: undefined,
    });
    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={clearedBuf}
        roots={ROOTS}
      />
    ));
    expect(screen.queryByTestId("files-editor-worker-change-status")).toBeNull();
  });

  it("clears cached unchanged file status on round completion and worker source events", () => {
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "worker-a",
        state: "ready",
        incarnation: "inc-1",
        worker_name: "worker-a",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);
    recordWorkerTreeRows("p1", [
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src/plain.ts" },
        name: "plain.ts",
        depth: 2,
        kind: "file",
        expanded: false,
      },
    ]);

    // Round finishes: cached unchanged row must be invalidated so reopening does not claim "Not changed".
    notifyWorkerRoundCompleted("job-1", "p1");

    openSourceInFilesStage({
      request: {
        projectId: "p1",
        rootId: "r1",
        path: "src/plain.ts",
        absolutePath: "/repo/app/src/plain.ts",
        workspaceKey: "ws-1",
        intent: "permanent",
      },
      rootLabelFor: () => "app",
      navigate: () => {},
    });
    const openedAfterRound = Object.values(projectFilesState("p1").byKey)[0]!;
    const first = render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={openedAfterRound}
        roots={ROOTS}
      />
    ));
    expect(screen.queryByTestId("files-editor-worker-change-status")).toBeNull();
    first.unmount();

    // Re-record unchanged row, then fire a worker-kind source event for the binding.
    clearFilesStoresForTests();
    recordWorkerTreeRows("p1", [
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src/plain.ts" },
        name: "plain.ts",
        depth: 2,
        kind: "file",
        expanded: false,
      },
    ]);
    notifyWorkerSourceChanges("p1", {
      project_id: "p1",
      workspace_id: "ws-1",
      workspace_kind: "worker",
      resync: false,
      changes: [{ root_id: "r1", path: "src/plain.ts", op: "write", origin: "agent", worker_id: "job-1", changed_at: "2026-01-01T00:00:00Z" }],
    });
    openSourceInFilesStage({
      request: {
        projectId: "p1",
        rootId: "r1",
        path: "src/plain.ts",
        absolutePath: "/repo/app/src/plain.ts",
        workspaceKey: "ws-1",
        intent: "permanent",
      },
      rootLabelFor: () => "app",
      navigate: () => {},
    });
    const openedAfterEvent = Object.values(projectFilesState("p1").byKey)[0]!;
    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={openedAfterEvent}
        roots={ROOTS}
      />
    ));
    expect(screen.queryByTestId("files-editor-worker-change-status")).toBeNull();
  });

  it("replaces stale buffer change and rename metadata atomically when a fresh authoritative tree row arrives for a retained tab", () => {
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        binding_job_id: "job-1",
        worker_label: "Worker 1",
        state: "ready",
        incarnation: "inc-1",
        changes_unavailable: false,
        roots: [{ id: "r1", label: "app", display_prefix: "" }],
      } as never,
    ]);

    // Retained open buffer carries stale renamed + renamedFrom metadata from before refresh.
    const retainedBuffer = {
      key: "ws-1:r1:src/a.ts",
      rootId: "r1",
      path: "src/a.ts",
      name: "a.ts",
      workspaceKey: "ws-1",
      jobId: "job-1",
      workerLabel: "Worker 1",
      incarnation: "inc-1",
      workerChange: "renamed" as const,
      workerRenamedFrom: "src/old.ts",
      workerChangeKnown: true,
      workerChangesUnavailable: false,
      loading: false,
      dirty: false,
      content: "baseline\n",
      savedContent: "baseline\n",
    } as never;

    // Before any live fact exists, fallback preserves the buffer's known metadata.
    const beforeRefresh = render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={retainedBuffer}
        roots={ROOTS}
      />
    ));
    const statusBefore = screen.getByTestId("files-editor-worker-change-status").textContent ?? "";
    expect(statusBefore).toContain("src/old.ts");
    beforeRefresh.unmount();

    // Fresh authoritative tree rows mark src/a.ts unchanged and src/b.ts changed.
    recordWorkerTreeRows("p1", [
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src/a.ts" },
        name: "a.ts",
        depth: 2,
        kind: "file",
        expanded: false,
      },
      {
        address: { workspace_key: "ws-1", root_id: "r1", path: "src/b.ts" },
        name: "b.ts",
        depth: 2,
        kind: "file",
        expanded: false,
        worker_change: "changed",
      },
    ]);

    // Retained tab adopts the fresh unchanged fact atomically, clearing both stale status and rename metadata.
    const afterRefresh = render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={retainedBuffer}
        roots={ROOTS}
      />
    ));
    const statusAfter = screen.getByTestId("files-editor-worker-change-status").textContent ?? "";
    expect(statusAfter).toContain("Not changed");
    expect(statusAfter).not.toContain("src/old.ts");
    afterRefresh.unmount();
  });

  it("does not show Copied in worker banner or editor toolbar when clipboard write fails", async () => {
    const buf = openWorkerBuffer({
      workerLabel: "Audit imports",
      workerDisplayPrefix: "@R2/",
    });
    copyToClipboard.mockRejectedValueOnce(new Error("clipboard denied"));
    const banner = render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={buf}
        roots={ROOTS}
      />
    ));
    const btn = screen.getByTestId("files-editor-worker-copy-path");
    fireEvent.click(btn);
    await waitFor(() => expect(copyToClipboard).toHaveBeenCalledOnce());
    await Promise.resolve();
    expect(btn.textContent).toBe("Copy path");
    banner.unmount();

    copyToClipboard.mockRejectedValueOnce(new Error("clipboard denied"));
    await createRoot(async (dispose) => {
      const menus = createEditorToolbarMenus({
        setToolbarMenu: vi.fn(),
        roots: () => ROOTS,
        buffer: () => buf,
        activeReaderHandle: () => undefined,
        activeEditorView: () => undefined,
      });
      menus.onCopy();
      await Promise.resolve();
      await Promise.resolve();
      expect(menus.copiedPath()).toBe(false);
      dispose();
    });
  });
});
