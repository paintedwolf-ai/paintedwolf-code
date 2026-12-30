import { reportSurfaceFailure } from "../../notices/surface-failure.ts";
import { recoverPickRefusal } from "../../components/git/git-worktree-inspection.ts";
import type { ProjectFilesViewProps } from "../components/project-files-view-props.ts";
import { chatLocation, chatLocationsStatus, locationRowPath, treeAddress } from "../source/chat-locations.ts";
import { isOutsideRoot, OUTSIDE_ROOT_LABEL, outsideRootId } from "../source/outside-namespace.ts";
import { createFileContextActions, createFilePathIntents } from "../commands/file-context-actions.ts";
import { createFilesSelection } from "../tree/files-selection.ts";
import { createFilesTabCommands } from "../tabs/files-tab-commands.ts";
import { createFilesEditorActions } from "../editor/files-editor-actions.ts";
import { createFileRestoration } from "../history/file-restoration-commands.ts";
import { createFileConfirmations } from "../commands/file-confirmations.ts";
import { createFileMutationCommands } from "../commands/file-mutation-commands.ts";
import { createSourceHistoryCommands } from "../history/project-files-history.ts";
import { createFilesTreeReveal } from "../tree/files-tree-reveal.ts";
import { beginSourceNavigation } from "../../platform/navigation/source-navigation-intent.ts";
import { createEffect, createSignal, onCleanup, untrack } from "solid-js";
import type { SourceChange } from "../../api/types.ts";
import { useResidentLive } from "../../ui/resident-activity.ts";
import { type ContextMenuAnchor, type ContextMenuItem } from "../../components/ContextMenu.tsx";
import { recordInventoryOpen } from "../tree/file-inventory.ts";
import { createFilesWorkspace } from "../source/files-workspace.ts";
import {
  activeProjectWorktreeIds,
  checkoutWriteTargetFor,
  UNKNOWN_CHECKOUT_WRITE_ERROR,
} from "../source/files-checkout-scope.ts";
import type { FilesScope } from "../components/files-scope.ts";
import { type FilesTreeHandle, type FilesTreeSelection } from "../tree/files-tree-context.ts";
import { dirtyFilesBuffersUnderPath, openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { type BufferOpenIntent } from "../documents/files-buffer-state.ts";
import { filesContextMenuItems, type FilesContextTarget } from "../commands/project-files-context-menu.ts";
import type { NewEntryKind } from "../commands/project-files-create.ts";
import { pushProjectJump } from "../components/project-files-jump-bridge.ts";
import { type DirtyGuardResult } from "../commands/project-files-lifecycle.ts";
import { fileDisplayName, type FileBufferKey } from "../components/project-files-model.ts";
import { onProjectFilesRevealRequest, takeProjectFilesRevealRequest } from "../tree/project-files-reveal.ts";
import { workerWorkspacesForProject } from "../source/worker-workspaces.ts";
import { setFilesStagePaneMode } from "../review/review-pane.ts";
import { deletedPathsInScope } from "../tree/scope-resolution.ts";

type TreeInteraction = {
  props: Pick<ProjectFilesViewProps, "projectId" | "document" | "onOpenInNewWindow" | "onOpenFileInNewWindow">;
  scope: Pick<FilesScope, "projectId" | "client" | "sourceSessionId" | "state" | "activeBuffer" |
    "filesRoots" | "rootLabelFor" | "lifecycleHooks" | "copyAbsolutePathRef" | "copyRelativePathRef">;
  directoryEntries: ReturnType<typeof createFilesWorkspace>["directoryEntries"];
  confirmDirectoryChange: ReturnType<typeof createFilesWorkspace>["confirmDirectoryChange"];
  observeDirectory: ReturnType<typeof createFilesWorkspace>["observeDirectory"];
  workspaceSettled: () => boolean;
  filesWorkspaceId: () => string;
  mountedTreeWorkspace: () => string;
  scopeMarksVersion: () => number;
  stageEl: () => HTMLDivElement | undefined;
  showFilesTree: () => void;
  setDeleteGuard: ReturnType<typeof createFileConfirmations>["setDeleteGuard"];
  requestCloseTab: ReturnType<typeof createFileConfirmations>["requestCloseTab"];
  requestCloseFamily: ReturnType<typeof createFilesTabCommands>["requestCloseFamily"];
  openFilesList: () => void;
  editorContextActions: ReturnType<typeof createFilesEditorActions>["editorContextActions"];
  openReviewRowFile: Parameters<typeof createFilePathIntents>[0]["openReviewRowFile"];
  runFileRevert: ReturnType<typeof createFileRestoration>["runFileRevert"];
};

export function createFilesTreeInteraction(options: TreeInteraction) {
  const { props, scope, directoryEntries, confirmDirectoryChange, observeDirectory,
    workspaceSettled, filesWorkspaceId, mountedTreeWorkspace, scopeMarksVersion,
    stageEl, showFilesTree, setDeleteGuard, requestCloseTab, requestCloseFamily,
    openFilesList, editorContextActions, openReviewRowFile, runFileRevert } = options;
  const { client, sourceSessionId, state, filesRoots } = scope;
  const [ctxMenu, setCtxMenu] = createSignal<{
    anchor: ContextMenuAnchor;
    items: ContextMenuItem[];
  } | null>(null);
  let observedActiveOrigin = false;
  createEffect(() => `${scope.projectId()}\0${scope.activeBuffer()?.key ?? ""}`, () => {
    if (observedActiveOrigin) setCtxMenu(null);
    observedActiveOrigin = true;
  });
  const { selectedEntry, setSelectedEntry, selectedProjectRoot, selectedFolder } = createFilesSelection(scope);
  const [renaming, setRenaming] = createSignal<{
    rootId: string;
    path: string;
    isDir: boolean;
  } | null>(null);
  const mutations = createFileMutationCommands({
      ...scope, directoryEntries,
      noteLifecycleChange: (label) => noteLifecycleChange(label),
      reportHistoryFailure: (error) => sourceHistory.reportHistoryFailure(error),
    });
  const { trashConfirm, setTrashConfirm, setMoveSource, setMoveError, duplicateEntry, commitRename, onMovePath } = mutations;
  const sourceHistory = createSourceHistoryCommands(scope);
  const { noteLifecycleChange, runSourceHistory } = sourceHistory;
  let tree: FilesTreeHandle | undefined;
  const applyPendingTreeReveal = (checkouts = state().rootCheckouts) => {
    if (!tree) return;
    const req = takeProjectFilesRevealRequest(props.projectId, (candidate) => {
      if (!candidate.worktreeId) return true;
      const checkout = checkouts[candidate.rootId.trim()];
      return Boolean(checkout && checkout.worktreeId === candidate.worktreeId);
    });
    if (req) revealInTree(req.rootId, req.path, req.isDir, req.workspaceKey);
  };
  onCleanup(onProjectFilesRevealRequest(applyPendingTreeReveal));
  createEffect(() => ({
    workers: workerWorkspacesForProject(props.projectId),
    workspace: filesWorkspaceId(),
    checkouts: state().rootCheckouts,
  }), ({ checkouts }) => untrack(() => applyPendingTreeReveal(checkouts)));
  const browse = async (rootId: string, dir: string) => {
    const c = client();
    if (!c) throw new Error("Sidecar is not connected.");
    return recoverPickRefusal("read", { projectId: props.projectId, worktreeIds: activeProjectWorktreeIds(props.projectId) }, (wt) => wt
      ? c.browseProjectSource(props.projectId, { rootId, dir }, sourceSessionId(), wt)
      : c.browseProjectSource(props.projectId, { rootId, dir }, sourceSessionId()));
  };

  const treeReveal = createFilesTreeReveal({
    projectId: props.projectId,
    workspaceId: filesWorkspaceId,
    available: () => props.document == null && client() != null,
    rootIds: () => filesRoots().map((root) => root.id),
    buffers: () => Object.values(state().byKey),
    deletedPaths: (rootId) => {
      void scopeMarksVersion();
      return deletedPathsInScope(props.projectId, rootId);
    },
    outsideAddress: (rootId, path) => {
      const outside = outsideRootId(props.projectId);
      if (!outside || rootId !== outside) return undefined;
      const address = treeAddress(props.projectId, outside, rootId, path);
      const location = address && chatLocation(props.projectId, address.rootId);
      return { available: location?.available ?? false };
    },
    browse,
  });

  const lifecycleHooks = () => ({
    guardDirtyUnderPath: async (
      rootId: string,
      path: string,
    ): Promise<DirtyGuardResult> => {
      const dirty = dirtyFilesBuffersUnderPath(props.projectId, rootId, path);
      if (dirty.length === 0) return "proceed";
      return new Promise((resolve) => {
        setDeleteGuard({ rootId, path, resolve });
      });
    },
    confirmChange: (change: SourceChange) => {
      confirmDirectoryChange(change);
      tree?.confirmChange(change);
    },
    openFile: (args: { rootId: string; rootLabel: string; path: string }) =>
      openFilesBuffer(props.projectId, { ...args, intent: "permanent" }),
    rootLabelFor: scope.rootLabelFor,
  });

  createEffect(() => ({ projectId: props.projectId, client: client() }), () => {
    void untrack(sourceHistory.refreshSourceHistory);
  });

  const resolveRootId = (rootId: string) =>
    rootId.trim() || filesRoots()[0]?.id || "";

  const createTargetDir = (): { rootId: string; dir: string } | null => {
    const sel = selectedEntry();
    if (!sel?.workspaceKey && sel?.kind === "folder") {
      return { rootId: sel.rootId, dir: sel.path };
    }
    if (!sel?.workspaceKey && sel?.kind === "file") {
      const slash = sel.path.lastIndexOf("/");
      const dir = slash < 0 ? "." : sel.path.slice(0, slash) || ".";
      return { rootId: sel.rootId, dir };
    }
    const root = filesRoots()[0];
    if (!root) return null;
    return { rootId: root.id, dir: "." };
  };

  const [requestedTreeReveal, setRequestedTreeReveal] = createSignal<{
    projectId: string; chatId?: string; rootId: string; path: string; isDir: boolean; workspaceKey?: string; current: () => boolean;
  } | null>(null);
  // An explicit reveal selects its file until the reader navigates again.
  const [explicitTreeReveal, setExplicitTreeReveal] = createSignal<{
    rootId: string; path: string; revision: number; workspaceKey?: string;
  } | null>(null);
  const revealInTree = (rootId: string, path: string, isDir = false, workspaceKey?: string) => {
    const intent = beginSourceNavigation();
    showFilesTree();
    setFilesStagePaneMode(props.projectId, "files");
    const resolved = workspaceKey ? rootId : resolveRootId(rootId);
    setExplicitTreeReveal(isDir ? null : { rootId: resolved, path, revision: state().aimRevision, ...(workspaceKey ? { workspaceKey } : {}) });
    setRequestedTreeReveal({
      projectId: props.projectId,
      chatId: sourceSessionId(),
      rootId: resolved,
      path,
      isDir,
      ...(workspaceKey ? { workspaceKey } : {}),
      current: intent.current,
    });
  };
  createEffect(() => {
    const request = requestedTreeReveal();
    if (!request) return;
    const projectId = props.projectId;
    const chatId = sourceSessionId();
    if (!request.current() || request.projectId !== projectId || request.chatId !== chatId) {
      return { request, address: undefined, active: false };
    }
    if (!workspaceSettled() || mountedTreeWorkspace() !== filesWorkspaceId()) return;
    if (request.workspaceKey) {
      return { request, address: { rootId: request.rootId, path: request.path }, active: true };
    }
    if (isOutsideRoot(projectId, request.rootId)) {
      const status = chatLocationsStatus(projectId, chatId);
      if (status === "pending") return;
      if (status === "failed") {
        return { request, address: undefined, active: false };
      }
    }
    const address = treeAddress(projectId, outsideRootId(projectId), request.rootId, request.path);
    return { request, address, active: true };
  }, (ready) => {
    if (!ready) return;
    const { request, address, active } = ready;
    setRequestedTreeReveal(null);
    if (!active || !request.current()) return;
    if (address) {
      untrack(() => {
        if (request.workspaceKey) tree?.revealPath(address.rootId, address.path, request.isDir, request.workspaceKey);
        else tree?.revealPath(address.rootId, address.path, request.isDir);
      }, false);
    }
  });

  const { ctxActions, openContextMenu } = createFileContextActions({
    ...scope, resolveRootId,
    startTreeCreate: () => tree?.startCreate, setRenaming, setMoveError, setMoveSource,
    duplicateEntry, setTrashConfirm,
    addPathToChat: (...args) => void addPathToChat(...args),
    explainFileInReview: (...args) => explainFileInReview(...args),
    collapseTreeAll: () => tree?.collapseAll,
    expandTreeAll: () => tree?.expandAll, requestCloseTab, requestCloseFamily, openFilesList,
    onOpenInNewWindow: () => props.onOpenInNewWindow,
    onOpenFileInNewWindow: () => props.onOpenFileInNewWindow,
    openFile: (...args) => openFile(...args), runFileRevert: (...args) => runFileRevert(...args),
    revealInTree, treeReveal, activeInfoActions: () => activeInfoActions(), editorContextActions, setCtxMenu,
  });

  const live = useResidentLive();
  createEffect(() => live() && workspaceSettled() ? selectedFolder() : null, (folder) => {
    if (folder) return untrack(() => observeDirectory(folder.root.id, folder.path));
  });

  const { copyAbsolutePathRef, copyRelativePathRef, addPathToChat, explainFileInReview, activeInfoActions } =
    createFilePathIntents({ ...scope, openReviewRowFile });

  createEffect(stageEl, (stage) => {
    if (!stage) return;
    stage.addEventListener("contextmenu", openContextMenu);
    return () => stage.removeEventListener("contextmenu", openContextMenu);
  });

  const createEntry = async (
    kind: NewEntryKind,
    rootId: string,
    path: string,
  ) => {
    const c = client();
    if (!c) throw new Error("Sidecar is not connected.");
    const req = { operation_id: crypto.randomUUID(), path, kind, root_id: rootId };
    const res = await recoverPickRefusal("write", { projectId: props.projectId, worktreeIds: activeProjectWorktreeIds(props.projectId) }, (wt) => {
      const target = checkoutWriteTargetFor(props.projectId, rootId, wt);
      if (!target) throw new Error(UNKNOWN_CHECKOUT_WRITE_ERROR);
      return c.createProjectSourceEntry(props.projectId, req, sourceSessionId(), target);
    });
    noteLifecycleChange(
      `${kind === "folder" ? "Created folder" : "Created file"} ${fileDisplayName(res.path)}`,
    );
    return res.path;
  };

  let disposed = false;
  onCleanup(() => { disposed = true; });
  let openRevision = 0;
  const openFile = (selection: FilesTreeSelection, intent: BufferOpenIntent) => {
    const projectId = props.projectId;
    const current = ++openRevision;
    const aimRevision = state().aimRevision;
    const address = selection.rootId === outsideRootId(projectId)
      ? treeAddress(projectId, selection.rootId, selection.rootId, selection.path)
      : undefined;
    const location = chatLocation(projectId, selection.locationId ?? address?.rootId ?? "");
    const row = location && locationRowPath(location, selection.path);
    const c = client();
    if (!c || !location || !row || selection.fileId || selection.deleted) {
      publishOpenedFile(selection, intent);
      return;
    }
    void c.openChatLocationFile(projectId, location.id, { path: row }).then(opened => {
      if (disposed || current !== openRevision || state().aimRevision !== aimRevision || props.projectId !== projectId) return;
      publishOpenedFile({ rootId: opened.root_id, rootLabel: OUTSIDE_ROOT_LABEL, path: opened.path, fileId: opened.file_id }, intent);
    }).catch(error => {
      if (disposed || current !== openRevision || state().aimRevision !== aimRevision || props.projectId !== projectId) return;
      reportSurfaceFailure({ code: "files_open_outside_failed", title: "Couldn’t open file", suggestedAction: "Try opening the location again." }, error, projectId);
    });
  };

  function publishOpenedFile(selection: FilesTreeSelection, intent: BufferOpenIntent) {
    setSelectedEntry({
      rootId: selection.rootId,
      path: selection.path,
      kind: "file",
      ...(selection.workspaceKey ? { workspaceKey: selection.workspaceKey } : {}),
    });
    const key = openFilesBuffer(props.projectId, {
      rootId: selection.rootId,
      rootLabel: selection.rootLabel,
      path: selection.path,
      fileId: selection.fileId,
      intent,
      ...(selection.workspaceKey ? {
        workspaceKey: selection.workspaceKey,
        incarnation: selection.incarnation,
        workerLabel: selection.workerLabel,
        workerDisplayPrefix: selection.displayPrefix,
        workerChange: selection.workerChange,
        workerRenamedFrom: selection.renamedFrom,
        workerChangesUnavailable: selection.changesUnavailable,
        workerChangeKnown: true,
        ...(selection.workerId ? { jobId: selection.workerId } : {}),
      } : {}),
    });
    if (!selection.workspaceKey) {
      recordInventoryOpen(props.projectId, selection);
    }
    pushProjectJump(props.projectId, {
      bufferKey: key,
      rootId: selection.rootId,
      path: selection.path,
      line: 1,
    });
  }

  const openFilesMenu = (anchor: ContextMenuAnchor, target: FilesContextTarget) => {
    const items = filesContextMenuItems(target, ctxActions());
    if (items?.length) setCtxMenu({ anchor, items });
  };
  const openTabContextMenu = (key: FileBufferKey, anchor: ContextMenuAnchor) => {
    const buf = state().byKey[key];
    if (buf) openFilesMenu(anchor, { surface: "tab", bufferKey: key, rootId: buf.rootId, path: buf.path, name: buf.name });
  };


  return { selectedEntry, setSelectedEntry, selectedProjectRoot, selectedFolder,
    renaming, setRenaming,
    mutations, trashConfirm, commitRename, onMovePath, sourceHistory, runSourceHistory,
    tree: () => tree, setTreeHandle: (handle: FilesTreeHandle) => { tree = handle; applyPendingTreeReveal(); },
    browse, treeReveal, lifecycleHooks, createTargetDir, explicitTreeReveal, revealInTree,
    copyAbsolutePathRef, copyRelativePathRef, createEntry, openFile, openFilesMenu,
    openTabContextMenu, ctxMenu, setCtxMenu };
}
