import type { CommandActivityView } from "./command-activity-facts.ts";
import type {
  ActionDescriptor,
  ActionFact,
  Message,
  ChatContentReference,
  ToolCall,
  FileEditPreview,
  NavigationTarget,
  VisualArtifact,
  WorkerSummaryMeta,
  WorkerInstructReceipt,
  ExternalAccess,
  SkillActivation,
  ToolProcessHandle,
  ToolCompletion,
  InvocationReceipt,
  CommandActivityState,
  CommandProgramReceipt,
  VerdictOutcome,
  HostSecretRedactionMeta,
  ToolFeedback,
  ToolResultOutcome,
} from "../../api/types.ts";
import {
  isCommandProgramStateActive,
  isCommandProgramStateUnsuccessful,
  isInvocationStatusUnsuccessful,
  isMessageOriginExternallyAuthored,
  isToolResultOutcomeUnsuccessful,
} from "../../api/vocab-groups.generated.ts";
import {
  REDACTION_FIELD_TOOL_RESULT_ARGS,
  toolCallArgsRedactionField,
  type ToolArgsRedaction,
} from "../transcript/content/redaction-spans.ts";
import { formatBackgroundTerminationReason } from "../../project/background-termination-reason.ts";
import { resolveChickletTitle } from "./tool-chicklet-titles.ts";
import { skillReadResource, skillResourceTitle } from "../skill/skill-read.ts";
import {
  STATUS_FROM_ACTION_TOOLS,
  TOOL_CARD_KINDS,
  type ToolCardKind,
  TOOL_CARD_KIND,
} from "./tool-presentation.generated.ts";
import { catalogOwn, presentedToolName } from "./presented-tool-name.ts";
import {
  getBackgroundProcessSnapshot,
  type BackgroundProcessSnapshot,
  hasHydratedBackgroundProcesses,
  isBackgroundProcessAbsentAfterRead,
} from "./background-process-store.ts";
import { ACTION_FACT_KIND, BACKGROUND_PROCESS_TERMINATION_REASON, INVOCATION_STATUS } from "../../api/vocab.generated.ts";

/** Stable transcript row identity. */
export function toolPartStableId(
  assistantMessageId: string,
  call: Pick<ToolCall, "id">,
): string {
  return `${assistantMessageId}:${call.id.trim()}`;
}

/** Host-native tool card view. */
export type ToolPartKind = ToolCardKind;

export type ToolPartStatus = "running" | "completed" | "error";

export interface ToolPartView {
  /** Assistant-row and tool-call identity. */
  id: string;
  /** Host tool-call identity. */
  toolCallId: string;
  /** Host progress first placed this row at the assistant call. */
  shownInFlight?: true;
  /** Assistant row that issued this call. */
  assistantMessageId: string;
  /** Durable workflow scope for grouping; absent for an ordinary chat batch. */
  workflowRunId?: string;
  messageId: string;
  tool: string;
  kind: ToolPartKind;
  status: ToolPartStatus;
  title?: string;
  displaySubject?: string;
  args?: Record<string, unknown>;
  output?: string | null;
  outputReference?: ChatContentReference;
  argsReference?: ChatContentReference;
  argsMessageId?: string;
  error?: string | null;
  jobId?: string;
  childSessionId?: string;
  /** Text changes the call made, one per file. */
  fileEdits?: readonly FileEditPreview[];
  sourceLocations?: readonly NavigationTarget[];
  /** Further text changes the result does not hold. */
  fileEditsOmitted?: number;
  visual?: VisualArtifact | null;
  /** Host-stamped exceptional external-access detail for the transcript chicklet. */
  externalAccess?: ExternalAccess | null;
  /** Whether the host marked result bytes as externally authored. */
  externallyAuthored?: boolean;
  /** Host-stamped skill activation. */
  skill?: SkillActivation | null;
  /** Persisted worker lifecycle and grounding. */
  workerSummary?: WorkerSummaryMeta;
  /** What an instruct_worker call did. */
  instruction?: WorkerInstructReceipt | null;
  completion?: ToolCompletion | null;
  /** Host-stamped live process handle. */
  process?: ToolProcessHandle | null;
  /** Host-stamped accepted review verdict. */
  verdict?: VerdictOutcome | null;
  /** Contract receipt for the action shown by this card. */
  invocation?: InvocationReceipt | null;
  /** Host program receipt; present only for portable command programs. */
  commandProgram?: CommandProgramReceipt | null;
  commandActivity?: CommandActivityView;
  sourceObservation?: ActionFact;
  /** Host provenance for redacted result spans. */
  redaction?: HostSecretRedactionMeta | null;
  /** Host provenance for rendered argument spans. */
  argsRedaction?: ToolArgsRedaction | null;
  /** Host-stamped result classification. */
  outcome?: ToolResultOutcome;
  /** Host-stamped guidance codes. */
  codes?: string[];
  /** Structured guidance facts. */
  feedback?: ToolFeedback[];
  /** The host's account of this action for the action card. */
  action?: ActionDescriptor;
  /** Further calls the host folded into this card, such as one terminal session's. */
  foldMembers?: ToolPartView[];
}

