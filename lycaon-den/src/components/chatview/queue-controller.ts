import { createSignal, onCleanup, type Accessor } from "solid-js";
import type { QueueDraft } from "../../api/types.ts";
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
  setPaused: (paused: boolean) => void;
  fireNow: (itemId: string) => void;
  remove: (itemId: string) => void;
  link: (itemIds: string[]) => void;
  unlink: (itemIds: string[]) => void;
  reorder: (orderedIds: string[]) => void;
  update: (itemId: string, text: string) => void;
  send: () => void;
  /** Releases a reservation the turn has not taken yet. */
  cancelSend: () => void;
};

type ArrangeCycle = {
  sessionId: string;
  projectId: string;
  holdBeforeArrange: boolean;
  mutationFailed: boolean;
};

type QueueActionFn = (
  appStore: AppStore,
  client: NonNullable<ReturnType<typeof getLycaonClient>>,
  sessionId: string,
  expectedRevision?: number,
) => Promise<QueueDraft | void>;

/** Controls persistent pauses and transient arrangement holds. */
export function createQueueController(deps: QueueControllerDeps): QueueController {
  const [arranging, setArranging] = createSignal(false);
  let arrangeDepth = 0;
  let activeArrange: ArrangeCycle | undefined;
  const sessionChains = new Map<string, Promise<void>>();
  const sessionRevisions = new Map<string, number>();

  const matchesActiveSession = (sid: string): boolean => {
    const activeId = deps.appStore.state.currentSession?.id?.trim();
    return !activeId || activeId === sid;
  };

  const rememberActiveRevision = (sid: string): void => {
    if (!matchesActiveSession(sid)) return;
    const rev = deps.appStore.state.queueDraft?.revision;
    if (rev !== undefined) sessionRevisions.set(sid, rev);
  };

  const runQueueAction = (
    action: QueueActionFn,
    opts?: {
      sessionId?: string;
      projectId?: string;
      shouldRun?: () => boolean;
      onFailure?: () => void;
    },
  ) => {
    const client = getLycaonClient();
    if (!client) return;
    const sessionId = (opts?.sessionId ?? deps.sessionId()).trim();
    if (!sessionId) return;
    const projectId = opts?.projectId ?? (deps.appStore.state.currentSession?.project_id ?? "");
    rememberActiveRevision(sessionId);

    const exec = async () => {
      if (opts?.shouldRun && !opts.shouldRun()) return;
      try {
        const revision = matchesActiveSession(sessionId)
          ? (deps.appStore.state.queueDraft?.revision ?? sessionRevisions.get(sessionId))
          : sessionRevisions.get(sessionId);
        const draft = await action(deps.appStore, client, sessionId, revision);
        if (draft) sessionRevisions.set(sessionId, draft.revision);
      } catch (err: unknown) {
        opts?.onFailure?.();
        // Queue failures have no inline status surface.
        reportSessionNoticeError(err, projectId, sessionId);
      }
    };

    const prior = sessionChains.get(sessionId);
    const run = prior ? prior.then(exec, exec) : exec();
    const settled = run.finally(() => {
      if (sessionChains.get(sessionId) === settled) sessionChains.delete(sessionId);
    });
    sessionChains.set(sessionId, settled);
  };

  const releaseArrangeCycle = (cycle: ArrangeCycle) => {
    if (cycle.holdBeforeArrange) return;
    runQueueAction(
      (s, c, sid, rev) => (rev === undefined ? setQueueHold(s, c, sid, false) : setQueueHold(s, c, sid, false, rev)),
      {
        sessionId: cycle.sessionId,
        projectId: cycle.projectId,
        // Never release an intentional pause or blindly unhold after a failed edit.
        shouldRun: () => !cycle.holdBeforeArrange && !cycle.mutationFailed,
      },
    );
  };

  const beginArrange = () => {
    const sid = deps.sessionId().trim();
    if (!sid) return;
    if (arrangeDepth > 0 && activeArrange && activeArrange.sessionId !== sid) {
      const prior = activeArrange;
      activeArrange = undefined;
      arrangeDepth = 0;
      setArranging(false);
      releaseArrangeCycle(prior);
    }
    arrangeDepth += 1;
    if (arrangeDepth > 1) return;
    const holdBeforeArrange = matchesActiveSession(sid)
      ? (deps.appStore.state.queueDraft?.hold ?? false)
      : false;
    const cycle: ArrangeCycle = {
      sessionId: sid,
      projectId: deps.appStore.state.currentSession?.project_id ?? "",
      holdBeforeArrange,
      mutationFailed: false,
    };
    activeArrange = cycle;
    setArranging(true);
    if (!holdBeforeArrange) {
      runQueueAction(
        (s, c, sId, rev) => (rev === undefined ? setQueueHold(s, c, sId, true) : setQueueHold(s, c, sId, true, rev)),
        { sessionId: cycle.sessionId, projectId: cycle.projectId },
      );
    }
  };

  const endArrange = () => {
    if (arrangeDepth === 0) return;
    arrangeDepth -= 1;
    if (arrangeDepth > 0) return;
    setArranging(false);
    const cycle = activeArrange;
    activeArrange = undefined;
    if (cycle) releaseArrangeCycle(cycle);
  };

  // Release transient holds when the card unmounts.
  onCleanup(() => {
    if (arrangeDepth > 0 && activeArrange) {
      const cycle = activeArrange;
      activeArrange = undefined;
      arrangeDepth = 0;
      releaseArrangeCycle(cycle);
    }
  });

  const runArrangeMutation = (action: QueueActionFn) => {
    const cycle = activeArrange;
    const sid = deps.sessionId().trim();
    const targetCycle = cycle && cycle.sessionId === sid ? cycle : undefined;
    runQueueAction(action, {
      sessionId: sid,
      onFailure: () => {
        if (targetCycle) targetCycle.mutationFailed = true;
      },
    });
  };

  return {
    arranging,
    beginArrange,
    endArrange,
    setPaused: (paused) => {
      const sid = deps.sessionId().trim();
      // Rebase the restored hold state during arrangement for the same session.
      if (activeArrange && activeArrange.sessionId === sid) {
        activeArrange.holdBeforeArrange = paused;
      }
      runQueueAction(
        (s, c, sId, rev) => (rev === undefined ? setQueueHold(s, c, sId, paused) : setQueueHold(s, c, sId, paused, rev)),
        { sessionId: sid },
      );
    },
    fireNow: (id) => {
      deps.onSend?.();
      runQueueAction((s, c, sid, rev) =>
        rev === undefined ? fireQueueItemNow(s, c, sid, id) : fireQueueItemNow(s, c, sid, id, rev),
      );
    },
    remove: (id) => runArrangeMutation((s, c, sid, rev) =>
      rev === undefined ? removeQueueItems(s, c, sid, [id]) : removeQueueItems(s, c, sid, [id], rev),
    ),
    link: (ids) => runArrangeMutation((s, c, sid, rev) =>
      rev === undefined ? linkQueueItems(s, c, sid, ids) : linkQueueItems(s, c, sid, ids, rev),
    ),
    unlink: (ids) => runArrangeMutation((s, c, sid, rev) =>
      rev === undefined ? unlinkQueueItems(s, c, sid, ids) : unlinkQueueItems(s, c, sid, ids, rev),
    ),
    reorder: (ids) => runArrangeMutation((s, c, sid, rev) =>
      rev === undefined ? reorderQueue(s, c, sid, ids) : reorderQueue(s, c, sid, ids, rev),
    ),
    update: (id, text) => runArrangeMutation((s, c, sid, rev) =>
      rev === undefined ? updateQueueItem(s, c, sid, id, text) : updateQueueItem(s, c, sid, id, text, rev),
    ),
    send: () => {
      deps.onSend?.();
      arrangeDepth = 0;
      activeArrange = undefined;
      setArranging(false);
      runQueueAction((s, c, sid, rev) =>
        rev === undefined ? sendQueue(s, c, sid) : sendQueue(s, c, sid, rev),
      );
    },
    cancelSend: () => runQueueAction((s, c, sid, rev) =>
      rev === undefined ? cancelQueueSend(s, c, sid) : cancelQueueSend(s, c, sid, rev),
    ),
  };
}
