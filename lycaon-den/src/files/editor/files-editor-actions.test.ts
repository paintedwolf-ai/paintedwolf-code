// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { filesControllerFixture } from "../../test/files-controller-fixture.ts";
import { createFilesEditorActions } from "./files-editor-actions.ts";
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
  const [currentProjectId, setCurrentProjectId] = createSignal(f.projectId);
  const bufA = makeBuffer("root:src/a.ts", "src/a.ts");
  const bufB = makeBuffer("root:src/b.ts", "src/b.ts");
  const [active, setActive] = createSignal<FileBuffer | null>(bufA);
  const copyAbsolutePathRef = vi.fn();
  const copyRelativePathRef = vi.fn();
  const runGoToDefinition = vi.fn();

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
      setSaveError: vi.fn(),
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

  it("drops stale secondary and secret menu callbacks after buffer switch or DOM disconnect", async () => {
    const f = setupActionsFixture();
    const menuActions = f.actions.editorContextActions(f.symbolTarget, f.viewA, 6);

    // Live markSelection opens the dialog; stale invocation after switching buffers does not.
    expect(menuActions.editorSecret?.markSelection).toBeTypeOf("function");

    f.setActive(f.bufB);
    flush();

    menuActions.editorAddSelectionToChat?.();
    menuActions.editorSymbol?.rename();
    menuActions.editorSelectionVerb?.("explain");
    menuActions.editorEmphasizeScope?.();
    menuActions.editorSecret?.markSelection?.();
    await Promise.resolve();

    expect(f.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f.runGoToDefinition).not.toHaveBeenCalled();

    // Disconnecting the origin editor's DOM node invalidates captured callbacks even without a buffer switch.
    const f2 = setupActionsFixture();
    const menuActions2 = f2.actions.editorContextActions(f2.symbolTarget, f2.viewA, 6);
    f2.viewA!.dom.parentElement?.remove();

    menuActions2.editorCopyPath?.();
    menuActions2.editorCopyRelativePath?.();
    menuActions2.editorAddSelectionToChat?.();
    menuActions2.editorSymbol?.rename();
    menuActions2.editorSymbol?.goToDefinition();
    menuActions2.editorSelectionVerb?.("explain");
    menuActions2.editorEmphasizeScope?.();
    menuActions2.editorSecret?.markSelection?.();

    expect(f2.copyAbsolutePathRef).not.toHaveBeenCalled();
    expect(f2.copyRelativePathRef).not.toHaveBeenCalled();
    expect(f2.runGoToDefinition).not.toHaveBeenCalled();
  });
});
