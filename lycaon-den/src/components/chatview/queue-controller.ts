import { createSignal, onCleanup, type Accessor } from "solid-js";
import {
  cancelQueueSend,
  fireQueueItemNow,
  sendQueue,
  linkQueueItems,
  removeQueueItems,
  reorderQueue,
  setQueueHold,
  unlinkQueueItems,
  updateQueueItem,
} from "../../chat/actions/queue-actions.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { reportSessionNoticeError } from "../../notices/notice-store.ts";
import type { QueueDraft } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";

export type QueueControllerDeps = {
  appStore: AppStore;
  sessionId: Accessor<string>;
  /** Marks an explicit user send. */
  onSend?: () => void;
};

export type QueueController = {
  arranging: Accessor<boolean>;
  /** Preserves an explicit pause across arrangement holds. */
  beginArrange: () => void;
  endArrange: () => void;
  /** Sets the persistent pause state. */
  setPaused: (paused: boolean) => Promise<boolean>;
  fireNow: (itemId: string) => Promise<boolean>;
  remove: (itemId: string) => Promise<boolean>;
  link: (itemIds: string[]) => Promise<boolean>;
  unlink: (itemIds: string[]) => Promise<boolean>;
  reorder: (orderedIds: string[]) => Promise<boolean>;
  update: (itemId: string, text: string) => Promise<boolean>;
  send: () => Promise<boolean>;
  /** Releases a reservation the turn has not taken yet. */
  cancelSend: () => Promise<boolean>;
};

type QueueActionOptions = {
  targetSessionId?: string;
  /** When true, skips execution if an earlier step in the active chain failed. */
  dependsOnChain?: boolean;
  /** Marks an arrange mutation whose in-flight status keeps the transient hold active. */
  arrangeMutation?: boolean;
  /** Marks a transient arrange-hold request whose host handler skips expected_revision. */
  transientHold?: boolean;
  /** Called only when this step actually runs and succeeds. */
  onSuccess?: () => void;
};

