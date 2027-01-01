import type {
  BoardWorker,
  WorkerResult,
  WorkerResultDisposition,
  WorkerState,
  WorkerTask,
} from "../../api/types.ts";
import { isWorkerStatusInProgress } from "../../api/vocab-groups.generated.ts";
import type { PendingWorkerApproval } from "./worker-approval-model.ts";
import { workerFailureDisplay } from "./worker-failure-model.ts";
import { summaryRowStatus, workerDependencyCounts, workerDependencyLabel } from "./workers-model.ts";
import { WORKER_ROSTER_WORKSPACE_STATE, WORKER_STATE, WORKER_STATE_REASON, WORKER_STATUS } from "../../api/vocab.generated.ts";

export type WorkerDispositionBadge = {
  disposition: WorkerResultDisposition;
  label: string;
  shelveReason?: string;
};

export type WorkerUnreadBadge = {
  count: number;
  label: string;
};

function clipOneLine(text: string | undefined, max = 120): string | undefined {
  const line = text
    ?.split("\n")
    .map((part) => part.trim())
    .find(Boolean);
  if (!line) return undefined;
  return line.length > max ? `${line.slice(0, max - 1)}…` : line;
}

function oneLine(text: string | undefined): string | undefined {
  return text?.replace(/\s+/g, " ").trim() || undefined;
}

const RESULT_DISPOSITION_STATE = {
  unaccounted: "delivered",
  open: "delivered",
  landed: "idle",
  undone: "idle",
  rejected: "idle",
  shelved: "idle",
  accounted: "idle",
} as const satisfies Record<WorkerResultDisposition, WorkerState>;

/** Derived worker state from board or round facts; never marks change ops as execution. */
function derivedWorkerState(
  worker?: WorkerTask,
  boardWorker?: BoardWorker,
): WorkerState | undefined {
  if (boardWorker?.state) return boardWorker.state;
  if (!worker) return undefined;
  if (worker.status === WORKER_STATUS.FAILED) return "failed";
  if (worker.status === WORKER_STATUS.CANCELED) return "closed";
  if (isWorkerStatusInProgress(worker.status)) {
    return "working";
  }
  if (worker.status === WORKER_STATUS.PENDING) {
    return workerDependencyCounts(worker).ready !== (worker.dependencies?.length ?? 0)
      ? "waiting"
      : "working";
  }
  if (worker.status === WORKER_STATUS.COMPLETE) {
    if (summaryRowStatus(worker.result?.status) === "needs_decision") return "asking";
    const disp = worker.result_disposition;
    if (disp && Object.hasOwn(RESULT_DISPOSITION_STATE, disp)) return RESULT_DISPOSITION_STATE[disp];
  }
  return undefined;
}

const workerStateReasons = new Set(Object.values(WORKER_STATE_REASON));

function unknownWorkerReason(boardWorker?: BoardWorker): boolean {
  return boardWorker?.reason !== undefined && !workerStateReasons.has(boardWorker.reason);
}

/** Parked is the typed wait: the board's reason or the job's waiting status; reason text only describes it. */
function workerParked(worker?: WorkerTask, boardWorker?: BoardWorker): boolean {
  return boardWorker?.reason === WORKER_STATE_REASON.PARKED || worker?.status === WORKER_STATUS.WAITING;
}

/** Sentence-case status badge label when collaboration state facts are present. */
export function workerStateBadgeLabel(
  worker?: WorkerTask,
  boardWorker?: BoardWorker,
  pendingApproval?: PendingWorkerApproval,
): string | undefined {
  if (unknownWorkerReason(boardWorker)) return undefined;
  if (pendingApproval || boardWorker?.reason === WORKER_STATE_REASON.APPROVAL_WAIT) {
    return "Waiting for approval";
  }
  if (workerParked(worker, boardWorker)) return "Parked";
  const state = derivedWorkerState(worker, boardWorker);
  switch (state) {
    case WORKER_STATE.PLANNED:
      return "Planned";
    case WORKER_STATE.WAITING:
      return "Waiting";
    case WORKER_STATE.WORKING:
      return boardWorker?.reason === WORKER_STATE_REASON.QUEUED || worker?.status === WORKER_STATUS.PENDING
        ? "Queued"
        : "Working";
    case WORKER_STATE.ASKING:
      return "Asking";
    case WORKER_STATE.DELIVERED:
      return "Delivered";
    case WORKER_STATE.IDLE:
      return "Idle";
    case WORKER_STATE.FAILED:
      return "Failed";
    case WORKER_STATE.RECOVERING:
      return "Recovering";
    case WORKER_STATE.CLOSED:
      return worker?.status === WORKER_STATUS.CANCELED ? undefined : "Closed";
    default:
      return undefined;
  }
}

