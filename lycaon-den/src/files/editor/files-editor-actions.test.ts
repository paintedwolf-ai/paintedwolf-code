// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { filesControllerFixture } from "../../test/files-controller-fixture.ts";

const mockAddEditorSelectionToChat = vi.hoisted(() => vi.fn(async () => true));
const mockBeginRenameCard = vi.hoisted(() => vi.fn(async () => {}));
const mockRunSelectionVerbAction = vi.hoisted(() => vi.fn(async () => {}));
const mockResolveScopeForView = vi.hoisted(() => vi.fn(async () => ({ startLine: 1, endLine: 1 })));
const mockEmphasizeScopePreview = vi.hoisted(() => vi.fn());

vi.mock("./files-selection-to-chat.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./files-selection-to-chat.ts")>();
  return { ...actual, addEditorSelectionToChat: mockAddEditorSelectionToChat };
});
vi.mock("../../components/source/inline-edit/run-editor-action.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../components/source/inline-edit/run-editor-action.ts")>();
  return {
    ...actual,
    beginRenameCard: mockBeginRenameCard,
    runSelectionVerbAction: mockRunSelectionVerbAction,
    resolveScopeForView: mockResolveScopeForView,
  };
});
vi.mock("../../components/source/editor/codemirror-theme.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../components/source/editor/codemirror-theme.ts")>();
  return { ...actual, emphasizeScopePreview: mockEmphasizeScopePreview };
});

import { createFilesEditorActions } from "./files-editor-actions.ts";
import { filesContextMenuItems, type FilesContextMenuActions } from "../commands/project-files-context-menu.ts";
import { clearOutsideRoot, recordOutsideRoot } from "../source/outside-namespace.ts";
import { publishProjectFolders } from "../source/project-checkout-test-fixture.ts";
import { seedStockFrame } from "../../contributions/stock-frame-test.ts";
import { resetContributionStoreForTest } from "../../contributions/contribution-store.ts";
import { invokeCommand, resetDispatcherForTests } from "../../shortcuts/dispatcher.ts";
import { bindFilesCommands } from "../commands/files-command-bindings.ts";
import { createAppStore } from "../../store/app-state.ts";
import {
  completeFilesEditorAttach,
  destroyFilesEditor,
  resetFilesEditorHostForTests,
} from "./files-editor-host.ts";
import type { FileBuffer, ProjectFilesState } from "../documents/files-buffer-state.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";

const disposers: Array<() => void> = [];

afterEach(() => {
  disposers.splice(0).forEach((dispose) => dispose());
  resetFilesEditorHostForTests();
  resetProjectFilesForTests();
  resetDispatcherForTests();
  resetContributionStoreForTest();
  clearOutsideRoot("proj-editor-actions");
  vi.clearAllMocks();
});

function makeBuffer(key: string, path: string): FileBuffer {
  return {
    key,
    kind: "text",
    rootId: "root",
    rootLabel: "Root",
    path,
    name: path.split("/").pop() ?? path,
    content: "const target = 1;\n",
    draft: "const target = 1;\n",
    dirty: false,
    preview: false,
    pinned: false,
    loading: false,
    error: null,
    baseSha256: "sha",
    documentId: `doc-${key}`,
  } as unknown as FileBuffer;
}

