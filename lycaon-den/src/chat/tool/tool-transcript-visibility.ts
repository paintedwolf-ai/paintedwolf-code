import type { Message } from "../../api/types.ts";
import { presentedToolName } from "./presented-tool-name.ts";
import {
  COORDINATOR_INTERNAL_TOOLS,
  LONG_RUNNING_COORDINATOR_TOOLS,
  TOOL_PROGRAM_ACTIVITY,
} from "./tool-presentation.generated.ts";
import { TOOL_RESULT_UI_VISIBILITY } from "../../api/vocab.generated.ts";
import { TOOL_PROGRAM_ACTIVITY_KIND } from "./tool-presentation-vocab.ts";

export const FORM_PROGRAM_TOOLS: ReadonlySet<string> = new Set(
  Object.entries(TOOL_PROGRAM_ACTIVITY)
    .filter(([, activity]) => activity === TOOL_PROGRAM_ACTIVITY_KIND.FORM)
    .map(([name]) => name),
);

export const PROGRAM_ACTIVITY_TOOLS: ReadonlySet<string> = new Set(
  Object.keys(TOOL_PROGRAM_ACTIVITY),
);

export function isFormProgramTool(toolName: string): boolean {
  return FORM_PROGRAM_TOOLS.has(presentedToolName(toolName));
}

const MAX_SESSIONS = 8;
const MAX_CALLS_PER_SESSION = 2048;
const shown = new Map<string, Set<string>>();

export function noteToolCallShownInFlight(sessionId: string, callId: string): void {
  const calls = shown.get(sessionId) ?? new Set<string>();
  shown.delete(sessionId);
  shown.set(sessionId, calls);
  calls.delete(callId);
  calls.add(callId);
  if (calls.size > MAX_CALLS_PER_SESSION) calls.delete(calls.values().next().value!);
  if (shown.size > MAX_SESSIONS) shown.delete(shown.keys().next().value!);
}

export function wasToolCallShownInFlight(sessionId: string, callId: string): boolean {
  if (!shown.get(sessionId)?.has(callId)) return false;
  noteToolCallShownInFlight(sessionId, callId);
  return true;
}

const LONG_RUNNING_TOOL_SET = new Set<string>(LONG_RUNNING_COORDINATOR_TOOLS);
const COORDINATOR_INTERNAL_TOOL_SET = new Set<string>(
  COORDINATOR_INTERNAL_TOOLS,
);

/** Settled benign results remain visible for lifecycle tools. */
function isLifecycleVisibleTool(tool: string): boolean {
  const name = presentedToolName(tool);
  return LONG_RUNNING_TOOL_SET.has(name) && !PROGRAM_ACTIVITY_TOOLS.has(name);
}

/** Tools that orient the coordinator privately. */
export function isCoordinatorInternalTool(toolName: string): boolean {
  return COORDINATOR_INTERNAL_TOOL_SET.has(presentedToolName(toolName));
}

type ToolPartTranscriptOmitOptions = {
  verboseMode: boolean;
  shownInFlight?: boolean;
};

type ToolTranscriptVisibility =
  | "visible"
  | "verbose_only"
  | "hidden";

/** Resolve transcript visibility before a tool surface mounts. */
function toolTranscriptVisibility(
  resultMsg: Message | undefined,
  toolName: string,
  shownInFlight: boolean,
): ToolTranscriptVisibility {
  if (isCoordinatorInternalTool(toolName)) return "hidden";
  if (shownInFlight || isLifecycleVisibleTool(toolName)) return "visible";
  if (!resultMsg) return "verbose_only";
  const result = resultMsg.tool_result;
  if (result?.process?.running && result.process.handle?.trim()) return "visible";
  if (result?.file_edit_previews?.some((edit) => edit.path.trim() !== "") || (result?.file_edits_omitted ?? 0) > 0) return "visible";
  return result?.ui_visibility === TOOL_RESULT_UI_VISIBILITY.BENIGN ? "verbose_only" : "visible";
}

/** Quiet chat defers ordinary tools until they settle. */
export function shouldOmitToolPartFromTranscript(
  resultMsg: Message | undefined,
  toolName: string,
  options: ToolPartTranscriptOmitOptions,
): boolean {
  const visibility = toolTranscriptVisibility(resultMsg, toolName, options.shownInFlight ?? false);
  if (visibility === "visible") return false;
  if (visibility === "hidden") return true;
  return !options.verboseMode;
}

/** Whether the row is placed at the assistant call. */
export function toolDrawsWhileRunning(toolName: string, options: ToolPartTranscriptOmitOptions): boolean {
  return !shouldOmitToolPartFromTranscript(undefined, toolName, options);
}