/** Visible disposition of the worker's latest result, distinct from unread messages. */
export function workerDispositionPresentation(
  worker?: Pick<WorkerTask, "result_disposition" | "shelve_reason">,
  boardWorker?: BoardWorker,
): WorkerDispositionBadge | undefined {
  const disp = boardWorker?.result_disposition ?? worker?.result_disposition;
  if (!disp) return undefined;
  const shelveReason =
    boardWorker?.shelve_reason?.trim() || worker?.shelve_reason?.trim();
  switch (disp) {
    case "unaccounted":
      return { disposition: disp, label: "Not accounted for" };
    case "accounted":
      return { disposition: disp, label: "Accounted for" };
    case "open":
      return { disposition: disp, label: "Open changes" };
    case "landed":
      return { disposition: disp, label: "Landed" };
    case "undone":
      return { disposition: disp, label: "Undone by a rewind" };
    case "rejected":
      return { disposition: disp, label: "Rejected" };
    case "shelved":
      return {
        disposition: disp,
        label: shelveReason ? `Shelved · ${clipOneLine(shelveReason, 64)}` : "Shelved",
        shelveReason,
      };
  }
}

/** Where a round's changes still are, and why they could not be saved for landing. */
export function workerKeptChangesLine(
  worker?: Pick<WorkerTask, "kept_workspace" | "result">,
): string | undefined {
  const reason = clipOneLine(worker?.result?.unsaved_changes, 160);
  if (!worker?.kept_workspace) return reason || undefined;
  const line = `Changes are still in ${worker.kept_workspace}`;
  return reason ? `${line} · ${reason}` : line;
}

/** Unread worker messages not yet read by the coordinator. */
export function workerUnreadPresentation(
  boardWorker?: BoardWorker,
): WorkerUnreadBadge | undefined {
  const count = boardWorker?.unread_message_count ?? 0;
  if (count <= 0) return undefined;
  return {
    count,
    label: count === 1 ? "1 unread message" : `${count} unread messages`,
  };
}

const UNREAD_FACT_LABEL = {
  scope: "what it could change",
  files: "its files",
  result: "its result",
  failure: "why it failed",
  workspace: "its workspace",
  landing: "whether its changes landed",
  prerequisites: "what it waited for",
  times: "its times",
} as const satisfies Record<NonNullable<WorkerResult["unread_facts"]>[number], string>;

/** What an interruption or a damaged record left unsure about a worker's round. */
export function workerMissingFactsLine(worker: WorkerTask, boardWorker?: BoardWorker): string | undefined {
  const unread = worker.result?.unread_facts ?? [];
  if (unread.length > 0) {
    return `Stored record unreadable: ${unread.map((fact) => UNREAD_FACT_LABEL[fact]).join(", ")}`;
  }
  const missing = boardWorker?.latest_job_id === worker.id ? boardWorker.missing_work : undefined;
  if (!missing) return undefined;
  const hasReadable = Boolean(missing.paths?.length || missing.paths_unknown || missing.folders?.length);
  if (missing.unread && !hasReadable) {
    return "Could not read whether changes are missing after an interruption";
  }
  const paths = [...(missing.paths ?? [])];
  if (missing.paths_omitted) paths.push(`${missing.paths_omitted} more`);
  if (missing.paths_unknown) paths.push(paths.length > 0 ? "possibly others" : "files not known");
  const folders = missing.folders?.length ? ` · Copies in ${missing.folders.join(", ")}` : "";
  const unreadNote = missing.unread ? " · Some interruption records could not be read" : "";
  return `Interrupted · Changes may be missing: ${paths.join(", ")}${folders}${unreadNote}`;
}

