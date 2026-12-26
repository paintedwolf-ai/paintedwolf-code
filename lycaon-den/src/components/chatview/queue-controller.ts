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
type InFlightItem = { goal: ItemGoal; promise: Promise<boolean> };
type ItemRecord = { desired?: ItemGoal; inFlight?: InFlightItem };
type ChatQueueRecord = {
  items: Map<string, ItemRecord>;
  holdDesired: boolean;
  holdInFlight?: boolean;
  arrangeDepth: number;
  savingCount: number;
  failedHold: boolean;
  pending: Promise<void>;
  chainCount: number;
  chainFailed: boolean;
  chainRevision?: number;
};

type QueueSessionMemory = { chats: Map<string, ChatQueueRecord>; rev: Accessor<number>; touch: () => void };
const sessionMemoryByStore = new WeakMap<AppStore, QueueSessionMemory>();

function getQueueSessionMemory(appStore: AppStore): QueueSessionMemory {
  let memory = sessionMemoryByStore.get(appStore);
  if (!memory) {
    const [rev, setRev] = createSignal(0);
    memory = { chats: new Map(), rev, touch: () => setRev((n) => n + 1) };
    sessionMemoryByStore.set(appStore, memory);
  }
  return memory;
}

const goalsEqual = (a?: ItemGoal, b?: ItemGoal): boolean =>
  a === b ||
  (a?.kind === "removed" && b?.kind === "removed") ||
  (a?.kind === "text" && b?.kind === "text" && a.text.trim() === b.text.trim());

type QueueActionOptions = {
  /** When true, skips execution if an earlier step in the chat's active chain failed. */
  dependsOnChain?: boolean;
  /** Marks an arrange mutation whose in-flight status keeps the arranging hold active. */
  arrangeMutation?: boolean;
  /** Marks a per-window arrange-hold request whose host handler skips expected_revision. */
  transientHold?: boolean;
  /** Called only when this step actually runs and succeeds. */
  onSuccess?: (draft?: QueueDraft) => void;
};