const STATUS_FROM_ACTION_TOOL_SET = new Set<string>(STATUS_FROM_ACTION_TOOLS);

/** Host-declared card rendering family. */
export function classifyToolKind(toolName: string): ToolPartKind {
  const kind = catalogOwn(TOOL_CARD_KINDS, presentedToolName(toolName));
  return kind === undefined ? TOOL_CARD_KIND.GENERIC : kind;
}

function toolOutputText(msg?: Message): string | null {
  if (!msg) return null;
  const raw = msg.tool_result?.content ?? msg.content;
  const trimmed = raw?.trim();
  return trimmed ? trimmed : null;
}

function withHandle(
  process?: ToolProcessHandle | null,
): ToolProcessHandle | null {
  return process?.handle?.trim() ? process : null;
}

/** Live process returned before command completion. */
export function liveToolProcess(part: ToolPartView): ToolProcessHandle | null {
  return withHandle(part.process);
}

function statusFromToolResult(
  resultMsg: Message | undefined,
  output: string | null,
): ToolPartStatus {
  const invocation = resultMsg?.tool_result?.invocation;
  if (invocation?.status === INVOCATION_STATUS.RUNNING) return "running";
  if (isInvocationStatusUnsuccessful(invocation?.status)) return "error";
  if (invocation?.status === INVOCATION_STATUS.COMPLETED) {
    return withHandle(resultMsg?.tool_result?.process)?.running
      ? "running"
      : "completed";
  }
  const program = resultMsg?.tool_result?.command_program;
  if (program) {
    if (isCommandProgramStateActive(program.state)) return "running";
    if (isCommandProgramStateUnsuccessful(program.state)) return "error";
    return withHandle(resultMsg?.tool_result?.process)?.running ? "running" : "completed";
  }
  if (!output && !resultMsg?.tool_result?.content_ref) return "running";
  const outcome = resultMsg?.tool_result?.outcome;
  if (isToolResultOutcomeUnsuccessful(outcome)) return "error";
  // A live handle is not completion.
  if (withHandle(resultMsg?.tool_result?.process)?.running) return "running";
  return "completed";
}

const BACKGROUND_PROCESS_ERROR_ACTIVITY_STATE = {
  running: false,
  waiting: false,
  completed: false,
  refused: true,
  failed: true,
  interrupted: false,
  unknown: false,
} as const satisfies Record<CommandActivityState, boolean>;

function processDisplayStatus(snapshot: BackgroundProcessSnapshot): ToolPartStatus {
  if (snapshot.running) return "running";
  const state = snapshot.activity?.state;
  return (state !== undefined && BACKGROUND_PROCESS_ERROR_ACTIVITY_STATE[state]) || snapshot.terminationReason === BACKGROUND_PROCESS_TERMINATION_REASON.TIMED_OUT
    ? "error"
    : "completed";
}

/** Resolves status against the live process mirror. */
export function toolPartDisplayStatus(
  part: ToolPartView,
  sessionId?: string,
): ToolPartStatus {
  if (part.status === "error") return part.status;
  const job = part.commandActivity?.fact.job_handle;
  if (job && sessionId) {
    const sid = sessionId.trim();
    if (sid) {
      const snapshot = getBackgroundProcessSnapshot(sid, job);
      if (snapshot) return processDisplayStatus(snapshot);
      if (isBackgroundProcessAbsentAfterRead(sid, job)) {
        return part.status === "running" ? "completed" : part.status;
      }
    }
    return part.status;
  }
  const live = liveToolProcess(part);
  if (!live) return part.status;
  const sid = sessionId?.trim();
  if (!sid) return live.running ? "running" : "completed";
  const snap = getBackgroundProcessSnapshot(sid, live.handle);
  if (snap) return processDisplayStatus(snap);
  if (hasHydratedBackgroundProcesses(sid)) return "completed";
  return live.running ? "running" : "completed";
}

