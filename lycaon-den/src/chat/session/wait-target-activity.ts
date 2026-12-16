import type {
  ActivityCallRole,
  ActivityEvent,
  ActivityLocalPhase,
  TurnLoadTrigger,
} from "../../api/types.ts";
import type { ToolPartView } from "../tool/tool-part-model.ts";

const TERMINAL_WAIT_DELIVERY_LABEL = "Command finished · waiting for result delivery";

const DECIDING_LABELS: Record<TurnLoadTrigger, string> = {
  turn: "Local AI is deciding what to load",
  request: "Local AI is matching tools",
  lookup: "Local AI is matching skills",
  tool_event: "Local AI is choosing a skill for this tool",
  visibility: "Updating available tools and skills",
};

const LOCAL_PHASE_LABELS: Record<ActivityLocalPhase, string> = {
  turn_preparation: "Preparing context",
  message_assembly: "Assembling prompt context",
  tool_projection: "Preparing available tools",
  policy_binding: "Loading policy rules",
  history_read: "Reading conversation history",
  history_fit: "Fitting conversation context",
  outbound_gate: "Preparing model request",
  credential_wait: "Checking credential files",
};

// Utility and background leases never block the session's own work.
const BLOCKS_FOREGROUND: Record<ActivityCallRole, boolean> = {
  coordinator: true,
  worker: true,
  utility: false,
  background: false,
};

export function formatDecidingActivity(activity: ActivityEvent): string {
  return DECIDING_LABELS[activity.decision_trigger ?? "turn"];
}

export function formatPreparingContextActivity(activity: ActivityEvent): string {
  const phase = activity.local_phase;
  const base = phase ? LOCAL_PHASE_LABELS[phase] : "Preparing context";
  return activity.stalled === true ? `${base} · stalled` : base;
}

export function formatIndexingCredentialsActivity(
  activity: ActivityEvent,
  extraRootCount = 0,
): string | undefined {
  if (activity.kind !== "indexing_credentials" || !activity.indexing) return undefined;
  const {
    root_label,
    directories_visited,
    credential_files_read,
    cumulative_directories_visited,
    cumulative_credential_files_read,
    step_reason,
  } = activity.indexing;
  const dirs = Math.max(directories_visited, cumulative_directories_visited ?? 0);
  const filesCount = Math.max(credential_files_read, cumulative_credential_files_read ?? 0);
  const folders = `${dirs} ${dirs === 1 ? "folder" : "folders"}`;
  const files = `${filesCount} ${filesCount === 1 ? "file" : "files"}`;
  const verb = step_reason === "coverage_repair"
    ? "Repairing credential coverage"
    : step_reason === "publication_wait"
      ? "Waiting for file changes"
      : "Checking credential files";
  const suffix = extraRootCount > 0 ? ` (+${extraRootCount} more)` : "";
  return `${verb} in ${root_label}${suffix} · ${folders} · ${files}`;
}

/** The host closes leases of superseded attempts, so the newest edge leads. */
function compareNewestFirst(a: ActivityEvent, b: ActivityEvent): number {
  return b.seq - a.seq;
}

/** Active leases of this session that block its foreground, newest first. */
export function filterForegroundCandidateActivities(
  activities: readonly ActivityEvent[] | undefined,
  sessionId?: string,
): ActivityEvent[] {
  const sid = sessionId?.trim();
  return (activities ?? [])
    .filter((a) =>
      a.status === "active" &&
      BLOCKS_FOREGROUND[a.role] === true &&
      (!sid || !a.session_id?.trim() || a.session_id.trim() === sid),
    )
    .sort(compareNewestFirst);
}

export function waitLeaseForCall(
  activities: readonly ActivityEvent[] | undefined,
  toolCallId: string,
): ActivityEvent | undefined {
  return activities?.find((activity) =>
    activity.status === "active" && activity.kind === "awaiting_wake" &&
    activity.tool_call_id === toolCallId,
  );
}

function isDeliveringWait(activity: ActivityEvent | undefined): boolean {
  return activity?.wait_delivery === "report_pending" || activity?.wait_delivery === "delivering";
}

export function terminalWaitDeliveryLabel(activity: ActivityEvent | undefined): string | undefined {
  if (isDeliveringWait(activity) && activity?.wait_triggers?.some((trigger) =>
    trigger === "process_done" || trigger === "program_done",
  )) {
    return TERMINAL_WAIT_DELIVERY_LABEL;
  }
  return undefined;
}

export function isWaitResultSettled(part: Pick<ToolPartView, "status" | "completion">): boolean {
  return part.status !== "running" && part.completion?.state !== "parked";
}

export function isPendingWaitPart(
  part: Pick<ToolPartView, "tool" | "toolCallId" | "status" | "completion">,
  activities?: readonly ActivityEvent[],
): boolean {
  const tool = part.tool.trim().toLowerCase();
  if (tool === "wait" && part.status === "running") return true;
  if (part.completion?.state !== "parked") return false;
  return (tool === "wait" || tool === "command") && !!waitLeaseForCall(activities, part.toolCallId);
}

/** Active host phase blocking a session handoff, ranked highest-priority first. */
export function resolveBlockingHostPhaseLabel(
  activities: readonly ActivityEvent[] | undefined,
  sessionId?: string,
): string | undefined {
  const candidates = filterForegroundCandidateActivities(activities, sessionId);
  if (candidates.length === 0) return undefined;

  const deciding = candidates.find((a) => a.kind === "deciding");
  if (deciding) return formatDecidingActivity(deciding);

  const indexingList = candidates.filter((a) => a.kind === "indexing_credentials" && !!a.indexing);
  if (indexingList.length > 0) {
    const distinctRoots = new Set(indexingList.map((a) => a.indexing?.root_id ?? a.activity_id));
    return formatIndexingCredentialsActivity(indexingList[0]!, Math.max(0, distinctRoots.size - 1));
  }
  const preparing = candidates.find((a) => a.kind === "preparing_context");
  if (preparing) return formatPreparingContextActivity(preparing);
  if (candidates.some((a) => a.kind === "starting_workflow")) return "Starting workflow";
  return undefined;
}

export function hasImmediateWaitTransition(
  sessionId: string | undefined,
  activities: readonly ActivityEvent[] | undefined,
): boolean {
  return filterForegroundCandidateActivities(activities, sessionId).some((activity) =>
    (activity.kind === "indexing_credentials" && !!activity.indexing) ||
    (activity.kind === "awaiting_wake" && !!activity.tool_call_id && !!activity.wait_delivery),
  );
}
