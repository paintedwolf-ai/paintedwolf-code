import type { DatabaseGapReason } from "../../api/types.ts";

/** Why a database this chat may see could not be read, and what to do next. */
export const databaseGapCopy: Record<DatabaseGapReason, string> = {
  recovery: "Its saved data is damaged or incomplete. A new chat starts with a new database.",
  limit: "Reading it needs more room than this chat's databases have free. Refresh when other work in this chat has finished.",
  busy: "Its folder is being moved. Refresh when the move finishes.",
  writing: "It is being updated. Refresh when the update finishes.",
  changed: "It changed while the list loaded. Refresh to see it.",
  unavailable: "It could not be opened. Refresh to try again.",
};
