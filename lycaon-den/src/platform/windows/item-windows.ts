import { createSignal } from "solid-js";
import { invoke } from "@tauri-apps/api/core";
import { TAURI_PLATFORM } from "../../../shared/shell-vocabulary.generated.ts";
import { isTauriRuntime, tauriPlatform, type TauriPlatform } from "../runtime.ts";
import { listenHostEvent } from "./window-channel.ts";

export type OpenItemWindowArgs =
  | {
      kind: "session";
      projectId: string;
      sessionId: string;
      title: string;
      position?: ItemWindowDropPosition;
    }
  | {
      kind: "file";
      projectId: string;
      rootId: string;
      path: string;
      /** A file outside the project is opened by its ID. */
      fileId?: string;
      worktreeId?: string;
      branchId?: string;
      title: string;
      position?: ItemWindowDropPosition;
    }
  | {
      kind: "context";
      projectId: string;
      stageId: string;
      title: string;
      position?: ItemWindowDropPosition;
    };

/** Screen coordinates of the tab drop. */
export type ItemWindowDropPosition = {
  x: number;
  y: number;
};

/** Controls the native window created during a tab drag. */
export type FileTabWindowDrag = {
  begin: (
    bufferKey: string,
    position: ItemWindowDropPosition,
  ) => Promise<string>;
  move: (label: string, position: ItemWindowDropPosition) => Promise<boolean>;
  finish: (
    label: string,
    position: ItemWindowDropPosition,
  ) => Promise<boolean>;
  cancel: (label: string) => Promise<boolean>;
  /**
   * Carries the tab with a native drag (Linux, where windows have no global
   * position) and resolves to the shell's transfer token.
   */
  transfer?: (bufferKey: string) => Promise<string>;
};

/** How a native tab transfer settled for its initiating window. */
export type FileTabTransferSettled = {
  token: string;
  outcome: "committed" | "cancelled";
};

export type FileTabWindowDragEvent = {
  phase: "hover" | "leave" | "drop";
  dragLabel: string;
  projectId: string;
  rootId: string;
  path: string;
  /** A file outside the project is opened by its ID. */
  fileId?: string;
  worktreeId?: string;
  branchId?: string;
  title: string;
  /** Client coordinates in the receiving window. */
  positionX: number;
  positionY: number;
  /** A native drag delivery the recipient commits or returns; `dragLabel` is its token. */
  transfer: boolean;
};

export type ItemWindowView = {
  label: string;
  title: string;
  /** Host-assigned workspace view slot. Stable for this app lifetime. */
  viewNumber: number;
  kind: "session" | "file" | "context";
  projectId: string;
  sessionId?: string;
  rootId?: string;
  path?: string;
  /** A file outside the project is opened by its ID. */
  fileId?: string;
  worktreeId?: string;
  branchId?: string;
  stageId?: string;
};

let inventoryReadyNow = false;
const [inventoryReady, publishInventoryReady] = createSignal(false);

export function itemWindowInventoryReady(): boolean {
  inventoryReady();
  return inventoryReadyNow;
}

function setInventoryReady(next: boolean): void {
  inventoryReadyNow = next;
  publishInventoryReady(next);
}

let currentViews: readonly ItemWindowView[] = [];
const [views, publishViews] = createSignal(currentViews);

function setViews(next: readonly ItemWindowView[]): void {
  currentViews = next;
  publishViews(next);
}
type ViewMirror = { users: number; ready: Promise<void>; stop: () => void };
let viewMirror: ViewMirror | undefined;

/** Live native window registry. */
export function itemWindowViews(): readonly ItemWindowView[] {
  views();
  return currentViews;
}

export async function openItemWindow(
  args: OpenItemWindowArgs,
): Promise<void> {
  if (!isTauriRuntime()) throw new Error("Item windows require the desktop shell");
  await invoke("open_item_window", {
    kind: args.kind,
    projectId: args.projectId,
    sessionId: args.kind === "session" ? args.sessionId : null,
    rootId: args.kind === "file" ? args.rootId : null,
    path: args.kind === "file" ? args.path : null,
    fileId: args.kind === "file" ? (args.fileId ?? null) : null,
    worktreeId: args.kind === "file" ? (args.worktreeId ?? null) : null,
    branchId: args.kind === "file" ? (args.branchId ?? null) : null,
    stageId: args.kind === "context" ? args.stageId : null,
    title: args.title,
    positionX: args.position?.x ?? null,
    positionY: args.position?.y ?? null,
  });
}

