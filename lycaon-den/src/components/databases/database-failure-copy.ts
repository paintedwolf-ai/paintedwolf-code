import { LycaonApiError } from "../../api/http.ts";
import {
  isApiErrorCodeDatabaseCommitUnsettled, isApiErrorCodeDatabaseFailure, isApiErrorCodeDatabaseReceiptRefusal,
} from "../../api/vocab-groups.generated.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { databaseReviewReasonCopy } from "./database-review-copy.ts";

function sourceRefusal(reason: unknown): string | undefined {
  return Object.entries(databaseReviewReasonCopy).find(([id]) => id === reason)?.[1];
}

/**
 * Gives the host's reason for a failed database request, or `otherwise`. `next`
 * is what can still be done with the proposal the request was about.
 */
export function databaseFailureCopy(error: unknown, otherwise: string, next = ""): string {
  if (!(error instanceof LycaonApiError) || !isApiErrorCodeDatabaseFailure(error.code)) return otherwise;
  if (error.code === API_ERROR_CODE.DATABASE_SOURCE_REFUSED) {
    const why = sourceRefusal(error.details?.reason);
    if (why) return [why, "The proposal stays open.", next].filter(Boolean).join(" ");
  }
  return [error.message, error.suggestedAction].filter(Boolean).join(" ") || otherwise;
}

/** True when the host says that a change may be saved although the request failed. */
export function databaseMayHaveSaved(error: unknown): boolean {
  return error instanceof LycaonApiError && isApiErrorCodeDatabaseCommitUnsettled(error.code);
}

/**
 * True when the host's answer settles that nothing was saved. A receipt check
 * is settled only by an answer about the receipt itself.
 */
export function nothingSaved(error: unknown, checking: boolean): boolean {
  if (!(error instanceof LycaonApiError)) return false;
  return checking ? isApiErrorCodeDatabaseReceiptRefusal(error.code) : !databaseMayHaveSaved(error);
}
