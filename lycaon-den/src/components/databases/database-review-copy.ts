import type {
  DatabaseFileResult, DatabasePlan, DatabaseReviewOperation, DatabaseReviewReason, DatabaseReviewState, DatabaseWriteEffect,
} from "../../api/types.ts";

/** Fact label placed beside a generation whose inputs were incomplete. */
export function incompleteInputsFact(partial?: boolean): string {
  return partial ? " · Incomplete inputs" : "";
}

/** What a proposal would do. */
export const databaseReviewOperationCopy: Record<DatabaseReviewOperation, string> = {
  rename: "Rename a definition",
  retarget: "Point calls at another definition",
  sql: "Run an SQL command again",
};

/** How far a proposal has come. databaseReviewNextStep says what can be done. */
const databaseReviewStateCopy: Record<DatabaseReviewState, string> = {
  pending: "Not prepared yet.",
  ready: "Ready.",
  refused: "Not possible.",
  canceled: "Canceled.",
  applying: "Applying.",
  applied: "Applied.",
  partial: "Some files were changed, the others were not.",
  unconfirmed: "Some source changes may have applied.",
  failed: "Source changes failed.",
  awaiting_approval: "Waiting for your decision.",
  authorized: "Authorized for one matching retry.",
  declined: "Declined.",
};

/** What is wrong with a proposal. databaseReviewNextStep says what can be done. */
export const databaseReviewReasonCopy: Record<DatabaseReviewReason, string> = {
  stale_snapshot: "The request came from an earlier reading of the source.",
  incomplete_inventory: "Not every file in the source folder could be listed.",
  incomplete_source: "Not every source file could be analyzed.",
  unsafe_rename: "The new name could change what other code refers to.",
  unsafe_retarget: "The other definition does not fit these calls.",
  result_too_large: "A changed file would be too large to analyze.",
  binding_changed: "Other code would mean something else after the change.",
  incomplete_recheck: "The changed source could not be analyzed in full.",
  preview_too_large: "The change is too large to review.",
  reviews_full: "Too many other changes were waiting for a decision.",
  cannot_validate_source: "The source changed or could not be read while the proposal was made.",
  destination_scope: "This chat may not change one of the files.",
  destination_read_only: "One of the files is read-only.",
  destination_too_large: "One of the files is larger than the editing limit.",
  destination_unavailable: "One of the files is not available to this chat.",
  source_changed: "A file changed after the proposal was made.",
  no_publication: "No file was changed.",
  inspect_source_ledger: "Not every file could be confirmed.",
};

/** What a person can do next with a source proposal, from its state and the actions the host accepts. */
export function databaseReviewNextStep({ state, allowed_actions: actions }: Pick<DatabasePlan, "state" | "allowed_actions">): string {
  if (actions.includes("apply")) return "Review the changes, then apply them.";
  if (actions.includes("reconcile")) return "Check file history to see which files changed.";
  if (state === "pending") return "The chat prepares it the next time it uses this database and may save.";
  if (state === "refused" || state === "partial" || state === "failed" || actions.includes("cancel")) return "Ask the chat for a new proposal.";
  return "";
}

/** What became of a proposal's files, in the order they are named. */
const databaseFileResultCopy: Record<DatabaseFileResult, string> = {
  saved: "Changed:",
  not_saved: "Not changed:",
  unknown: "Not confirmed:",
};

function filesCopy(outcomes: DatabasePlan["outcomes"] = []): string[] {
  return Object.entries(databaseFileResultCopy).flatMap(([result, label]) => {
    const paths = outcomes.filter((file) => file.result === result).map((file) => file.path);
    return paths.length ? [`${label} ${paths.join(", ")}.`] : [];
  });
}

/** Says how a proposal stands, why, what became of its files, and what can be done next. */
export function databaseReviewCopy(plan: Pick<DatabasePlan, "state" | "reason" | "allowed_actions" | "outcomes">): string {
  return [
    databaseReviewStateCopy[plan.state], plan.reason && databaseReviewReasonCopy[plan.reason],
    ...filesCopy(plan.outcomes), databaseReviewNextStep(plan),
  ]
    .filter(Boolean).join(" ");
}

/** What a statement does to one table. */
export const databaseWriteEffectCopy: Record<DatabaseWriteEffect, string> = {
  drop_table: "Drops the table",
  drop_view: "Drops the view",
  drop_index: "Drops an index",
  drop_column: "Drops a column",
  alter_table: "Changes the table's structure",
  create_table: "Creates the table",
  create_view: "Creates the view",
  create_index: "Creates an index",
  insert_or_update: "Inserts rows, or updates the ones already there",
  replace: "Inserts rows and replaces the ones they collide with",
  delete_or_update: "Deletes or updates rows",
  delete_all: "Deletes all rows",
  delete_filtered: "Deletes the rows that match a condition",
  delete: "Deletes up to all rows",
  update_or_replace: "Updates rows and replaces the ones they collide with",
  update_all: "Updates all rows",
  update_filtered: "Updates the rows that match a condition",
  update: "Updates up to all rows",
  insert: "Inserts rows",
  schema_change: "Changes the database's structure",
};
