import { isProgressStateTerminal } from "../../api/vocab-groups.generated.ts";
import type {
  CoordinatorBatchPhase,
  Message,
  ProgressChange,
  ProgressChangeKind,
  ProgressCompleteMeta,
  ProgressState,
  ProgressStep,
  ProgressUpdateSummary,
} from "../../api/types.ts";
import {
  COORDINATOR_BATCH_PHASE,
  MESSAGE_KIND,
  PROGRESS_CHANGE_KIND,
  PROGRESS_STATE,
} from "../../api/vocab.generated.ts";

type ProgressHistoryEntry = {
  key: string;
  kind: ProgressChangeKind | "completed" | "summary";
  label: string;
  state: ProgressState | "summary";
  ts: string;
};

function itemCountLabel(count: number, noun: string): string {
  return `${count} ${noun}${count === 1 ? "" : "s"}`;
}

export function progressUpdateSummaryLabel(
  summary: ProgressUpdateSummary,
  initial: boolean,
): string {
  const parts = [
    initial
      ? `${itemCountLabel(summary.total_steps, "progress item")} added`
      : `${itemCountLabel(summary.change_count, "progress item")} updated`,
  ];
  if (!initial) parts.push(`${summary.total_steps} total`);
  if (summary.pending > 0) parts.push(`${summary.pending} pending`);
  if (summary.done > 0) parts.push(`${summary.done} done`);
  if (summary.na > 0) parts.push(`${summary.na} not applicable`);
  return parts.join(" · ");
}

function progressChangeLabel(change: ProgressChange): string {
  const prev = change.prev_label?.trim();
  if (change.kind === PROGRESS_CHANGE_KIND.UPDATED && prev) {
    return `${prev} → ${change.label}`;
  }
  return change.label;
}

function progressChangeDisplayState(
  change: ProgressChange,
): ProgressState {
  if (change.kind === PROGRESS_CHANGE_KIND.REMOVED) return "na";
  return change.state;
}

function progressChangesToSteps(
  changes: readonly ProgressChange[],
): ProgressStep[] {
  return changes.map((change) => ({
    label: progressChangeLabel(change),
    state: progressChangeDisplayState(change),
    ...(change.verification ? { verification: change.verification } : {}),
  }));
}

/** A progress row in the transcript: the plan as authored, a later change, or the finished plan. */
export const PROGRESS_SNAPSHOT_META = {
  created: { title: "Progress", testId: "progress-strip-created" },
  updated: { title: "Updated", testId: "progress-strip-delta" },
  completed: { title: "Done", testId: "progress-strip-completed" },
} as const;

export type ProgressSnapshotKind = keyof typeof PROGRESS_SNAPSHOT_META;

type ProgressSnapshotSource = {
  kind: ProgressSnapshotKind;
  steps?: readonly ProgressStep[];
  changes?: readonly ProgressChange[];
  summary?: ProgressUpdateSummary;
};

/** The counts of an update too large to list: its summary arrives with no rows. */
export function progressAggregateSummary(update: {
  steps?: readonly ProgressStep[];
  changes?: readonly ProgressChange[];
  summary?: ProgressUpdateSummary;
}): ProgressUpdateSummary | undefined {
  const listed = (update.steps?.length ?? 0) + (update.changes?.length ?? 0);
  return listed === 0 ? update.summary : undefined;
}

/** The rows a snapshot lists; an aggregate update is one row. */
export function progressSnapshotSteps(source: ProgressSnapshotSource): ProgressStep[] {
  const aggregate = progressAggregateSummary(source);
  if (aggregate) {
    return [{
      label: progressUpdateSummaryLabel(aggregate, source.kind === "created"),
      state: aggregate.pending > 0 ? "pending" : "done",
    }];
  }
  if (source.kind === "updated") return progressChangesToSteps(source.changes ?? []);
  return [...(source.steps ?? [])];
}

/** The steps a snapshot covers, which an aggregate update states without listing them. */
export function progressSnapshotCount(source: ProgressSnapshotSource, listed: number): number {
  const aggregate = progressAggregateSummary(source);
  if (!aggregate) return listed;
  return source.kind === "created" ? aggregate.total_steps : aggregate.change_count;
}

/** How far the plan stands after a listed update, when the host stated it. */
export function progressUpdateStanding(source: ProgressSnapshotSource): string | undefined {
  if (source.kind !== "updated" || !source.summary || progressAggregateSummary(source)) return undefined;
  return `${source.summary.done} of ${source.summary.total_steps}`;
}

