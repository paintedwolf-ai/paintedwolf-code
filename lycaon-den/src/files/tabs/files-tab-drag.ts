import { createEffect, createSignal, getOwner, onCleanup, untrack } from "solid-js";
import { cancelPointerChatAttachmentDrag, finishPointerChatAttachmentDrag, updatePointerChatAttachmentDrag } from "../../chat/composer/chat-attachment-drag.ts";
import { clearFileTabDropTarget, commitFileTabTransfer, listenFileTabWindowDrag, returnFileTabTransfer, updateFileTabDropTarget, type FileTabWindowDrag, type FileTabWindowDragEvent, type ItemWindowDropPosition } from "../../platform/windows/item-windows.ts";
import { createFilesTabTransfers } from "./files-tab-transfer.ts";
import { isShellLayoutUnstable, onShellLayoutSettled } from "../../shell/shell-layout-busy.ts";
import { scheduleSessionFidelityPersist } from "../editor/editor-session-fidelity.ts";
import { scheduleFilesHotExitPersist } from "../documents/files-hot-exit.ts";
import { isComposedBufferKind, isWorkerFileBuffer } from "../documents/project-files-buffer-kind.ts";
import { moveFilesBuffer, setFilesActiveBuffer } from "../documents/project-files-buffers.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { type FileBufferKey } from "../components/project-files-model.ts";
import { isOutsideRoot, OUTSIDE_ROOT_LABEL } from "../source/outside-namespace.ts";
import type { FilesScope } from "../components/files-scope.ts";

type TabDragDependencies = Pick<FilesScope, "projectId" | "state" | "filesRoots" | "tabsElement" | "scrollerElement" | "closeBuffer"> & {
  fileTabWindowDrag: () => FileTabWindowDrag | undefined;
  openInNewWindow: () => ((key?: FileBufferKey, position?: ItemWindowDropPosition) => void | Promise<void>) | undefined;
  onFileTabMovedOut: () => ((key: FileBufferKey) => void | Promise<void>) | undefined;
};

