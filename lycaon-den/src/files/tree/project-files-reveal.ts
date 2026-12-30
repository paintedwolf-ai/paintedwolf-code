import { beginSourceNavigation } from "../../platform/navigation/source-navigation-intent.ts";
import { workerWorkspaceForWorker, type WorkerWorkspaceOwner } from "../source/worker-workspaces.ts";

type ProjectFilesRevealRequest = {
  projectId: string;
  rootId: string;
  path: string;
  isDir: boolean;
  worktreeId?: string;
  workspaceKey?: string;
};

/** A worker's workspace, whose key is known only once Files lists it. */
type WorkerWorkspaceRevealRequest = { projectId: string; worker: WorkerWorkspaceOwner };

let pending: {
  request: ProjectFilesRevealRequest | WorkerWorkspaceRevealRequest;
  current: () => boolean;
} | null = null;
const listeners = new Set<() => void>();

export function setProjectFilesRevealRequest(
  req: ProjectFilesRevealRequest | WorkerWorkspaceRevealRequest,
): void {
  pending = { request: { ...req }, current: beginSourceNavigation().current };
  for (const listener of listeners) listener();
}

export function takeProjectFilesRevealRequest(
  projectId: string,
  ready?: (req: ProjectFilesRevealRequest) => boolean,
): ProjectFilesRevealRequest | null {
  if (pending?.request.projectId !== projectId) return null;
  if (!pending.current()) {
    pending = null;
    return null;
  }
  const req = pending.request;
  if (!("worker" in req)) {
    if (ready && !ready(req)) return null;
    pending = null;
    return req;
  }
  // Stays pending until a Files view lists the worker's workspace.
  const ws = workerWorkspaceForWorker(projectId, req.worker);
  if (!ws) return null;
  pending = null;
  return { projectId, rootId: ws.workspace_key, path: ".", isDir: true, workspaceKey: ws.workspace_key };
}

export function onProjectFilesRevealRequest(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}
