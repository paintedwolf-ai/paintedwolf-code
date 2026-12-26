import { LycaonApiError } from "../../api/http.ts";
import type { DatabaseTransferReason } from "../../api/types.ts";
import {
  isApiErrorCodeDatabaseCommitUnsettled, isApiErrorCodeDatabaseFailure, isApiErrorCodeDatabaseReceiptRefusal,
} from "../../api/vocab-groups.generated.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { databaseReviewReasonCopy } from "./database-review-copy.ts";

function formatLimitBytes(bytes: number | undefined): string {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes <= 0) return "";
  if (bytes >= 1024 * 1024 && bytes % (1024 * 1024) === 0) return `${bytes / (1024 * 1024)} MiB`;
  if (bytes >= 1024 && bytes % 1024 === 0) return `${bytes / 1024} KiB`;
  return `${bytes} B`;
}

export const databaseTransferReasonCopy: Record<DatabaseTransferReason, (limitBytes?: number) => string> = {
  too_large: (limitBytes) => {
    const limit = formatLimitBytes(limitBytes);
    return limit
      ? `Larger than ${limit}. Export a smaller table or choose a smaller file.`
      : "Too large to transfer. Export a smaller table or choose a smaller file.";
  },
  table_not_found: () => "No table with that name exists in this database. Check the table name and try again.",
  table_exists: () => "A table with that name already exists in this database. Rename or remove it before importing.",
  protected_table: () => "That table name is reserved. Choose a different table.",
  changed: () => "The database changed. Refresh and review again.",
  invalid_file: () => "This file is not a valid table export from this chat. Choose an exported SQLite file from this chat.",
  nothing_to_transfer: () => "This database has no saved tables or checkpoint yet. Save a change first.",
  read_only: () => "This database is read-only right now. Switch out of Ask mode or choose a writable database.",
  unavailable: () => "This database is no longer available in this chat. Refresh the list.",
};

function sourceRefusal(reason: unknown): string | undefined {
  return Object.entries(databaseReviewReasonCopy).find(([id]) => id === reason)?.[1];
}

function transferRefusal(reason: unknown, limitBytes: unknown): string | undefined {
  const entry = Object.entries(databaseTransferReasonCopy).find(([id]) => id === reason);
  if (!entry) return undefined;
  return entry[1](typeof limitBytes === "number" ? limitBytes : undefined);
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
  if (error.code === API_ERROR_CODE.DATABASE_TRANSFER_REFUSED) {
    const why = transferRefusal(error.details?.reason, error.details?.limit_bytes);
    if (why) return why;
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
