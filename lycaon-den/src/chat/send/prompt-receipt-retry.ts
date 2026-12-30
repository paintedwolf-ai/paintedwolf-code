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

const retainedRetriesByStore = new WeakMap<object, Map<string, RetainedPromptRetry>>();

/**
 * Consumes a retained prompt request when the person's content is unchanged
 * and the prompt has not yet appeared in the chat, otherwise discards any
 * stale entry and builds a fresh request with a new UUID.
 */
export function takePromptRetryRequest(
  appStore: AppStore,
  sessionId: string,
  fingerprint: string,
  buildFreshRequest: (operationId: string) => PromptRequest,
): { request: PromptRequest; reused: boolean } {
  const bySession = retainedRetriesByStore.get(appStore.actions);
  const retained = bySession?.get(sessionId);
  if (bySession && retained) {
    bySession.delete(sessionId);
    if (bySession.size === 0) retainedRetriesByStore.delete(appStore.actions);
  }
  if (retained && retained.fingerprint === fingerprint) {
    const alreadyInTranscript =
      appStore.state.transcriptSessionId?.trim() === sessionId.trim() &&
      appStore.state.messages.some((m) => m.id === retained.request.operation_id);
    if (!alreadyInTranscript) {
      return { request: retained.request, reused: true };
    }
  }
  return { request: buildFreshRequest(crypto.randomUUID()), reused: false };
}

/** Binds an uncertain prompt request to its content fingerprint for a manual resend. */
export function retainPromptRetry(
  appStore: AppStore,
  sessionId: string,
  entry: RetainedPromptRetry,
): void {
  let bySession = retainedRetriesByStore.get(appStore.actions);
  if (!bySession) {
    bySession = new Map();
    retainedRetriesByStore.set(appStore.actions, bySession);
  }
  bySession.set(sessionId, entry);
}

/**
 * Drops a retained prompt retry entry once the host echoes its operation_id
 * in the chat transcript or queue, and clears the restored draft if unchanged.
 */
export function reconcileRetainedPromptOnMessageIds(
  appStore: AppStore,
  sessionId: string,
  messageIds: readonly (string | undefined)[],
): void {
  const bySession = retainedRetriesByStore.get(appStore.actions);
  const retained = bySession?.get(sessionId);
  if (!bySession || !retained) return;
  const targetId = retained.request.operation_id;
  if (!messageIds.some((id) => id?.trim() === targetId)) return;

  bySession.delete(sessionId);
  if (bySession.size === 0) retainedRetriesByStore.delete(appStore.actions);

  if (appStore.state.pendingSends[sessionId]?.some((entry) => entry.operationId === targetId)) {
    appStore.actions.removePendingSends(sessionId, [targetId]);
  }
  if (appStore.state.sessionActivity[sessionId]?.promptSubmissions?.some((hold) => hold.id === targetId)) {
    appStore.actions.releasePromptSubmission(sessionId, targetId);
  }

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
