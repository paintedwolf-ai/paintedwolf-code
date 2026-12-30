import { loadFailed, loaded, unloaded } from "./load-state.ts";
import { upsertPendingCheckpoint } from "../chat/checkpoint/checkpoint-model.ts";
import { checkpointAppliesToSessionView } from "../chat/checkpoint/checkpoint-session-scope.ts";
import { reconcileWorkersFromBoard } from "./workers-board-sync.ts";
import type { StoreSetter } from "solid-js";
import type { BoardView } from "../api/types.ts";
import type { AppState, AppStoreActions } from "./app-state-model.ts";

export function boardMatchesCurrentSession(
  currentSessionId: string | undefined,
  board: BoardView | undefined,
): boolean {
  if (!board) return true;
  const current = currentSessionId?.trim();
  const boardSession = board.session_id?.trim();
  return !current || !boardSession || boardSession === current;
}

function applyBoardActiveWorkflowRun(
  draft: Pick<AppState, "activeWorkflowRun" | "workflowRuns" | "workflowEventEpoch">,
  incoming: NonNullable<BoardView["active_workflow_run"]>,
): void {
  const currentActive = draft.activeWorkflowRun;
  const known = draft.workflowRuns.find((r) => r.id === incoming.id);
  const newest =
    currentActive?.id === incoming.id &&
    (currentActive.revision ?? 0) >= (known?.revision ?? -1)
      ? currentActive
      : known;
  if (newest && (newest.revision ?? 0) > (incoming.revision ?? 0)) {
    if (currentActive?.id !== incoming.id) {
      draft.workflowEventEpoch++;
      draft.activeWorkflowRun = newest;
    }
    return;
  }
  draft.workflowEventEpoch++;
  draft.activeWorkflowRun =
    !incoming.ui && newest?.ui ? { ...incoming, ui: newest.ui } : incoming;
}

function settleLoadingBoard(draft: AppState): void {
  if (draft.boardLoad.state !== "loading") return;
  draft.boardLoad =
    draft.boardLoad.previous !== undefined
      ? loaded(draft.boardLoad.previous)
      : unloaded();
}