export function createFilesTabDrag({ projectId, state, filesRoots, tabsElement, scrollerElement,
  fileTabWindowDrag, openInNewWindow, onFileTabMovedOut, closeBuffer }: TabDragDependencies) {
  const [dragKey, setDragKey] = createSignal<FileBufferKey | null>(null);
  const [dropAt, setDropAt] = createSignal<{
    key: FileBufferKey;
    after: boolean;
  } | null>(null);
  const [externalDrop, setExternalDrop] = createSignal<{
    dragLabel: string;
    target: { key: FileBufferKey; after: boolean } | null;
  } | null>(null);
  const visibleDropAt = () => dropAt() ?? externalDrop()?.target ?? null;
  const [pullOffPreview, setPullOffPreview] = createSignal<{
    name: string;
    x: number;
    y: number;
  } | null>(null);
  const canTransferFileBuffer = (buf: { kind: Parameters<typeof isComposedBufferKind>[0]; jobId?: string; workspaceKey?: string; branchId?: string } | undefined) =>
    Boolean(buf && !isComposedBufferKind(buf.kind) && !isWorkerFileBuffer(buf));
  let activeDragCleanup: (() => void) | null = null;
  let dragDisposed = false;
  if (getOwner()) {
    onCleanup(() => {
      dragDisposed = true;
      activeDragCleanup?.();
      activeDragCleanup = null;
    });
  }

  const dropTargetFromPoint = (
    x: number,
  ): { key: FileBufferKey; after: boolean } | null => {
    const tabsEl = tabsElement();
    if (!tabsEl) return null;
    let last: { key: FileBufferKey; after: boolean } | null = null;
    for (const tab of tabsEl.querySelectorAll<HTMLElement>(".den-files-tab")) {
      const key = tab.dataset.key;
      if (!key) continue;
      const rect = tab.getBoundingClientRect();
      if (x < rect.left) return { key, after: false };
      if (x <= rect.right) {
        return { key, after: x > rect.left + rect.width / 2 };
      }
      last = { key, after: true };
    }
    return last;
  };

  /** Opens a tab dropped from another window; false when this window cannot. */
  const acceptExternalTabDrop = (
    event: FileTabWindowDragEvent,
    target: { key: FileBufferKey; after: boolean } | null,
  ): boolean => {
    if (event.projectId !== projectId()) return false;
    const outside = isOutsideRoot(projectId(), event.rootId);
    const rootLabel = outside ? OUTSIDE_ROOT_LABEL : filesRoots().find((candidate) => candidate.id === event.rootId)?.label;
    if (rootLabel === undefined || (outside && !event.fileId)) return false;
    const before = projectFilesState(projectId());
    const targetIndex = target
      ? before.order.indexOf(target.key) + (target.after ? 1 : 0)
      : before.order.length;
    const key = openFilesBuffer(projectId(), {
      rootId: event.rootId,
      rootLabel,
      path: event.path,
      ...(event.fileId ? { fileId: event.fileId } : {}),
      ...(event.worktreeId ? { worktreeId: event.worktreeId } : {}),
      ...(event.branchId !== undefined ? { branchId: event.branchId } : {}),
      intent: "permanent",
    });
    const order = projectFilesState(projectId()).order;
    const from = order.indexOf(key);
    let to = targetIndex;
    if (from >= 0 && target?.key !== key) {
      if (from < to) to -= 1;
      moveFilesBuffer(projectId(), key, to);
    }
    setFilesActiveBuffer(projectId(), key);
    scheduleFilesHotExitPersist(projectId());
    scheduleSessionFidelityPersist();
    return true;
  };

  /** Names the open tab a gesture picked up, so a tab reopened meanwhile is not moved in its place. */
  const pickUpTab = (key: FileBufferKey) => {
    const originProjectId = projectId();
    return { originProjectId, runTransfers: transfers, originOpening: transfers.captureOpening(originProjectId, key) };
  };

  const pullOffWithoutNativeDrag = (key: FileBufferKey, position?: ItemWindowDropPosition, pickedUp = pickUpTab(key)) => {
    const { originProjectId, runTransfers, originOpening } = pickedUp;
    if (!originOpening) return;
    void runTransfers.publishDraft(key, originProjectId, originOpening)
      .then(async () => {
        if (dragDisposed || !runTransfers.isSameOpening(originProjectId, key, originOpening)) return;
        const open = openInNewWindow();
        if (!open) return;
        await open(key, position);
        if (dragDisposed || !runTransfers.isSameOpening(originProjectId, key, originOpening)) return;
        await runTransfers.releaseCommittedSource(key, originProjectId, originOpening);
      })
      .catch((err) => console.debug("[item-window] move file failed", err));
  };

  let transfers = createFilesTabTransfers({ projectId, closeBuffer, onFileTabMovedOut });

  let fileTabDropReady = false;
  let fileTabDropSyncScheduled = false;
  const scheduleFileTabDropTargetSync = () => {
    if (fileTabDropSyncScheduled) return;
    fileTabDropSyncScheduled = true;
    queueMicrotask(() => {
      fileTabDropSyncScheduled = false;
      syncFileTabDropTarget();
    });
  };
  const syncFileTabDropTarget = () => {
    if (!fileTabDropReady || isShellLayoutUnstable()) return;
    const tabsScrollerEl = scrollerElement();
    const rect = tabsScrollerEl?.isConnected
      ? tabsScrollerEl.getBoundingClientRect()
      : null;
    if (!rect || rect.width <= 0 || rect.height <= 0) {
      void clearFileTabDropTarget().catch((err) => {
        console.debug("[item-window] clear tab drop target failed", err);
      });
      return;
    }
    void updateFileTabDropTarget(projectId(), rect).catch((err) => {
      console.debug("[item-window] update tab drop target failed", err);
    });
  };

  // Resize and layout settle are the only drop-target geometry changes.

  const onTabPointerDown = (key: FileBufferKey, e: PointerEvent) => {
    if (e.button !== 0) return;
    if (
      e.target instanceof HTMLElement &&
      e.target.closest(".den-files-tab__close, .den-files-tab__header")
    ) {
      return;
    }
    const pointerTarget =
      e.currentTarget instanceof HTMLElement ? e.currentTarget : null;
    const pointerId = e.pointerId;
    const startX = e.clientX;
    const startY = e.clientY;
    const pickedUp = pickUpTab(key);
    let dragging = false;
    let pulledOff = false;
    // The release commits the place the last move found, before the drawn marker catches up.
    let dropTarget: { key: FileBufferKey; after: boolean } | null = null;
    const aimDrop = (target: typeof dropTarget) => {
      dropTarget = target;
      setDropAt(target);
    };
    type NativePull = {
      mode: "active" | "finish" | "cancel";
      label: string | null;
      queuedPosition: ItemWindowDropPosition | null;
      moving: Promise<void> | null;
      promise: Promise<string>;
    };
    let nativePull: NativePull | null = null;

    const sendNativePullMove = (pull: NativePull) => {
      const controller = fileTabWindowDrag();
      const label = pull.label;
      const position = pull.queuedPosition;
      if (!controller || !label || !position || pull.moving) return;
      pull.queuedPosition = null;
      pull.moving = controller
        .move(label, position)
        .then(
          () => undefined,
          (err) => console.debug("[item-window] move drag window failed", err),
        )
        .finally(() => {
          pull.moving = null;
          if (pull.mode === "active") sendNativePullMove(pull);
        });
    };

    const cancelNativePull = (pull: NativePull) => {
      pull.mode = "cancel";
      pull.queuedPosition = null;
      if (nativePull === pull) nativePull = null;
      void pull.promise
        .then(
          async (label) => {
            await pull.moving;
            await fileTabWindowDrag()?.cancel(label);
          },
          (err) => console.debug("[item-window] begin drag failed", err),
        )
        .catch((err) => console.debug("[item-window] cancel drag failed", err));
    };

    const updateNativePull = (position: ItemWindowDropPosition) => {
      const controller = fileTabWindowDrag();
      const dragged = state().byKey[key];
      if (!controller || !canTransferFileBuffer(dragged)) return;
      if (!nativePull) {
        const pull: NativePull = {
          mode: "active",
          label: null,
          queuedPosition: position,
          moving: null,
          promise: controller.begin(key, position),
        };
        nativePull = pull;
        void pull.promise.then(
          (label) => {
            pull.label = label;
            if (pull.mode !== "active" || nativePull !== pull) return;
            setPullOffPreview(null);
            sendNativePullMove(pull);
          },
          () => {
            if (nativePull === pull) nativePull = null;
          },
        );
        return;
      }
      nativePull.queuedPosition = position;
      sendNativePullMove(nativePull);
    };

    const finishNativePull = (
      pull: NativePull,
      position: ItemWindowDropPosition,
    ) => {
      const controller = fileTabWindowDrag();
      if (!controller) return;
      const { originProjectId, runTransfers, originOpening } = pickedUp;
      pull.mode = "finish";
      pull.queuedPosition = null;
      if (nativePull === pull) nativePull = null;
      let pendingLabel: string | undefined;
      void pull.promise
        .then(async (label) => {
          pendingLabel = label;
          if (
            dragDisposed ||
            !originOpening ||
            !runTransfers.isSameOpening(originProjectId, key, originOpening)
          ) {
            throw new Error("The native drag was superseded before completion.");
          }
          await runTransfers.publishDraft(key, originProjectId, originOpening);
          await pull.moving;
          if (
            dragDisposed ||
            !runTransfers.isSameOpening(originProjectId, key, originOpening)
          ) {
            throw new Error("The native drag was superseded before completion.");
          }
          if (!(await controller.finish(label, position))) {
            throw new Error("The native drag window could not be finalized.");
          }
          // The destination is committed even if releasing the original tab fails.
          pendingLabel = undefined;
          await runTransfers.releaseCommittedSource(key, originProjectId, originOpening);
        })
        .catch((err) => {
          if (pendingLabel !== undefined) {
            void controller.cancel(pendingLabel).catch((cancelErr) =>
              console.debug("[item-window] cancel drag failed", cancelErr),
            );
          }
          console.debug("[item-window] move file failed", err);
        });
    };

    const move = (ev: PointerEvent) => {
      if (!dragging) {
        if (
          Math.abs(ev.clientX - startX) < 5 &&
          Math.abs(ev.clientY - startY) < 5
        ) {
          return;
        }
        // Capturing a press would redirect the label's click to the container.
        if (pointerTarget && Number.isFinite(pointerId)) {
          try {
            pointerTarget.setPointerCapture(pointerId);
          } catch {
            // The pointer may have ended before this move was delivered.
          }
        }
        dragging = true;
        setDragKey(key);
        document.body.style.cursor = "grabbing";
        document.body.style.userSelect = "none";
      }
      if (updatePointerChatAttachmentDrag(ev.clientX, ev.clientY)) {
        pulledOff = false;
        if (nativePull) cancelNativePull(nativePull);
        setPullOffPreview(null);
        aimDrop(null);
        return;
      }
      const stripRect = scrollerElement()?.getBoundingClientRect();
      pulledOff = Boolean(
        (fileTabWindowDrag() || openInNewWindow()) &&
        stripRect &&
        (ev.clientX < stripRect.left - 24 ||
          ev.clientX > stripRect.right + 24 ||
          ev.clientY < stripRect.top - 24 ||
          ev.clientY > stripRect.bottom + 24),
      );
      const transfer = fileTabWindowDrag()?.transfer;
      const dragged = state().byKey[key];
      if (pulledOff && transfer && canTransferFileBuffer(dragged)) {
        // The native drag owns the pointer from here; this gesture ends locally.
        transfers.start(transfer, key);
        finish(false);
        return;
      }
      if (pulledOff && canTransferFileBuffer(dragged)) {
        updateNativePull({ x: ev.screenX, y: ev.screenY });
        if (!nativePull?.label) {
          setPullOffPreview({
            name: state().byKey[key]?.name ?? "File",
            x: ev.clientX,
            y: ev.clientY,
          });
        }
        aimDrop(null);
      } else {
        if (nativePull) cancelNativePull(nativePull);
        setPullOffPreview(null);
        aimDrop(dropTargetFromPoint(ev.clientX));
      }
    };
    const finish = (commit: boolean, ev?: PointerEvent) => {
      if (activeDragCleanup === cleanup) activeDragCleanup = null;
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      window.removeEventListener("pointercancel", cancel);
      window.removeEventListener("keydown", onKey, true);
      if (
        pointerTarget &&
        Number.isFinite(pointerId) &&
        pointerTarget.hasPointerCapture(pointerId)
      ) {
        pointerTarget.releasePointerCapture(pointerId);
      }
      if (!dragging) return;
      document.body.style.cursor = "";
      document.body.style.userSelect = "";
      // Suppress the click emitted after a tab drag.
      const squash = (ce: MouseEvent) => {
        ce.stopPropagation();
        ce.preventDefault();
      };
      window.addEventListener("click", squash, { capture: true, once: true });
      setTimeout(() => window.removeEventListener("click", squash, true), 0);
      const target = dropTarget;
      setDragKey(null);
      aimDrop(null);
      setPullOffPreview(null);
      const buffer = state().byKey[key];
      const claimedByChat =
        commit && ev && buffer?.rootId.trim() && buffer.path.length > 0
          ? finishPointerChatAttachmentDrag(
              {
                kind: "path-file",
                projectId: projectId(),
                rootId: buffer.rootId,
                path: buffer.path,
                name: buffer.name,
              },
              ev.clientX,
              ev.clientY,
            )
          : (cancelPointerChatAttachmentDrag(), false);
      if (claimedByChat) {
        if (nativePull) cancelNativePull(nativePull);
        return;
      }
      // Composed, worker, and linked-worktree panes cannot transfer across windows without checkout/worker IPC.
      if (commit && pulledOff && canTransferFileBuffer(buffer)) {
        const position = ev ? { x: ev.screenX, y: ev.screenY } : undefined;
        if (nativePull && position) {
          finishNativePull(nativePull, position);
          return;
        }
        pullOffWithoutNativeDrag(key, position, pickedUp);
        return;
      }
      if (nativePull) cancelNativePull(nativePull);
      if (!commit || !target) return;
      const order = state().order;
      const from = order.indexOf(key);
      let to = order.indexOf(target.key) + (target.after ? 1 : 0);
      if (from < 0 || to < 0) return;
      if (from < to) to -= 1;
      moveFilesBuffer(projectId(), key, to);
    };
    const cleanup = () => untrack(() => finish(false), false);
    const up = (ev: PointerEvent) => finish(true, ev);
    const cancel = () => finish(false);
    const onKey = (ke: KeyboardEvent) => {
      if (ke.key === "Escape" && dragging) {
        ke.stopPropagation();
        finish(false);
      }
    };
    activeDragCleanup?.();
    activeDragCleanup = cleanup;
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
    window.addEventListener("pointercancel", cancel);
    window.addEventListener("keydown", onKey, true);
  };

  const observeDrops = () => {
    createEffect(
      () => [projectId(), scrollerElement()] as const,
      ([currentProjectId, tabsScrollerEl]) => {
        let disposed = false;
        let stopDragEvents: (() => void) | null = null;
        let stopTransferEvents: (() => void) | null = null;
        const runTransfers = createFilesTabTransfers({ projectId, closeBuffer, onFileTabMovedOut });
        transfers = runTransfers;
        void runTransfers.observe()
          .then((stop) => { if (disposed) stop(); else stopTransferEvents = stop; })
          .catch((err) => console.debug("[item-window] listen for tab transfer failed", err));
        scheduleFileTabDropTargetSync();
        const observer =
          typeof ResizeObserver === "undefined"
            ? null
            : new ResizeObserver(scheduleFileTabDropTargetSync);
        const stopLayoutSettle = onShellLayoutSettled(scheduleFileTabDropTargetSync);
        if (tabsScrollerEl) observer?.observe(tabsScrollerEl);
        window.addEventListener("resize", scheduleFileTabDropTargetSync);
        void listenFileTabWindowDrag((event) => {
          if (event.projectId !== currentProjectId) return;
          if (event.phase === "leave") {
            if (externalDrop()?.dragLabel === event.dragLabel)
              setExternalDrop(null);
            return;
          }
          const target = dropTargetFromPoint(event.positionX);
          if (event.phase === "hover") {
            setExternalDrop({ dragLabel: event.dragLabel, target });
            return;
          }
          const accepted = acceptExternalTabDrop(event, target);
          if (externalDrop()?.dragLabel === event.dragLabel) setExternalDrop(null);
          if (!event.transfer) return;
          const settle = accepted ? commitFileTabTransfer : returnFileTabTransfer;
          void settle(event.dragLabel).catch((err) => console.debug("[item-window] settle tab transfer failed", err));
        })
          .then((stop) => {
            if (disposed) stop();
            else {
              stopDragEvents = stop;
              fileTabDropReady = true;
              scheduleFileTabDropTargetSync();
            }
          })
          .catch((err) =>
            console.debug("[item-window] listen for tab drag failed", err),
          );
        return () => {
          disposed = true;
          activeDragCleanup?.();
          activeDragCleanup = null;
          fileTabDropReady = false;
          observer?.disconnect();
          stopLayoutSettle();
          window.removeEventListener("resize", scheduleFileTabDropTargetSync);
          stopDragEvents?.();
          stopTransferEvents?.();
          runTransfers.dispose();
          setExternalDrop(null);
          void clearFileTabDropTarget().catch((err) =>
            console.debug("[item-window] clear tab drop target failed", err),
          );
        };
      },
    );
  };
  return {
    dragKey,
    visibleDropAt,
    pullOffPreview,
    onTabPointerDown,
    observeDrops,
    acceptExternalTabDrop,
    pullOffWithoutNativeDrag,
  };
}
