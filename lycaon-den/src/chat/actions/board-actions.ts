import type { LycaonClient } from "../../api/client.ts";
import type { Project } from "../../api/types.ts";
import { boardAtWorkflowEpoch } from "../../store/board-sync.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { isLoaded, valueOf, loading, loadFailed } from "../../store/load-state.ts";
import { loadPendingCheckpointsForSessionView } from "../checkpoint/checkpoint-session-scope.ts";
import { projectIdForPath } from "../../store/app-state.ts";
import { gitWriteInFlight, refreshGitStatus, settleGitWrites } from "./git-status-reads.ts";
import { resolveScope } from "../../components/git-repo-scope.ts";
import { resolveGitWorktreeTarget } from "../../store/git-cache-actions.ts";
import { createCoalescedAsyncScheduler } from "../../store/coalesced-async.ts";
import {
  boardHasGitPulse,
  gitStatusFromBoardPulse,
  shouldSkipGitStatusFetch,
} from "./board-git-coalesce.ts";

function resolveProjectId(
  appStore: AppStore,
  projectDir: string,
  projects: readonly Project[],
): string | undefined {
  return (
    projectIdForPath(projects, projectDir) ??
    appStore.state.currentSession?.project_id
  );
}

export const BOARD_REFRESH_COALESCE_MS = 300;

type BoardFlight = {
  client: LycaonClient;
  promise: Promise<void>;
  sessionViewEpoch: number;
  boardEventEpoch: number;
  workerEventEpoch: number;
  workflowEventEpoch: number;
};

const boardFlights = new WeakMap<AppStore, Map<string, BoardFlight>>();

export type BoardRefreshScheduler = {
  scheduleBoard: (
    projectDir: string,
    sessionId: string,
    includeGit?: boolean,
  ) => void;
  cancel: () => void;
};

export function createBoardRefreshScheduler(
  appStore: AppStore,
  getClient: () => LycaonClient | null,
  projects: () => readonly Project[],
): BoardRefreshScheduler {
  let target:
    | { projectDir: string; sessionId: string; includeGit: boolean; epoch: number }
    | undefined;

  const board = createCoalescedAsyncScheduler(async () => {
    const current = target;
    target = undefined;
    const client = getClient();
    if (!client || !current || current.epoch !== appStore.state.sessionViewEpoch) return;
    await refreshBoard(
      appStore,
      client,
      current.projectDir,
      projects(),
      current.sessionId,
      { includeGit: current.includeGit },
    );
  }, BOARD_REFRESH_COALESCE_MS);

  return {
    scheduleBoard: (projectDir, sessionId, includeGit = false) => {
      target = {
        projectDir,
        sessionId,
        epoch: appStore.state.sessionViewEpoch,
        includeGit: includeGit || target?.includeGit === true,
      };
      board.schedule();
    },
    cancel: () => {
      board.cancel();
      target = undefined;
    },
  };
}

export function refreshBoardSnapshot(
  appStore: AppStore,
  client: LycaonClient,
  projectDir: string,
  projects: readonly Project[],
  sessionId?: string,
): Promise<void> {
  const projectId = resolveProjectId(appStore, projectDir, projects);
  const sid =
    sessionId?.trim() || appStore.state.currentSession?.id?.trim() || "";
  if (!projectId || !sid) return Promise.resolve();
  let flights = boardFlights.get(appStore);
  if (!flights) {
    flights = new Map();
    boardFlights.set(appStore, flights);
  }
  const key = `${projectId}\u0000${sid}`;
  const existing = flights.get(key);
  const epoch = appStore.state.sessionViewEpoch;
  const eventEpoch = appStore.state.boardEventEpoch;
  const workflowEventEpoch = appStore.state.workflowEventEpoch;
  const workerEventEpoch = appStore.state.workerEventEpochs[sid] ?? 0;
  if (
    existing?.client === client &&
    existing.sessionViewEpoch === epoch &&
    existing.boardEventEpoch === eventEpoch &&
    existing.workflowEventEpoch === workflowEventEpoch &&
    existing.workerEventEpoch === workerEventEpoch
  ) {
    return existing.promise;
  }
  appStore.actions.setBoardLoad(sid, epoch, eventEpoch, loading(appStore.state.boardLoad));
  const flight: Promise<void> = client
    .getBoard(projectId, sid)
    .then((board) => {
      if (
        flights?.get(key)?.promise === flight &&
        appStore.state.sessionViewEpoch === epoch &&
        appStore.state.currentSession?.id === sid
      ) {
        appStore.actions.setBoardSnapshot(
          sid,
          epoch,
          eventEpoch,
          workerEventEpoch,
          boardAtWorkflowEpoch(board, workflowEventEpoch, appStore.state.workflowEventEpoch),
        );
      }
    })
    .catch((err) => {
      if (flights?.get(key)?.promise === flight) {
        appStore.actions.setBoardLoad(sid, epoch, eventEpoch, loadFailed(err, appStore.state.boardLoad));
      }
      throw err;
    })
    .finally(() => {
      if (flights?.get(key)?.promise === flight) flights.delete(key);
    });
  flights.set(key, {
    client,
    promise: flight,
    sessionViewEpoch: epoch,
    boardEventEpoch: eventEpoch,
    workflowEventEpoch,
    workerEventEpoch,
  });
  return flight;
}

