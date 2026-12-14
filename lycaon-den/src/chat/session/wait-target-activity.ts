import type { ActivityEvent, TurnLoadTrigger } from "../../api/types.ts";
import { presentedToolName } from "../tool/presented-tool-name.ts";
import type { ToolPartView } from "../tool/tool-part-model.ts";
import { ACTIVITY_KIND, ACTIVITY_STATUS, WAIT_DELIVERY_STATE } from "../../api/vocab.generated.ts";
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

export function formatDecidingActivity(activity: ActivityEvent): string {
  const trigger = activity.decision_trigger;
  if (trigger === undefined) return UNKNOWN_DECIDING_LABEL;
  return Object.hasOwn(DECIDING_LABELS, trigger)
    ? DECIDING_LABELS[trigger]
    : UNKNOWN_DECIDING_LABEL;
}

export function formatIndexingCredentialsActivity(activity: ActivityEvent): string | undefined {
  if (activity.kind !== ACTIVITY_KIND.INDEXING_CREDENTIALS || !activity.indexing) return undefined;
  const { root_label, directories_visited, credential_files_read } = activity.indexing;
  const folders = `${directories_visited} ${directories_visited === 1 ? "folder" : "folders"}`;
  const files = `${credential_files_read} ${credential_files_read === 1 ? "file" : "files"}`;
  return `Checking credential files in ${root_label} · ${folders} · ${files}`;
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
  const sid = sessionId?.trim();
  const active = (activities ?? []).filter(
    (a) => a.status === ACTIVITY_STATUS.ACTIVE && (!sid || !a.session_id?.trim() || a.session_id.trim() === sid),
  );
  const deciding = active.find((a) => a.kind === ACTIVITY_KIND.DECIDING);
  if (deciding) return formatDecidingActivity(deciding);
  const indexing = active.find((a) => a.kind === ACTIVITY_KIND.INDEXING_CREDENTIALS && a.indexing);
  if (indexing) return formatIndexingCredentialsActivity(indexing);
  if (active.some((a) => a.kind === ACTIVITY_KIND.PREPARING_CONTEXT)) return "Preparing context";
  if (active.some((a) => a.kind === ACTIVITY_KIND.STARTING_WORKFLOW)) return "Starting workflow";
  return undefined;
}

export function hasImmediateWaitTransition(
  sessionId: string | undefined,
  activities: readonly ActivityEvent[] | undefined,
): boolean {
  return activities?.some((activity) =>
    activity.status === ACTIVITY_STATUS.ACTIVE && (!sessionId || !activity.session_id || activity.session_id === sessionId) &&
    ((activity.kind === ACTIVITY_KIND.INDEXING_CREDENTIALS && !!activity.indexing) ||
      (activity.kind === ACTIVITY_KIND.AWAITING_WAKE && !!activity.tool_call_id && !!activity.wait_delivery)),
  ) ?? false;
}
