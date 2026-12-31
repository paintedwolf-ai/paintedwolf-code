import type { BoardEvent, BoardView } from "../api/types.ts";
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
  state?: Pick<AppState, "boardEventEpoch" | "workflowEventEpoch" | "sessionViewEpoch" | "currentSession">,
): BoardCoalescer {
  let workflowEpoch = 0;
  return createBoardCoalescer(
    (snapshot) => actions.setBoard(
      state ? boardAtWorkflowEpoch(snapshot, workflowEpoch, state.workflowEventEpoch) : snapshot,
    ),
    state
      ? {
          accepts: (snapshot) =>
            boardMatchesCurrentSession(state.currentSession?.id, snapshot),
          acceptedEpoch: () =>
            `${state.sessionViewEpoch}:${state.boardEventEpoch}`,
          onSchedule: (snapshot) => {
            workflowEpoch = state.workflowEventEpoch;
            actions.markBoardEventScheduled(snapshot);
          },
          onCancel: () => actions.cancelPendingBoardEvent(),
        }
      : undefined,
  );
}
