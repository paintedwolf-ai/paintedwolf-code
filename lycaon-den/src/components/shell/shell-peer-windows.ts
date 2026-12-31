import { type ShellScope } from "./shell-scope.ts";
import { createEffect, createMemo, untrack } from "solid-js";
import { type WindowSubject } from "../../platform/windows/window-subject.ts";
import { isContextNavItemId } from "../../settings/editor/context-nav-prefs.ts";
import { currentSplitFocusRegion } from "../../shell/workspace-layout.ts";
import { resolvePeerOpenSubject, type PeerOpenSubject, peerWindowsForSubject } from "../../shortcuts/peer-view-subject.ts";
import { projectFilesState, type FileBuffer } from "../../files/documents/files-buffer-state.ts";
import { isComposedBufferKind, isWorkerFileBuffer } from "../../files/documents/project-files-buffer-kind.ts";
import {
  branchIdForWorktree,
  resolveBufferWriteTarget,
  singleCheckoutWorktreeId,
  UNKNOWN_CHECKOUT_WRITE_ERROR,
} from "../../files/source/files-checkout-scope.ts";
import { isOutsideRoot, OUTSIDE_ROOT_LABEL } from "../../files/source/outside-namespace.ts";
import { projectScope } from "../../notices/notice-scope.ts";
import { publishNotice } from "../../notices/notice-store.ts";
import { stageLabelFor } from "../stage/stage-registry.tsx";
import { beginFileItemWindowDrag, beginFileTabTransfer, closeItemWindow, focusItemWindow, itemWindowViews, openItemWindow, type ItemWindowDropPosition } from "../../platform/windows/item-windows.ts";
import { clientIdentity } from "../../platform/connection/client-identity.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import { resolveSourceRequest } from "../../platform/navigation/open-source.ts";
import { currentWindowNumber, nextWindowLabel, windowLabelForNumber } from "../../platform/windows/window-numbers.ts";
import { mainWorkspaceViewPresents } from "../../platform/windows/workspace-view-registry.ts";
import { editorDocumentParticipantsFor } from "../../files/documents/editor-document.ts";
import { type FileBufferKey } from "../../files/components/project-files-model.ts";
import { openSourceInFilesStage } from "../../files/components/project-files-open.ts";
import { CONTEXT_NAV_ITEM_ID, type ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

type PeerWindowDependencies = Pick<ShellScope,
  "shell" | "appStore" | "projects" | "activeProjectId" | "activeProject" | "stageAvailable" | "projectSessions" | "activeChat"> & {
  /** What this window presents when it is itself a peer window. */
  itemSubject: WindowSubject | null;
  stageColumnStageId: () => ContextNavItemId | null;
  placeableStageId: () => ContextNavItemId | null;
  splitLive: () => boolean;
  openStage: (stage: ContextNavItemId) => void;
};

export type ShellPeerWindows = ReturnType<typeof createShellPeerWindows>;

type WindowFile = Pick<FileBuffer, "rootId"> & Partial<Pick<FileBuffer, "worktreeId" | "branchId" | "checkoutUnavailable" | "fileId">>;

/** Window addresses distinguish an explicit main checkout from an unresolved tab. Files outside the project open by ID. */
function checkoutAddressForBuffer(
  projectId: string,
  buffer: WindowFile,
): { worktreeId?: string; branchId?: string; fileId?: string } | null {
  if (isOutsideRoot(projectId, buffer.rootId)) return buffer.fileId ? { fileId: buffer.fileId } : null;
  const target = resolveBufferWriteTarget(projectId, buffer);
  if (!target) return null;
  if (target.checkoutTarget === "project") return { branchId: "" };
  const worktreeId = singleCheckoutWorktreeId(target.worktreeId);
  if (!worktreeId) return null;
  const branchId = buffer.branchId ?? branchIdForWorktree(projectId, buffer.rootId, worktreeId);
  if (branchId === undefined) return null;
  return branchId === "" ? { branchId } : { worktreeId, branchId };
}

function reportUnknownCheckout(projectId: string) {
  publishNotice({ message: UNKNOWN_CHECKOUT_WRITE_ERROR }, projectScope(projectId));
}

/** The peer windows beside this one: what they show, and opening, raising, and closing them.
 * A peer window presents its own subject once its project is known. */
export function createShellPeerWindows({ shell, appStore, projects, activeProjectId, activeProject,
  stageAvailable, itemSubject, stageColumnStageId, placeableStageId, splitLive, projectSessions, activeChat, openStage }: PeerWindowDependencies) {
  const activeFileBuffer = () => {
    const projectId = shell.state.activeProjectId;
    const filesState = projectId != null ? projectFilesState(projectId) : null;
    const activeKey = filesState?.activeKey ?? null;
    return activeKey && filesState ? filesState.byKey[activeKey] ?? null : null;
  };

  /** Title of the selected chat, which may not be the one bound mid-switch. */
  const selectedChatTitle = (sessionId: string): string => {
    const current = appStore.state.currentSession;
    const bound = current?.id === sessionId ? current.title?.trim() : undefined;
    const row = projectSessions.state.rows.find((r) => r.id === sessionId);
    return bound || row?.title?.trim() || sessionId;
  };

  const resolveFocusedSubject = (reportUnknown: boolean): PeerOpenSubject | null => {
    const projectId = shell.state.activeProjectId;
    const chat = activeChat();
    const stageId = stageColumnStageId() ?? placeableStageId();
    const activeBuf = activeFileBuffer();
    const file = activeBuf && !isWorkerFileBuffer(activeBuf) && !isComposedBufferKind(activeBuf.kind)
      && stageId === CONTEXT_NAV_ITEM_ID.FILES ? activeBuf : null;
    const peer = itemSubject?.kind === "file" ? itemSubject : null;
    const owner = peer?.projectId ?? projectId;
    const buffer = peer ?? file;
    const checkout = owner && buffer ? checkoutAddressForBuffer(owner, buffer) : null;
    const subject = resolvePeerOpenSubject({
      windowSubject: peer && checkout ? { ...peer, ...checkout } : itemSubject,
      projectId,
      session: chat
        ? { sessionId: chat.sessionId, title: selectedChatTitle(chat.sessionId) }
        : null,
      contextStage: stageId,
      contextTitle: stageId ? stageLabelFor(stageId) : null,
      // Keep the file present during focus selection, even if its checkout
      // is unknown. Otherwise the Files stage becomes the detach target.
      activeFile: file ? { rootId: file.rootId, path: file.path, title: file.name, ...checkout } : null,
      splitFocusRegion: splitLive() ? currentSplitFocusRegion() : null,
      splitLive: splitLive(),
    });
    if (subject?.kind === "file" && !checkout) {
      if (reportUnknown) reportUnknownCheckout(subject.projectId);
      return null;
    }
    return subject;
  };
  const focusedPeerSubject = () => resolveFocusedSubject(false);

  const fileSubject = itemSubject?.kind === "file" ? itemSubject : null;
  let itemFileOpened = false;
  createEffect(() => {
    if (!fileSubject || itemFileOpened || appStore.state.sidecarStatus !== "connected") return;
    return projects.byId(fileSubject.projectId);
  }, (project) => {
    if (!project || !fileSubject || itemFileOpened) return;
    itemFileOpened = true;
    void untrack(async () => {
      // Bind the project before the Files stage mounts.
      if (shell.state.activeProjectId !== fileSubject.projectId) {
        shell.beginStageSwitch({ projectId: fileSubject.projectId, kind: "cross-project" });
      }
      const resolved = resolveSourceRequest(
        {
          projectId: fileSubject.projectId,
          rootId: fileSubject.rootId,
          path: fileSubject.path,
          ...(fileSubject.fileId ? { fileId: fileSubject.fileId } : {}),
          ...(fileSubject.worktreeId ? { worktreeId: fileSubject.worktreeId } : {}),
          ...(fileSubject.branchId !== undefined ? { branchId: fileSubject.branchId } : {}),
          intent: "permanent",
        },
        () => ({ roots: project.roots, outsideRootId: project.outside_root_id }),
      );
      if (resolved.status !== "resolved") {
        itemFileOpened = false;
        return;
      }
      openStage("files");
      openSourceInFilesStage({
        request: resolved.request,
        rootLabelFor: (rootId) => rootId === project.outside_root_id
          ? OUTSIDE_ROOT_LABEL
          : project.roots.find((root) => root.id === rootId)?.label ?? rootId,
        navigate: () => openStage("files"),
      });
    }).catch((err) => {
      itemFileOpened = false;
      console.debug("[item-window] open file failed", err);
    });
  }, { schedule: true });

  const contextSubject = itemSubject?.kind === "context" ? itemSubject : null;
  let itemContextOpened = false;
  createEffect(() => {
    if (!contextSubject || itemContextOpened || appStore.state.sidecarStatus !== "connected") return false;
    return projects.byId(contextSubject.projectId) != null;
  }, (projectReady) => {
    if (!projectReady || !contextSubject || itemContextOpened) return;
    itemContextOpened = true;
    untrack(() => {
      if (shell.state.activeProjectId !== contextSubject.projectId) {
        shell.beginStageSwitch({ projectId: contextSubject.projectId, kind: "cross-project" });
      }
      openStage(contextSubject.stageId as ContextNavItemId);
    });
  }, { schedule: true });

  const sessionWindowViewNumbers = createMemo(() => {
    const numbers = new Map<string, number[]>();
    for (const view of itemWindowViews()) {
      if (view.kind !== "session" || !view.sessionId) continue;
      const existing = numbers.get(view.sessionId) ?? [];
      existing.push(view.viewNumber);
      numbers.set(view.sessionId, existing);
    }
    return numbers;
  });
  const sessionWindowCounts = createMemo(() =>
    new Map([...sessionWindowViewNumbers()].map(([sessionId, numbers]) => [sessionId, numbers.length])));
  const sessionWindowIds = createMemo(
    () => new Set(sessionWindowViewNumbers().keys()),
  );
  /** Context entries with one or more live peer windows for this project, by view number. */
  const contextWindowViewNumbers = createMemo(() => {
    const projectId = activeProjectId();
    const numbers = new Map<ContextNavItemId, number[]>();
    for (const view of itemWindowViews()) {
      if (
        view.kind !== "context" ||
        view.projectId !== projectId ||
        !view.stageId ||
        !isContextNavItemId(view.stageId)
      ) continue;
      const existing = numbers.get(view.stageId) ?? [];
      existing.push(view.viewNumber);
      numbers.set(view.stageId, existing);
    }
    return numbers;
  });
  const detachedStageIds = createMemo(() => new Set(contextWindowViewNumbers().keys()));
  const stageInPeerWindow = (stageId: ContextNavItemId | null) =>
    stageId != null && detachedStageIds().has(stageId);
  const projectPeerViews = createMemo(() => {
    const projectId = activeProjectId();
    return itemWindowViews().filter((view) => view.projectId === projectId);
  });

  /** Whether the main window, seen from a peer window, presents the subject. */
  const mainPresentsSubject = (subject: PeerOpenSubject | null): boolean => {
    if (!subject) return false;
    if (subject.kind === "file") {
      return editorDocumentParticipantsFor(
        subject.projectId,
        subject.rootId,
        subject.path,
        subject.branchId,
      ).includes("window:main");
    }
    return mainWorkspaceViewPresents(
      subject.kind === "session"
        ? { kind: "session", projectId: subject.projectId, sessionId: subject.sessionId }
        : { kind: "stage", projectId: subject.projectId, stageId: subject.stageId },
    );
  };

  /** Other windows for the focused subject — switcher data, not a fact. */
  const focusedPeerViews = createMemo(() => {
    const subject = focusedPeerSubject();
    return peerWindowsForSubject(itemWindowViews(), subject, {
      selfClientId: clientIdentity(),
      mainPresents: mainPresentsSubject(subject),
    });
  });

  const sessionPeer = (sessionId: string, viewNumber?: number) =>
    itemWindowViews().find((view) =>
      view.kind === "session" && view.sessionId === sessionId &&
      (viewNumber === undefined || view.viewNumber === viewNumber));
  /** A session peer window presents its own chat; go-to-chat focuses it here. */
  const isThisSessionWindow = (sessionId: string) =>
    itemSubject?.kind === "session" && itemSubject.sessionId === sessionId;
  const stagePeer = (stageId: ContextNavItemId, viewNumber?: number) => {
    const projectId = activeProjectId();
    return itemWindowViews().find((view) =>
      view.kind === "context" && view.projectId === projectId && view.stageId === stageId &&
      (viewNumber === undefined || view.viewNumber === viewNumber));
  };
  const filePeer = (path: string, rootId?: string, branchId?: string) => {
    const projectId = activeProjectId();
    return itemWindowViews().find((view) =>
      view.kind === "file" && view.projectId === projectId &&
      view.path === path && (rootId === undefined || view.rootId === rootId) &&
      (branchId === undefined || (view.branchId ?? "") === branchId));
  };
  const raise = (peer: { label: string } | undefined) => { if (peer) void focusItemWindow(peer.label); };
  const close = (peer: { label: string } | undefined) => { if (peer) void closeItemWindow(peer.label); };

  const focusWindowByNumber = async (num: number): Promise<boolean> => {
    const label = windowLabelForNumber(projectPeerViews(), num);
    if (!label) return false;
    await focusItemWindow(label);
    return true;
  };

  const cycleNextPeerWindow = async (): Promise<boolean> => {
    const label = nextWindowLabel(projectPeerViews(), currentWindowNumber(itemSubject));
    if (!label) return false;
    await focusItemWindow(label);
    return true;
  };

  const detachStageToWindow = async (stageId: ContextNavItemId) => {
    const projectId = activeProjectId();
    if (!projectId || !stageAvailable(stageId)) return;
    const project = activeProject();
    const name = project?.name?.trim() || "Untitled project";
    try {
      await openItemWindow({
        kind: "context",
        projectId,
        stageId,
        title: `${stageLabelFor(stageId)} — ${name}`,
      });
    } catch (err) {
      console.debug("[item-window] open context failed", err);
    }
  };

  const openFocusedSubjectInNewWindow = async () => {
    if (!isTauriRuntime()) return;
    const subject = resolveFocusedSubject(true);
    if (!subject) return;
    try {
      if (subject.kind === "session") {
        await openItemWindow({
          kind: "session",
          projectId: subject.projectId,
          sessionId: subject.sessionId,
          title: subject.title,
        });
        return;
      }
      if (subject.kind === "file") {
        await openItemWindow({
          kind: "file",
          projectId: subject.projectId,
          rootId: subject.rootId,
          path: subject.path,
          ...(subject.fileId ? { fileId: subject.fileId } : {}),
          ...(subject.worktreeId ? { worktreeId: subject.worktreeId } : {}),
          ...(subject.branchId !== undefined ? { branchId: subject.branchId } : {}),
          title: subject.title,
        });
        return;
      }
      await detachStageToWindow(subject.stageId);
    } catch (err) {
      console.debug("[item-window] open focused subject failed", err);
    }
  };

  const requireCheckout = (projectId: string, file: WindowFile) => {
    const checkout = checkoutAddressForBuffer(projectId, file);
    if (checkout) return checkout;
    reportUnknownCheckout(projectId);
    throw new Error(UNKNOWN_CHECKOUT_WRITE_ERROR);
  };

  /** Opens a tree row, which shows its folder's displayed checkout. */
  const openFileWindow = async (file: { rootId: string; path: string; fileId?: string; title: string }) => {
    const projectId = activeProjectId();
    if (!projectId) throw new Error("No project is bound to the file.");
    await openItemWindow({
      kind: "file", projectId, rootId: file.rootId, path: file.path, title: file.title,
      ...requireCheckout(projectId, file),
    });
  };

  const resolveTransferableBuffer = (key: FileBufferKey) => {
    const projectId = activeProjectId();
    if (!projectId) throw new Error("No project is bound to the file tab.");
    const buffer = projectFilesState(projectId).byKey[key];
    if (!buffer) throw new Error("The file tab is no longer open.");
    if (isWorkerFileBuffer(buffer) || isComposedBufferKind(buffer.kind)) {
      throw new Error("Worker overlay files cannot be moved to another window.");
    }
    return { projectId, buffer, checkout: requireCheckout(projectId, buffer) };
  };

  const openFileInNewWindow = async (
    key: FileBufferKey,
    position?: ItemWindowDropPosition,
  ) => {
    const { projectId, buffer, checkout } = resolveTransferableBuffer(key);
    await openItemWindow({
      kind: "file",
      projectId,
      rootId: buffer.rootId,
      path: buffer.path,
      ...checkout,
      title: buffer.name,
      position,
    });
  };

  const beginFileWindowDrag = async (
    key: string,
    position: ItemWindowDropPosition,
  ): Promise<string> => {
    const { projectId, buffer, checkout } = resolveTransferableBuffer(key);
    return await beginFileItemWindowDrag({
      kind: "file",
      projectId,
      rootId: buffer.rootId,
      path: buffer.path,
      ...checkout,
      title: buffer.name,
      position,
    });
  };

  const transferFileTab = async (key: string): Promise<string> => {
    const { projectId, buffer, checkout } = resolveTransferableBuffer(key);
    return await beginFileTabTransfer({
      projectId,
      rootId: buffer.rootId,
      path: buffer.path,
      ...checkout,
      title: buffer.name,
    });
  };

  const closeStageWindows = (stageId: ContextNavItemId) => {
    const projectId = activeProjectId();
    for (const view of itemWindowViews()) {
      if (
        view.kind === "context" &&
        view.projectId === projectId &&
        view.stageId === stageId
      ) {
        void closeItemWindow(view.label);
      }
    }
  };

  return {
    focusedPeerSubject, detachStageToWindow, openFocusedSubjectInNewWindow, openFileWindow,
    openFileInNewWindow, beginFileWindowDrag, transferFileTab, closeStageWindows,
    sessionWindowIds, sessionWindowCounts, sessionWindowViewNumbers, contextWindowViewNumbers,
    detachedStageIds, stageInPeerWindow, projectPeerViews, focusedPeerViews,
    focusWindowByNumber, cycleNextPeerWindow, filePeer, sessionPeer, isThisSessionWindow,
    raiseSessionWindow: (sessionId: string, viewNumber?: number) => raise(sessionPeer(sessionId, viewNumber)),
    closeSessionWindow: (sessionId: string, viewNumber: number) => close(sessionPeer(sessionId, viewNumber)),
    raiseStageWindow: (stageId: ContextNavItemId, viewNumber?: number) => raise(stagePeer(stageId, viewNumber)),
    closeStageWindow: (stageId: ContextNavItemId, viewNumber: number) => close(stagePeer(stageId, viewNumber)),
    raiseFileWindow: (path: string, rootId?: string, branchId?: string) => raise(filePeer(path, rootId, branchId)),
  };
}
