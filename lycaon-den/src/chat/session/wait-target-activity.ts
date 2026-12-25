import type {
  ActivityCallRole,
  ActivityEvent,
  ActivityLocalPhase,
  TurnLoadTrigger,
} from "../../api/types.ts";
import { presentedToolName } from "../tool/presented-tool-name.ts";
import type { ToolPartView } from "../tool/tool-part-model.ts";
import { ACTIVITY_KIND, ACTIVITY_STATUS, CREDENTIAL_INDEXING_STEP_REASON, WAIT_DELIVERY_STATE } from "../../api/vocab.generated.ts";
import { WAIT_TOOLS } from "../tool/tool-presentation.generated.ts";
import { isFormProgramTool } from "../tool/tool-transcript-visibility.ts";

const WAIT_TOOL_SET = new Set<string>(WAIT_TOOLS);

export function isWaitTool(toolName: string): boolean {
  return WAIT_TOOL_SET.has(presentedToolName(toolName));
}

const TERMINAL_WAIT_DELIVERY_LABEL = "Command finished · waiting for result delivery";

const DECIDING_LABELS: Record<TurnLoadTrigger, string> = {
  turn: "Local AI is deciding what to load",
  request: "Local AI is matching tools",
  lookup: "Local AI is matching skills",
  tool_event: "Local AI is choosing a skill for this tool",
  visibility: "Updating available tools and skills",
};

const UNKNOWN_DECIDING_LABEL = "Local AI is deciding";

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
  const trigger = activity.decision_trigger;
  if (trigger === undefined) return UNKNOWN_DECIDING_LABEL;
  return Object.hasOwn(DECIDING_LABELS, trigger)
    ? DECIDING_LABELS[trigger]
    : UNKNOWN_DECIDING_LABEL;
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
  if (activity.kind !== ACTIVITY_KIND.INDEXING_CREDENTIALS || !activity.indexing) return undefined;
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
  const verb = step_reason === CREDENTIAL_INDEXING_STEP_REASON.COVERAGE_REPAIR
    ? "Repairing credential coverage"
    : step_reason === CREDENTIAL_INDEXING_STEP_REASON.PUBLICATION_WAIT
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
      a.status === ACTIVITY_STATUS.ACTIVE &&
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
    activity.status === ACTIVITY_STATUS.ACTIVE && activity.kind === ACTIVITY_KIND.AWAITING_WAKE &&
    activity.tool_call_id === toolCallId,
  );
}

function isDeliveringWait(activity: ActivityEvent | undefined): boolean {
  return activity?.wait_delivery === WAIT_DELIVERY_STATE.REPORT_PENDING || activity?.wait_delivery === WAIT_DELIVERY_STATE.DELIVERING;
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
  if (isWaitTool(part.tool) && part.status === "running") return true;
  if (part.completion?.state !== "parked") return false;
  return (isWaitTool(part.tool) || isFormProgramTool(part.tool)) && !!waitLeaseForCall(activities, part.toolCallId);
}

/** Active host phase blocking a session handoff, ranked highest-priority first. */
export function resolveBlockingHostPhaseLabel(
  activities: readonly ActivityEvent[] | undefined,
  sessionId?: string,
): string | undefined {
  const candidates = filterForegroundCandidateActivities(activities, sessionId);
  if (candidates.length === 0) return undefined;

  const deciding = candidates.find((a) => a.kind === ACTIVITY_KIND.DECIDING);
  if (deciding) return formatDecidingActivity(deciding);

  const indexingList = candidates.filter((a) => a.kind === ACTIVITY_KIND.INDEXING_CREDENTIALS && !!a.indexing);
  if (indexingList.length > 0) {
    const distinctRoots = new Set(indexingList.map((a) => a.indexing?.root_id ?? a.activity_id));
    return formatIndexingCredentialsActivity(indexingList[0]!, Math.max(0, distinctRoots.size - 1));
  }
  const preparing = candidates.find((a) => a.kind === ACTIVITY_KIND.PREPARING_CONTEXT);
  if (preparing) return formatPreparingContextActivity(preparing);
  if (candidates.some((a) => a.kind === ACTIVITY_KIND.STARTING_WORKFLOW)) return "Starting workflow";
  return undefined;
}

export function hasImmediateWaitTransition(
  sessionId: string | undefined,
  activities: readonly ActivityEvent[] | undefined,
): boolean {
  return filterForegroundCandidateActivities(activities, sessionId).some((activity) =>
    (activity.kind === ACTIVITY_KIND.INDEXING_CREDENTIALS && !!activity.indexing) ||
    (activity.kind === ACTIVITY_KIND.AWAITING_WAKE && !!activity.tool_call_id && !!activity.wait_delivery),
  );
}
