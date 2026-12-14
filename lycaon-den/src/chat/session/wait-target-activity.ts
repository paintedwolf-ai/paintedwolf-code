import type {
  ActivityEvent,
  ActivityLocalPhase,
  CredentialIndexingProgress,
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
  stalled: "Preparing context",
};

export type ActivityAttributionTier = "foreground" | "legacy" | "secondary";

export function classifyActivityAttribution(activity: ActivityEvent): ActivityAttributionTier {
  if (activity.role === "utility" || activity.role === "background") return "secondary";
  if (activity.role === "coordinator" || activity.role === "tool" || activity.role === "worker") return "foreground";
  return "legacy";
}

export function isSecondaryUtilityActivity(activity: ActivityEvent): boolean {
  return classifyActivityAttribution(activity) === "secondary";
}

export function formatDecidingActivity(activity: ActivityEvent): string {
  return DECIDING_LABELS[activity.decision_trigger ?? "turn"];
}

export function formatPreparingContextActivity(activity: ActivityEvent): string {
  const phase = activity.local_phase;
  const base = phase ? LOCAL_PHASE_LABELS[phase] : "Preparing context";
  const stalled = activity.stalled === true || phase === "stalled";
  return stalled ? `${base} · stalled` : base;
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

export type LeaseIndexingHighWater = {
  stepSeq: number;
  dirs: number;
  files: number;
  cumDirs: number;
  cumFiles: number;
};

export function isStaleIndexingProgress(
  existing: CredentialIndexingProgress | undefined,
  incoming: CredentialIndexingProgress | undefined,
  highWater?: LeaseIndexingHighWater,
): boolean {
  if (!incoming) return false;
  const prevSeq = Math.max(existing?.step_sequence ?? 0, highWater?.stepSeq ?? 0);
  const nextSeq = incoming.step_sequence ?? 0;
  if (prevSeq > 0 && nextSeq > 0) {
    if (nextSeq < prevSeq) return true;
    if (nextSeq === prevSeq) {
      const prevDirs = Math.max(existing?.directories_visited ?? 0, highWater?.dirs ?? 0);
      const prevFiles = Math.max(existing?.credential_files_read ?? 0, highWater?.files ?? 0);
      if (incoming.directories_visited < prevDirs || incoming.credential_files_read < prevFiles) {
        return true;
      }
    }
  }
  return false;
}

export function mergeMonotonicIndexingProgress(
  existing: CredentialIndexingProgress | undefined,
  incoming: CredentialIndexingProgress,
  highWater?: LeaseIndexingHighWater,
): { merged: CredentialIndexingProgress; nextHighWater: LeaseIndexingHighWater } {
  const prevCumDirs = Math.max(
    existing?.cumulative_directories_visited ?? existing?.directories_visited ?? 0,
    highWater?.cumDirs ?? 0,
  );
  const prevCumFiles = Math.max(
    existing?.cumulative_credential_files_read ?? existing?.credential_files_read ?? 0,
    highWater?.cumFiles ?? 0,
  );
  const incomingCumDirs = Math.max(incoming.cumulative_directories_visited ?? 0, incoming.directories_visited);
  const incomingCumFiles = Math.max(incoming.cumulative_credential_files_read ?? 0, incoming.credential_files_read);
  const cumDirs = Math.max(prevCumDirs, incomingCumDirs);
  const cumFiles = Math.max(prevCumFiles, incomingCumFiles);

  const prevSeq = Math.max(existing?.step_sequence ?? 0, highWater?.stepSeq ?? 0);
  const nextSeq = incoming.step_sequence ?? 0;
  const sameStep = nextSeq === prevSeq;
  const dirs = sameStep
    ? Math.max(existing?.directories_visited ?? 0, highWater?.dirs ?? 0, incoming.directories_visited)
    : incoming.directories_visited;
  const files = sameStep
    ? Math.max(existing?.credential_files_read ?? 0, highWater?.files ?? 0, incoming.credential_files_read)
    : incoming.credential_files_read;

  const merged: CredentialIndexingProgress = {
    ...incoming,
    directories_visited: dirs,
    credential_files_read: files,
  };
  if (incoming.cumulative_directories_visited !== undefined || cumDirs > dirs) {
    merged.cumulative_directories_visited = cumDirs;
  }
  if (incoming.cumulative_credential_files_read !== undefined || cumFiles > files) {
    merged.cumulative_credential_files_read = cumFiles;
  }
  return {
    merged,
    nextHighWater: {
      stepSeq: Math.max(prevSeq, nextSeq),
      dirs,
      files,
      cumDirs,
      cumFiles,
    },
  };
}

function compareTimestampDesc(a: ActivityEvent, b: ActivityEvent): number {
  const aTime = Date.parse(a.started_at);
  const bTime = Date.parse(b.started_at);
  const safeA = Number.isNaN(aTime) ? 0 : aTime;
  const safeB = Number.isNaN(bTime) ? 0 : bTime;
  if (safeA !== safeB) return safeB - safeA;
  return a.activity_id.localeCompare(b.activity_id);
}

/**
 * Selects the active foreground attempt ID (if any) from coordinator leases
 * so stale attempts cannot mask the current foreground attempt.
 */
export function activeForegroundAttemptId(activities: readonly ActivityEvent[]): string | undefined {
  const coordWithAttempt = activities
    .filter((a) => a.status === "active" && a.role === "coordinator" && !!a.attempt_id?.trim())
    .sort(compareTimestampDesc);
  return coordWithAttempt[0]?.attempt_id?.trim() || undefined;
}

/**
 * Filters active session leases to those eligible to represent the foreground
 * blocker: prefers active foreground dependencies for the current attempt,
 * excludes secondary utility/background waits unless nothing else exists,
 * and preserves legacy unattributed leases as session-level information.
 */
export function filterForegroundCandidateActivities(
  activities: readonly ActivityEvent[] | undefined,
  sessionId?: string,
): ActivityEvent[] {
  const sid = sessionId?.trim();
  const active = (activities ?? []).filter(
    (a) => a.status === "active" && (!sid || !a.session_id?.trim() || a.session_id.trim() === sid),
  );
  if (active.length === 0) return [];

  const currentAttempt = activeForegroundAttemptId(active);
  const foreground = active.filter((a) => {
    if (classifyActivityAttribution(a) !== "foreground") return false;
    if (currentAttempt && a.attempt_id?.trim() && a.attempt_id.trim() !== currentAttempt) {
      return false;
    }
    return true;
  });
  const legacy = active.filter((a) => classifyActivityAttribution(a) === "legacy");
  if (foreground.length > 0) {
    return [...foreground, ...legacy];
  }
  if (legacy.length > 0) {
    return legacy;
  }
  return [];
}

function compareIndexingPriority(a: ActivityEvent, b: ActivityEvent): number {
  const aTier = classifyActivityAttribution(a) === "foreground" ? 0 : 1;
  const bTier = classifyActivityAttribution(b) === "foreground" ? 0 : 1;
  if (aTier !== bTier) return aTier - bTier;
  const aSeq = a.indexing?.step_sequence ?? 0;
  const bSeq = b.indexing?.step_sequence ?? 0;
  if (aSeq !== bSeq) return bSeq - aSeq;
  return compareTimestampDesc(a, b);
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

  const fgPreparing = candidates.find(
    (a) => a.kind === "preparing_context" && classifyActivityAttribution(a) === "foreground",
  );
  const indexingList = candidates
    .filter((a) => a.kind === "indexing_credentials" && !!a.indexing)
    .sort(compareIndexingPriority);

  const fgIndexing = indexingList.filter((a) => classifyActivityAttribution(a) === "foreground");
  if (fgIndexing.length > 0) {
    const distinctRoots = new Set(fgIndexing.map((a) => a.indexing?.root_id ?? a.activity_id));
    return formatIndexingCredentialsActivity(fgIndexing[0]!, Math.max(0, distinctRoots.size - 1));
  }
  if (fgPreparing) {
    return formatPreparingContextActivity(fgPreparing);
  }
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
  return activities?.some((activity) =>
    activity.status === "active" &&
    !isSecondaryUtilityActivity(activity) &&
    (!sessionId || !activity.session_id || activity.session_id === sessionId) &&
    ((activity.kind === "indexing_credentials" && !!activity.indexing) ||
      (activity.kind === "awaiting_wake" && !!activity.tool_call_id && !!activity.wait_delivery)),
  ) ?? false;
}
