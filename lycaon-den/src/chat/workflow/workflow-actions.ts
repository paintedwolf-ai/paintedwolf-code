import { beginSessionModeAdmission, sessionModeView } from "../session/session-mode-state.ts";
import { upgradeSessionMode } from "../session/session-mode-upgrade.ts";
import {
  beginSessionSnapshotRead,
  captureBackendReadGuard,
} from "../../api/session-snapshot-refresh.ts";
import type { LycaonClient } from "../../api/client.ts";
import type {
  Message,
  StartWorkflowRunRequest,
  WorkflowRun,
  WorkflowSummary,
  BlueprintSummary,
} from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import {
  isApiErrorCodeWorkflowChanged,
  isApiErrorCodeWorkflowExitStale,
  isWorkflowRunStatusActive,
} from "../../api/vocab-groups.generated.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { projectIdForPath } from "../../store/app-state.ts";
import type { Project } from "../../api/types.ts";
import { catalogWorkflowRun, isAmbientRootRun } from "../../workflow/workflow-run-stack.ts";

function workflowRunIdsFromMessages(messages: readonly Message[]): string[] {
  const ids = new Set<string>();
  for (const m of messages) {
    const id = m.workflow_run_id?.trim();
    if (id) ids.add(id);
  }
  return [...ids];
}

/** Fetch runs referenced on transcript rows when list/active omit terminal history. */
export async function mergeWorkflowRunsFromMessages(
  client: LycaonClient,
  messages: readonly Message[],
  runs: readonly WorkflowRun[],
): Promise<WorkflowRun[]> {
  const byId = new Map(runs.map((r) => [r.id, r]));
  const missing = workflowRunIdsFromMessages(messages).filter((id) => !byId.has(id));
  if (missing.length === 0) return [...runs];
  const fetched = await Promise.all(
    missing.map((id) => client.getWorkflowRun(id).catch(() => null)),
  );
  for (const run of fetched) {
    if (run) byId.set(run.id, run);
  }
  return [...byId.values()].sort((a, b) => {
    const created = Date.parse(b.created_at) - Date.parse(a.created_at);
    return created || b.id.localeCompare(a.id);
  });
}

export type RefreshWorkflowOptions = {
  /** Load workflow catalog (drawer picker). Default true. */
  catalog?: boolean;
  /** Load session run history. Default true. */
  history?: boolean;
  /** Load blueprint summaries for the project library. Default true when catalog or history. */
  blueprints?: boolean;
};

type WorkflowStateSnapshot = {
  activeWorkflowRun: WorkflowRun | undefined;
  workflowRuns: WorkflowRun[];
  workflowCatalog: WorkflowSummary[];
  blueprints: BlueprintSummary[];
};

export type RefreshWorkflowCatalogOptions = {
  /** Optional caller-scoped freshness check (active session/project/client). */
  isCurrent?: () => boolean;
};

type WorkflowCatalogTracker = {
  nextSeq: number;
  appliedEpoch: number;
  appliedSeq: number;
};

type WorkflowCatalogRead = {
  seq: number;
  isFresh: (epoch: number) => boolean;
  commit: (epoch: number) => void;
};

export type WorkflowStateFetchResult = {
  snapshot: WorkflowStateSnapshot;
  catalogLoaded: boolean;
  catalogRead?: WorkflowCatalogRead;
};

const workflowCatalogTrackers = new WeakMap<AppStore, WorkflowCatalogTracker>();

function catalogTrackerFor(appStore: AppStore): WorkflowCatalogTracker {
  let tracker = workflowCatalogTrackers.get(appStore);
  if (!tracker) {
    tracker = { nextSeq: 0, appliedEpoch: -1, appliedSeq: 0 };
    workflowCatalogTrackers.set(appStore, tracker);
  }
  return tracker;
}

function beginWorkflowCatalogRead(appStore: AppStore): WorkflowCatalogRead {
  const tracker = catalogTrackerFor(appStore);
  const seq = ++tracker.nextSeq;
  return {
    seq,
    isFresh: (epoch: number) => tracker.appliedEpoch !== epoch || seq >= tracker.appliedSeq,
    commit: (epoch: number) => {
      tracker.appliedEpoch = epoch;
      tracker.appliedSeq = seq;
    },
  };
}

