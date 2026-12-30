import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import type { PromptAcceptedResponse, PromptRequest } from "../../api/types.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { pendingAttachmentsForSession } from "../composer/composer-attachment-store.ts";
import {
  clearComposerDocumentAttachments,
  updateComposerDocumentDraft,
} from "../composer/composer-document-store.ts";
import { composerDraftForSession, flushComposerDraftsToDisk } from "../composer/composer-drafts.ts";
import { promptPartsFromPendingAttachments } from "../composer/prompt-parts.ts";

/** Raised when a prompt acceptance receipt omits or disagrees with the submitted operation_id. */
export class PromptReceiptMismatchError extends Error {
  constructor() {
    super("Prompt receipt operation_id does not match the submitted operation.");
    this.name = "PromptReceiptMismatchError";
  }
}

/** True when the host may have admitted the prompt without delivering a matching receipt. */
export function isUncertainPromptReceiptError(error: unknown): boolean {
  return error instanceof BackendTransportError || error instanceof PromptReceiptMismatchError;
}

/** True when the host returned a clear non-retryable refusal rather than a server or transport failure. */
export function isClearPromptRefusal(error: unknown): boolean {
  if (!(error instanceof LycaonApiError)) return false;
  if (error.retryable === true) return false;
  return error.code !== API_ERROR_CODE.INTERNAL_ERROR;
}

/**
 * Submits a prompt and verifies that the receipt matches `operationId`.
 * Repeats the same request once on a lost answer or mismatched receipt so the
 * host replays its stored row instead of admitting a duplicate prompt.
 * Host refusals (such as 4xx API errors) are never retried.
 */
export async function sendPromptWithReceiptRetry(
  send: () => Promise<PromptAcceptedResponse>,
  operationId: string,
  canRetry?: () => boolean,
): Promise<PromptAcceptedResponse> {
  for (let attempt = 0; attempt < 2; attempt++) {
    try {
      const accepted = await send();
      if (accepted.operation_id === operationId) return accepted;
      throw new PromptReceiptMismatchError();
    } catch (error) {
      if (attempt === 0 && isUncertainPromptReceiptError(error) && (!canRetry || canRetry())) {
        continue;
      }
      throw error;
    }
  }
  throw new PromptReceiptMismatchError();
}

export type RetainedPromptRetry = {
  projectId: string;
  fingerprint: string;
  draftFingerprint: string;
  request: PromptRequest;
};

type SessionPromptTracking = {
  inFlight: Set<string>;
  retained?: RetainedPromptRetry;
  arrivedIds: Set<string>;
};

const trackingByStore = new WeakMap<object, Map<string, SessionPromptTracking>>();

function getTracking(appStore: AppStore, sessionId: string): SessionPromptTracking | undefined {
  return trackingByStore.get(appStore.actions)?.get(sessionId);
}

function ensureTracking(appStore: AppStore, sessionId: string): SessionPromptTracking {
  let bySession = trackingByStore.get(appStore.actions);
  if (!bySession) {
    bySession = new Map();
    trackingByStore.set(appStore.actions, bySession);
  }
  let tracking = bySession.get(sessionId);
  if (!tracking) {
    tracking = { inFlight: new Set(), arrivedIds: new Set() };
    bySession.set(sessionId, tracking);
  }
  return tracking;
}

function pruneTracking(appStore: AppStore, sessionId: string): void {
  const bySession = trackingByStore.get(appStore.actions);
  const tracking = bySession?.get(sessionId);
  if (!bySession || !tracking) return;
  if (tracking.inFlight.size === 0 && !tracking.retained) {
    bySession.delete(sessionId);
    if (bySession.size === 0) trackingByStore.delete(appStore.actions);
  }
}

/**
 * Single rule answering whether `operationId` has already arrived in `sessionId`,
 * via a remembered message/queue echo (including for closed chats) or the loaded transcript.
 */
export function hasPromptArrived(
  appStore: AppStore,
  sessionId: string,
  operationId: string,
): boolean {
  const id = operationId.trim();
  if (!id) return false;
  if (getTracking(appStore, sessionId)?.arrivedIds.has(id)) return true;
  return (
    appStore.state.transcriptSessionId?.trim() === sessionId.trim() &&
    appStore.state.messages.some((m) => m.id === id)
  );
}

