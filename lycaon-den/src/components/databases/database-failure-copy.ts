import { LycaonApiError } from "../../api/http.ts";
import {
  isApiErrorCodeDatabaseCommitUnsettled, isApiErrorCodeDatabaseFailure, isApiErrorCodeDatabaseReceiptRefusal,
} from "../../api/vocab-groups.generated.ts";

/** Gives the host's reason for a failed database request, or `otherwise`. */
export function databaseFailureCopy(error: unknown, otherwise: string): string {
  if (!(error instanceof LycaonApiError) || !isApiErrorCodeDatabaseFailure(error.code)) return otherwise;
  return [error.message, error.suggestedAction].filter(Boolean).join(" ") || otherwise;
}

/**
 * True when the host's answer settles that nothing was saved. A receipt check
 * is settled only by an answer about the receipt itself.
 */
export function nothingSaved(error: unknown, checking: boolean): boolean {
  if (!(error instanceof LycaonApiError)) return false;
  return checking ? isApiErrorCodeDatabaseReceiptRefusal(error.code) : !isApiErrorCodeDatabaseCommitUnsettled(error.code);
}
