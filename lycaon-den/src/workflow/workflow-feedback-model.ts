import type { Message, PendingFeedback, WorkflowFeedbackMeta, WorkflowRun } from "../api/types.ts";
import { WORKFLOW_RUN_STATUS } from "../api/vocab.generated.ts";

/**
 * A workflow phase awaits an open-ended answer via `request_user_feedback` / ask_user.
 * The interactive form lives in AskUserDock above the composer.
 */
export function pendingWorkflowFeedback(
  run: WorkflowRun | null | undefined,
): PendingFeedback | undefined {
  if (!run || run.status !== WORKFLOW_RUN_STATUS.RUNNING) return undefined;
  const feedback = run.ui?.pending_feedback;
  if (!feedback?.prompt?.trim()) return undefined;
  return feedback;
}

/** Mode-aware composer placeholder while an ask latch is open. */
export function askUserComposerPlaceholder(meta: {
  response_type?: string;
  options?: string[];
  allow_other?: boolean;
}): string {
	if (meta.response_type === "secret") return "Reply without sharing a secret…";
  const options = meta.options ?? [];
  if ((meta.response_type ?? "text") === "text" || options.length === 0) {
    return "Type your answer…";
  }
  if (meta.allow_other === true) {
    return "Describe another answer…";
  }
  return "Select an option above or type a listed option…";
}

/**
 * Composer placeholder shown while a feedback phase awaits an answer.
 * Without card meta, the free-text placeholder applies.
 */
export function workflowFeedbackComposerPlaceholder(
  run: WorkflowRun | null | undefined,
  meta?: { response_type?: string; options?: string[]; allow_other?: boolean },
): string | undefined {
  if (!pendingWorkflowFeedback(run)) return undefined;
  return askUserComposerPlaceholder(meta ?? { response_type: "text" });
}

/** Latest open workflow_feedback message matching the pending phase_id (and runId when provided). */
export function pendingAskFeedbackEntry(
  messages: readonly Message[] | null | undefined,
  phaseId: string | undefined,
  runId?: string,
): { meta: WorkflowFeedbackMeta; entryKey: string; runId?: string } | undefined {
  const phase = (phaseId ?? "").trim();
  if (!phase || !messages?.length) return undefined;
  const targetRunId = (runId ?? "").trim();
  for (let i = messages.length - 1; i >= 0; i--) {
    const msg = messages[i];
    const meta = msg?.workflow_feedback;
    if (!meta || meta.phase_id !== phase) continue;
    if ((meta.answer ?? "").trim()) continue;
    const msgRunId = (msg.workflow_run_id ?? "").trim();
    if (targetRunId && msgRunId !== targetRunId) continue;
    return {
      meta,
      entryKey: msg.id,
      runId: msgRunId || undefined,
    };
  }
  return undefined;
}

function sameStrings(
  a: readonly string[] | undefined,
  b: readonly string[] | undefined,
): boolean {
  if (a === b) return true;
  if (!a || !b || a.length !== b.length) return false;
  return a.every((value, i) => value === b[i]);
}

/** True when two dock metas would render the same question. */
export function sameAskDockMeta(
  a: WorkflowFeedbackMeta,
  b: WorkflowFeedbackMeta,
): boolean {
  return (
    a.phase_id === b.phase_id &&
    a.prompt === b.prompt &&
    a.response_type === b.response_type &&
    a.allow_other === b.allow_other &&
    a.artifact_id === b.artifact_id &&
    a.purpose === b.purpose &&
    sameStrings(a.options, b.options) &&
    sameStrings(a.artifact_ids, b.artifact_ids) &&
    a.secret?.name === b.secret?.name &&
    a.secret?.purpose === b.secret?.purpose &&
    a.secret?.scope === b.secret?.scope &&
    a.secret?.agent_use_ttl_ms === b.secret?.agent_use_ttl_ms
  );
}

export type RetainedAskDockMeta = {
  runId: string;
  meta: WorkflowFeedbackMeta;
};

/**
 * Dock meta whose identity survives transcript churn for the same run and phase.
 * The dock is keyed on this object and holds the unsent pick locally, so a new
 * identity for an unchanged question (as when an optimistic answer stamp drops
 * the source row) disposes it, while a different run never inherits the prior
 * run's question.
 */
export function retainAskDockMeta(
  previous: RetainedAskDockMeta | undefined,
  next: WorkflowFeedbackMeta | undefined,
  phaseId: string | null,
  runId: string | null = null,
): RetainedAskDockMeta | undefined {
  if (!phaseId) return undefined;
  const normalizedRun = (runId ?? "").trim();
  const held =
    previous &&
    previous.meta.phase_id === phaseId &&
    previous.runId === normalizedRun
      ? previous
      : undefined;
  if (next?.phase_id !== phaseId) return held;
  if (held && sameAskDockMeta(held.meta, next)) return held;
  return { runId: normalizedRun, meta: next };
}

/** Build dock meta from pending latch + optional transcript message meta. */
export function askUserDockMeta(
  pending: PendingFeedback,
  entryMeta?: WorkflowFeedbackMeta,
): WorkflowFeedbackMeta | undefined {
  if (entryMeta && entryMeta.phase_id === pending.phase_id) {
    return entryMeta;
  }
  if (!pending.response_type) {
    return undefined;
  }
  return {
    phase_id: pending.phase_id,
    prompt: pending.prompt,
    response_type: pending.response_type,
    options: pending.options,
    allow_other: pending.allow_other,
    artifact_id: pending.artifact_id,
    artifact_ids: pending.artifact_ids,
    purpose: pending.purpose,
    secret: pending.secret,
  };
}