function setupActionsFixture(opts?: { attachView?: boolean }) {
  const f = filesControllerFixture("proj-editor-actions");
  publishProjectFolders(f.projectId, "root");
  const [currentProjectId, setCurrentProjectId] = createSignal(f.projectId);
  const bufA = makeBuffer("root:src/a.ts", "src/a.ts");
  const bufB = makeBuffer("root:src/b.ts", "src/b.ts");
  const [active, setActive] = createSignal<FileBuffer | null>(bufA);
  const copyAbsolutePathRef = vi.fn();
  const copyRelativePathRef = vi.fn();
  const runGoToDefinition = vi.fn();
  const setSaveError = vi.fn();

  const hostA = document.createElement("div");
  document.body.appendChild(hostA);
  let viewA: EditorView | undefined;
  if (opts?.attachView !== false) {
    viewA = new EditorView({
      parent: hostA,
      state: EditorState.create({ doc: "const alpha = 1;\n", selection: { anchor: 6, head: 11 } }),
    });
    completeFilesEditorAttach({
      projectId: f.projectId,
      key: bufA.key,
      path: bufA.path,
      view: viewA,
      handlers: {},
      host: hostA,
    });
  }
  disposers.push(() => {
    viewA?.destroy();
    hostA.remove();
  });

  let disposeOwner!: () => void;
  const actions = createRoot((dispose) => {
    disposeOwner = dispose;
    disposers.push(dispose);
    return createFilesEditorActions({
      projectId: currentProjectId,
      sessionId: () => "session-1",
      client: () => f.client,
      activeBuffer: active,
      state: () =>
        ({
          activeKey: active()?.key ?? null,
          byKey: { [bufA.key]: bufA, [bufB.key]: bufB },
          order: [bufA.key, bufB.key],
        }) as unknown as ProjectFilesState,
      filesRoots: f.scope.filesRoots,
      versionForBuffer: () => null,
      editorPaneEl: () => hostA,
      ensureCleanDiskForEditorAction: async () => "proceed",
      setSaveError,
      copyAbsolutePathRef,
      copyRelativePathRef,
      runGoToDefinition,
    });
  });

  const symbolTarget = {
    kind: "symbol" as const,
    symbol: "alpha",
    from: 6,
    to: 11,
    source: "pointer" as const,
  };

  return {
    projectId: f.projectId,
    setCurrentProjectId,
    disposeOwner,
    bufA,
    bufB,
    viewA,
    setActive,
    actions,
    symbolTarget,
    copyAbsolutePathRef,
    copyRelativePathRef,
    runGoToDefinition,
    setSaveError,
    client: f.client,
  };
}