/** Registers an unanswered prompt operation so incoming echoes are remembered for it. */
export function trackInFlightPrompt(
  appStore: AppStore,
  sessionId: string,
  operationId: string,
): void {
  ensureTracking(appStore, sessionId).inFlight.add(operationId);
}

/** Releases an unanswered prompt operation and prunes chat tracking when idle. */
export function finishInFlightPrompt(
  appStore: AppStore,
  sessionId: string,
  operationId: string,
): void {
  const tracking = getTracking(appStore, sessionId);
  if (!tracking) return;
  tracking.inFlight.delete(operationId);
  pruneTracking(appStore, sessionId);
}

/**
 * Consumes a retained prompt retry entry when the person's content is unchanged
 * and the prompt has not yet arrived in the chat; otherwise discards any stale entry.
 */
export function takeRetainedPromptRetry(
  appStore: AppStore,
  sessionId: string,
  fingerprint: string,
): RetainedPromptRetry | undefined {
  const tracking = getTracking(appStore, sessionId);
  const retained = tracking?.retained;
  if (!tracking || !retained) return undefined;
  const arrived = hasPromptArrived(appStore, sessionId, retained.request.operation_id);
  tracking.retained = undefined;
  pruneTracking(appStore, sessionId);
  if (arrived || retained.fingerprint !== fingerprint) return undefined;
  return retained;
}

/** Binds an uncertain prompt request to its content fingerprint for a manual resend. */
export function retainPromptRetry(
  appStore: AppStore,
  sessionId: string,
  entry: RetainedPromptRetry,
): void {
  if (hasPromptArrived(appStore, sessionId, entry.request.operation_id)) return;
  ensureTracking(appStore, sessionId).retained = entry;
}

function clearRestoredDraftIfUnchanged(
  sessionId: string,
  retained: RetainedPromptRetry,
): void {
  const currentDraft = composerDraftForSession(sessionId).trim();
  const currentPending = pendingAttachmentsForSession(sessionId);
  if (!currentDraft && currentPending.length === 0) return;

  const currentParts = promptPartsFromPendingAttachments(currentPending);
  const currentDraftFingerprint = JSON.stringify({
    text: currentDraft,
    attachments: currentParts.attachments.length > 0 ? currentParts.attachments : undefined,
    references: currentParts.references.length > 0 ? currentParts.references : undefined,
    secrets: currentParts.secrets.length > 0 ? currentParts.secrets : undefined,
  });
  if (currentDraftFingerprint !== retained.draftFingerprint) return;

  const destination = { projectId: retained.projectId, sessionId };
  if (currentDraft) {
    updateComposerDocumentDraft(destination, "");
    void flushComposerDraftsToDisk();
  }
  if (currentPending.length > 0) {
    void clearComposerDocumentAttachments(destination).catch(() => undefined);
  }
}

/**
 * Records echoed message/queue IDs for a chat (open or closed) whenever an
 * unanswered or retained prompt exists for it, retiring any matching retained
 * entry and clearing its unchanged restored draft.
 */
export function recordPromptMessageEchoes(
  appStore: AppStore,
  sessionId: string,
  messageIds: readonly (string | undefined)[],
): void {
  const tracking = getTracking(appStore, sessionId);
  if (!tracking) return;

  for (const raw of messageIds) {
    const id = raw?.trim();
    if (!id) continue;
    if (tracking.inFlight.has(id) || tracking.retained?.request.operation_id === id) {
      tracking.arrivedIds.add(id);
    }
  }

  const retained = tracking.retained;
  if (!retained) return;
  const targetId = retained.request.operation_id;
  if (!tracking.arrivedIds.has(targetId)) return;

  tracking.retained = undefined;
  if (appStore.state.pendingSends[sessionId]?.some((entry) => entry.operationId === targetId)) {
    appStore.actions.removePendingSends(sessionId, [targetId]);
  }
  if (appStore.state.sessionActivity[sessionId]?.promptSubmissions?.some((hold) => hold.id === targetId)) {
    appStore.actions.releasePromptSubmission(sessionId, targetId);
  }
  clearRestoredDraftIfUnchanged(sessionId, retained);
  pruneTracking(appStore, sessionId);
}