/** The one line a finished plan rests as. */
export function progressCompletedLabel(steps: readonly ProgressStep[]): string {
  const done = steps.filter((step) => step.state === PROGRESS_STATE.DONE).length;
  const noun = steps.length === 1 ? "step" : "steps";
  if (done !== steps.length) return `${done} of ${steps.length} ${noun} done`;
  return steps.length === 1 ? "1 step done" : `All ${steps.length} steps done`;
}

function progressChangeEntries(
  message: Message,
  changes: readonly ProgressChange[],
): ProgressHistoryEntry[] {
  return changes.map((change, index) => ({
    key: `${message.id}:change:${index}`,
    kind: change.kind,
    label: progressChangeLabel(change),
    state: progressChangeDisplayState(change),
    ts: message.created_at,
  }));
}

function progressCompleteEntries(
  message: Message,
  complete: ProgressCompleteMeta,
): ProgressHistoryEntry[] {
  return complete.steps.map((step, index) => ({
    key: `${message.id}:complete:${index}`,
    kind: "completed",
    label: step.label,
    state: step.state,
    ts: message.created_at,
  }));
}

export function progressHistoryFromMessages(
  messages: readonly Message[],
): ProgressHistoryEntry[] {
  const updates = messages
    .filter((message) =>
      message.kind === MESSAGE_KIND.PROGRESS_UPDATE ||
      message.kind === MESSAGE_KIND.PROGRESS_COMPLETE
    )
    .slice()
    .sort((a, b) => {
      if (typeof a.ord === "number" && typeof b.ord === "number") {
        return a.ord - b.ord;
      }
      return 0;
    });

  const entries: ProgressHistoryEntry[] = [];
  for (const msg of updates) {
    if (msg.kind === MESSAGE_KIND.PROGRESS_COMPLETE) {
      if (msg.progress_complete) entries.push(...progressCompleteEntries(msg, msg.progress_complete));
      continue;
    }

    const meta = msg.progress_update;
    if (!meta) continue;
    const ts = msg.created_at;
    const aggregate = progressAggregateSummary(meta);
    if (aggregate) {
      entries.push({
        key: `${msg.id}:summary`,
        kind: "summary",
        label: progressUpdateSummaryLabel(aggregate, meta.initial === true),
        state: "summary",
        ts,
      });
      continue;
    }
    if (meta.initial) {
      const steps = meta.steps ?? [];
      steps.forEach((step, i) => {
        entries.push({
          key: `${msg.id}:step:${i}`,
          kind: "created",
          label: step.label,
          state: step.state,
          ts,
        });
      });
      continue;
    }
    entries.push(...progressChangeEntries(msg, meta.changes ?? []));
  }
  return entries;
}

/** Terminal rows move from live progress into the transcript. */
export function isTerminalProgressStep(state: string): boolean {
  return isProgressStateTerminal(state);
}

export function liveProgressItems(steps: readonly ProgressStep[]): ProgressStep[] {
  return steps.filter((s) => !isTerminalProgressStep(s.state));
}

function progressStepsMatch(
  a: readonly ProgressStep[],
  b: readonly ProgressStep[],
): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    const left = a[i]!;
    const right = b[i]!;
    if (left.label !== right.label || left.state !== right.state) return false;
  }
  return true;
}

function latestProgressCompleteMessage(
  messages: readonly Message[],
): ProgressCompleteMeta | undefined {
  for (let i = messages.length - 1; i >= 0; i--) {
    const m = messages[i]!;
    if (m.kind === MESSAGE_KIND.PROGRESS_COMPLETE && m.progress_complete) return m.progress_complete;
  }
  return undefined;
}

export function isProgressArchivedInTranscript(
  steps: readonly ProgressStep[],
  messages: readonly Message[],
): boolean {
  if (steps.length === 0) return false;
  if (steps.some((s) => !isTerminalProgressStep(s.state))) return false;
  const complete = latestProgressCompleteMessage(messages);
  if (!complete || complete.steps.length === 0) return false;
  return progressStepsMatch(complete.steps, steps);
}

/** A closed batch has no live phase. */
export type VisibleBatchPhase = Exclude<CoordinatorBatchPhase, "closed">;

export function visibleBatchPhase(
  phase: CoordinatorBatchPhase | undefined,
): VisibleBatchPhase | undefined {
  if (!phase || phase === COORDINATOR_BATCH_PHASE.CLOSED) return undefined;
  return phase;
}
