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
  /** Called only when this step actually runs and succeeds. */
  onSuccess?: () => void;
};

/** Controls persistent pauses and transient arrangement holds. */
export function createQueueController(deps: QueueControllerDeps): QueueController {
  const [arranging, setArranging] = createSignal(false);
  let arrangeDepth = 0;
  let ownsArrangeHold = false;
  let arrangeSessionId = "";
  let pending: Promise<void> = Promise.resolve();
  let chainCount = 0;
  let chainFailed = false;
  let chainRevision: number | undefined;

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
    chainCount += 1;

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
          chainRevision = draft.revision;
        }
        options.onSuccess?.();
        resolveResult(true);
      } catch (err: unknown) {
        if (dependsOnChain) {
          chainFailed = true;
        }
        // Queue failures have no inline status surface.
        reportSessionNoticeError(err, projectId, sessionId);
        resolveResult(false);
      } finally {
        chainCount -= 1;
        if (chainCount === 0) {
          chainFailed = false;
          chainRevision = undefined;
        }
      }
    };
    pending = pending.then(run, run);
    return result;
  };

  const releaseArrangeHold = (dependsOnChain: boolean) => {
    if (!ownsArrangeHold) return;
    const targetId = arrangeSessionId;
    if (!dependsOnChain) {
      ownsArrangeHold = false;
      arrangeSessionId = "";
      void runQueueAction(
        (s, c, sid, rev) => setQueueHold(s, c, sid, false, true, rev),
        { targetSessionId: targetId, dependsOnChain: false },
      );
      return;
    }
    void runQueueAction(
      (s, c, sid, rev) => {
        if (!ownsArrangeHold || arrangeSessionId !== targetId) {
          return Promise.resolve(undefined);
        }
        return setQueueHold(s, c, sid, false, true, rev);
      },
      {
        targetSessionId: targetId,
        dependsOnChain: true,
        onSuccess: () => {
          if (arrangeSessionId === targetId) {
            ownsArrangeHold = false;
            arrangeSessionId = "";
            arrangeDepth = 0;
            setArranging(false);
          }
        },
      },
    );
  };

  const beginArrange = () => {
    arrangeDepth += 1;
    if (arrangeDepth > 1) return;
    setArranging(true);
    ownsArrangeHold = true;
    arrangeSessionId = deps.sessionId();
    void runQueueAction(
      (s, c, sid, rev) => setQueueHold(s, c, sid, true, true, rev),
      { targetSessionId: arrangeSessionId, dependsOnChain: false },
    );
  };

  const endArrange = () => {
    if (arrangeDepth === 0) return;
    if (arrangeDepth > 1) {
      arrangeDepth -= 1;
      return;
    }
    if (chainCount === 0) {
      arrangeDepth = 0;
      setArranging(false);
    }
    releaseArrangeHold(true);
  };

  // Release transient holds when the card unmounts.
  onCleanup(() => {
    arrangeDepth = 0;
    setArranging(false);
    releaseArrangeHold(false);
  });

  return {
    arranging,
    beginArrange,
    endArrange,
    setPaused: (paused) =>
      runQueueAction((s, c, sid, rev) => setQueueHold(s, c, sid, paused, false, rev)),
    fireNow: (id) =>
      runQueueAction((s, c, sid, rev) => fireQueueItemNow(s, c, sid, id, rev), {
        onSuccess: () => deps.onSend?.(),
      }),
    remove: (id) =>
      runQueueAction((s, c, sid, rev) => removeQueueItems(s, c, sid, [id], rev)),
    link: (ids) =>
      runQueueAction((s, c, sid, rev) => linkQueueItems(s, c, sid, ids, rev)),
    unlink: (ids) =>
      runQueueAction((s, c, sid, rev) => unlinkQueueItems(s, c, sid, ids, rev)),
    reorder: (ids) =>
      runQueueAction((s, c, sid, rev) => reorderQueue(s, c, sid, ids, rev)),
    update: (id, text) =>
      runQueueAction((s, c, sid, rev) => updateQueueItem(s, c, sid, id, text, rev)),
    send: () =>
      runQueueAction((s, c, sid, rev) => sendQueue(s, c, sid, rev), {
        onSuccess: () => {
          deps.onSend?.();
          arrangeDepth = 0;
          ownsArrangeHold = false;
          arrangeSessionId = "";
          setArranging(false);
        },
      }),
    cancelSend: () =>
      runQueueAction((s, c, sid, rev) => cancelQueueSend(s, c, sid, rev)),
  };
}
