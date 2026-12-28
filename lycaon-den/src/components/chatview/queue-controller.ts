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
  holdAcquired: boolean;
  holdFailed: boolean;
  mutationFailed: boolean;
};

type QueueActionFn = (
  appStore: AppStore,
  client: NonNullable<ReturnType<typeof getLycaonClient>>,
  sessionId: string,
  expectedRevision?: number,
) => Promise<QueueDraft | void>;

function withOptionalRevision<Args extends unknown[]>(
  fn: (...args: [...Args, number?]) => Promise<QueueDraft | void>,
  args: Args,
  rev: number | undefined,
): Promise<QueueDraft | void> {
  return rev === undefined ? fn(...args) : fn(...args, rev);
}

/** Controls persistent pauses and transient arrangement holds. */
export function createQueueController(deps: QueueControllerDeps): QueueController {
  const [arranging, setArranging] = createSignal(false);
  let arrangeDepth = 0;
  let activeArrange: ArrangeCycle | undefined;
  const sessionChains = new Map<string, Promise<void>>();
  const sessionRevisions = new Map<string, number>();
  const pendingReleases = new Map<string, number>();

  const matchesActiveSession = (sid: string): boolean => {
    const activeId = deps.appStore.state.currentSession?.id?.trim();
    return !activeId || activeId === sid;
  };

  const rememberActiveRevision = (sid: string): void => {
    if (!matchesActiveSession(sid)) return;
    const rev = deps.appStore.state.queueDraft?.revision;
    if (rev !== undefined) sessionRevisions.set(sid, rev);
  };

  const pruneSessionRevision = (sid: string): void => {
    if (!sessionChains.has(sid) && activeArrange?.sessionId !== sid) {
      sessionRevisions.delete(sid);
    }
  };

  const runQueueAction = (
    action: QueueActionFn,
    opts?: {
      sessionId?: string;
      projectId?: string;
      shouldRun?: () => boolean;
      onSuccess?: () => void;
      onFailure?: () => void;
      onSettled?: () => void;
    },
  ) => {
    const client = getLycaonClient();
    if (!client) {
      opts?.onSettled?.();
      return;
    }
    const sessionId = (opts?.sessionId ?? deps.sessionId()).trim();
    if (!sessionId) {
      opts?.onSettled?.();
      return;
    }
    const projectId = opts?.projectId ?? (deps.appStore.state.currentSession?.project_id ?? "");
    rememberActiveRevision(sessionId);

    const exec = async () => {
      if (opts?.shouldRun && !opts.shouldRun()) return;
      try {
        const revision = matchesActiveSession(sessionId)
          ? undefined
          : sessionRevisions.get(sessionId);
        const draft = await action(deps.appStore, client, sessionId, revision);
        if (draft) sessionRevisions.set(sessionId, draft.revision);
        opts?.onSuccess?.();
      } catch (err: unknown) {
        opts?.onFailure?.();
        // Queue failures have no inline status surface.
        reportSessionNoticeError(err, projectId, sessionId);
      }
    };

    const prior = sessionChains.get(sessionId);
    const run = prior ? prior.then(exec, exec) : exec();
    const settled = run.finally(() => {
      opts?.onSettled?.();
      if (sessionChains.get(sessionId) === settled) {
        sessionChains.delete(sessionId);
        pruneSessionRevision(sessionId);
      }
    });
    sessionChains.set(sessionId, settled);
  };

  const releaseArrangeCycle = (cycle: ArrangeCycle) => {
    if (cycle.holdBeforeArrange) {
      pruneSessionRevision(cycle.sessionId);
      return;
    }
    pendingReleases.set(cycle.sessionId, (pendingReleases.get(cycle.sessionId) ?? 0) + 1);
    runQueueAction(
      (s, c, sid, rev) => withOptionalRevision(setQueueHold, [s, c, sid, false], rev),
      {
        sessionId: cycle.sessionId,
        projectId: cycle.projectId,
        // Never release an intentional pause, a hold we never acquired, or after a failed edit.
        shouldRun: () =>
          cycle.holdAcquired &&
          !cycle.holdBeforeArrange &&
          !cycle.holdFailed &&
          !cycle.mutationFailed,
        onSettled: () => {
          const remaining = (pendingReleases.get(cycle.sessionId) ?? 1) - 1;
          if (remaining <= 0) pendingReleases.delete(cycle.sessionId);
          else pendingReleases.set(cycle.sessionId, remaining);
        },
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
    // A pending transient release means the currently visible hold is from the prior cycle, not an intentional pause.
    const hasPendingRelease = (pendingReleases.get(sid) ?? 0) > 0;
    const holdBeforeArrange = !hasPendingRelease && matchesActiveSession(sid)
      ? (deps.appStore.state.queueDraft?.hold ?? false)
      : false;
    const cycle: ArrangeCycle = {
      sessionId: sid,
      projectId: deps.appStore.state.currentSession?.project_id ?? "",
      holdBeforeArrange,
      holdAcquired: false,
      holdFailed: false,
      mutationFailed: false,
    };
    activeArrange = cycle;
    setArranging(true);
    if (!holdBeforeArrange) {
      runQueueAction(
        (s, c, sId, rev) => withOptionalRevision(setQueueHold, [s, c, sId, true], rev),
        {
          sessionId: cycle.sessionId,
          projectId: cycle.projectId,
          onSuccess: () => {
            cycle.holdAcquired = true;
          },
          onFailure: () => {
            cycle.holdFailed = true;
            cycle.mutationFailed = true;
          },
        },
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
      // Do not silently replay an edit against competing changes if the cycle's initial hold failed.
      shouldRun: () => !targetCycle || !targetCycle.holdFailed,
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
      if (paused) pendingReleases.delete(sid);
      runQueueAction(
        (s, c, sId, rev) => withOptionalRevision(setQueueHold, [s, c, sId, paused], rev),
        { sessionId: sid },
      );
    },
    fireNow: (id) => {
      deps.onSend?.();
      runQueueAction((s, c, sid, rev) => withOptionalRevision(fireQueueItemNow, [s, c, sid, id], rev));
    },
    remove: (id) => runArrangeMutation((s, c, sid, rev) =>
      withOptionalRevision(removeQueueItems, [s, c, sid, [id]], rev),
    ),
    link: (ids) => runArrangeMutation((s, c, sid, rev) =>
      withOptionalRevision(linkQueueItems, [s, c, sid, ids], rev),
    ),
    unlink: (ids) => runArrangeMutation((s, c, sid, rev) =>
      withOptionalRevision(unlinkQueueItems, [s, c, sid, ids], rev),
    ),
    reorder: (ids) => runArrangeMutation((s, c, sid, rev) =>
      withOptionalRevision(reorderQueue, [s, c, sid, ids], rev),
    ),
    update: (id, text) => runArrangeMutation((s, c, sid, rev) =>
      withOptionalRevision(updateQueueItem, [s, c, sid, id, text], rev),
    ),
    send: () => {
      deps.onSend?.();
      arrangeDepth = 0;
      activeArrange = undefined;
      setArranging(false);
      runQueueAction((s, c, sid, rev) => withOptionalRevision(sendQueue, [s, c, sid], rev));
    },
    cancelSend: () => runQueueAction((s, c, sid, rev) =>
      withOptionalRevision(cancelQueueSend, [s, c, sid], rev),
    ),
  };
}