export async function beginFileItemWindowDrag(
  args: Extract<OpenItemWindowArgs, { kind: "file" }> & {
    position: ItemWindowDropPosition;
  },
): Promise<string> {
  if (!isTauriRuntime()) throw new Error("Item windows require the desktop shell");
  return await invoke<string>("begin_file_item_window_drag", {
    projectId: args.projectId,
    rootId: args.rootId,
    path: args.path,
    fileId: args.fileId ?? null,
    worktreeId: args.worktreeId ?? null,
    branchId: args.branchId ?? null,
    title: args.title,
    positionX: args.position.x,
    positionY: args.position.y,
  });
}

/**
 * Whether cross-window file tab transfer uses a native drag on the given
 * platform (Linux, where windows have no global position).
 */
export function supportsNativeFileTabTransfer(
  platform: TauriPlatform | null = tauriPlatform(),
): boolean {
  return platform === TAURI_PLATFORM.LINUX;
}

/** Starts a native drag for the tab while the pointer button is held. */
export async function beginFileTabTransfer(args: Omit<Extract<OpenItemWindowArgs, { kind: "file" }>, "kind" | "position">): Promise<string> {
  if (!isTauriRuntime()) throw new Error("Item windows require the desktop shell");
  return await invoke<string>("begin_native_file_tab_drag", {
    projectId: args.projectId,
    rootId: args.rootId,
    path: args.path,
    fileId: args.fileId ?? null,
    worktreeId: args.worktreeId ?? null,
    branchId: args.branchId ?? null,
    title: args.title,
  });
}

/** The tab's latest draft is published; the recipient may open it. */
export async function readyFileTabTransfer(token: string): Promise<void> {
  await invoke("ready_file_tab_transfer", { token });
}

/** The draft could not be published; the tab stays with this window. */
export async function abandonFileTabTransfer(token: string): Promise<void> {
  await invoke("abandon_file_tab_transfer", { token });
}

/** This window opened the delivered tab. */
export async function commitFileTabTransfer(token: string): Promise<void> {
  await invoke("commit_file_tab_transfer", { token });
}

/** This window could not open the delivered tab. */
export async function returnFileTabTransfer(token: string): Promise<void> {
  await invoke("return_file_tab_transfer", { token });
}

export async function listenFileTabTransfer(
  handler: (event: FileTabTransferSettled) => void,
): Promise<() => void> {
  return await listenHostEvent<FileTabTransferSettled>(
    "file-tab-transfer",
    ({ payload }) => handler(payload),
  );
}

export async function moveItemWindowDrag(
  label: string,
  position: ItemWindowDropPosition,
): Promise<boolean> {
  return await invoke<boolean>("move_item_window_drag", {
    label,
    positionX: position.x,
    positionY: position.y,
  });
}

export async function finishItemWindowDrag(
  label: string,
  position: ItemWindowDropPosition,
): Promise<boolean> {
  return await invoke<boolean>("finish_item_window_drag", {
    label,
    positionX: position.x,
    positionY: position.y,
  });
}

export async function cancelItemWindowDrag(label: string): Promise<boolean> {
  return await invoke<boolean>("cancel_item_window_drag", { label });
}

/** Reloading cancels pending tab drags and releases their hidden windows. */
export async function discardPendingItemWindowDrags(): Promise<void> {
  if (!isTauriRuntime()) return;
  try {
    await invoke("discard_pending_item_window_drags");
  } catch (err) {
    console.debug("[item-window] discard pending drags failed", err);
  }
}

/** Success-aware drop-target cache avoids duplicate IPC without hiding retries. */
let confirmedDropTarget: string | null = null;
let confirmedDropTargetSeq = 0;
let nextDropTargetSeq = 0;
let pendingDropTargetCount = 0;
let latestInFlightDropTarget: {
  key: string | null;
  seq: number;
  promise: Promise<void>;
} | null = null;

