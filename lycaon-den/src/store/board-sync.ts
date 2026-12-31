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

// A run event may change the waiting state without changing the run revision.
// Keep unrelated board data when an older snapshot arrives after that event.
export function boardAtWorkflowEpoch(
  board: BoardView,
  expected: number,
  current: number,
): BoardView {
  if (current === expected || !board.active_workflow_run) return board;
  return { ...board, active_workflow_run: undefined };
}

export function createStoreBoardCoalescer(
  actions: AppStoreActions,
  state?: Pick<
    AppState,
    "boardEventEpoch" | "workflowEventEpoch" | "sessionViewEpoch" | "currentSession" | "activeWorkflowRun" | "workflowRuns"
  >,
): BoardCoalescer {
  let workflowEpoch = 0;
  let scheduledRunId: string | undefined;
  return createBoardCoalescer(
    (snapshot) => {
      if (!state) {
        actions.setBoard(snapshot);
        return;
      }
      const next = boardAtWorkflowEpoch(snapshot, workflowEpoch, state.workflowEventEpoch);
      const boardRunId = next.active_workflow_run?.id;
      const selected = state.activeWorkflowRun;
      // While the board waited, a refetch that knew the board's run chose another one.
      // Keep that choice and take the rest of the board.
      const overtaken =
        boardRunId !== undefined &&
        selected?.id !== scheduledRunId &&
        selected?.id !== boardRunId &&
        (boardRunId === scheduledRunId || state.workflowRuns.some((run) => run.id === boardRunId));
      actions.setBoard(
        overtaken
          ? { ...next, active_workflow_run: selected ? storeSnapshot(selected) : undefined }
          : next,
      );
    },
    state
      ? {
          accepts: (snapshot) =>
            boardMatchesCurrentSession(state.currentSession?.id, snapshot),
          acceptedEpoch: () =>
            `${state.sessionViewEpoch}:${state.boardEventEpoch}`,
          onSchedule: (snapshot) => {
            workflowEpoch = state.workflowEventEpoch;
            scheduledRunId = state.activeWorkflowRun?.id;
            actions.markBoardEventScheduled(snapshot);
          },
          onCancel: () => actions.cancelPendingBoardEvent(),
        }
      : undefined,
  );
}
