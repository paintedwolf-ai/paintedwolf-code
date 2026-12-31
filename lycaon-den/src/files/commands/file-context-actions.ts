import type { createFilesTabCommands } from "../tabs/files-tab-commands.ts";
import { navigateFromStatusChip, statusChipNavigationAvailable } from "../../chat/status/status-navigation-sink.ts";
import { outsideFileRow, refreshChatLocations } from "../source/chat-locations.ts";
import { reportSurfaceFailure } from "../../notices/surface-failure.ts";
import { isOutsideRoot, outsideHostPath, outsideRootId } from "../source/outside-namespace.ts";
import { rootOpenScope } from "../source/files-checkout-scope.ts";
import { fileOpenTarget } from "../source/file-open-target.ts";
import {
  formatWorkerCopyPath,
  workerWorkspaceDescriptor,
  workerWorkspaceLabel,
  workerWorkspaceRoot,
} from "../source/worker-workspaces.ts";
import type { createFilesEditorActions } from "../editor/files-editor-actions.ts";
import type { createFileMutationCommands } from "../commands/file-mutation-commands.ts";
import type { createFilesTreeReveal } from "../tree/files-tree-reveal.ts";
import { addToChat } from "../../chat/composer/add-to-chat.ts";
import { EditorView } from "@codemirror/view";
import { copyToClipboard } from "../../utils/clipboard.ts";
import { editorSymbolTarget, type EditorSymbolTarget } from "../editor/editor-symbol-target.ts";
import { getFilesEditorView } from "../editor/files-editor-host.ts";
import { type FilesTreeSelection } from "../tree/files-tree-context.ts";
import { promoteFilesBuffer, toggleFilesBufferPinned } from "../documents/project-files-buffers.ts";
import type { BufferOpenIntent } from "../documents/files-buffer-state.ts";
import { filesContextMenuItems, resolveFilesContextTarget, type FilesContextMenuActions } from "../commands/project-files-context-menu.ts";
import type { NewEntryKind } from "../commands/project-files-create.ts";
import { trashConfirmBody } from "../commands/project-files-lifecycle.ts";
import { absolutePathForBuffer, fileDisplayName } from "../components/project-files-model.ts";
import { setFilesStagePaneMode } from "../review/review-pane.ts";
import { rootWorktreeMenuItems } from "./root-worktree-menu.ts";
import { type ContextMenuAnchor, type ContextMenuItem } from "../../components/ContextMenu.tsx";
import { emphasizeSymbolRangeOnly } from "../../components/source/editor/codemirror-theme.ts";
import { isWorkerFileBuffer, isComposedBufferKind } from "../documents/project-files-buffer-kind.ts";
import type { FilesScope } from "../components/files-scope.ts";

type FileContextDependencies = Pick<FilesScope, "projectId" | "client" | "sourceSessionId" | "state" | "activeBuffer" |
  "filesRoots" | "copyAbsolutePathRef" | "copyRelativePathRef"> & Pick<ReturnType<typeof createFileMutationCommands>,
  "setMoveError" | "setMoveSource" | "duplicateEntry" | "setTrashConfirm"> & {
  resolveRootId: (rootId: string) => string | undefined;
  startTreeCreate: () => ((kind: NewEntryKind, rootId: string, dir: string) => void) | undefined;
  setRenaming: (target: { rootId: string; path: string; isDir: boolean }) => void;
  addPathToChat: FilesContextMenuActions["addToChat"];
  explainFileInReview: NonNullable<FilesContextMenuActions["explainFile"]>;
  collapseTreeAll: () => FilesContextMenuActions["collapseAllFolders"] | undefined;
  expandTreeAll: () => FilesContextMenuActions["expandAllFolders"] | undefined;
  requestCloseTab: FilesContextMenuActions["closeTab"];
  requestCloseFamily: ReturnType<typeof createFilesTabCommands>["requestCloseFamily"];
  openFilesList: () => void;
  onOpenInNewWindow: () => ((key?: string) => void | Promise<void>) | undefined;
  onOpenFileInNewWindow: () => ((rootId: string, path: string, title: string, fileId?: string) => void | Promise<void>) | undefined;
  openFile: (selection: FilesTreeSelection, intent: BufferOpenIntent) => void;
  runFileRevert: (rootId: string, path: string, origin: "tree" | "review") => Promise<void>;
  revealInTree: FilesContextMenuActions["revealInTree"];
  treeReveal: Pick<ReturnType<typeof createFilesTreeReveal>, "action">;
  activeInfoActions: () => { copyPath: () => void; copyRelativePath: () => void; addToChat: () => void } | null;
  editorContextActions: ReturnType<typeof createFilesEditorActions>["editorContextActions"];
  setCtxMenu: (menu: { anchor: ContextMenuAnchor; items: ContextMenuItem[] }) => void;
};

