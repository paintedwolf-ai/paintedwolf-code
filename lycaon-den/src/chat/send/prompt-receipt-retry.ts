import type { PromptAcceptedResponse } from "../../api/types.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import type { AppStore } from "../../store/app-state-model.ts";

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
      if (canRetry && !canRetry()) return accepted;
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

type RetainedRetryIdentity = {
  fingerprint: string;
  operationId: string;
};

const retainedRetriesByStore = new WeakMap<object, Map<string, RetainedRetryIdentity>>();

/**
 * Consumes a retained retry operation_id when the prompt payload is unchanged,
 * otherwise discards any stale retry identity and mints a fresh UUID.
 */
export function takePromptRetryOperationId(
  appStore: AppStore,
  sessionId: string,
  fingerprint: string,
): { operationId: string; reused: boolean } {
  const bySession = retainedRetriesByStore.get(appStore.actions);
  const retained = bySession?.get(sessionId);
  if (bySession && retained) {
    bySession.delete(sessionId);
    if (bySession.size === 0) retainedRetriesByStore.delete(appStore.actions);
  }
  if (retained && retained.fingerprint === fingerprint) {
    return { operationId: retained.operationId, reused: true };
  }
  return { operationId: crypto.randomUUID(), reused: false };
}

/** Binds an uncertain operation_id to its prompt fingerprint for a manual resend. */
export function retainPromptRetryOperationId(
  appStore: AppStore,
  sessionId: string,
  fingerprint: string,
  operationId: string,
): void {
  let bySession = retainedRetriesByStore.get(appStore.actions);
  if (!bySession) {
    bySession = new Map();
    retainedRetriesByStore.set(appStore.actions, bySession);
  }
  bySession.set(sessionId, { fingerprint, operationId });
}
