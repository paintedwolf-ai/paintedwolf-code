import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { ProjectTrust, UpdateProjectTrustRequest } from "../../api/types.ts";

type TrustView = { projectId: string; value: ProjectTrust | null; error: string | null; mutationError: string | null };
let currentView: TrustView = { projectId: "", value: null, error: null, mutationError: null };
const [view, setView] = createSignal(currentView);
function publishView(next: TrustView): void {
  currentView = next;
  setView(next);
}
let generation = 0;
let scopeGeneration = 0;
let latestMutation = 0;
let currentClient: LycaonClient | null = null;
// Serializes review-open and save mutations per client and project; does not
// assume cross-client backend ordering when separate clients target one host.
let mutationQueues = new WeakMap<LycaonClient, Map<string, Promise<void>>>();

function queueMapForClient(client: LycaonClient): Map<string, Promise<void>> {
  let map = mutationQueues.get(client);
  if (!map) {
    map = new Map();
    mutationQueues.set(client, map);
  }
  return map;
}

export function projectTrustView(projectId: string): TrustView {
  const current = view();
  return current.projectId === projectId ? current : { projectId, value: null, error: null, mutationError: null };
}

function publishProjectTrust(trust: ProjectTrust): void {
  generation++;
  publishView({ projectId: trust.project_id, value: trust, error: null, mutationError: null });
}

function begin(client: LycaonClient, projectId: string): number {
  const projectChanged = currentView.projectId !== projectId;
  if (projectChanged || currentClient !== client) {
    scopeGeneration++;
    currentClient = client;
    if (projectChanged) {
      publishView({ projectId, value: null, error: null, mutationError: null });
    }
  }
  return ++generation;
}

function failed(projectId: string, mine: number, error: unknown): void {
  if (mine === generation) {
    publishView({
      projectId,
      value: currentView.projectId === projectId ? currentView.value : null,
      error: error instanceof Error ? error.message : "Could not load project trust.",
      mutationError: null,
    });
  }
}

export async function loadProjectTrust(client: LycaonClient, projectId: string): Promise<ProjectTrust> {
  const mine = begin(client, projectId);
  try {
    const trust = await client.getProjectTrust(projectId);
    if (mine === generation) publishProjectTrust(trust);
    return trust;
  } catch (error) { failed(projectId, mine, error); throw error; }
}

export function openProjectTrust(client: LycaonClient, projectId: string): Promise<ProjectTrust> {
  return enqueueProjectMutation(
    client,
    projectId,
    () => client.openProjectTrustReview(projectId),
    "Could not open trust changes.",
    "Project trust scope changed before review could open.",
  );
}

export function saveProjectTrust(client: LycaonClient, projectId: string, request: UpdateProjectTrustRequest): Promise<ProjectTrust> {
  return enqueueProjectMutation(
    client,
    projectId,
    () => client.updateProjectTrust(projectId, request),
    "Could not save project trust.",
    "Project trust scope changed before save could run.",
  );
}

function enqueueProjectMutation(
  client: LycaonClient,
  projectId: string,
  request: () => Promise<ProjectTrust>,
  errorMessage: string,
  scopeChangedMessage: string,
): Promise<ProjectTrust> {
  begin(client, projectId);
  const scope = scopeGeneration;
  const queues = queueMapForClient(client);
  const previous = queues.get(projectId);
  const execute = () => {
    if (scope !== scopeGeneration) {
      return Promise.reject(new Error(scopeChangedMessage));
    }
    return runScopedMutation(scope, request, errorMessage);
  };
  const run = previous ? previous.then(execute, execute) : execute();
  const tail = run.then(() => {}, () => {});
  queues.set(projectId, tail);
  void tail.finally(() => {
    if (queues.get(projectId) === tail) queues.delete(projectId);
  });
  return run;
}

async function runScopedMutation(scope: number, request: () => Promise<ProjectTrust>, errorMessage: string): Promise<ProjectTrust> {
  const mine = ++generation;
  latestMutation = mine;
  try {
    const trust = await request();
    // Mutation results supersede reads started while the write was pending.
    if (scope === scopeGeneration && latestMutation === mine) publishProjectTrust(trust);
    return trust;
  } catch (error) {
    if (scope === scopeGeneration && latestMutation === mine) {
      publishView({ ...currentView, mutationError: error instanceof Error ? error.message : errorMessage });
    }
    throw error;
  }
}

export function resetProjectTrustForTests(): void {
  generation++;
  scopeGeneration++;
  latestMutation = 0;
  currentClient = null;
  mutationQueues = new WeakMap();
  publishView({ projectId: "", value: null, error: null, mutationError: null });
}
