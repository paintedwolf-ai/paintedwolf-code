import { createEffect, createSignal, onCleanup, untrack, type Accessor } from "solid-js";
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
import { clientIdentity } from "../../platform/connection/client-identity.ts";
import { reportSessionNoticeError } from "../../notices/notice-store.ts";
import type { QueueDraft } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";

export type QueueControllerDeps = {
  appStore: AppStore;
  sessionId: Accessor<string>;
  /** Window identity for per-window arranging holds (defaults to clientIdentity()). */
  clientId?: string;
  /** Marks an explicit user send. */
  onSend?: () => void;
};

export type QueueController = {
  arranging: Accessor<boolean>;
  /** Returns unsaved edit text for an item in the current session, if any. */
  unsavedText: (itemId: string) => string | undefined;
  /** Records unsaved edit text for an item. */
  setDraftText: (itemId: string, text: string, savedText?: string) => void;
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

type ItemGoal = { kind: "text"; text: string } | { kind: "removed" };
type ItemRecord = { desired?: ItemGoal; inFlight?: ItemGoal };
type HoldRecord = { desired: boolean; inFlight?: boolean };

type QueueSessionMemory = {
  items: Map<string, Map<string, ItemRecord>>;
  holds: Map<string, HoldRecord>;
  rev: Accessor<number>;
  touch: () => void;
};

const sessionMemoryByStore = new WeakMap<AppStore, QueueSessionMemory>();

function getQueueSessionMemory(appStore: AppStore): QueueSessionMemory {
  let memory = sessionMemoryByStore.get(appStore);
  if (!memory) {
    const [rev, setRev] = createSignal(0);
    memory = { items: new Map(), holds: new Map(), rev, touch: () => setRev((n) => n + 1) };
    sessionMemoryByStore.set(appStore, memory);
  }
  return memory;
}

const goalsEqual = (a?: ItemGoal, b?: ItemGoal): boolean =>
  a === b ||
  (a?.kind === "removed" && b?.kind === "removed") ||
  (a?.kind === "text" && b?.kind === "text" && a.text.trim() === b.text.trim());

type QueueActionOptions = {
  targetSessionId?: string;
  /** When true, skips execution if an earlier step in the active chain failed. */
  dependsOnChain?: boolean;
  /** Marks an arrange mutation whose in-flight status keeps the transient hold active. */
  arrangeMutation?: boolean;
  /** Marks a transient arrange-hold request whose host handler skips expected_revision. */
  transientHold?: boolean;
  /** Called only when this step actually runs and succeeds. */
  onSuccess?: (draft?: QueueDraft) => void;
};

/** Controls persistent pauses and per-window arranging holds. */
export function createQueueController(deps: QueueControllerDeps): QueueController {
  const memory = getQueueSessionMemory(deps.appStore);
  const myClientId = deps.clientId ?? clientIdentity();
  const [arranging, setArranging] = createSignal(false);
  let arrangeDepth = 0;
  let openSessionId = "";
  let savingCount = 0;
  let failedHold = false;

  let pending: Promise<void> = Promise.resolve();
  let chainCount = 0;
  let chainFailed = false;
  let chainRevision: number | undefined;
  let chainSessionId = "";

  const getHold = (sid: string): HoldRecord => {
    let hold = memory.holds.get(sid);
    if (!hold) {
      hold = { desired: false };
      memory.holds.set(sid, hold);
    }
    return hold;
  };

  const draftFor = (sid: string, draftOverride?: QueueDraft | null): QueueDraft | null => {
    if (draftOverride !== undefined) return draftOverride;
    const draftSessionId = deps.appStore.state.currentSession?.id ?? deps.sessionId();
    return sid === draftSessionId ? (deps.appStore.state.queueDraft ?? null) : null;
  };

  const confirmedGoal = (sid: string, itemId: string, fallback?: string, draftOverride?: QueueDraft | null): ItemGoal | undefined => {
    const draft = draftFor(sid, draftOverride);
    if (draft) {
      const found = draft.queue_items.find((it) => it.id === itemId);
      return found ? { kind: "text", text: found.text } : { kind: "removed" };
    }
    return fallback !== undefined ? { kind: "text", text: fallback } : undefined;
  };

  const setItem = (sid: string, itemId: string, rec?: ItemRecord) => {
    let map = memory.items.get(sid);
    if (!rec || (!rec.desired && !rec.inFlight)) {
      if (!map?.delete(itemId)) return;
      if (map.size === 0) memory.items.delete(sid);
    } else {
      if (!map) {
        map = new Map();
        memory.items.set(sid, map);
      }
      map.set(itemId, rec);
    }
    memory.touch();
  };

  const pruneMatchedItems = (sid: string, draft: QueueDraft | null) => {
    if (!draft) return;
    const map = memory.items.get(sid);
    if (!map) return;
    let changed = false;
    for (const [itemId, rec] of [...map.entries()]) {
      if (rec.inFlight) continue;
      const found = draft.queue_items.find((it) => it.id === itemId);
      const host: ItemGoal = found ? { kind: "text", text: found.text } : { kind: "removed" };
      // A desired edit ends when the host has the exact text or the item is gone.
      if (!rec.desired || host.kind === "removed" || goalsEqual(rec.desired, host)) {
        map.delete(itemId);
        changed = true;
      }
    }
    if (map.size === 0) memory.items.delete(sid);
    if (changed) memory.touch();
  };

  const hasPendingItems = (sid: string, draftOverride?: QueueDraft | null) => {
    const map = memory.items.get(sid);
    if (!map) return false;
    for (const [itemId, rec] of map.entries()) {
      if (rec.inFlight) return true;
      if (rec.desired && !goalsEqual(rec.desired, confirmedGoal(sid, itemId, undefined, draftOverride))) return true;
    }
    return false;
  };

  const reconcile = (dependsOnChain = true, targetOverride?: string, draftOverride?: QueueDraft | null) => {
    const targetId = targetOverride || deps.sessionId();
    if (!targetId) return;
    const draft = draftFor(targetId, draftOverride);
    pruneMatchedItems(targetId, draft);
    const hold = getHold(targetId);
    const wasDesired = hold.desired;
    const wantHold = arrangeDepth > 0 || savingCount > 0 || failedHold || hasPendingItems(targetId, draft);
    hold.desired = wantHold;
    const hostHeld = draft ? Boolean(draft.arranging_clients?.includes(myClientId)) : wasDesired;
    if (wantHold === (hold.inFlight ?? hostHeld)) return;

    hold.inFlight = wantHold;
    let ok = false;
    void runQueueAction(
      (s, c, sid, rev) => setQueueHold(s, c, sid, wantHold, true, rev, myClientId),
      { targetSessionId: targetId, dependsOnChain: wantHold ? false : dependsOnChain, transientHold: true, onSuccess: () => { ok = true; } },
    ).finally(() => {
      if (hold.inFlight === wantHold) hold.inFlight = undefined;
      if (ok && hold.desired !== wantHold && !hold.inFlight) reconcile(false, targetId);
    });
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
    if (arrangeMutation) savingCount += 1;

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
        const expectedRevision = chainRevision !== undefined && chainSessionId === sessionId ? chainRevision : seenRevision;
        const draft = await action(deps.appStore, client, sessionId, expectedRevision);
        if (draft && typeof draft.revision === "number") {
          if (!options.transientHold || draft.revision <= expectedRevision + 1) {
            chainRevision = draft.revision;
            chainSessionId = sessionId;
          } else {
            chainRevision = undefined;
            chainSessionId = "";
          }
        }
        if (arrangeMutation) failedHold = false;
        options.onSuccess?.(draft ?? undefined);
        resolveResult(true);
      } catch (err: unknown) {
        if (dependsOnChain) chainFailed = true;
        if (arrangeMutation && (Boolean(draftFor(sessionId)?.arranging_clients?.includes(myClientId)) || getHold(sessionId).desired)) failedHold = true;
        // Queue failures have no inline status surface.
        reportSessionNoticeError(err, projectId, sessionId);
        resolveResult(false);
      } finally {
        if (arrangeMutation) savingCount -= 1;
        chainCount -= 1;
        if (chainCount === 0) {
          chainFailed = false;
          chainRevision = undefined;
          chainSessionId = "";
        }
        if (arrangeMutation) reconcile(true, sessionId);
      }
    };
    pending = pending.then(run, run);
    return result;
  };

  const sendItemGoal = (sid: string, itemId: string, goal: ItemGoal): Promise<boolean> => {
    const normalized: ItemGoal = goal.kind === "text" ? { kind: "text", text: goal.text.trim() } : { kind: "removed" };
    const cur = memory.items.get(sid)?.get(itemId);
    const confirmed = confirmedGoal(sid, itemId);
    if (goalsEqual(normalized, cur?.inFlight ?? confirmed)) {
      setItem(sid, itemId, !cur?.inFlight && goalsEqual(normalized, confirmed) ? undefined : { desired: normalized, inFlight: cur?.inFlight });
      reconcile(true, sid);
      return Promise.resolve(true);
    }
    setItem(sid, itemId, { desired: normalized, inFlight: normalized });
    const req = normalized.kind === "removed"
      ? (s: AppStore, c: NonNullable<ReturnType<typeof getLycaonClient>>, id: string, rev: number) => removeQueueItems(s, c, id, [itemId], rev)
      : (s: AppStore, c: NonNullable<ReturnType<typeof getLycaonClient>>, id: string, rev: number) => updateQueueItem(s, c, id, itemId, normalized.text, rev);
    return runQueueAction(req, {
      targetSessionId: sid,
      arrangeMutation: true,
      dependsOnChain: true,
      onSuccess: (draft) => {
        const latest = memory.items.get(sid)?.get(itemId);
        if (!latest) return;
        const inFlight = latest.inFlight === normalized ? undefined : latest.inFlight;
        const desired = !inFlight && goalsEqual(latest.desired, normalized) ? undefined : latest.desired;
        setItem(sid, itemId, { desired, inFlight });
        if (draft) pruneMatchedItems(sid, draft);
      },
    }).finally(() => {
      const latest = memory.items.get(sid)?.get(itemId);
      if (!latest || latest.inFlight !== normalized) return;
      const desired = goalsEqual(latest.desired, confirmedGoal(sid, itemId)) ? undefined : latest.desired;
      setItem(sid, itemId, { desired, inFlight: undefined });
    });
  };

  const flushSessionItems = (sid: string, onlyItemId?: string): { removedTarget: boolean } => {
    const map = memory.items.get(sid);
    if (!map) return { removedTarget: false };
    const entries = onlyItemId !== undefined
      ? (map.has(onlyItemId) ? [[onlyItemId, map.get(onlyItemId)!] as const] : [])
      : [...map.entries()];
    let removedTarget = false;
    for (const [itemId, rec] of entries) {
      if (!rec.desired) continue;
      const goal: ItemGoal = rec.desired.kind === "text" && !rec.desired.text.trim() ? { kind: "removed" } : rec.desired;
      if (goal.kind === "removed" && onlyItemId === itemId) removedTarget = true;
      void sendItemGoal(sid, itemId, goal);
    }
    return { removedTarget };
  };

  createEffect(
    () => [deps.sessionId(), deps.appStore.state.queueDraft, deps.appStore.state.sidecarStatus] as const,
    ([sid, draft, status]) => {
      if (status === "connected" || status === undefined) {
        untrack(() => reconcile(false, sid, draft ?? null));
      }
    },
  );

  onCleanup(() => {
    const targetId = openSessionId || deps.sessionId();
    openSessionId = "";
    arrangeDepth = 0;
    setArranging(false);
    reconcile(false, targetId);
  });

  return {
    arranging,
    unsavedText: (itemId) => {
      memory.rev();
      const desired = memory.items.get(deps.sessionId())?.get(itemId)?.desired;
      return !desired ? undefined : desired.kind === "removed" ? "" : desired.text;
    },
    setDraftText: (itemId, text, savedText) => {
      const sid = deps.sessionId();
      if (!sid) return;
      const cur = memory.items.get(sid)?.get(itemId);
      const confirmed = confirmedGoal(sid, itemId, savedText);
      const goal: ItemGoal = text.trim() ? { kind: "text", text } : { kind: "removed" };
      setItem(sid, itemId, !cur?.inFlight && goalsEqual(goal, confirmed) ? undefined : { desired: goal, inFlight: cur?.inFlight });
      reconcile(false, sid);
    },
    discardDraft: (itemId) => {
      const sid = deps.sessionId();
      if (!sid) return;
      const cur = memory.items.get(sid)?.get(itemId);
      setItem(sid, itemId, cur?.inFlight ? { ...cur, desired: undefined } : undefined);
      if (!hasPendingItems(sid)) failedHold = false;
      reconcile(true, sid);
    },
    beginArrange: () => {
      if (arrangeDepth === 0) openSessionId = deps.sessionId();
      arrangeDepth += 1;
      setArranging(arrangeDepth > 0);
      reconcile(false, openSessionId);
    },
    endArrange: () => {
      if (arrangeDepth === 0) return;
      arrangeDepth -= 1;
      setArranging(arrangeDepth > 0);
      const target = openSessionId || deps.sessionId();
      if (arrangeDepth === 0) openSessionId = "";
      reconcile(true, target);
    },
    setPaused: (paused) => {
      const sid = deps.sessionId();
      if (!paused) flushSessionItems(sid);
      return runQueueAction((s, c, id, rev) => setQueueHold(s, c, id, paused, false, rev), {
        targetSessionId: sid,
        dependsOnChain: !paused,
        onSuccess: () => {
          if (!paused) failedHold = false;
        },
      });
    },
    fireNow: (id) => {
      const sid = deps.sessionId();
      if (flushSessionItems(sid, id).removedTarget) return Promise.resolve(false);
      return runQueueAction((s, c, sessionId, rev) => fireQueueItemNow(s, c, sessionId, id, rev), {
        targetSessionId: sid,
        dependsOnChain: true,
        onSuccess: () => deps.onSend?.(),
      });
    },
    remove: (id) => sendItemGoal(deps.sessionId(), id, { kind: "removed" }),
    link: (ids) => runQueueAction((s, c, sid, rev) => linkQueueItems(s, c, sid, ids, rev), { arrangeMutation: true }),
    unlink: (ids) => runQueueAction((s, c, sid, rev) => unlinkQueueItems(s, c, sid, ids, rev), { arrangeMutation: true }),
    reorder: (ids) => runQueueAction((s, c, sid, rev) => reorderQueue(s, c, sid, ids, rev), { arrangeMutation: true }),
    update: (id, text) => {
      const trimmed = text.trim();
      return sendItemGoal(deps.sessionId(), id, trimmed ? { kind: "text", text: trimmed } : { kind: "removed" });
    },
    send: () => {
      const sid = deps.sessionId();
      flushSessionItems(sid);
      return runQueueAction((s, c, sessionId, rev) => sendQueue(s, c, sessionId, rev), {
        targetSessionId: sid,
        dependsOnChain: true,
        onSuccess: (draft) => {
          deps.onSend?.();
          failedHold = false;
          if (draft) pruneMatchedItems(sid, draft);
        },
      });
    },
    cancelSend: () => runQueueAction((s, c, sid, rev) => cancelQueueSend(s, c, sid, rev)),
  };
}