/** High-priority state and result line rendered from backend worker facts. */
export function workerFactActivityLine(
  worker?: WorkerTask,
  boardWorker?: BoardWorker,
  pendingApproval?: PendingWorkerApproval,
): string | null {
  if (unknownWorkerReason(boardWorker)) return null;
  if (boardWorker?.reason === WORKER_STATE_REASON.INSTRUCTIONS_UNREADABLE) {
    return (boardWorker.round ?? worker?.round ?? 0) > 1
      ? "The saved instructions are damaged. Open the worker’s history to review earlier rounds."
      : "The saved instructions are damaged.";
  }
  if (boardWorker?.reason === WORKER_STATE_REASON.RESULT_UNREADABLE) {
    return "A saved result is damaged and cannot be read.";
  }
  if (boardWorker?.reason === WORKER_STATE_REASON.ROUND_UNREADABLE) {
    return "The saved record of this round is damaged and cannot be read.";
  }
  if (pendingApproval) {
    return `Waiting for approval · ${pendingApproval.commandSummary}`;
  }
  const state = derivedWorkerState(worker, boardWorker);
  if (state === WORKER_STATE.RECOVERING) {
    return boardWorker?.reason === WORKER_STATE_REASON.RECOVERY_REQUIRED
      ? boardWorker.state_label?.trim() || "Recovering interrupted workspace settlement"
      : null;
  }
  if (state === WORKER_STATE.ASKING) {
    const question = oneLine(boardWorker?.question);
    return question ? `Asking: ${question}` : "Waiting for an answer";
  }
  if (workerParked(worker, boardWorker)) {
    const parkedReason =
      boardWorker?.parked_reason?.trim() || worker?.parked_reason?.trim();
    return parkedReason ? `Parked · ${parkedReason}` : "Parked — waiting for condition";
  }
  if (state === WORKER_STATE.FAILED || worker?.status === WORKER_STATUS.FAILED) {
    const failure = workerFailureDisplay(worker);
    const message = oneLine(failure?.message);
    if (message) return message;
    return boardWorker?.state_label?.trim() || "Worker failed";
  }
  if (state === WORKER_STATE.WAITING) {
    if (boardWorker?.reason === WORKER_STATE_REASON.RUN_PAUSED) return "Held while the workflow is paused";
    return (
      (worker ? workerDependencyLabel(worker) : undefined) ??
      boardWorker?.state_label?.trim() ??
      "Waiting on prerequisites"
    );
  }
  if (state === WORKER_STATE.WORKING) {
    const round = boardWorker?.round ?? worker?.round ?? 1;
    const about = clipOneLine(boardWorker?.about);
    if (round > 1 && about) return `Round ${round} · ${about}`;
    return null;
  }
  if (boardWorker?.workspace_state === WORKER_ROSTER_WORKSPACE_STATE.UNREADABLE) {
    return "Saved changes are missing or damaged";
  }
  const disp = boardWorker?.result_disposition ?? worker?.result_disposition;
  if (disp === "shelved") {
    const reason =
      boardWorker?.shelve_reason?.trim() || worker?.shelve_reason?.trim();
    const summary = clipOneLine(worker?.result?.summary, 80);
    if (reason && summary) return `${summary} · Shelved — ${reason}`;
    return reason ? `Shelved — ${reason}` : summary ?? "Shelved";
  }
  if (worker?.status === WORKER_STATUS.COMPLETE) {
    const summary = clipOneLine(worker.result?.summary, 120);
    if (summary) return summary;
  }
  if (boardWorker?.workspace_state === WORKER_ROSTER_WORKSPACE_STATE.REFRESHED) return "Workspace refreshed";
  if (boardWorker?.workspace_state === WORKER_ROSTER_WORKSPACE_STATE.RESET) return "Workspace reset";
  return null;
}
