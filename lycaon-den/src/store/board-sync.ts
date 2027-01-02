import type { BoardEvent, BoardView } from "../api/types.ts";
import { snapshot as storeSnapshot } from "solid-js";
import type { AppState, AppStoreActions } from "./app-state-model.ts";
import { boardMatchesCurrentSession } from "./session-coordination-actions.ts";

/** Matches EventHub server debounce. */
export const BOARD_COALESCE_MS = 200;

export type BoardCoalescer = {
  schedule: (event: BoardEvent) => void;
  cancel: () => void;
  flush: () => void;
};

type BoardCoalescerOptions = {
  /** Returns whether the incoming board belongs in the waiting slot. */
  accepts?: (snapshot: BoardView) => boolean;
  /** Returns the current accepted board epoch; if it advances while waiting, the event is dropped. */
  acceptedEpoch?: () => string | number;
  /** Called when an event arrives, before recording the waiting epoch. */
  onSchedule?: (snapshot: BoardView) => void;
  /** Called when a waiting event is cancelled before flushing. */
  onCancel?: () => void;
};

/** Debounce burst board SSE events into a single store update. */
export function createBoardCoalescer(
  apply: (snapshot: BoardView) => void,
  options?: BoardCoalescerOptions,
): BoardCoalescer {
  let timer: ReturnType<typeof setTimeout> | undefined;
  let pending: BoardView | undefined;
  let scheduledEpoch: string | number | undefined;

  const flush = () => {
    timer = undefined;
    const next = pending;
    const epoch = scheduledEpoch;
    pending = undefined;
    scheduledEpoch = undefined;
    if (!next) return;
    if (options?.acceptedEpoch && options.acceptedEpoch() !== epoch) return;
    apply(next);
  };

  return {
    schedule(event: BoardEvent) {
      if (options?.accepts && !options.accepts(event.snapshot)) return;
      pending = event.snapshot;
      options?.onSchedule?.(event.snapshot);
      scheduledEpoch = options?.acceptedEpoch?.();
      if (timer) clearTimeout(timer);
      timer = setTimeout(flush, BOARD_COALESCE_MS);
    },
    cancel() {
      const hadPending = pending !== undefined;
      if (timer) clearTimeout(timer);
      timer = undefined;
      pending = undefined;
      scheduledEpoch = undefined;
      if (hadPending) options?.onCancel?.();
    },
    flush,
  };
}

type WorkflowView = Pick<AppState, "workflowEventEpoch" | "activeWorkflowRun" | "workflowRuns">;

/** What was known of the workflow runs when a board was asked for or began to wait. */
export type WorkflowMark = { epoch: number; selectedRunId: string | undefined };

export function workflowMark(state: WorkflowView): WorkflowMark {
  return { epoch: state.workflowEventEpoch, selectedRunId: state.activeWorkflowRun?.id };
}

/**
 * The board with its active run as it is known now. A run event can change the
 * waiting state without a new revision, and a refetch can select another run,
 * so revisions alone do not show that the board's run is older.
 */
export function boardSinceWorkflowMark(board: BoardView, mark: WorkflowMark, state: WorkflowView): BoardView {
  const incoming = board.active_workflow_run;
  if (!incoming || state.workflowEventEpoch === mark.epoch) return board;
  const selected = state.activeWorkflowRun;
  const listed = state.workflowRuns.find((run) => run.id === incoming.id);
  if (selected?.id !== incoming.id && !listed) return board;
  if (selected?.id === incoming.id || selected?.id !== mark.selectedRunId) {
    return { ...board, active_workflow_run: selected ? storeSnapshot(selected) : undefined };
  }
  // Run events never select a run, so the board's choice stands.
  return listed?.ui && listed.revision >= incoming.revision
    ? { ...board, active_workflow_run: storeSnapshot(listed) }
    : board;
}

export function createStoreBoardCoalescer(
  actions: AppStoreActions,
  state?: WorkflowView & Pick<AppState, "boardEventEpoch" | "sessionViewEpoch" | "currentSession">,
): BoardCoalescer {
  if (!state) return createBoardCoalescer((snapshot) => actions.setBoard(snapshot));
  let mark = workflowMark(state);
  return createBoardCoalescer(
    (snapshot) => actions.setBoard(boardSinceWorkflowMark(snapshot, mark, state)),
    {
      accepts: (snapshot) => boardMatchesCurrentSession(state.currentSession?.id, snapshot),
      acceptedEpoch: () => `${state.sessionViewEpoch}:${state.boardEventEpoch}`,
      onSchedule: (snapshot) => {
        mark = workflowMark(state);
        actions.markBoardEventScheduled(snapshot);
      },
      onCancel: () => actions.cancelPendingBoardEvent(),
    },
  );
}