function toolPartSummaryTitle(part: ToolPartView): string {
  // The host-stamped skill identifies the activation reliably.
  const activated = part.skill?.name?.trim();
  const resource = skillReadResource(part);
  if (resource) {
    const requested = typeof part.args?.need === "string" ? part.args.need.trim() : "";
    const name = activated || requested;
    return name ? `${name} · ${skillResourceTitle(resource)}` : skillResourceTitle(resource);
  }
  if (activated) return activated;
  const titled = part.title?.trim();
  if (titled && titled !== part.tool) return titled;
  const fromArgs = resolveChickletTitle(part.tool, part.args);
  if (fromArgs && fromArgs !== part.tool) return fromArgs;
  return part.tool;
}

/** Resolves the message and field path carrying argument spans. */
function argsRedactionFor(
  resultMsg: Message | undefined,
  assistantCall: AssistantCallSite | undefined,
): ToolArgsRedaction | null {
  const fromResult = resultMsg?.host_secret_redaction;
  if (fromResult && resultMsg?.tool_result?.tool_args) {
    return { meta: fromResult, fieldPrefix: REDACTION_FIELD_TOOL_RESULT_ARGS };
  }
  const fromCall = assistantCall?.message.host_secret_redaction;
  if (fromCall) {
    return {
      meta: fromCall,
      fieldPrefix: toolCallArgsRedactionField(assistantCall.index),
    };
  }
  return null;
}

export type AssistantCallSite = { message: Message; index: number };

function descriptorPartStatus(action: ActionDescriptor): ToolPartStatus {
  if (action.status === "error") return "error";
  if (action.status === "running") return "running";
  return "completed";
}

/** Builds a tool card from a call and optional result. */
export function toolPartFromCall(
  call: ToolCall,
  resultMsg: Message | undefined,
  assistantMessageId: string,
  workflowRunId?: string,
  assistantCall?: AssistantCallSite,
): ToolPartView {
  const output = toolOutputText(resultMsg);
  const resultAction = resultMsg?.tool_result?.action;
  const status =
    STATUS_FROM_ACTION_TOOL_SET.has(presentedToolName(call.name)) && resultAction
      ? descriptorPartStatus(resultAction)
      : statusFromToolResult(resultMsg, output);
  const jobId = resultMsg?.tool_result?.dispatch?.worker_id?.trim();
  return {
    id: toolPartStableId(assistantMessageId, call),
    toolCallId: call.id,
    assistantMessageId,
    workflowRunId:
      workflowRunId?.trim() || resultMsg?.workflow_run_id?.trim() || undefined,
    messageId: resultMsg?.id ?? assistantMessageId,
    tool: call.name,
    kind: classifyToolKind(call.name),
    status,
    title: resultMsg?.tool_result?.display_title ?? call.display_title ?? resolveChickletTitle(call.name, call.args),
    displaySubject: resultMsg?.tool_result?.display_subject,
    args: call.args,
    output,
    outputReference: resultMsg?.tool_result?.content_ref,
    argsReference: call.args_ref ?? resultMsg?.tool_result?.tool_args_ref,
    argsMessageId: call.args_ref ? assistantMessageId : resultMsg?.id,
    error: status === "error" ? output : null,
    jobId,
    childSessionId: resultMsg?.tool_result?.dispatch?.child_session_id?.trim(),
    fileEdits: resultMsg?.tool_result?.file_edit_previews ?? [],
    sourceLocations: resultMsg?.source_context?.locations,
    fileEditsOmitted: resultMsg?.tool_result?.file_edits_omitted ?? 0,
    visual: resultMsg?.tool_result?.visual ?? null,
    externalAccess: resultMsg?.tool_result?.external_access ?? null,
    externallyAuthored: isMessageOriginExternallyAuthored(resultMsg?.origin),
    // Result-row provenance identifies host redaction.
    redaction: resultMsg?.host_secret_redaction ?? null,
    argsRedaction: argsRedactionFor(resultMsg, assistantCall),
    skill: resultMsg?.tool_result?.skill ?? null,
    workerSummary: resultMsg?.worker_summary,
    instruction: resultMsg?.tool_result?.instruction ?? null,
    completion: resultMsg?.tool_result?.completion ?? null,
    process: resultMsg?.tool_result?.process ?? null,
    invocation: resultMsg?.tool_result?.invocation ?? null,
    commandProgram: resultMsg?.tool_result?.command_program ?? null,
    sourceObservation: resultMsg?.tool_result?.card_facts?.find((fact) => fact.kind === ACTION_FACT_KIND.SOURCE_OBSERVATION),
    verdict: resultMsg?.tool_result?.verdict ?? null,
    outcome: resultMsg?.tool_result?.outcome,
    codes: resultMsg?.tool_result?.codes,
    feedback: resultMsg?.tool_result?.feedback,
    action: resultMsg?.tool_result?.action ?? call.action,
  };
}

