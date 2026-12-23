import { isApiErrorCode, LycaonApiError } from "../../api/http.ts";

const failureCopy: Partial<Record<LycaonApiError["code"], string>> = {
  database_busy: "Another operation is using this database. Try again when it finishes.",
  database_limit_reached: "This is too large to do here.",
  database_damaged: "The saved data is damaged or incomplete.",
  database_unreadable: "The database could not be read. Try again.",
  database_access_changed: "This chat's access to the database changed. Refresh to see what is available.",
};

/** Says why the host refused a database request, or `otherwise`. */
export function databaseFailureCopy(error: unknown, otherwise: string): string {
  if (!(error instanceof LycaonApiError)) return otherwise;
  return failureCopy[error.code] ?? otherwise;
}

/**
 * True when the host's answer settles that nothing was saved. A receipt check
 * is settled only by an answer about the receipt itself.
 */
export function nothingSaved(error: unknown, checking: boolean): boolean {
  if (checking) return isApiErrorCode(error, ["invalid_request", "idempotency_conflict"]);
  return error instanceof LycaonApiError && !isApiErrorCode(error, ["database_commit_unconfirmed", "internal_error"]);
}
