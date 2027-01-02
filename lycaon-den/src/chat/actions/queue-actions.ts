import { sessionModeView } from "../session/session-mode-state.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { QueueDraft, QueueMutateRequest } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE, QUEUE_MUTATE_OP } from "../../api/vocab.generated.ts";

/** Ignore refreshes older than their triggering event. */
export async function refreshQueue(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  minRevision = 0,
): Promise<QueueDraft | undefined> {
  if (!sessionId.trim()) return undefined;
  const epoch = appStore.state.sessionViewEpoch;
  const draft = await client.getSessionQueue(sessionId);
  if (minRevision > 0 && draft.revision < minRevision) {
    return undefined;
  }
  return appStore.actions.setQueueDraft(sessionId, epoch, draft) ? draft : undefined;
}

async function mutateQueue(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  body: Omit<QueueMutateRequest, "expected_revision">,
  expectedRevisionOverride?: number,
): Promise<QueueDraft | undefined> {
  const sid = sessionId.trim();
  if (!sid) return undefined;
  const epoch = appStore.state.sessionViewEpoch;
  const activeSessionId = appStore.state.currentSession?.id?.trim();
  const matchesActive = !activeSessionId || activeSessionId === sid;
  const revision = matchesActive
    ? (expectedRevisionOverride ?? appStore.state.queueDraft?.revision ?? 0)
    : expectedRevisionOverride;
  if (revision === undefined) return undefined;
  const upgrading = (body.op === QUEUE_MUTATE_OP.SEND || body.op === QUEUE_MUTATE_OP.FIRE_NOW) &&
    sessionModeView(appStore, sid).upgrade !== undefined;
  try {
    const draft = await client.updateSessionQueue(sid, {
      ...body,
      ...(upgrading && { mode: "agent" as const }),
      expected_revision: revision,
    });
    appStore.actions.setQueueDraft(sid, epoch, draft);
    return draft;
  } catch (err) {
    if (
      err instanceof LycaonApiError && err.code === API_ERROR_CODE.QUEUE_REVISION_CONFLICT &&
      appStore.state.sessionViewEpoch === epoch &&
      appStore.state.currentSession?.id.trim() === sid
    ) {
      await refreshQueue(appStore, client, sid);
    }
    throw err;
  }
}

export const removeQueueItems = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemIds: string[],
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "remove", item_ids: itemIds }, expectedRevision);

export const reorderQueue = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  orderedIds: string[],
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "reorder", item_ids: orderedIds }, expectedRevision);

export const updateQueueItem = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemId: string,
  text: string,
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "update", item_ids: [itemId], text }, expectedRevision);

export const linkQueueItems = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemIds: string[],
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "link", item_ids: itemIds }, expectedRevision);

export const unlinkQueueItems = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemIds: string[],
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "unlink", item_ids: itemIds }, expectedRevision);

export const fireQueueItemNow = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemId: string,
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "fire_now", item_ids: [itemId] }, expectedRevision);

export const sendQueue = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "send" }, expectedRevision);

/** Return an unclaimed reservation to the editable queue. */
export const cancelQueueSend = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  expectedRevision?: number,
) => mutateQueue(appStore, client, sessionId, { op: "cancel_send" }, expectedRevision);

export const setQueueHold = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  hold: boolean,
  transient = false,
  expectedRevision?: number,
  clientId?: string,
) =>
  mutateQueue(appStore, client, sessionId, {
    op: "hold",
    hold,
    ...(transient && { transient: true, ...(clientId ? { client_id: clientId } : {}) }),
  }, expectedRevision);