function publishFileTabDropTargetState(
  targetKey: string | null,
  dispatch: () => Promise<void>,
): Promise<void> {
  if (
    latestInFlightDropTarget &&
    latestInFlightDropTarget.key === targetKey &&
    pendingDropTargetCount === 1
  ) {
    return latestInFlightDropTarget.promise;
  }
  if (pendingDropTargetCount === 0 && confirmedDropTarget === targetKey) {
    return Promise.resolve();
  }
  const seq = ++nextDropTargetSeq;
  pendingDropTargetCount += 1;
  const promise = (async () => {
    try {
      await dispatch();
      if (seq > confirmedDropTargetSeq) {
        confirmedDropTarget = targetKey;
        confirmedDropTargetSeq = seq;
      }
    } finally {
      pendingDropTargetCount -= 1;
      if (latestInFlightDropTarget?.seq === seq) {
        latestInFlightDropTarget = null;
      }
    }
  })();
  latestInFlightDropTarget = { key: targetKey, seq, promise };
  return promise;
}

export async function updateFileTabDropTarget(
  projectId: string,
  rect: Pick<DOMRect, "x" | "y" | "width" | "height">,
): Promise<void> {
  if (!isTauriRuntime()) return;
  const targetKey = [projectId, rect.x, rect.y, rect.width, rect.height].join(
    "\u0000",
  );
  await publishFileTabDropTargetState(targetKey, () =>
    invoke("update_file_tab_drop_target", {
      projectId,
      x: rect.x,
      y: rect.y,
      width: rect.width,
      height: rect.height,
    }),
  );
}

export async function clearFileTabDropTarget(): Promise<void> {
  if (!isTauriRuntime()) return;
  await publishFileTabDropTargetState(null, () =>
    invoke("clear_file_tab_drop_target"),
  );
}


export async function closeCurrentPeerWindow(): Promise<boolean> {
  if (!isTauriRuntime()) return false;
  const { getCurrentWebviewWindow } = await import(
    "@tauri-apps/api/webviewWindow"
  );
  await getCurrentWebviewWindow().close();
  return true;
}

export async function listenFileTabWindowDrag(
  handler: (event: FileTabWindowDragEvent) => void,
): Promise<() => void> {
  return await listenHostEvent<FileTabWindowDragEvent>(
    "file-tab-window-drag",
    ({ payload }) => handler(payload),
  );
}

export async function focusItemWindow(label: string): Promise<boolean> {
  if (!isTauriRuntime()) return false;
  try {
    return await invoke<boolean>("focus_item_window", { label });
  } catch {
    return false;
  }
}

export async function closeItemWindow(label: string): Promise<boolean> {
  if (!isTauriRuntime()) return false;
  try {
    return await invoke<boolean>("close_item_window", { label });
  } catch {
    return false;
  }
}

/** Shares one native registry subscription across mounted shells. */
export async function startItemWindowViewMirror(): Promise<() => void> {
  if (!isTauriRuntime()) {
    setViews([]);
    setInventoryReady(true);
    return () => {};
  }
  if (!viewMirror) {
    setInventoryReady(false);
    setViews([]);
    const mirror: ViewMirror = { users: 0, ready: Promise.resolve(), stop: () => {} };
    viewMirror = mirror;
    mirror.ready = (async () => {
      let receivedEvent = false;
      try {
        mirror.stop = await listenHostEvent<ItemWindowView[]>(
          "item-window-views-changed",
          (event) => {
            if (viewMirror !== mirror) return;
            receivedEvent = true;
            setViews(event.payload);
            setInventoryReady(true);
          },
        );
        try {
          const initial = await invoke<ItemWindowView[]>("list_item_window_views");
          if (viewMirror === mirror && !receivedEvent) {
            setViews(initial);
            setInventoryReady(true);
          }
        } catch (error) {
          if (!receivedEvent) throw error;
        }
      } catch (error) {
        if (viewMirror === mirror) {
          viewMirror = undefined;
          setInventoryReady(false);
        }
        mirror.stop();
        throw error;
      }
    })();
  }
  const mirror = viewMirror;
  mirror.users++;
  await mirror.ready;
  let stopped = false;
  return () => {
    if (stopped) return;
    stopped = true;
    if (--mirror.users !== 0) return;
    if (viewMirror === mirror) { viewMirror = undefined; setInventoryReady(false); }
    mirror.stop();
  };
}