export async function fetchWorkflowStateResult(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  opts?: RefreshWorkflowOptions,
): Promise<WorkflowStateFetchResult> {
  const loadCatalog = opts?.catalog !== false;
  const loadHistory = opts?.history !== false;
  const loadBlueprints = opts?.blueprints ?? (loadCatalog || loadHistory);

  const projectId = projectIdForPath(projects, projectDir);
  const activeP = client.getActiveWorkflowRun(sessionId);
  const runsP = loadHistory
    ? client.listSessionWorkflowRuns(sessionId, { limit: 50 }).then((page) => page.runs)
    : Promise.resolve(appStore.state.workflowRuns);
  // Catalog failures do not block transcript hydration or wipe an already-loaded catalog.
  const catalogRead = loadCatalog ? beginWorkflowCatalogRead(appStore) : undefined;
  let catalogLoaded = false;
  const catalogP = loadCatalog
    ? client
        .listWorkflows({ projectId, sessionId })
        .then((items) => {
          catalogLoaded = true;
          return items;
        })
        .catch(() => appStore.state.workflowCatalog)
    : Promise.resolve(appStore.state.workflowCatalog);
  const blueprintsP =
    loadBlueprints && projectId
      ? client.listBlueprints(projectId).catch(() => [] as BlueprintSummary[])
      : Promise.resolve(appStore.state.blueprints);

  const [active, runs, catalog, blueprintSummaries] = await Promise.all([
    activeP,
    runsP,
    catalogP,
    blueprintsP,
  ]);

  return {
    snapshot: {
      activeWorkflowRun: active ?? undefined,
      workflowRuns: runs,
      workflowCatalog: catalog,
      blueprints: blueprintSummaries,
    },
    catalogLoaded,
    catalogRead,
  };
}

const workflowRefreshes = new WeakMap<AppStore, object>();

export async function refreshWorkflowState(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  opts?: RefreshWorkflowOptions,
): Promise<void> {
  const epoch = appStore.state.sessionViewEpoch;
  const eventEpoch = appStore.state.workflowEventEpoch;
  const isSameBackend = captureBackendReadGuard(appStore);
  const request = {};
  if (appStore.state.currentSession?.id?.trim() === sessionId.trim()) workflowRefreshes.set(appStore, request);
  const { snapshot, catalogLoaded, catalogRead } = await fetchWorkflowStateResult(
    appStore,
    client,
    sessionId,
    projectDir,
    projects,
    opts,
  );
  const isSameSession =
    isSameBackend() &&
    appStore.state.currentSession?.id?.trim() === sessionId.trim() &&
    appStore.state.sessionViewEpoch === epoch;
  const applyCatalog = catalogLoaded && !!catalogRead?.isFresh(epoch);
  if (workflowRefreshes.get(appStore) !== request || appStore.state.workflowEventEpoch !== eventEpoch) {
    if (applyCatalog && catalogRead && isSameSession) {
      catalogRead.commit(epoch);
      appStore.actions.setWorkflowCatalog(sessionId, epoch, snapshot.workflowCatalog);
    }
    return;
  }
  if (!isSameSession) return;
  const workflowCatalog = applyCatalog
    ? snapshot.workflowCatalog
    : appStore.state.workflowCatalog;
  if (applyCatalog && catalogRead && isSameSession) {
    catalogRead.commit(epoch);
  }
  appStore.actions.setWorkflowState(sessionId, epoch, {
    ...snapshot,
    workflowCatalog,
  });
}