/** Controls persistent pauses and per-window arranging holds via one per-chat store record. */
export function createQueueController(deps: QueueControllerDeps): QueueController {
  const memory = getQueueSessionMemory(deps.appStore);
  const myClientId = deps.clientId ?? clientIdentity();
  const [arranging, setArranging] = createSignal(false);
  let localArrangeDepth = 0;
  let localArrangeSid = "";

  const getChat = (sid: string): ChatQueueRecord => {
    let chat = memory.chats.get(sid);
    if (!chat) {
      chat = { items: new Map(), holdDesired: false, arrangeDepth: 0, savingCount: 0, failedHold: false, pending: Promise.resolve(), chainCount: 0, chainFailed: false };
      memory.chats.set(sid, chat);
    }
    return chat;
  };

  const draftFor = (sid: string): QueueDraft | null => deps.appStore.state.queueDrafts?.[sid] ?? null;

  const confirmedGoal = (sid: string, itemId: string, fallback?: string): ItemGoal | undefined => {
    const draft = draftFor(sid);
    if (draft) {
      const found = draft.queue_items.find((it) => it.id === itemId);
      return found ? { kind: "text", text: found.text } : { kind: "removed" };
    }
    return fallback !== undefined ? { kind: "text", text: fallback } : undefined;
  };

  const setItem = (sid: string, itemId: string, rec?: ItemRecord) => {
    const chat = getChat(sid);
    if (!rec || (!rec.desired && !rec.inFlight)) {
      if (!chat.items.delete(itemId)) return;
    } else {
      chat.items.set(itemId, rec);
    }
    memory.touch();
  };

  const pruneMatchedItems = (sid: string, draft: QueueDraft | null) => {
    const chat = memory.chats.get(sid);
    if (!draft || !chat) return;
    let changed = false;
    for (const [itemId, rec] of [...chat.items.entries()]) {
      if (rec.inFlight) continue;
      const found = draft.queue_items.find((it) => it.id === itemId);
      const host: ItemGoal = found ? { kind: "text", text: found.text } : { kind: "removed" };
      // A desired edit ends when the host has the exact text or the item is gone.
      if (!rec.desired || host.kind === "removed" || goalsEqual(rec.desired, host)) {
        chat.items.delete(itemId);
        changed = true;
      }
    }
    if (changed) memory.touch();
  };

  const hasPendingItems = (sid: string): boolean => {
    const chat = memory.chats.get(sid);
    if (!chat) return false;
    for (const [itemId, rec] of chat.items.entries()) {
      if (rec.inFlight) return true;
      if (rec.desired && !goalsEqual(rec.desired, confirmedGoal(sid, itemId))) return true;
    }
    return false;
  };

  const reconcile = (sid: string, dependsOnChain = true) => {
    if (!sid) return;
    const draft = draftFor(sid);
    pruneMatchedItems(sid, draft);
    const chat = getChat(sid);
    const wasDesired = chat.holdDesired;
    const wantHold = chat.arrangeDepth > 0 || chat.savingCount > 0 || chat.failedHold || hasPendingItems(sid);
    chat.holdDesired = wantHold;
    const hostHeld = draft ? Boolean(draft.arranging_clients?.includes(myClientId)) : wasDesired;
    if (wantHold === (chat.holdInFlight ?? hostHeld)) return;

    chat.holdInFlight = wantHold;
    let ok = false;
    void runQueueAction(
      sid,
      (s, c, id, rev) => setQueueHold(s, c, id, wantHold, true, rev, myClientId),
      { dependsOnChain: wantHold ? false : dependsOnChain, transientHold: true, onSuccess: () => { ok = true; } },
    ).finally(() => {
      if (chat.holdInFlight === wantHold) chat.holdInFlight = undefined;
      if (ok && chat.holdDesired !== wantHold && chat.holdInFlight === undefined) reconcile(sid, false);
    });
  };

  const runQueueAction = (
    sessionId: string,
    action: (appStore: AppStore, client: NonNullable<ReturnType<typeof getLycaonClient>>, sessionId: string, expectedRevision: number) => Promise<QueueDraft | undefined | void>,
    options: QueueActionOptions = {},
  ): Promise<boolean> => {
    if (!sessionId) return Promise.resolve(false);
    const chat = getChat(sessionId);
    const projectId = deps.appStore.state.currentSession?.project_id ?? "";
    const seenRevision = draftFor(sessionId)?.revision ?? 0;
    const dependsOnChain = options.dependsOnChain ?? true;
    const arrangeMutation = options.arrangeMutation ?? false;
    chat.chainCount += 1;
    if (arrangeMutation) chat.savingCount += 1;

    let resolveResult!: (ok: boolean) => void;
    const result = new Promise<boolean>((resolve) => { resolveResult = resolve; });

    const run = async () => {
      try {
        if (dependsOnChain && chat.chainFailed) { resolveResult(false); return; }
        const client = getLycaonClient();
        if (!client) { resolveResult(false); return; }
        const expectedRevision = chat.chainRevision ?? seenRevision;
        const draft = await action(deps.appStore, client, sessionId, expectedRevision);
        if (draft && typeof draft.revision === "number") {
          chat.chainRevision = !options.transientHold || draft.revision <= expectedRevision + 1 ? draft.revision : undefined;
        }
        if (arrangeMutation) chat.failedHold = false;
        options.onSuccess?.(draft ?? undefined);
        resolveResult(true);
      } catch (err: unknown) {
        if (dependsOnChain) chat.chainFailed = true;
        if (arrangeMutation && (Boolean(draftFor(sessionId)?.arranging_clients?.includes(myClientId)) || chat.holdDesired)) {
          chat.failedHold = true;
        }
        // Queue failures have no inline status surface.
        reportSessionNoticeError(err, projectId, sessionId);
        resolveResult(false);
      } finally {
        if (arrangeMutation) chat.savingCount -= 1;
        chat.chainCount -= 1;
        if (chat.chainCount === 0) { chat.chainFailed = false; chat.chainRevision = undefined; }
        if (arrangeMutation) reconcile(sessionId, true);
      }
    };
    chat.pending = chat.pending.then(run, run);
    return result;
  };

  const sendItemGoal = (sid: string, itemId: string, goal: ItemGoal): Promise<boolean> => {
    const normalized: ItemGoal = goal.kind === "text" ? { kind: "text", text: goal.text.trim() } : { kind: "removed" };
    const cur = memory.chats.get(sid)?.items.get(itemId);
    const confirmed = confirmedGoal(sid, itemId);
    if (goalsEqual(normalized, cur?.inFlight?.goal ?? confirmed)) {
      setItem(sid, itemId, !cur?.inFlight && goalsEqual(normalized, confirmed) ? undefined : { desired: normalized, inFlight: cur?.inFlight });
      reconcile(sid, true);
      return cur?.inFlight ? cur.inFlight.promise : Promise.resolve(true);
    }
    const req = normalized.kind === "removed"
      ? (s: AppStore, c: NonNullable<ReturnType<typeof getLycaonClient>>, id: string, rev: number) => removeQueueItems(s, c, id, [itemId], rev)
      : (s: AppStore, c: NonNullable<ReturnType<typeof getLycaonClient>>, id: string, rev: number) => updateQueueItem(s, c, id, itemId, normalized.text, rev);
    const promise = runQueueAction(sid, req, {
      arrangeMutation: true,
      dependsOnChain: true,
      onSuccess: (draft) => {
        const latest = memory.chats.get(sid)?.items.get(itemId);
        if (!latest) return;
        const inFlight = latest.inFlight?.goal === normalized ? undefined : latest.inFlight;
        const desired = !inFlight && goalsEqual(latest.desired, normalized) ? undefined : latest.desired;
        setItem(sid, itemId, { desired, inFlight });
        if (draft) pruneMatchedItems(sid, draft);
      },
    }).finally(() => {
      const latest = memory.chats.get(sid)?.items.get(itemId);
      if (!latest || latest.inFlight?.goal !== normalized) return;
      const desired = goalsEqual(latest.desired, confirmedGoal(sid, itemId)) ? undefined : latest.desired;
      setItem(sid, itemId, { desired, inFlight: undefined });
    });
    setItem(sid, itemId, { desired: normalized, inFlight: { goal: normalized, promise } });
    return promise;
  };

  const flushSessionItems = (sid: string, onlyItemId?: string): { removedTarget: boolean } => {
    const chat = memory.chats.get(sid);
    if (!chat) return { removedTarget: false };
    const entries = onlyItemId !== undefined
      ? (chat.items.has(onlyItemId) ? [[onlyItemId, chat.items.get(onlyItemId)!] as const] : [])
      : [...chat.items.entries()];
    let removedTarget = false;
    for (const [itemId, rec] of entries) {
      if (!rec.desired) continue;
      const goal: ItemGoal = rec.desired.kind === "text" && !rec.desired.text.trim() ? { kind: "removed" } : rec.desired;
      if (goal.kind === "removed" && onlyItemId === itemId) removedTarget = true;
      void sendItemGoal(sid, itemId, goal);
    }
    return { removedTarget };
  };

  const adjustArrange = (delta: number, dependsOnChain: boolean) => {
    const sid = localArrangeSid || deps.sessionId();
    if (!sid) return;
    if (delta > 0 && localArrangeDepth === 0) localArrangeSid = sid;
    const applied = delta < 0 ? -Math.min(localArrangeDepth, -delta) : delta;
    localArrangeDepth += applied;
    if (localArrangeDepth === 0) localArrangeSid = "";
    setArranging(localArrangeDepth > 0);
    if (applied !== 0) {
      const chat = getChat(sid);
      chat.arrangeDepth = Math.max(0, chat.arrangeDepth + applied);
    }
    reconcile(sid, dependsOnChain);
  };

  createEffect(
    () => {
      const sid = deps.sessionId();
      return [sid, sid ? deps.appStore.state.queueDrafts?.[sid] : undefined, deps.appStore.state.sidecarStatus] as const;
    },
    ([sid, _draft, status]) => {
      if (sid && (status === "connected" || status === undefined)) untrack(() => reconcile(sid, false));
    },
  );

  onCleanup(() => adjustArrange(-localArrangeDepth, false));

  return {
    arranging,
    unsavedText: (itemId) => {
      memory.rev();
      const desired = memory.chats.get(deps.sessionId())?.items.get(itemId)?.desired;
      return !desired ? undefined : desired.kind === "removed" ? "" : desired.text;
    },
    setDraftText: (itemId, text, savedText) => {
      const sid = deps.sessionId();
      if (!sid) return;
      const cur = memory.chats.get(sid)?.items.get(itemId);
      const confirmed = confirmedGoal(sid, itemId, savedText);
      const goal: ItemGoal = text.trim() ? { kind: "text", text } : { kind: "removed" };
      setItem(sid, itemId, !cur?.inFlight && goalsEqual(goal, confirmed) ? undefined : { desired: goal, inFlight: cur?.inFlight });
      reconcile(sid, false);
    },
    discardDraft: (itemId) => {
      const sid = deps.sessionId();
      if (!sid) return;
      const cur = memory.chats.get(sid)?.items.get(itemId);
      setItem(sid, itemId, cur?.inFlight ? { ...cur, desired: undefined } : undefined);
      if (!hasPendingItems(sid)) getChat(sid).failedHold = false;
      reconcile(sid, true);
    },
    beginArrange: () => adjustArrange(1, false),
    endArrange: () => { if (localArrangeDepth > 0) adjustArrange(-1, true); },
    setPaused: (paused) => {
      const sid = deps.sessionId();
      if (!paused) flushSessionItems(sid);
      return runQueueAction(sid, (s, c, id, rev) => setQueueHold(s, c, id, paused, false, rev), {
        dependsOnChain: !paused,
        onSuccess: () => { if (!paused) getChat(sid).failedHold = false; },
      });
    },
    fireNow: (id) => {
      const sid = deps.sessionId();
      if (flushSessionItems(sid, id).removedTarget) return Promise.resolve(false);
      return runQueueAction(sid, (s, c, sessionId, rev) => fireQueueItemNow(s, c, sessionId, id, rev), {
        dependsOnChain: true,
        onSuccess: () => deps.onSend?.(),
      });
    },
    remove: (id) => sendItemGoal(deps.sessionId(), id, { kind: "removed" }),
    link: (ids) => runQueueAction(deps.sessionId(), (s, c, sid, rev) => linkQueueItems(s, c, sid, ids, rev), { arrangeMutation: true }),
    unlink: (ids) => runQueueAction(deps.sessionId(), (s, c, sid, rev) => unlinkQueueItems(s, c, sid, ids, rev), { arrangeMutation: true }),
    reorder: (ids) => runQueueAction(deps.sessionId(), (s, c, sid, rev) => reorderQueue(s, c, sid, ids, rev), { arrangeMutation: true }),
    update: (id, text) => {
      const trimmed = text.trim();
      return sendItemGoal(deps.sessionId(), id, trimmed ? { kind: "text", text: trimmed } : { kind: "removed" });
    },
    send: () => {
      const sid = deps.sessionId();
      flushSessionItems(sid);
      return runQueueAction(sid, (s, c, sessionId, rev) => sendQueue(s, c, sessionId, rev), {
        dependsOnChain: true,
        onSuccess: (draft) => {
          deps.onSend?.();
          getChat(sid).failedHold = false;
          if (draft) pruneMatchedItems(sid, draft);
        },
      });
    },
    cancelSend: () => runQueueAction(deps.sessionId(), (s, c, sid, rev) => cancelQueueSend(s, c, sid, rev)),
  };
}