export function toolSummaryFields(
  part: ToolPartView,
  sessionId?: string,
): {
  status: ToolPartStatus;
  title: string;
} {
  return {
    status: toolPartDisplayStatus(part, sessionId),
    title: toolPartSummaryTitle(part),
  };
}

function commandActivityOutcome(part: ToolPartView, activity: CommandActivityView, sessionId?: string): string {
  const job = activity.fact.job_handle;
  const snapshot = job && sessionId ? getBackgroundProcessSnapshot(sessionId, job) : undefined;
  if (snapshot?.running) return "Running";
  if (snapshot?.terminationReason && snapshot.terminationReason !== BACKGROUND_PROCESS_TERMINATION_REASON.EXITED) return formatBackgroundTerminationReason(snapshot.terminationReason);
  if (snapshot?.activity) return snapshot.activity.outcome;
  if (part.process && part.status !== "error") {
    const process = sessionId ? getBackgroundProcessSnapshot(sessionId, part.process.handle) : undefined;
    if (toolPartDisplayStatus(part, sessionId) === "running") return "Running";
    if (process?.terminationReason && process.terminationReason !== BACKGROUND_PROCESS_TERMINATION_REASON.EXITED) return formatBackgroundTerminationReason(process.terminationReason);
    if (process?.activity) return process.activity.outcome;
    return "Completed";
  }
  const repetitions = activity.fact.repetitions ?? 0;
  const outcome = activity.fact.outcome === "Failed" ? "Did not complete" : activity.fact.outcome === "Refused" ? "Declined" : activity.fact.outcome;
  return `${outcome}${repetitions > 1 ? ` · ${repetitions.toLocaleString()} runs` : ""}`;
}

/** Folded work a row stands for, counted independently of how many calls it folded. */
function commandActivityCounts(activity: CommandActivityView): string {
  const reads = activity.outputReads ?? 0;
  if (reads > 0) return ` · ${reads.toLocaleString()} output ${reads === 1 ? "read" : "reads"}`;
  const steps = activity.fact.steps?.length ?? 0;
  return steps > 1 ? ` · ${steps.toLocaleString()} steps` : "";
}

export function toolCompletionLabel(part: ToolPartView, sessionId?: string): string | undefined {
  const activity = part.commandActivity;
  if (activity) return commandActivityOutcome(part, activity, sessionId) + commandActivityCounts(activity);
  const completion = part.completion;
  const operation = completion?.operation.trim().replaceAll("_", " ");
  const state = completion?.state.trim().replaceAll("_", " ");
  if (!operation || !state) return undefined;
  return `${operation} · ${state}`;
}

/** True when tool arguments target a local loopback service. */
export function isLoopbackTarget(args?: Record<string, unknown>): boolean {
  if (!args) return false;
  if (args.capability_request && typeof args.capability_request === "object") {
    const cap = args.capability_request as Record<string, unknown>;
    if (cap.loopback_connect) return true;
  }
  const rawUrl = typeof args.url === "string" ? args.url.trim() : "";
  if (!rawUrl) return false;
  try {
    const parsed = new URL(rawUrl);
    const host = parsed.hostname.toLowerCase();
    return (
      host === "localhost" ||
      host === "127.0.0.1" ||
      host === "::1" ||
      host === "[::1]" ||
      host.endsWith(".localhost") ||
      host.endsWith(".local") ||
      /^127(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/.test(host)
    );
  } catch {
    // An address that does not parse names no host, so it is not called local.
    return false;
  }
}