describe("editor context menu origin lifetime", () => {
  it("executes captured menu callbacks normally while the origin buffer and editor remain live", () => {
    const f = setupActionsFixture();
    const menuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);

    menuActions.editorCopyPath?.();
    menuActions.editorCopyRelativePath?.();
    menuActions.editorSymbol?.goToDefinition();

    expect(f.copyAbsolutePathRef).toHaveBeenCalledExactlyOnceWith("root", "src/a.ts");
    expect(f.copyRelativePathRef).toHaveBeenCalledExactlyOnceWith("root", "src/a.ts");
    expect(f.runGoToDefinition).toHaveBeenCalledExactlyOnceWith(6);
  });

  it("drops stale menu callbacks after switching to another active buffer", () => {
    const f = setupActionsFixture();
    const menuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);

    f.setActive(f.bufB);
    flush();

    menuActions.editorCopyPath?.();
    menuActions.editorCopyRelativePath?.();
    menuActions.editorSymbol?.goToDefinition();

    expect(f.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f.copyRelativePathRef).not.toHaveBeenCalled();
    expect(f.runGoToDefinition).not.toHaveBeenCalled();
  });

  it("drops stale menu callbacks when the origin buffer key is revisited after an intervening switch", () => {
    const f = setupActionsFixture();
    const menuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);

    f.setActive(f.bufB);
    flush();
    f.setActive(f.bufA);
    flush();

    menuActions.editorCopyPath?.();
    menuActions.editorCopyRelativePath?.();
    menuActions.editorSymbol?.goToDefinition();

    expect(f.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f.copyRelativePathRef).not.toHaveBeenCalled();
    expect(f.runGoToDefinition).not.toHaveBeenCalled();
  });

  it("drops stale menu callbacks after the captured editor is disposed", () => {
    const f = setupActionsFixture();
    const menuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);

    destroyFilesEditor(f.projectId, f.bufA.key);

    menuActions.editorCopyPath?.();
    menuActions.editorCopyRelativePath?.();
    menuActions.editorSymbol?.goToDefinition();

    expect(f.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f.copyRelativePathRef).not.toHaveBeenCalled();
    expect(f.runGoToDefinition).not.toHaveBeenCalled();
  });

  it("drops stale menu callbacks when switching projects even with an identical buffer key", () => {
    const f = setupActionsFixture({ attachView: false });
    const menuActions = f.actions.editorContextActions(f.symbolTarget, undefined, 6);

    f.setCurrentProjectId("proj-other");
    flush();

    menuActions.editorCopyPath?.();
    menuActions.editorCopyRelativePath?.();
    menuActions.editorSymbol?.goToDefinition();

    expect(f.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f.copyRelativePathRef).not.toHaveBeenCalled();
    expect(f.runGoToDefinition).not.toHaveBeenCalled();
  });

  it("drops stale menu callbacks after scope disposal even without a captured editor view", () => {
    const f = setupActionsFixture({ attachView: false });
    const menuActions = f.actions.editorContextActions(f.symbolTarget, undefined, 6);

    f.disposeOwner();

    menuActions.editorCopyPath?.();
    menuActions.editorCopyRelativePath?.();
    menuActions.editorSymbol?.goToDefinition();

    expect(f.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f.copyRelativePathRef).not.toHaveBeenCalled();
    expect(f.runGoToDefinition).not.toHaveBeenCalled();
  });

  it("executes secondary and secret menu callbacks when live and suppresses their effects after buffer switch or DOM disconnect", async () => {
    const f = setupActionsFixture();
    const menuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);

    expect(menuActions.editorAddSelectionToChat).toBeTypeOf("function");
    expect(menuActions.editorSymbol?.rename).toBeTypeOf("function");
    expect(menuActions.editorSelectionVerb).toBeTypeOf("function");
    expect(menuActions.editorEmphasizeScope).toBeTypeOf("function");
    expect(menuActions.editorSecret?.markSelection).toBeTypeOf("function");

    // 1. Live invocations trigger each callback's own observable effect.
    menuActions.editorAddSelectionToChat!();
    menuActions.editorSymbol!.rename!();
    menuActions.editorSelectionVerb!("explain");
    menuActions.editorEmphasizeScope!();
    menuActions.editorSecret!.markSelection!();

    await vi.waitFor(() => expect(mockEmphasizeScopePreview).toHaveBeenCalledTimes(1));
    expect(mockAddEditorSelectionToChat).toHaveBeenCalledTimes(1);
    expect(mockBeginRenameCard).toHaveBeenCalledTimes(1);
    expect(mockRunSelectionVerbAction).toHaveBeenCalledTimes(1);
    expect(mockResolveScopeForView).toHaveBeenCalledTimes(1);
    expect(f.actions.markSecretTarget()).toMatchObject({ path: "src/a.ts", line: 1 });

    // 2. After switching to another buffer, every stale callback suppresses its own effect.
    vi.clearAllMocks();
    f.actions.setMarkSecretTarget(null);
    f.setActive(f.bufB);
    flush();

    menuActions.editorAddSelectionToChat!();
    menuActions.editorSymbol!.rename!();
    menuActions.editorSelectionVerb!("explain");
    menuActions.editorEmphasizeScope!();
    menuActions.editorSecret!.markSelection!();

    expect(mockAddEditorSelectionToChat).not.toHaveBeenCalled();
    expect(mockBeginRenameCard).not.toHaveBeenCalled();
    expect(mockRunSelectionVerbAction).not.toHaveBeenCalled();
    expect(mockResolveScopeForView).not.toHaveBeenCalled();
    expect(mockEmphasizeScopePreview).not.toHaveBeenCalled();
    expect(f.actions.markSecretTarget()).toBeNull();

    // 3. Actually disconnecting the origin editor's DOM node suppresses every captured callback.
    vi.clearAllMocks();
    const f2 = setupActionsFixture();
    const menuActions2 = f2.actions.editorContextActions(f2.symbolTarget, f2.viewA, 6);
    expect(f2.viewA!.dom.isConnected).toBe(true);
    f2.viewA!.dom.parentElement!.remove();
    expect(f2.viewA!.dom.isConnected).toBe(false);

    menuActions2.editorCopyPath!();
    menuActions2.editorCopyRelativePath!();
    menuActions2.editorSymbol!.goToDefinition();
    menuActions2.editorAddSelectionToChat!();
    menuActions2.editorSymbol!.rename!();
    menuActions2.editorSelectionVerb!("explain");
    menuActions2.editorEmphasizeScope!();
    menuActions2.editorSecret!.markSelection!();

    expect(f2.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f2.copyRelativePathRef).not.toHaveBeenCalled();
    expect(f2.runGoToDefinition).not.toHaveBeenCalled();
    expect(mockAddEditorSelectionToChat).not.toHaveBeenCalled();
    expect(mockBeginRenameCard).not.toHaveBeenCalled();
    expect(mockRunSelectionVerbAction).not.toHaveBeenCalled();
    expect(mockResolveScopeForView).not.toHaveBeenCalled();
    expect(mockEmphasizeScopePreview).not.toHaveBeenCalled();
    expect(f2.actions.markSecretTarget()).toBeNull();
  });

  it("rechecks origin liveness after awaiting scope resolution before emphasizing preview", async () => {
    // 1. Invalidate origin while resolveScopeForView is pending -> release -> no preview.
    let resolveStale!: (scope: { startLine: number; endLine: number }) => void;
    const pendingStale = new Promise<{ startLine: number; endLine: number }>((resolve) => {
      resolveStale = resolve;
    });
    mockResolveScopeForView.mockImplementationOnce(() => pendingStale);

    const staleFixture = setupActionsFixture();
    const staleMenu = staleFixture.actions.editorContextActions(staleFixture.symbolTarget, staleFixture.viewA, 6);
    staleMenu.editorEmphasizeScope!();
    await vi.waitFor(() => expect(mockResolveScopeForView).toHaveBeenCalledTimes(1));

    staleFixture.setActive(staleFixture.bufB);
    flush();

    resolveStale({ startLine: 1, endLine: 1 });
    await pendingStale;
    await new Promise<void>((resolve) => queueMicrotask(resolve));
    expect(mockEmphasizeScopePreview).not.toHaveBeenCalled();

    // 2. Control: origin remains live across the same deferred resolution -> preview runs.
    vi.clearAllMocks();
    let resolveLive!: (scope: { startLine: number; endLine: number }) => void;
    const pendingLive = new Promise<{ startLine: number; endLine: number }>((resolve) => {
      resolveLive = resolve;
    });
    mockResolveScopeForView.mockImplementationOnce(() => pendingLive);

    const liveFixture = setupActionsFixture();
    const liveMenu = liveFixture.actions.editorContextActions(liveFixture.symbolTarget, liveFixture.viewA, 6);
    liveMenu.editorEmphasizeScope!();
    await vi.waitFor(() => expect(mockResolveScopeForView).toHaveBeenCalledTimes(1));

    resolveLive({ startLine: 1, endLine: 1 });
    await pendingLive;
    await vi.waitFor(() =>
      expect(mockEmphasizeScopePreview).toHaveBeenCalledExactlyOnceWith(liveFixture.viewA, 1, 1),
    );
  });
});