export function createSessionCoordinationActions(state: AppState, setState: StoreSetter<AppState>): Pick<AppStoreActions,
  "setPendingCheckpoints" | "mergeCheckpoint" | "setBoard" | "markBoardEventScheduled" | "cancelPendingBoardEvent" | "setBoardLoad" | "setBoardSnapshot" | "setWorkflowState" | "setWorkflowCatalog" | "applyWorkflowRunEvent"> {
  return {
    setPendingCheckpoints(sessionId, sessionViewEpoch, expectedEventEpoch, checkpoints) {
      setState((draft) => {
        if (
          draft.currentSession?.id?.trim() !== sessionId.trim() ||
          draft.sessionViewEpoch !== sessionViewEpoch ||
          draft.checkpointEventEpoch !== expectedEventEpoch
        ) {
          return;
        }
        draft.pendingCheckpoints = checkpoints;
      });
    },
    mergeCheckpoint(event) {
      setState((draft) => {
        const currentId = draft.currentSession?.id?.trim();
        if (
          currentId &&
          !checkpointAppliesToSessionView(
            event.session_id,
            currentId,
            draft.workers,
          )
        ) {
          return;
        }
        draft.checkpointEventEpoch++;
        draft.pendingCheckpoints = upsertPendingCheckpoint(
          draft.pendingCheckpoints,
          event,
        );
      });
    },
    setBoard(board) {
      setState((draft) => {
        if (!boardMatchesCurrentSession(draft.currentSession?.id, board)) {
          return;
        }
        draft.boardEventEpoch++;
        const workerSessionId =
          board?.session_id?.trim() || draft.currentSession?.id?.trim();
        if (workerSessionId) {
          draft.workerEventEpochs[workerSessionId] =
            (draft.workerEventEpochs[workerSessionId] ?? 0) + 1;
        }
        draft.board = board;
        // Board snapshots carry the enriched active run (ui.pending_feedback).
        draft.boardLoad = loaded(true);
        if (board?.active_workflow_run) {
          applyBoardActiveWorkflowRun(draft, board.active_workflow_run);
        }
        const nextWorkers = reconcileWorkersFromBoard(draft.workers, board);
        if (nextWorkers !== draft.workers) {
          draft.workers = nextWorkers;
        }
      });
    },
    markBoardEventScheduled(board) {
      setState((draft) => {
        if (!boardMatchesCurrentSession(draft.currentSession?.id, board)) {
          return;
        }
        draft.boardEventEpoch++;
      });
    },
    cancelPendingBoardEvent() {
      setState((draft) => {
        settleLoadingBoard(draft);
      });
    },
    setBoardLoad(sessionId, epoch, eventEpoch, load) {
      if (state.currentSession?.id !== sessionId || state.sessionViewEpoch !== epoch || state.boardEventEpoch !== eventEpoch) return;
      setState((draft) => { draft.boardLoad = load; });
    },
    setBoardSnapshot(
      sessionId,
      sessionViewEpoch,
      expectedBoardEventEpoch,
      expectedWorkerEventEpoch,
      board,
    ) {
      setState((draft) => {
        const sid = sessionId.trim();
        if (
          draft.currentSession?.id?.trim() !== sid ||
          draft.sessionViewEpoch !== sessionViewEpoch ||
          (board?.session_id?.trim() &&
            board.session_id.trim() !== sid)
        ) {
          return;
        }
        if (draft.boardEventEpoch !== expectedBoardEventEpoch) {
          settleLoadingBoard(draft);
          return;
        }
        if ((draft.workerEventEpochs[sid] ?? 0) !== expectedWorkerEventEpoch) {
          draft.boardLoad = loadFailed("Project activity changed during loading.", draft.boardLoad);
          return;
        }
        draft.boardEventEpoch = expectedBoardEventEpoch + 1;
        draft.boardLoad = loaded(true);
        draft.workerEventEpochs[sid] = expectedWorkerEventEpoch + 1;
        draft.board = board;
        if (board?.active_workflow_run) {
          applyBoardActiveWorkflowRun(draft, board.active_workflow_run);
        }
        const nextWorkers = reconcileWorkersFromBoard(draft.workers, board);
        if (nextWorkers !== draft.workers) {
          draft.workers = nextWorkers;
        }
      });
    },
    setWorkflowState(sessionId, epoch, input) {
      setState((draft) => {
        if (draft.currentSession?.id?.trim() !== sessionId.trim() || draft.sessionViewEpoch !== epoch) return;
        draft.workflowEventEpoch++;
        draft.activeWorkflowRun = input.activeWorkflowRun;
        draft.workflowRuns = input.workflowRuns;
        draft.workflowCatalog = input.workflowCatalog;
        draft.blueprints = input.blueprints;
      });
    },
    setWorkflowCatalog(sessionId, epoch, workflowCatalog, projectId) {
      setState((draft) => {
        const current = draft.currentSession;
        if (current?.id?.trim() !== sessionId.trim() || draft.sessionViewEpoch !== epoch) return;
        if (projectId !== undefined && current.project_id?.trim() !== projectId.trim()) return;
        draft.workflowCatalog = workflowCatalog;
      });
    },
    applyWorkflowRunEvent(event) {
      const run = event.run;
      if (!run && event.run_unread && event.workflow_run_id) {
        const id = event.workflow_run_id;
        setState((draft) => {
          const index = draft.workflowRuns.findIndex((known) => known.id === id);
          const active = draft.activeWorkflowRun;
          if (index < 0 && active?.id !== id) return;
          const markUnread = (known: NonNullable<AppState["activeWorkflowRun"]>) => ({
            ...known,
            ui: { current_phase_label: "", ...known.ui, waits_for_unread: "run" as const },
          });
          const listed = draft.workflowRuns[index];
          if (listed) draft.workflowRuns[index] = markUnread(listed);
          if (active?.id === id) draft.activeWorkflowRun = markUnread(active);
          draft.workflowEventEpoch++;
        });
        return;
      }
      const runId = run?.id?.trim();
      if (!run || !runId) return;
      setState((draft) => {
        // Runs are session-scoped; a background session's run is not this view's.
        if (draft.currentSession?.id?.trim() !== run.session_id?.trim()) return;
        const index = draft.workflowRuns.findIndex((r) => r.id === runId);
        if (index < 0) {
          draft.workflowRuns = [...draft.workflowRuns, run];
        } else {
          // Revision orders streamed state against an in-flight refetch.
          if ((draft.workflowRuns[index]?.revision ?? 0) > run.revision) return;
          const existing = draft.workflowRuns[index];
          draft.workflowRuns[index] =
            !run.ui && existing?.ui ? { ...run, ui: existing.ui } : run;
        }
        draft.workflowEventEpoch++;
        // Run updates preserve the host-selected active run.
        if (draft.activeWorkflowRun?.id === runId) {
          draft.activeWorkflowRun =
            !run.ui && draft.activeWorkflowRun.ui
              ? { ...run, ui: draft.activeWorkflowRun.ui }
              : run;
        }
      });
    },
  };
}
