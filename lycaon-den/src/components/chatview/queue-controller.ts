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
  endArrange: (opts?: { discard?: boolean }) => void;
  /** Sets the persistent pause state. */
  setPaused: (paused: boolean) => void;
  fireNow: (itemId: string) => void;
  remove: (itemId: string) => Promise<boolean>;
  link: (itemIds: string[]) => void;
  unlink: (itemIds: string[]) => void;
  reorder: (orderedIds: string[]) => void;
  update: (itemId: string, text: string) => Promise<boolean>;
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

function callWithRevision<Args extends readonly unknown[]>(
  fn: (...args: [...Args, expectedRevision?: number]) => Promise<QueueDraft | void>,
  rev: number | undefined,
  ...args: Args
): Promise<QueueDraft | void> {
  return rev === undefined ? fn(...args) : fn(...args, rev);
}

/** Controls persistent pauses and transient arrangement holds. */
export function createQueueController(deps: QueueControllerDeps): QueueController {
  const [arranging, setArranging] = createSignal(false);
  let arrangeDepth = 0;
  let activeArrange: ArrangeCycle | undefined;
  const sessionChains = new Map<string, Promise<unknown>>();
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
  ): Promise<boolean> => {
    const client = getLycaonClient();
    if (!client) {
      opts?.onSettled?.();
      return Promise.resolve(false);
    }
    const sessionId = (opts?.sessionId ?? deps.sessionId()).trim();
    if (!sessionId) {
      opts?.onSettled?.();
      return Promise.resolve(false);
    }
    const projectId = opts?.projectId ?? (deps.appStore.state.currentSession?.project_id ?? "");
    rememberActiveRevision(sessionId);

    const exec = async (): Promise<boolean> => {
      if (opts?.shouldRun && !opts.shouldRun()) return false;
      try {
        const revision = matchesActiveSession(sessionId)
          ? undefined
          : sessionRevisions.get(sessionId);
        const draft = await action(deps.appStore, client, sessionId, revision);
        if (draft) sessionRevisions.set(sessionId, draft.revision);
        opts?.onSuccess?.();
        return true;
      } catch (err: unknown) {
        opts?.onFailure?.();
        // Queue failures have no inline status surface.
        reportSessionNoticeError(err, projectId, sessionId);
        return false;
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
    return run;
  };

  const releaseArrangeCycle = (cycle: ArrangeCycle) => {
    if (cycle.holdBeforeArrange) {
      pruneSessionRevision(cycle.sessionId);
      return;
    }
    pendingReleases.set(cycle.sessionId, (pendingReleases.get(cycle.sessionId) ?? 0) + 1);
    void runQueueAction(
      (s, c, sid, rev) => callWithRevision(setQueueHold, rev, s, c, sid, false),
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
      void runQueueAction(
        (s, c, sId, rev) => callWithRevision(setQueueHold, rev, s, c, sId, true),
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

  const endArrange = (opts?: { discard?: boolean }) => {
    if (arrangeDepth === 0) return;
    arrangeDepth -= 1;
    if (arrangeDepth > 0) return;
    setArranging(false);
    const cycle = activeArrange;
    activeArrange = undefined;
    if (cycle) {
      if (opts?.discard) cycle.mutationFailed = false;
      releaseArrangeCycle(cycle);
    }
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

  const runArrangeMutation = (action: QueueActionFn): Promise<boolean> => {
    const cycle = activeArrange;
    const sid = deps.sessionId().trim();
    const targetCycle = cycle && cycle.sessionId === sid ? cycle : undefined;
    const startedAfterHoldFailure = targetCycle?.holdFailed ?? false;
    return runQueueAction(action, {
      sessionId: sid,
      // Do not silently replay an edit queued before the cycle's initial hold failed;
      // an explicit retry after the conflict settles runs against the refreshed revision.
      shouldRun: () => !targetCycle || startedAfterHoldFailure || !targetCycle.holdFailed,
      onSuccess: () => {
        if (targetCycle) targetCycle.mutationFailed = false;
      },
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
      void runQueueAction(
        (s, c, sId, rev) => callWithRevision(setQueueHold, rev, s, c, sId, paused),
        { sessionId: sid },
      );
    },
    fireNow: (id) => {
      deps.onSend?.();
      void runQueueAction((s, c, sid, rev) => callWithRevision(fireQueueItemNow, rev, s, c, sid, id));
    },
    remove: (id) => runArrangeMutation((s, c, sid, rev) =>
      callWithRevision(removeQueueItems, rev, s, c, sid, [id]),
    ),
    link: (ids) => {
      void runArrangeMutation((s, c, sid, rev) => callWithRevision(linkQueueItems, rev, s, c, sid, ids));
    },
    unlink: (ids) => {
      void runArrangeMutation((s, c, sid, rev) => callWithRevision(unlinkQueueItems, rev, s, c, sid, ids));
    },
    reorder: (ids) => {
      void runArrangeMutation((s, c, sid, rev) => callWithRevision(reorderQueue, rev, s, c, sid, ids));
    },
    update: (id, text) => runArrangeMutation((s, c, sid, rev) =>
      callWithRevision(updateQueueItem, rev, s, c, sid, id, text),
    ),
    send: () => {
      deps.onSend?.();
      arrangeDepth = 0;
      activeArrange = undefined;
      setArranging(false);
      void runQueueAction((s, c, sid, rev) => callWithRevision(sendQueue, rev, s, c, sid));
    },
    cancelSend: () => {
      void runQueueAction((s, c, sid, rev) => callWithRevision(cancelQueueSend, rev, s, c, sid));
    },
  };
}
