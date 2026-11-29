import type { ActivityEvent, BackgroundProcessTerminationReason, TurnLoadTrigger } from "../../api/types.ts";
import type { CardAction } from "../action/action-merge.ts";
import { formatActionRow } from "../action/action-format.ts";
import {
  getBackgroundProcessSnapshot,
  getRecordedBackgroundTerminationReason,
  hasHydratedBackgroundProcesses,
} from "../tool/background-process-store.ts";
import type { ToolPartStatus, ToolPartView } from "../tool/tool-part-model.ts";
import { formatBackgroundTerminationReason } from "../../project/background-termination-reason.ts";

export const TERMINAL_WAIT_DELIVERY_LABEL = "Command finished · waiting for result delivery";

const DECIDING_LABELS: Record<TurnLoadTrigger, string> = {
  turn: "Local AI is deciding what to load",
  request: "Local AI is matching tools",
  lookup: "Local AI is matching skills",
  tool_event: "Local AI is choosing a skill for this tool",
  visibility: "Updating available tools and skills",
};

export function formatDecidingActivity(activity: ActivityEvent): string {
  return DECIDING_LABELS[activity.decision_trigger ?? "turn"];
}

export function formatIndexingCredentialsActivity(activity: ActivityEvent): string | undefined {
  if (activity.kind !== "indexing_credentials" || !activity.indexing) return undefined;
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
    activity.status === "active" && activity.kind === "awaiting_wake" &&
    activity.tool_call_id === toolCallId,
  );
}

export function isDeliveringWait(activity: ActivityEvent | undefined): boolean {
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
  const sid = sessionId?.trim();
  const active = (activities ?? []).filter(
    (a) => a.status === "active" && (!sid || !a.session_id?.trim() || a.session_id.trim() === sid),
  );
  const deciding = active.find((a) => a.kind === "deciding");
  if (deciding) return formatDecidingActivity(deciding);
  const indexing = active.find((a) => a.kind === "indexing_credentials" && a.indexing);
  if (indexing) return formatIndexingCredentialsActivity(indexing);
  if (active.some((a) => a.kind === "preparing_context")) return "Preparing context";
  if (active.some((a) => a.kind === "starting_workflow")) return "Starting workflow";
  return undefined;
}

export function hasImmediateWaitTransition(
  sessionId: string | undefined,
  activities: readonly ActivityEvent[] | undefined,
): boolean {
  return activities?.some((activity) =>
    activity.status === "active" && (!sessionId || !activity.session_id || activity.session_id === sessionId) &&
    ((activity.kind === "indexing_credentials" && !!activity.indexing) ||
      (activity.kind === "awaiting_wake" && !!activity.tool_call_id && !!activity.wait_delivery)),
  ) ?? false;
}

export function resolveLiveProcessCardPresentation(
  sessionId: string | undefined,
  jobHandle: string | undefined,
  action: CardAction,
  fallbackReason?: BackgroundProcessTerminationReason,
): { status: ToolPartStatus; outcome: string } {
  const baseStatus: ToolPartStatus = action.status === "done" ? "completed" : action.status;
  const baseOutcome = formatActionRow(action);
  const sid = sessionId?.trim();
  const hid = jobHandle?.trim();
  if (!sid || !hid || baseStatus === "error") {
    return { status: baseStatus, outcome: baseOutcome };
  }
  const snapshot = getBackgroundProcessSnapshot(sid, hid);
  if (snapshot) {
    if (snapshot.running) return { status: "running", outcome: baseOutcome || "Running" };
    const reason = snapshot.terminationReason;
    if (reason && reason !== "exited") {
      return {
        status: reason === "timed_out" ? "error" : "completed",
        outcome: formatBackgroundTerminationReason(reason),
      };
    }
    const code = snapshot.exitCode;
    if (code !== undefined && code !== 0) {
      return { status: "error", outcome: `Failed · exit ${code}` };
    }
    return { status: "completed", outcome: code !== undefined ? `Completed · exit ${code}` : "Completed" };
  }
  const recorded = fallbackReason ?? getRecordedBackgroundTerminationReason(sid, hid);
  if (recorded) {
    return { status: "completed", outcome: formatBackgroundTerminationReason(recorded) };
  }
  if (hasHydratedBackgroundProcesses(sid)) {
    return { status: "completed", outcome: "Finished" };
  }
  return { status: baseStatus, outcome: baseOutcome };
}
