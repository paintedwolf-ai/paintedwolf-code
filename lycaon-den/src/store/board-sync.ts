import type { BoardEvent, BoardView } from "../api/types.ts";
import type { AppState, AppStoreActions } from "./app-state-model.ts";

/** Matches EventHub server debounce. */
export const BOARD_COALESCE_MS = 200;

export type BoardCoalescer = {
  schedule: (event: BoardEvent) => void;
  cancel: () => void;
  flush: () => void;
};

type BoardCoalescerOptions = {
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

export function createStoreBoardCoalescer(
  actions: AppStoreActions,
  state?: Pick<AppState, "boardEventEpoch" | "sessionViewEpoch">,
): BoardCoalescer {
  return createBoardCoalescer(
    (snapshot) => actions.setBoard(snapshot),
    state
      ? {
          acceptedEpoch: () =>
            `${state.sessionViewEpoch}:${state.boardEventEpoch}`,
          onSchedule: (snapshot) => actions.markBoardEventScheduled(snapshot),
          onCancel: () => actions.cancelPendingBoardEvent(),
        }
      : undefined,
  );
}
