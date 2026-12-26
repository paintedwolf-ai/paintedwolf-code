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
  /** Returns unsaved edit text for an item in the current session, if any. */
  unsavedText: (itemId: string) => string | undefined;
  /** Records unsaved edit text for an item; clears it when matching savedText. */
  setDraftText: (itemId: string, text: string, savedText: string) => void;
  /** Explicitly discards unsaved edit text for an item (e.g. Escape). */
  discardDraft: (itemId: string) => void;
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

type UnsavedEditsMap = Readonly<Record<string, Readonly<Record<string, string>>>>;

type QueueSessionMemory = {
  /** Synchronous source of truth for imperative hold/save checks. */
  currentDrafts: UnsavedEditsMap;
  /** Reactive mirror for Solid JSX consumers. */
  drafts: Accessor<UnsavedEditsMap>;
  setDrafts: (next: UnsavedEditsMap) => void;
  heldSessions: Set<string>;
};

const sessionMemoryByStore = new WeakMap<AppStore, QueueSessionMemory>();

function getQueueSessionMemory(appStore: AppStore): QueueSessionMemory {
  let memory = sessionMemoryByStore.get(appStore);
  if (!memory) {
    const [drafts, setDrafts] = createSignal<UnsavedEditsMap>({});
    memory = { currentDrafts: {}, drafts, setDrafts, heldSessions: new Set() };
    sessionMemoryByStore.set(appStore, memory);
  }
  return memory;
}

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
  const memory = getQueueSessionMemory(deps.appStore);
  const [arranging, setArranging] = createSignal(false);
  // Four separate facts govern the transient arrange hold:
  // 1. open editors/drags (arrangeDepth),
  // 2. arrange mutations currently in flight (savingCount),
  // 3. a hold retained after a failed arrange mutation (failedHold),
  // 4. unsaved item edits stored per (session, item) outside the card.
  let arrangeDepth = 0;
  let savingCount = 0;
  let failedHold = false;
  let arrangeSessionId = "";
  let holdEpoch = 0;

  let pending: Promise<void> = Promise.resolve();
  let chainCount = 0;
  let chainFailed = false;
  let chainRevision: number | undefined;
  const inFlightDrafts = new Map<string, string>();
  const draftKey = (sessionId: string, itemId: string) => `${sessionId}\0${itemId}`;

  const hasUnsavedEdits = (sessionId: string) => {
    const sessionDrafts = memory.currentDrafts[sessionId];
    return !!sessionDrafts && Object.keys(sessionDrafts).length > 0;
  };

  const commitDrafts = (next: UnsavedEditsMap) => {
    memory.currentDrafts = next;
    memory.setDrafts(next);
  };

  const setSessionDraft = (sessionId: string, itemId: string, text: string) => {
    const prev = memory.currentDrafts;
    const sessionDrafts = prev[sessionId] ?? {};
    if (sessionDrafts[itemId] === text) return;
    commitDrafts({
      ...prev,
      [sessionId]: { ...sessionDrafts, [itemId]: text },
    });
  };

  const deleteSessionDraft = (sessionId: string, itemId: string) => {
    const prev = memory.currentDrafts;
    const sessionDrafts = prev[sessionId];
    if (!sessionDrafts || !(itemId in sessionDrafts)) return;
    const nextSession = { ...sessionDrafts };
    delete nextSession[itemId];
    const next = { ...prev };
    if (Object.keys(nextSession).length === 0) {
      delete next[sessionId];
    } else {
      next[sessionId] = nextSession;
    }
    commitDrafts(next);
  };

  const clearSessionDrafts = (sessionId: string) => {
    const prev = memory.currentDrafts;
    if (!(sessionId in prev)) return;
    const next = { ...prev };
    delete next[sessionId];
    commitDrafts(next);
  };

  const clearDraftIfMatches = (sessionId: string, itemId: string, savedText: string) => {
    const current = memory.currentDrafts[sessionId]?.[itemId];
    if (current !== undefined && current.trim() === savedText.trim()) {
      deleteSessionDraft(sessionId, itemId);
    }
  };

  const needsArrangeHold = (sessionId: string) =>
    arrangeDepth > 0 || savingCount > 0 || failedHold || hasUnsavedEdits(sessionId);

  const syncArrangeHold = (dependsOnChain = true, targetOverride?: string) => {
    const targetId = targetOverride || arrangeSessionId || deps.sessionId();
    if (!targetId) return;
    const wantHold = needsArrangeHold(targetId);
    const hostArrangeHeld = memory.heldSessions.has(targetId);
    if (wantHold && !hostArrangeHeld) {
      memory.heldSessions.add(targetId);
      arrangeSessionId = targetId;
      void runQueueAction(
        (s, c, sid, rev) => setQueueHold(s, c, sid, true, true, rev),
        { targetSessionId: targetId, dependsOnChain: false, transientHold: true },
      );
      return;
    }
    if (!wantHold && hostArrangeHeld) {
      memory.heldSessions.delete(targetId);
      if (arrangeSessionId === targetId) arrangeSessionId = "";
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
        if (arrangeMutation && memory.heldSessions.has(sessionId)) {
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
          syncArrangeHold(true, sessionId);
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

  // Release transient holds on unmount only when nothing unsaved or in flight remains.
  onCleanup(() => {
    const targetId = arrangeSessionId || deps.sessionId();
    arrangeDepth = 0;
    setArranging(false);
    syncArrangeHold(false, targetId);
  });

  const queueDraftUpdate = (sid: string, itemId: string, text: string): Promise<boolean> => {
    const trimmed = text.trim();
    const key = draftKey(sid, itemId);
    inFlightDrafts.set(key, trimmed);
    return runQueueAction((s, c, sessionId, rev) => updateQueueItem(s, c, sessionId, itemId, trimmed, rev), {
      targetSessionId: sid,
      arrangeMutation: true,
      dependsOnChain: true,
      onSuccess: () => clearDraftIfMatches(sid, itemId, trimmed),
    }).finally(() => {
      if (inFlightDrafts.get(key) === trimmed) {
        inFlightDrafts.delete(key);
      }
    });
  };

  const flushSessionDrafts = (sid: string, onlyItemId?: string): { removedTarget: boolean } => {
    const sessionDrafts = memory.currentDrafts[sid];
    if (!sessionDrafts) return { removedTarget: false };
    const entries = onlyItemId !== undefined
      ? (onlyItemId in sessionDrafts ? [[onlyItemId, sessionDrafts[onlyItemId]!] as const] : [])
      : Object.entries(sessionDrafts);
    let removedTarget = false;
    for (const [itemId, rawText] of entries) {
      const trimmed = rawText.trim();
      if (!trimmed) {
        if (onlyItemId !== undefined && itemId === onlyItemId) {
          removedTarget = true;
        }
        void runQueueAction((s, c, sessionId, rev) => removeQueueItems(s, c, sessionId, [itemId], rev), {
          targetSessionId: sid,
          arrangeMutation: true,
          dependsOnChain: true,
          onSuccess: () => deleteSessionDraft(sid, itemId),
        });
        continue;
      }
      if (inFlightDrafts.get(draftKey(sid, itemId)) === trimmed) {
        continue;
      }
      void queueDraftUpdate(sid, itemId, trimmed);
    }
    return { removedTarget };
  };

  return {
    arranging,
    unsavedText: (itemId) => memory.drafts()[deps.sessionId()]?.[itemId],
    setDraftText: (itemId, text, savedText) => {
      const sid = deps.sessionId();
      if (!sid) return;
      if (text.trim() === savedText) {
        deleteSessionDraft(sid, itemId);
      } else {
        setSessionDraft(sid, itemId, text);
        syncArrangeHold(false, sid);
      }
    },
    discardDraft: (itemId) => {
      const sid = deps.sessionId();
      if (!sid) return;
      deleteSessionDraft(sid, itemId);
      if (!hasUnsavedEdits(sid)) {
        failedHold = false;
      }
      syncArrangeHold(true, sid);
    },
    beginArrange,
    endArrange,
    setPaused: (paused) => {
      const sid = deps.sessionId();
      if (!paused) {
        flushSessionDrafts(sid);
      }
      return runQueueAction((s, c, id, rev) => setQueueHold(s, c, id, paused, false, rev), {
        targetSessionId: sid,
        dependsOnChain: !paused,
        onSuccess: () => {
          if (!paused) {
            failedHold = false;
            memory.heldSessions.delete(sid);
            if (arrangeSessionId === sid) arrangeSessionId = "";
            holdEpoch += 1;
          }
        },
      });
    },
    fireNow: (id) => {
      const sid = deps.sessionId();
      const { removedTarget } = flushSessionDrafts(sid, id);
      if (removedTarget) {
        return Promise.resolve(false);
      }
      return runQueueAction((s, c, sessionId, rev) => fireQueueItemNow(s, c, sessionId, id, rev), {
        targetSessionId: sid,
        dependsOnChain: true,
        onSuccess: () => deps.onSend?.(),
      });
    },
    remove: (id) => {
      const sid = deps.sessionId();
      return runQueueAction((s, c, sessionId, rev) => removeQueueItems(s, c, sessionId, [id], rev), {
        targetSessionId: sid,
        arrangeMutation: true,
        onSuccess: () => deleteSessionDraft(sid, id),
      });
    },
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
    update: (id, text) => {
      const sid = deps.sessionId();
      if (sid && memory.currentDrafts[sid]?.[id] === undefined) {
        setSessionDraft(sid, id, text);
      }
      return queueDraftUpdate(sid, id, text);
    },
    send: () => {
      const sid = deps.sessionId();
      flushSessionDrafts(sid);
      return runQueueAction((s, c, sessionId, rev) => sendQueue(s, c, sessionId, rev), {
        targetSessionId: sid,
        dependsOnChain: true,
        onSuccess: () => {
          deps.onSend?.();
          clearSessionDrafts(sid);
          arrangeDepth = 0;
          failedHold = false;
          memory.heldSessions.delete(sid);
          if (arrangeSessionId === sid) arrangeSessionId = "";
          holdEpoch += 1;
          setArranging(false);
        },
      });
    },
    cancelSend: () =>
      runQueueAction((s, c, sid, rev) => cancelQueueSend(s, c, sid, rev)),
  };
}