/** Controls persistent pauses and transient arrangement holds. */
export function createQueueController(deps: QueueControllerDeps): QueueController {
  const [arranging, setArranging] = createSignal(false);
  // Three separate facts govern the transient arrange hold:
  // 1. open editors/drags (arrangeDepth),
  // 2. arrange mutations currently in flight (savingCount),
  // 3. a hold retained after a failed arrange mutation (failedHold).
  let arrangeDepth = 0;
  let savingCount = 0;
  let failedHold = false;
  let hostArrangeHeld = false;
  let arrangeSessionId = "";
  let holdEpoch = 0;

  let pending: Promise<void> = Promise.resolve();
  let chainCount = 0;
  let chainFailed = false;
  let chainRevision: number | undefined;

  const needsArrangeHold = () => arrangeDepth > 0 || savingCount > 0 || failedHold;

  const syncArrangeHold = (dependsOnChain = true) => {
    const wantHold = needsArrangeHold();
    if (wantHold && !hostArrangeHeld) {
      hostArrangeHeld = true;
      arrangeSessionId = deps.sessionId();
      const targetId = arrangeSessionId;
      void runQueueAction(
        (s, c, sid, rev) => setQueueHold(s, c, sid, true, true, rev),
        { targetSessionId: targetId, dependsOnChain: false, transientHold: true },
      );
      return;
    }
    if (!wantHold && hostArrangeHeld) {
      hostArrangeHeld = false;
      const targetId = arrangeSessionId;
      arrangeSessionId = "";
      const releaseEpoch = holdEpoch;
      void runQueueAction(
        (s, c, sid, rev) => {
          if (releaseEpoch !== holdEpoch) return Promise.resolve(undefined);
          return setQueueHold(s, c, sid, false, true, rev);
        },
        { targetSessionId: targetId, dependsOnChain, transientHold: true },
      );
    }
  };

  const runQueueAction = (
    action: (
      appStore: AppStore,
      client: NonNullable<ReturnType<typeof getLycaonClient>>,
      sessionId: string,
      expectedRevision: number,
    ) => Promise<QueueDraft | undefined | void>,
    options: QueueActionOptions = {},
  ): Promise<boolean> => {
    const sessionId = options.targetSessionId ?? deps.sessionId();
    const projectId = deps.appStore.state.currentSession?.project_id ?? "";
    const seenRevision = deps.appStore.state.queueDraft?.revision ?? 0;
    const dependsOnChain = options.dependsOnChain ?? true;
    const arrangeMutation = options.arrangeMutation ?? false;
    chainCount += 1;
    if (arrangeMutation) {
      savingCount += 1;
    }

    let resolveResult!: (ok: boolean) => void;
    const result = new Promise<boolean>((resolve) => {
      resolveResult = resolve;
    });

    const run = async () => {
      try {
        if (dependsOnChain && chainFailed) {
          resolveResult(false);
          return;
        }
        const client = getLycaonClient();
        if (!client) {
          resolveResult(false);
          return;
        }
        const expectedRevision = dependsOnChain && chainRevision !== undefined
          ? chainRevision
          : seenRevision;
        const draft = await action(deps.appStore, client, sessionId, expectedRevision);
        if (draft && typeof draft.revision === "number") {
          if (!options.transientHold || draft.revision <= expectedRevision + 1) {
            chainRevision = draft.revision;
          } else {
            chainRevision = undefined;
          }
        }
        if (arrangeMutation) {
          failedHold = false;
        }
        options.onSuccess?.();
        resolveResult(true);
      } catch (err: unknown) {
        if (dependsOnChain) {
          chainFailed = true;
        }
        if (arrangeMutation && hostArrangeHeld) {
          failedHold = true;
        }
        // Queue failures have no inline status surface.
        reportSessionNoticeError(err, projectId, sessionId);
        resolveResult(false);
      } finally {
        if (arrangeMutation) {
          savingCount -= 1;
        }
        chainCount -= 1;
        if (chainCount === 0) {
          chainFailed = false;
          chainRevision = undefined;
        }
        if (arrangeMutation) {
          syncArrangeHold(true);
        }
      }
    };
    pending = pending.then(run, run);
    return result;
  };

  const beginArrange = () => {
    arrangeDepth += 1;
    setArranging(arrangeDepth > 0);
    syncArrangeHold(false);
  };

  const endArrange = () => {
    if (arrangeDepth === 0) return;
    arrangeDepth -= 1;
    setArranging(arrangeDepth > 0);
    syncArrangeHold(true);
  };

  // Release transient holds when the card unmounts.
  onCleanup(() => {
    arrangeDepth = 0;
    savingCount = 0;
    failedHold = false;
    setArranging(false);
    syncArrangeHold(false);
  });

  return {
    arranging,
    beginArrange,
    endArrange,
    setPaused: (paused) =>
      runQueueAction((s, c, sid, rev) => setQueueHold(s, c, sid, paused, false, rev), {
        onSuccess: () => {
          if (!paused) {
            failedHold = false;
            hostArrangeHeld = false;
            arrangeSessionId = "";
            holdEpoch += 1;
          }
        },
      }),
    fireNow: (id) =>
      runQueueAction((s, c, sid, rev) => fireQueueItemNow(s, c, sid, id, rev), {
        onSuccess: () => deps.onSend?.(),
      }),
    remove: (id) =>
      runQueueAction((s, c, sid, rev) => removeQueueItems(s, c, sid, [id], rev), {
        arrangeMutation: true,
      }),
    link: (ids) =>
      runQueueAction((s, c, sid, rev) => linkQueueItems(s, c, sid, ids, rev), {
        arrangeMutation: true,
      }),
    unlink: (ids) =>
      runQueueAction((s, c, sid, rev) => unlinkQueueItems(s, c, sid, ids, rev), {
        arrangeMutation: true,
      }),
    reorder: (ids) =>
      runQueueAction((s, c, sid, rev) => reorderQueue(s, c, sid, ids, rev), {
        arrangeMutation: true,
      }),
    update: (id, text) =>
      runQueueAction((s, c, sid, rev) => updateQueueItem(s, c, sid, id, text, rev), {
        arrangeMutation: true,
      }),
    send: () =>
      runQueueAction((s, c, sid, rev) => sendQueue(s, c, sid, rev), {
        onSuccess: () => {
          deps.onSend?.();
          arrangeDepth = 0;
          failedHold = false;
          hostArrangeHeld = false;
          arrangeSessionId = "";
          holdEpoch += 1;
          setArranging(false);
        },
      }),
    cancelSend: () =>
      runQueueAction((s, c, sid, rev) => cancelQueueSend(s, c, sid, rev)),
  };
}