const OPEN_WINDOW_FAILED = {
  code: "files_open_window_failed",
  title: "Couldn’t open file in a new window",
  suggestedAction: "Try again from the file's menu.",
};

const HIDE_LOCATION_FAILED = {
  code: "files_location_hide_failed",
  title: "Couldn’t hide location",
  suggestedAction: "Try again from the location's menu.",
};

const ADD_TO_CHAT_FAILED = {
  code: "files_add_to_chat_failed",
  title: "Couldn’t add to chat",
  suggestedAction: "Try again from the file's menu.",
};

export function createFileContextActions(options: FileContextDependencies) {
  const bufferForKey = (key: string) => options.state().byKey[key];
  const moveToTrash: FilesContextMenuActions["moveToTrash"] = (rootId, path, name, isDir) =>
    options.setTrashConfirm({
      operationId: crypto.randomUUID(),
      sessionId: options.sourceSessionId(),
      rootId,
      path,
      name,
      isDir,
      body: trashConfirmBody(name, isDir),
    });

  const ctxActions = (
    capturedSymbolTarget: EditorSymbolTarget = {
      kind: "missing",
      reason: "whitespace",
    },
    capturedEditorView?: EditorView,
    capturedPosition?: number | null,
  ): FilesContextMenuActions => ({
    newFile: (rootId, dir) => {
      const rid = options.resolveRootId(rootId);
      if (!rid) return;
      options.startTreeCreate()?.("file", rid, dir);
    },
    newFolder: (rootId, dir) => {
      const rid = options.resolveRootId(rootId);
      if (!rid) return;
      options.startTreeCreate()?.("folder", rid, dir);
    },
    rename: (rootId, path, isDir) => options.setRenaming({ rootId, path, isDir }),
    moveTo: (rootId, path, isDir) => {
      options.setMoveError(null);
      options.setMoveSource({ rootId, path, isDir });
    },
    duplicate: (rootId, path, isDir) =>
      void options.duplicateEntry(rootId, path, isDir),
    moveToTrash,
    ...(statusChipNavigationAvailable() ? {
      manageLocationAccess: () => navigateFromStatusChip({ kind: "project-configuration", section: "approvals" }),
    } : {}),
    hideChatLocation: (locationId) => {
      const client = options.client();
      const projectId = options.projectId();
      if (!client) return;
      void client.updateSourceChatLocation(projectId, locationId, { hidden: true })
        .then(() => refreshChatLocations(projectId))
        .catch((error: unknown) => reportSurfaceFailure(HIDE_LOCATION_FAILED, error instanceof Error ? error.message : "The location could not be hidden.", projectId));
    },
    rootWorktreeItems: (rootId) => rootWorktreeMenuItems(options.projectId(), rootId),
    copyPath: (rootId, path) => options.copyAbsolutePathRef(rootId, path),
    copyRelativePath: (rootId, path) => options.copyRelativePathRef(rootId, path),
    copyWorkerPath: (workspaceKey, rootId, path) => {
      const pid = options.projectId();
      const desc = workerWorkspaceDescriptor(pid, workspaceKey);
      const wsRoot = workerWorkspaceRoot(pid, workspaceKey, rootId);
      const label = workerWorkspaceLabel(desc);
      void copyToClipboard(formatWorkerCopyPath(label, wsRoot?.display_prefix, path));
    },
    hasProjectRoot: (rootId) => options.filesRoots().some((r) => r.id === rootId),
    isWorkerTab: (bufferKey) => isWorkerFileBuffer(bufferForKey(bufferKey)),
    addToChat: (rootId, path, isDir) => void options.addPathToChat(rootId, path, isDir),
    explainFile: options.explainFileInReview,
    openInTarget: (target) => {
      const roots = options.filesRoots();
      const pid = options.projectId();
      const outside = outsideRootId(pid);
      if (target.surface === "tab") {
        const buffer = bufferForKey(target.bufferKey);
        return buffer ? fileOpenTarget(buffer, roots, undefined, outside, pid) : null;
      }
      if (target.surface === "editor" || target.surface === "gutter" || target.surface === "info-card" || target.surface === "image-viewer") {
        const buffer = options.activeBuffer();
        const view = buffer ? getFilesEditorView(pid, buffer.key) : null;
        const line = target.surface === "gutter" ? target.line ?? undefined
          : view ? view.state.doc.lineAt(view.state.selection.main.head).number : undefined;
        return buffer ? fileOpenTarget(buffer, roots, line, outside, pid) : null;
      }
      if (target.surface === "tree-background") {
        const root = roots[0];
        return root ? { absolutePath: root.path, ...rootOpenScope(pid, roots, root), entryKind: "folder" } : null;
      }
      if (target.surface !== "tree-row" && target.surface !== "breadcrumb" && target.surface !== "changed-file") return null;
      if (target.surface === "tree-row" && target.workspaceKey) return null;
      if (outside && target.rootId === outside) {
        return { absolutePath: outsideHostPath(target.path), projectId: pid, projectRoots: roots.map((r) => r.path),
          entryKind: "isDir" in target && target.isDir ? "folder" : "file",
          unavailable: "deleted" in target && target.deleted ? "This file is not present on disk." : undefined };
      }
      const root = roots.find((r) => r.id === target.rootId);
      if (!root) return null;
      return { absolutePath: absolutePathForBuffer(root.path, target.path), ...rootOpenScope(pid, roots, root),
        entryKind: "isDir" in target && target.isDir ? "folder" : "file",
        unavailable: "deleted" in target && target.deleted ? "This file is not present on disk." : undefined };
    },
    collapseAllFolders: (scope) => options.collapseTreeAll()?.(scope),
    expandAllFolders: (scope) => options.expandTreeAll()?.(scope),
    closeTab: (bufferKey) => options.requestCloseTab(bufferKey),
    closeOtherTabs: (bufferKey) =>
      options.requestCloseFamily("closeOthers", bufferKey),
    closeToTheRight: (bufferKey) =>
      options.requestCloseFamily("closeToTheRight", bufferKey),
    closeSavedTabs: () => options.requestCloseFamily("closeSaved", options.state().activeKey),
    closeAllTabs: () => options.requestCloseFamily("closeAll", options.state().activeKey),
    keepOpenTab: (bufferKey) =>
      promoteFilesBuffer(options.projectId(), bufferKey),
    tabIsPreview: (bufferKey) => Boolean(bufferForKey(bufferKey)?.preview),
    togglePinTab: (bufferKey) =>
      toggleFilesBufferPinned(options.projectId(), bufferKey),
    tabIsPinned: (bufferKey) => Boolean(bufferForKey(bufferKey)?.pinned),
    openFilesList: options.openFilesList,
    openInNewWindow: (bufferKey) => {
      void Promise.resolve(options.onOpenInNewWindow()?.(bufferKey)).catch((err) =>
        console.debug("[item-window] open file failed", err),
      );
    },
    ...(options.onOpenFileInNewWindow()
      ? {
          openFileInNewWindow: (rootId: string, path: string, title: string) => {
            const projectId = options.projectId();
            const row = outsideFileRow(projectId, outsideRootId(projectId), { rootId, path });
            const client = options.client();
            void (async () => {
              // The host opens a file outside the project by ID.
              const outside = row && client ? await client.openChatLocationFile(projectId, row.locationId, { path: row.path }) : undefined;
              await options.onOpenFileInNewWindow()?.(outside?.root_id ?? rootId, outside?.path ?? path, title, outside?.file_id);
            })().catch((err) => reportSurfaceFailure(OPEN_WINDOW_FAILED, err, projectId));
          },
        }
      : {}),
    renameTab: (bufferKey) => {
      const buf = bufferForKey(bufferKey);
      if (buf && !isWorkerFileBuffer(buf)) {
        options.setRenaming({ rootId: buf.rootId, path: buf.path, isDir: false });
      }
    },
    trashTab: (bufferKey) => {
      const buf = bufferForKey(bufferKey);
      if (!buf || isWorkerFileBuffer(buf)) return;
      moveToTrash(buf.rootId, buf.path, buf.name, false);
    },
    copyTabPath: (bufferKey) => {
      const buf = bufferForKey(bufferKey);
      if (!buf) return;
      if (buf.workspaceKey) {
        const pid = options.projectId();
        const desc = workerWorkspaceDescriptor(pid, buf.workspaceKey);
        const wsRoot = workerWorkspaceRoot(pid, buf.workspaceKey, buf.rootId);
        const label = buf.workerLabel?.trim() || workerWorkspaceLabel(desc);
        void copyToClipboard(formatWorkerCopyPath(label, buf.workerDisplayPrefix ?? wsRoot?.display_prefix, buf.path));
        return;
      }
      options.copyAbsolutePathRef(buf.rootId, buf.path);
    },
    copyTabRelativePath: (bufferKey) => {
      const buf = bufferForKey(bufferKey);
      if (buf) options.copyRelativePathRef(buf.rootId, buf.path);
    },
    showTabChanges: (bufferKey) => {
      const buf = bufferForKey(bufferKey);
      if (buf) setFilesStagePaneMode(options.projectId(), "review");
    },
    openFile: (rootId, path) => {
      const root = options.filesRoots().find((r) => r.id === rootId);
      options.openFile(
        {
          rootId,
          rootLabel: root?.label ?? "repo",
          path,
        },
        "permanent",
      );
    },
    revertChangedFile: (rootId, path, origin = "tree") => void options.runFileRevert(rootId, path, origin),
    addTabToChat: (bufferKey) => {
      const buf = bufferForKey(bufferKey);
      if (buf) void options.addPathToChat(buf.rootId, buf.path, false);
    },
    copyPathLine: (path, line) => {
      const buf = options.activeBuffer();
      const p = path.trim() || buf?.path || "";
      if (!p) return;
      const root = options.filesRoots().find((r) => r.id === buf?.rootId);
      if (!root) return;
      void copyToClipboard(`${absolutePathForBuffer(root.path, p)}:${line}`);
    },
    copyRelativePathLine: (path, line) => {
      const buf = options.activeBuffer();
      const p = path.trim() || buf?.path || "";
      if (!p) return;
      void copyToClipboard(`${p}:${line}`);
    },
    addPathLineToChat: (path, line) => {
      const buf = options.activeBuffer();
      const p = path.trim() || buf?.path || "";
      const rootId = buf?.rootId ?? "";
      if (!p || !rootId) return;
      void copyToClipboard(`${p}:${line}`);
      void options.addPathToChat(rootId, p, false);
    },
    revealInTree: options.revealInTree,
    tabRevealInTree: (key) => options.treeReveal.action(() => bufferForKey(key), options.revealInTree),
    editorRevealInTree: options.treeReveal.action(options.activeBuffer, options.revealInTree),
    infoCopyPath: () => options.activeInfoActions()?.copyPath(),
    infoCopyRelativePath: () => options.activeInfoActions()?.copyRelativePath(),
    infoAddToChat: () => options.activeInfoActions()?.addToChat(),
    ...options.editorContextActions(capturedSymbolTarget, capturedEditorView, capturedPosition),
  });

  const captureEditorSymbolTarget = (
    pointer?: { x: number; y: number },
    target?: EventTarget | null,
  ): { view: EditorView; target: EditorSymbolTarget; position: number | null } | null => {
    const buf = options.activeBuffer();
    if (!buf || isComposedBufferKind(buf.kind)) return null;
    const editorRoot = target instanceof Element
      ? target.closest<HTMLElement>(".cm-editor")
      : null;
    const view = editorRoot
      ? EditorView.findFromDOM(editorRoot)
      : getFilesEditorView(options.projectId(), buf.key);
    if (!view) return null;
    // A right-click leaves the caret where it was, so the document position
    // under the pointer is what the menu addresses.
    const position = pointer ? view.posAtCoords(pointer) : null;
    return {
      view,
      position,
      target: pointer
        ? editorSymbolTarget(view.state, { source: "pointer", position })
        : editorSymbolTarget(view.state, { source: "caret" }),
    };
  };

  const showCapturedSymbol = (
    captured: { view: EditorView; target: EditorSymbolTarget } | null,
  ) => {
    if (!captured || captured.target.kind !== "symbol") return;
    emphasizeSymbolRangeOnly(
      captured.view,
      captured.target.from,
      captured.target.to,
    );
  };

  const openContextMenu = (e: MouseEvent) => {
    if (e.defaultPrevented) return;
    const target = resolveFilesContextTarget(e.target);
    // macOS spells a secondary click either as button 2 or as Ctrl and the
    // primary button; only the keyboard menu key arrives without a pointer.
    const pointerDriven = e.button !== 0 || e.ctrlKey;
    const captured =
      target.surface === "editor"
        ? captureEditorSymbolTarget(pointerDriven ? { x: e.clientX, y: e.clientY } : undefined, e.target)
        : null;
    const items = filesContextMenuItems(
      target,
      ctxActions(captured?.target, captured?.view, captured?.position),
    );
    if (items === null) return;
    e.preventDefault();
    if (items.length === 0) return;
    showCapturedSymbol(captured);
    options.setCtxMenu({ anchor: { x: e.clientX, y: e.clientY }, items });
  };

  return { ctxActions, openContextMenu };
}