/** Catalog-only refresh for the workflow picker; never touches run/history/blueprints or supersedes full hydration. */
export async function refreshWorkflowCatalog(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  opts?: RefreshWorkflowCatalogOptions,
): Promise<void> {
  const normalizedSessionId = sessionId.trim();
  const currentSession = appStore.state.currentSession;
  if (!normalizedSessionId || currentSession?.id?.trim() !== normalizedSessionId) return;

  const projectId = projectIdForPath(projects, projectDir);
  const currentProjectId = currentSession.project_id?.trim() || undefined;
  if (projectId && currentProjectId && projectId.trim() !== currentProjectId) return;
  const expectedProjectId = projectId?.trim() || currentProjectId;

  const epoch = appStore.state.sessionViewEpoch;
  const isSameBackend = captureBackendReadGuard(appStore);
  const catalogRead = beginWorkflowCatalogRead(appStore);

  let catalog: WorkflowSummary[];
  try {
    catalog = await client.listWorkflows({ projectId, sessionId });
  } catch {
    // Transient catalog errors preserve any already-loaded catalog.
    return;
  }

  if (
    !isSameBackend() ||
    !catalogRead.isFresh(epoch) ||
    (opts?.isCurrent && !opts.isCurrent())
  ) {
    return;
  }

  const activeSession = appStore.state.currentSession;
  if (
    activeSession?.id?.trim() !== normalizedSessionId ||
    appStore.state.sessionViewEpoch !== epoch ||
    (expectedProjectId !== undefined && activeSession.project_id?.trim() !== expectedProjectId)
  ) {
    return;
  }

  catalogRead.commit(epoch);
  appStore.actions.setWorkflowCatalog(sessionId, epoch, catalog, expectedProjectId);
}

export type WorkflowMutationOptions = {
  /** Reported separately when the command succeeded and only the post-mutation refresh failed. */
  onRefreshError?: (err: unknown) => void;
};

async function refreshWorkflowAfterMutation(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  isSameBackend: () => boolean,
  onRefreshError?: (err: unknown) => void,
): Promise<void> {
  if (!isSameBackend()) return;
  try {
    await refreshWorkflowState(appStore, client, sessionId, projectDir, projects);
  } catch {
    if (!isSameBackend()) return;
    try {
      await refreshWorkflowState(appStore, client, sessionId, projectDir, projects);
    } catch (retryErr) {
      if (isSameBackend()) onRefreshError?.(retryErr);
    }
  }
}

async function mutateWorkflowAndRefresh<T>(
  appStore: AppStore,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  client: LycaonClient,
  mutate: () => Promise<T>,
  isSameBackend?: () => boolean,
  opts?: WorkflowMutationOptions,
): Promise<T> {
  const backendRead = isSameBackend ? undefined : beginSessionSnapshotRead(appStore, sessionId);
  const sameBackend = isSameBackend ?? backendRead!.isSameBackend;
  try {
    let value: T;
    try {
      value = await mutate();
    } catch (err) {
      if (sameBackend()) await refreshWorkflowState(appStore, client, sessionId, projectDir, projects).catch(() => undefined);
      throw err;
    }
    await refreshWorkflowAfterMutation(
      appStore,
      client,
      sessionId,
      projectDir,
      projects,
      sameBackend,
      opts?.onRefreshError,
    );
    return value;
  } finally {
    backendRead?.finish();
  }
}

export async function startWorkflowForSession(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  req: Omit<StartWorkflowRunRequest, "operation_id"> & { operation_id?: string },
  opts?: WorkflowMutationOptions,
): Promise<WorkflowRun> {
  const admission = beginSessionModeAdmission(appStore, sessionId, req.mode);
  const backendRead = beginSessionSnapshotRead(appStore, sessionId);
  try {
    const operationId = req.operation_id || crypto.randomUUID();
    const reviewed = catalogWorkflowRun(
      appStore.state.activeWorkflowRun,
      appStore.state.workflowRuns,
    ) ?? appStore.state.activeWorkflowRun;
    const intent = admission.mode ? { ...req, mode: admission.mode } : req;
    const command = reviewed
      ? {
          ...intent,
          operation_id: operationId,
          replace_run_id: reviewed.id,
          expected_revision: reviewed.revision,
        }
      : { ...intent, operation_id: operationId };
    let run: WorkflowRun;
    try {
      run = await client.startWorkflowRun(sessionId, command);
    } catch (err) {
      if (err instanceof LycaonApiError && isApiErrorCodeWorkflowChanged(err.code)) {
        if (backendRead.isSameBackend()) await refreshWorkflowState(appStore, client, sessionId, projectDir, projects).catch(() => undefined);
        throw new Error("The workflow changed. Review it and try again.");
      }
      throw err;
    }
    if (backendRead.isSameBackend()) {
      admission.confirm();
      await refreshWorkflowAfterMutation(
        appStore,
        client,
        sessionId,
        projectDir,
        projects,
        backendRead.isSameBackend,
        opts?.onRefreshError,
      );
    }
    return run;
  } finally {
    backendRead.finish();
    admission.finish();
  }
}

