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
): Promise<void> {
  if (!sessionId.trim()) return;
  const epoch = appStore.state.sessionViewEpoch;
  const expectedRevision = appStore.state.queueDraft?.revision ?? 0;
  const upgrading = (body.op === QUEUE_MUTATE_OP.SEND || body.op === QUEUE_MUTATE_OP.FIRE_NOW) &&
    sessionModeView(appStore, sessionId).upgrade !== undefined;
  try {
    const draft = await client.updateSessionQueue(sessionId, {
      ...body,
      ...(upgrading && { mode: "agent" as const }),
      expected_revision: expectedRevision,
    });
    appStore.actions.setQueueDraft(sessionId, epoch, draft);
  } catch (err) {
    if (
      err instanceof LycaonApiError && err.code === API_ERROR_CODE.QUEUE_REVISION_CONFLICT &&
      appStore.state.sessionViewEpoch === epoch &&
      appStore.state.currentSession?.id.trim() === sessionId.trim()
    ) {
      await refreshQueue(appStore, client, sessionId);
    }
    throw err;
  }
}

export const removeQueueItems = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemIds: string[],
) => mutateQueue(appStore, client, sessionId, { op: "remove", item_ids: itemIds });

export const reorderQueue = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  orderedIds: string[],
) => mutateQueue(appStore, client, sessionId, { op: "reorder", item_ids: orderedIds });

export const updateQueueItem = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemId: string,
  text: string,
) => mutateQueue(appStore, client, sessionId, { op: "update", item_ids: [itemId], text });

export const linkQueueItems = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemIds: string[],
) => mutateQueue(appStore, client, sessionId, { op: "link", item_ids: itemIds });

export const unlinkQueueItems = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemIds: string[],
) => mutateQueue(appStore, client, sessionId, { op: "unlink", item_ids: itemIds });

export const fireQueueItemNow = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  itemId: string,
) => mutateQueue(appStore, client, sessionId, { op: "fire_now", item_ids: [itemId] });

export const sendQueue = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
) => mutateQueue(appStore, client, sessionId, { op: "send" });

/** Return an unclaimed reservation to the editable queue. */
export const cancelQueueSend = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
) => mutateQueue(appStore, client, sessionId, { op: "cancel_send" });

export const setQueueHold = (
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  hold: boolean,
  transient = false,
) =>
  mutateQueue(appStore, client, sessionId, {
    op: "hold",
    hold,
    ...(transient && { transient: true }),
  });