/** Path references and handoffs shared by menus, info cards, and summaries. */
export function createFilePathIntents(options: Pick<FilesScope, "projectId" | "filesRoots" | "rootLabelFor" | "activeBuffer"> & {
  openReviewRowFile: (rootId: string, path: string) => void;
}) {
  const copyAbsolutePathRef = (rootId: string, path: string) => {
    if (isOutsideRoot(options.projectId(), rootId)) {
      void copyToClipboard(outsideHostPath(path));
      return;
    }
    const root = options.filesRoots().find((r) => r.id === rootId);
    if (!root) return;
    void copyToClipboard(absolutePathForBuffer(root.path, path));
  };

  const copyRelativePathRef = (_rootId: string, path: string) => {
    void copyToClipboard(path);
  };

  const reportAddToChatFailure = (failure: unknown, projectId: string) => {
    reportSurfaceFailure(
      ADD_TO_CHAT_FAILED,
      failure instanceof Error
        ? failure.message
        : typeof failure === "string"
          ? failure
          : "The file could not be added to chat.",
      projectId,
    );
  };

  const stagePathToChat = async (
    rootId: string,
    path: string,
    isDir: boolean,
    nameOverride?: string,
  ): Promise<void> => {
    const projectId = options.projectId();
    const name =
      nameOverride?.trim() ||
      (path === "." || path === ""
        ? options.rootLabelFor(rootId)
        : fileDisplayName(path));
    try {
      const result = isDir
        ? await addToChat({
            kind: "path-folder",
            projectId,
            rootId,
            path,
            name,
          })
        : await addToChat(
            {
              kind: "path-file",
              projectId,
              rootId,
              path,
              name,
            },
            { roots: options.filesRoots() },
          );
      if (!result.ok && !result.canceled) {
        reportAddToChatFailure(result.reason, projectId);
      }
    } catch (error) {
      reportAddToChatFailure(error, projectId);
    }
  };

  const addPathToChat = (rootId: string, path: string, isDir: boolean) =>
    stagePathToChat(rootId, path, isDir);

  const explainFileInReview = (rootId: string, path: string) => {
    options.openReviewRowFile(rootId, path);
    setFilesStagePaneMode(options.projectId(), "review");
  };

  const activeInfoActions = () => {
    const buf = options.activeBuffer();
    if (!buf) return null;
    const absRoot = options.filesRoots().find((r) => r.id === buf.rootId);
    const abs = absRoot
      ? absolutePathForBuffer(absRoot.path, buf.path)
      : undefined;
    return {
      copyPath: () => {
        if (abs) {
          void copyToClipboard(abs);
        }
      },
      copyRelativePath: () => void copyToClipboard(buf.path),
      addToChat: () => {
        const rootId = buf.rootId.trim();
        if (!rootId) return;
        void stagePathToChat(rootId, buf.path, false, buf.name);
      },
    };
  };

  return { copyAbsolutePathRef, copyRelativePathRef, addPathToChat, explainFileInReview, activeInfoActions };
}