export async function exitActiveWorkflow(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  reason?: string,
  target?: WorkflowRun,
  opts?: WorkflowMutationOptions,
): Promise<WorkflowRun | null> {
  const active = target ?? catalogWorkflowRun(
    appStore.state.activeWorkflowRun,
    appStore.state.workflowRuns,
  ) ?? appStore.state.activeWorkflowRun;
  if (!active) return null;
  const backendRead = beginSessionSnapshotRead(appStore, sessionId);
  const exit = (run: WorkflowRun) =>
    mutateWorkflowAndRefresh(
      appStore,
      sessionId,
      projectDir,
      projects,
      client,
      () =>
        client.exitWorkflowRun(run.id, {
          expected_revision: run.revision,
          ...(reason ? { reason } : {}),
        }),
      backendRead.isSameBackend,
      opts,
    );
  try {
    return await exit(active);
  } catch (err) {
    if (
      !(err instanceof LycaonApiError && isApiErrorCodeWorkflowExitStale(err.code)) ||
      !backendRead.isSameBackend()
    ) {
      throw err;
    }
    // The view was stale: a named run is reread; a typed /exit means the host's current catalog run.
    const current = target
      ? await client.getWorkflowRun(target.id)
      : await hostCatalogRun(client, sessionId, backendRead.isSameBackend);
    if (!backendRead.isSameBackend()) throw err;
    return current && isWorkflowRunStatusActive(current.status) ? await exit(current) : current ?? null;
  } finally {
    backendRead.finish();
  }
}

async function hostCatalogRun(
  client: LycaonClient,
  sessionId: string,
  isSameBackend: () => boolean,
): Promise<WorkflowRun | null> {
  let run = await client.getActiveWorkflowRun(sessionId);
  if (!isSameBackend() || !run || isAmbientRootRun(run)) return null;
  while (run.parent_run_id) {
    const parent = await client.getWorkflowRun(run.parent_run_id);
    if (!isSameBackend()) return null;
    if (isAmbientRootRun(parent)) break;
    run = parent;
  }
  return run;
}

export async function pauseActiveWorkflow(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  opts?: WorkflowMutationOptions,
): Promise<void> {
  const run = appStore.state.activeWorkflowRun;
  if (!run) return;
  await mutateWorkflowAndRefresh(
    appStore,
    sessionId,
    projectDir,
    projects,
    client,
    () => client.pauseWorkflowRun(run.id, { expected_revision: run.revision }),
    undefined,
    opts,
  );
}

export async function resumeActiveWorkflow(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  opts?: WorkflowMutationOptions,
): Promise<void> {
  const run = appStore.state.activeWorkflowRun;
  if (!run) return;
  if (sessionModeView(appStore, sessionId).upgrade && !(await upgradeSessionMode(appStore, client, sessionId))) return;
  await mutateWorkflowAndRefresh(
    appStore,
    sessionId,
    projectDir,
    projects,
    client,
    () => client.resumeWorkflowRun(run.id, { expected_revision: run.revision }),
    undefined,
    opts,
  );
}

export async function advanceActiveWorkflow(
  appStore: AppStore,
  client: LycaonClient,
  sessionId: string,
  projectDir: string,
  projects: readonly Project[],
  opts?: WorkflowMutationOptions,
): Promise<void> {
  const run = appStore.state.activeWorkflowRun;
  if (!run) return;
  if (sessionModeView(appStore, sessionId).upgrade && !(await upgradeSessionMode(appStore, client, sessionId))) return;
  await mutateWorkflowAndRefresh(
    appStore,
    sessionId,
    projectDir,
    projects,
    client,
    () => client.advanceWorkflowRun(run.id, { expected_revision: run.revision }),
    undefined,
    opts,
  );
}