export async function refreshBoard(
  appStore: AppStore,
  client: LycaonClient,
  projectDir: string,
  projects: readonly Project[],
  sessionId?: string,
  options?: { includeGit?: boolean },
): Promise<void> {
  const epoch = appStore.state.sessionViewEpoch;
  const sid = sessionId?.trim() || appStore.state.currentSession?.id;
  const projectId = resolveProjectId(appStore, projectDir, projects);
  const isCurrent = () =>
    !!sid &&
    appStore.state.sessionViewEpoch === epoch &&
    appStore.state.currentSession?.id === sid &&
    appStore.state.currentSession?.project_id === projectId;
  if (!isCurrent()) return;
  await refreshBoardSnapshot(appStore, client, projectDir, projects, sid);
  if (!isCurrent() || options?.includeGit === false) return;
  await maybeRefreshGitAfterBoard(appStore, client, projectDir, projects);
}

export async function maybeRefreshGitAfterBoard(
  appStore: AppStore,
  client: LycaonClient,
  projectDir: string,
  projects: readonly Project[],
): Promise<"skipped" | "fetched" | "none"> {
  // A pulse from a board that arrived mid-write can predate it; only a fresh read follows the write.
  const followsWrite = gitWriteInFlight(appStore);
  if (followsWrite) {
    const epoch = appStore.state.sessionViewEpoch;
    await settleGitWrites(appStore);
    if (appStore.state.sessionViewEpoch !== epoch) return "none";
  }
  const projectId = resolveProjectId(appStore, projectDir, projects);
  if (!projectId) return "none";
  const board = followsWrite ? undefined : appStore.state.board;
  const prev = valueOf(appStore.state.gitStatus);
  const repos = appStore.state.gitRepos ?? [];
  const pulseRepo = boardHasGitPulse(board) ? (board.git.repo_id ?? "").trim() : "";
  let repoId = pulseRepo;
  if (repos.length > 0) {
    const scope = resolveScope(
      repos,
      appStore.state.gitActiveRepoId ?? "",
      appStore.state.gitScopePin ?? null,
    );
    // Scoped repository views keep their own status.
    if (scope.kind === "all" || scope.kind === "root") {
      return "none";
    }
    if (pulseRepo && pulseRepo !== scope.repoId) {
      return "none";
    }
    repoId = scope.repoId;
  }
  // The pulse describes the chat's own checkout; a picked worktree's status comes only from its read.
  const pulse = boardHasGitPulse(board) && !resolveGitWorktreeTarget(appStore.state, projectId, repoId)
    ? board.git
    : undefined;
  if (pulse) {
    if (isLoaded(appStore.state.gitStatus) && shouldSkipGitStatusFetch(pulse, prev)) {
      return "skipped";
    }
    appStore.actions.setGitStatus(gitStatusFromBoardPulse(pulse, prev));
  }
  await refreshGitStatus(appStore, client, projectId, appStore.state.currentSession?.id, {
    refreshSet: false,
    repoId: repoId || undefined,
  });
  return "fetched";
}

const workerRefreshes = new WeakMap<AppStore, object>();
const checkpointRefreshes = new WeakMap<AppStore, object>();

export async function refreshSessionWorkers(
  appStore: AppStore,
  client: LycaonClient,
  projectDir: string,
  projects: readonly Project[],
  sessionId: string,
): Promise<void> {
  const projectId = resolveProjectId(appStore, projectDir, projects);
  const sid = sessionId.trim();
  if (!projectId || !sid) return;
  const sessionEpoch = appStore.state.sessionViewEpoch;
  const eventEpoch = appStore.state.workerEventEpochs[sid] ?? 0;
  const request = {};
  if (appStore.state.currentSession?.id?.trim() === sid) workerRefreshes.set(appStore, request);
  const workers = await client.listWorkers(projectId, { sessionId, scope: "family" });
  if (
    workerRefreshes.get(appStore) !== request ||
    appStore.state.currentSession?.id?.trim() !== sid ||
    appStore.state.sessionViewEpoch !== sessionEpoch
  ) {
    return;
  }
  if (!appStore.actions.mergeSessionWorkers(sid, workers, eventEpoch)) {
    return;
  }
  await refreshPendingCheckpointsForSession(
    appStore,
    client,
    sessionId,
  ).catch(() => undefined);
}

export async function refreshPendingCheckpointsForSession(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
): Promise<void> {
  const sid = sessionId.trim();
  if (!sid) return;
  const sessionEpoch = appStore.state.sessionViewEpoch;
  const checkpointEventEpoch = appStore.state.checkpointEventEpoch;
  const request = {};
  if (appStore.state.currentSession?.id?.trim() === sid) checkpointRefreshes.set(appStore, request);
  const pending = await loadPendingCheckpointsForSessionView(
    client,
    sid,
  );
  if (checkpointRefreshes.get(appStore) !== request) return;
  appStore.actions.setPendingCheckpoints(
    sid,
    sessionEpoch,
    checkpointEventEpoch,
    pending,
  );
}