describe("outside tab editor actions", () => {
  it("omits selection actions, inline edit, and rename on outside tabs while keeping normal tabs complete", () => {
    seedStockFrame();
    const f = setupActionsFixture();
    const outsideBuf = {
      ...makeBuffer("outside:tmp/notes.ts", "tmp/notes.ts"),
      rootId: "outside-root",
      rootLabel: "Outside project",
      fileId: "file-outside-1",
    } as unknown as FileBuffer;
    recordOutsideRoot(f.projectId, "outside-root");

    const editableEl = document.createElement("div");
    editableEl.setAttribute("contenteditable", "true");
    document.body.appendChild(editableEl);
    disposers.push(() => editableEl.remove());

    const baseMenuActions = {
      openFile: vi.fn(),
      openInNewWindow: vi.fn(),
      newFile: vi.fn(),
      newFolder: vi.fn(),
      rename: vi.fn(),
      moveTo: vi.fn(),
      duplicate: vi.fn(),
      moveToTrash: vi.fn(),
      copyPath: vi.fn(),
      copyRelativePath: vi.fn(),
      addToChat: vi.fn(),
      openTab: vi.fn(),
      closeTab: vi.fn(),
      closeOtherTabs: vi.fn(),
      closeTabsToRight: vi.fn(),
      closeAllTabs: vi.fn(),
      togglePinTab: vi.fn(),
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
    } as unknown as FilesContextMenuActions;

    const editorTarget = {
      surface: "editor" as const,
      hasSelection: true,
      textEdit: {
        kind: "editable" as const,
        snapshot: { el: editableEl, start: 0, end: 5, range: null, readOnly: false },
      },
    };

    // Normal tab offers selection actions, inline edit, and rename.
    const normalMenuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);
    expect(normalMenuActions.editorSelectionVerb).toBeTypeOf("function");
    expect(normalMenuActions.editorSymbol.rename).toBeTypeOf("function");
    const normalItems = filesContextMenuItems(editorTarget, { ...baseMenuActions, ...normalMenuActions })!;
    expect(normalItems.find((i) => i.testId === "files-ctx-editor-rename")).toBeDefined();
    expect(normalItems.find((i) => i.testId === "files-ctx-editor-inline-edit")).toBeDefined();
    expect(normalItems.find((i) => i.testId === "files-ctx-editor-ask")).toBeDefined();

    // Outside tab omits selection actions, inline edit, and rename, while keeping allowed actions.
    f.setActive(outsideBuf);
    flush();
    const outsideMenuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);
    expect(outsideMenuActions.editorSelectionVerb).toBeUndefined();
    expect(outsideMenuActions.editorSymbol.rename).toBeUndefined();
    const outsideItems = filesContextMenuItems(editorTarget, { ...baseMenuActions, ...outsideMenuActions })!;
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-rename")).toBeUndefined();
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-inline-edit")).toBeUndefined();
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-ask")).toBeUndefined();

    // Still offered on outside tabs: copy, copy path, go to definition, secret actions, add selection to chat.
    expect(outsideItems.find((i) => i.label === "Copy")).toBeDefined();
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-copy-path")).toBeDefined();
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-copy-relative-path")).toBeDefined();
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-go-to-definition")).toBeDefined();
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-mark-secret")).toBeDefined();
    expect(outsideItems.find((i) => i.testId === "files-ctx-editor-add-to-chat")).toBeDefined();
  });

  it("does nothing on inline edit and rename shortcuts for an outside tab without requests or checkout errors", () => {
    const f = setupActionsFixture();
    const outsideBuf = {
      ...makeBuffer("outside:tmp/notes.ts", "tmp/notes.ts"),
      rootId: "outside-root",
      rootLabel: "Outside project",
      fileId: "file-outside-1",
    } as unknown as FileBuffer;
    recordOutsideRoot(f.projectId, "outside-root");
    f.setActive(outsideBuf);
    flush();

    const getSourceSpy = vi.fn();
    f.client.getProjectSource = getSourceSpy as never;

    createRoot((dispose) => {
      disposers.push(dispose);
      bindFilesCommands({
        scope: {
          projectId: () => f.projectId,
          client: () => f.client,
          sourceSessionId: () => "session-1",
          activeBuffer: () => outsideBuf,
          state: () => ({ activeKey: outsideBuf.key, byKey: { [outsideBuf.key]: outsideBuf }, order: [outsideBuf.key] }) as unknown as ProjectFilesState,
          aimedKey: () => outsideBuf.key,
          versionForBuffer: () => null,
          setSaveError: f.setSaveError,
        },
        appStore: createAppStore(),
        tree: () => ({ startCreate: vi.fn(), collapseAll: vi.fn(), expandAll: vi.fn(), confirmChange: vi.fn(), revealPath: vi.fn() }),
        createTargetDir: () => ({ rootId: "outside-root", dir: "." }),
        showFilesTree: vi.fn(),
        toggleFilesTree: vi.fn(),
        onCloseTabIdle: vi.fn(),
        treeReveal: { unavailable: () => null },
        revealInTree: vi.fn(),
        editorPaneEl: () => undefined,
        readerHandles: new Map(),
        tabs: { moveTab: vi.fn(), cycleTab: vi.fn(), restoreJumpEntry: vi.fn(), openFilesList: vi.fn(), reopenClosedTab: vi.fn() },
        requestCloseTab: vi.fn(),
        documents: { performSave: vi.fn(async () => true), toggleLineEndings: vi.fn() },
        versions: { returnToCurrent: vi.fn(), stepVersion: vi.fn() },
        restoration: { runSelectedVersionRestore: vi.fn(async () => {}), runFileRevert: vi.fn(async () => {}), runEditorHunkReject: vi.fn(async () => {}) },
        editorActions: f.actions,
        runSourceHistory: vi.fn(async () => {}),
        runGoToDefinition: f.runGoToDefinition,
      });
    });
    flush();

    expect(f.actions.buildEditorActionContext()).toBeNull();
    expect(invokeCommand("editor.inlineEdit")).toBe("ran");
    expect(invokeCommand("editor.renameSymbol")).toBe("ran");

    expect(mockBeginRenameCard).not.toHaveBeenCalled();
    expect(mockResolveScopeForView).not.toHaveBeenCalled();
    expect(mockRunSelectionVerbAction).not.toHaveBeenCalled();
    expect(getSourceSpy).not.toHaveBeenCalled();
    expect(f.setSaveError).not.toHaveBeenCalled();
  });
});
