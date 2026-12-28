import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { ProjectTrust, UpdateProjectTrustRequest } from "../../api/types.ts";

type TrustView = { projectId: string; value: ProjectTrust | null; error: string | null };
let currentView: TrustView = { projectId: "", value: null, error: null };
const [view, setView] = createSignal(currentView);
function publishView(next: TrustView): void {
  currentView = next;
  setView(next);
}
let generation = 0;
let scopeGeneration = 0;
let latestMutation = 0;
const saveQueues = new Map<string, Promise<void>>();

export function projectTrustView(projectId: string): TrustView {
  const current = view();
  return current.projectId === projectId ? current : { projectId, value: null, error: null };
}

function publishProjectTrust(trust: ProjectTrust): void {
  generation++;
  publishView({ projectId: trust.project_id, value: trust, error: null });
}

function begin(projectId: string): number {
  if (currentView.projectId !== projectId) {
    scopeGeneration++;
    publishView({ projectId, value: null, error: null });
  }
  return ++generation;
}

function failed(projectId: string, mine: number, error: unknown): void {
  if (mine === generation) publishView({ projectId, value: null, error: error instanceof Error ? error.message : "Could not load project trust." });
}

export async function loadProjectTrust(client: LycaonClient, projectId: string): Promise<ProjectTrust> {
  const mine = begin(projectId);
  try {
    const trust = await client.getProjectTrust(projectId);
    if (mine === generation) publishProjectTrust(trust);
    return trust;
  } catch (error) { failed(projectId, mine, error); throw error; }
}

export function openProjectTrust(client: LycaonClient, projectId: string): Promise<ProjectTrust> {
  return mutateProjectTrust(projectId, () => client.openProjectTrustReview(projectId), "Could not open trust changes.");
}

export function saveProjectTrust(client: LycaonClient, projectId: string, request: UpdateProjectTrustRequest): Promise<ProjectTrust> {
  begin(projectId);
  const scope = scopeGeneration;
  const queueKey = `${scope}:${projectId}`;
  const previous = saveQueues.get(queueKey);
  const execute = () => {
    if (scope !== scopeGeneration) {
      return Promise.reject(new Error("Project trust scope changed before save could run."));
    }
    return runScopedMutation(scope, () => client.updateProjectTrust(projectId, request), "Could not save project trust.");
  };
  const run = previous ? previous.then(execute, execute) : execute();
  const tail = run.then(() => {}, () => {});
  saveQueues.set(queueKey, tail);
  void tail.finally(() => {
    if (saveQueues.get(queueKey) === tail) saveQueues.delete(queueKey);
  });
  return run;
}

async function mutateProjectTrust(projectId: string, request: () => Promise<ProjectTrust>, errorMessage: string): Promise<ProjectTrust> {
  begin(projectId);
  return runScopedMutation(scopeGeneration, request, errorMessage);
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
      publishView({ ...currentView, error: error instanceof Error ? error.message : errorMessage });
    }
    throw error;
  }
}

export function resetProjectTrustForTests(): void {
  generation++;
  scopeGeneration++;
  latestMutation = 0;
  saveQueues.clear();
  publishView({ projectId: "", value: null, error: null });
}
