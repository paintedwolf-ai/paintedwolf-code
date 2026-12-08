import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type {
  RestoreWorkerWorkspaceResponse,
  WorkerWorkspaceChangeKind,
  WorkerWorkspaceChangeSummary,
  WorkerWorkspaceDescriptor,
  WorkerWorkspaceRoot,
  WorkerWorkspaceState,
} from "../../api/types.ts";

export type WorkerRestoreReport = {
  unavailableFiles: string[];
  substitutedFiles: string[];
};

export type WorkerRestoreState = {
  restoring: boolean;
  error: string | null;
  report: WorkerRestoreReport | null;
};

type ProjectWorkerState = {
  descriptors: Map<string, WorkerWorkspaceDescriptor>;
  order: string[];
  restore: Map<string, WorkerRestoreState>;
  inFlightRestore: Map<string, Promise<RestoreWorkerWorkspaceResponse>>;
};

const byProject = new Map<string, ProjectWorkerState>();
const workerSourceListeners = new Map<string, Set<(event: import("../../api/types.ts").SourceChangesEvent) => void>>();
const [revision, setRevision] = createSignal(0);
const [refreshEpoch, setRefreshEpoch] = createSignal(0);

/** Subscribes a Files tree view to worker-kind source events for its project. */
export function onWorkerSourceChanges(
  projectId: string,
  listener: (event: import("../../api/types.ts").SourceChangesEvent) => void,
): () => void {
  const pid = projectId.trim();
  if (!pid) return () => {};
  let set = workerSourceListeners.get(pid);
  if (!set) {
    set = new Set();
    workerSourceListeners.set(pid, set);
  }
  set.add(listener);
  return () => {
    set?.delete(listener);
    if (set?.size === 0) workerSourceListeners.delete(pid);
  };
}

/** Routes a worker-kind source event to subscribed tree views. */
export function notifyWorkerSourceChanges(
  projectId: string,
  event: import("../../api/types.ts").SourceChangesEvent,
): void {
  const listeners = workerSourceListeners.get(projectId.trim());
  if (!listeners) return;
  for (const listener of [...listeners]) listener(event);
}

function projectState(projectId: string): ProjectWorkerState {
  const pid = projectId.trim();
  let state = byProject.get(pid);
  if (!state) {
    state = { descriptors: new Map(), order: [], restore: new Map(), inFlightRestore: new Map() };
    byProject.set(pid, state);
  }
  return state;
}

function bump(): void {
  setRevision((value) => value + 1);
}

/** Records the current chat family's worker workspaces reported by the paged tree view. */
export function recordWorkerWorkspaces(
  projectId: string,
  workspaces: readonly WorkerWorkspaceDescriptor[],
): void {
  const pid = projectId.trim();
  if (!pid) return;
  const state = projectState(pid);
  const nextKeys = new Set(workspaces.map((ws) => ws.workspace_key));
  let changed = state.order.length !== workspaces.length;
  const nextOrder: string[] = [];
  for (let i = 0; i < workspaces.length; i++) {
    const ws = workspaces[i]!;
    nextOrder.push(ws.workspace_key);
    const prev = state.descriptors.get(ws.workspace_key);
    if (
      state.order[i] !== ws.workspace_key ||
      !prev ||
      prev.state !== ws.state ||
      prev.incarnation !== ws.incarnation ||
      prev.worker_name !== ws.worker_name ||
      prev.binding_job_id !== ws.binding_job_id ||
      prev.changes_unavailable !== ws.changes_unavailable ||
      prev.change_summary?.changed !== ws.change_summary?.changed ||
      prev.change_summary?.deleted !== ws.change_summary?.deleted ||
      prev.roots.length !== ws.roots.length
    ) {
      changed = true;
    }
    state.descriptors.set(ws.workspace_key, ws);
  }
  for (const key of [...state.descriptors.keys()]) {
    if (!nextKeys.has(key)) {
      state.descriptors.delete(key);
      changed = true;
    }
  }
  state.order = nextOrder;
  if (changed) bump();
}

export function workerWorkspacesForProject(projectId: string): WorkerWorkspaceDescriptor[] {
  revision();
  const state = byProject.get(projectId.trim());
  if (!state) return [];
  return state.order
    .map((key) => state.descriptors.get(key))
    .filter((ws): ws is WorkerWorkspaceDescriptor => ws != null);
}

export type WorkerWorkspaceOwner = { recordId?: string; jobId: string };

/** The workspace bound to a worker, once a Files view has listed it. */
export function workerWorkspaceForWorker(
  projectId: string,
  owner: WorkerWorkspaceOwner,
): WorkerWorkspaceDescriptor | undefined {
  const recordId = owner.recordId?.trim();
  const jobId = owner.jobId.trim();
  return workerWorkspacesForProject(projectId).find(
    (ws) => (recordId && ws.worker_record_id === recordId) || ws.binding_job_id === jobId,
  );
}

export function workerWorkspaceDescriptor(
  projectId: string,
  workspaceKey: string | undefined,
): WorkerWorkspaceDescriptor | undefined {
  revision();
  const key = workspaceKey?.trim();
  if (!key) return undefined;
  return byProject.get(projectId.trim())?.descriptors.get(key);
}

export function workerWorkspaceRoot(
  projectId: string,
  workspaceKey: string | undefined,
  rootId: string | undefined,
): WorkerWorkspaceRoot | undefined {
  const descriptor = workerWorkspaceDescriptor(projectId, workspaceKey);
  if (!descriptor || !rootId) return undefined;
  return descriptor.roots.find((root) => root.captured_root_id === rootId);
}

export function workerWorkspacesRefreshEpoch(): number {
  return refreshEpoch();
}

export function requestWorkerWorkspacesRefresh(): void {
  setRefreshEpoch((value) => value + 1);
}

export function workerRestoreState(
  projectId: string,
  workspaceKey: string,
): WorkerRestoreState {
  revision();
  return (
    byProject.get(projectId.trim())?.restore.get(workspaceKey) ?? {
      restoring: false,
      error: null,
      report: null,
    }
  );
}

/** Runs explicit person-initiated Restore single-flight per workspace and records its materialize report. */
export function restoreWorkerWorkspace(
  client: LycaonClient,
  projectId: string,
  sessionId: string,
  workspaceKey: string,
): Promise<RestoreWorkerWorkspaceResponse> {
  const pid = projectId.trim();
  const state = projectState(pid);
  const existing = state.inFlightRestore.get(workspaceKey);
  if (existing) return existing;
  const current = state.restore.get(workspaceKey);
  state.restore.set(workspaceKey, {
    restoring: true,
    error: null,
    report: current?.report ?? null,
  });
  bump();
  const promise = (async () => {
    try {
      const response = await client.restoreWorkerWorkspace(sessionId, workspaceKey);
      if (response.descriptor) {
        state.descriptors.set(workspaceKey, response.descriptor);
        if (!state.order.includes(workspaceKey)) state.order.push(workspaceKey);
      }
      const unavailableFiles = response.unavailable_files ?? [];
      const substitutedFiles = response.substituted_files ?? [];
      state.restore.set(workspaceKey, {
        restoring: false,
        error: null,
        report:
          unavailableFiles.length > 0 || substitutedFiles.length > 0
            ? { unavailableFiles, substitutedFiles }
            : null,
      });
      bump();
      requestWorkerWorkspacesRefresh();
      return response;
    } catch (error: unknown) {
      const message =
        error instanceof Error && error.message.trim()
          ? error.message.trim()
          : "Couldn't restore workspace.";
      state.restore.set(workspaceKey, {
        restoring: false,
        error: message,
        report: current?.report ?? null,
      });
      bump();
      throw error;
    }
  })().finally(() => {
    if (state.inFlightRestore.get(workspaceKey) === promise) {
      state.inFlightRestore.delete(workspaceKey);
    }
  });
  state.inFlightRestore.set(workspaceKey, promise);
  return promise;
}

export function clearWorkerWorkspacesForTests(): void {
  byProject.clear();
  bump();
}

/** Human label for a worker workspace row or document chrome. */
export function workerWorkspaceLabel(
  descriptor: Pick<WorkerWorkspaceDescriptor, "worker_name" | "workspace_key"> | undefined,
  fallbackName?: string,
): string {
  const name = descriptor?.worker_name?.trim() || fallbackName?.trim();
  if (name) return name;
  const key = descriptor?.workspace_key?.trim();
  return key && key.length >= 8 ? `worker-${key.slice(0, 8)}` : "Worker";
}

/** Full state copy for non-ready workspace rows (aria-label, data-tip, and banner). */
export function workerWorkspaceStateCopy(state: WorkerWorkspaceState | undefined): string {
  switch (state) {
    case "preparing":
      return "Preparing workspace";
    case "recovering":
      return "Recovering workspace";
    case "volume_unavailable":
      return "Drive not connected";
    case "cleared":
      return "Cleared to save space";
    case "gone":
      return "No longer available";
    default:
      return "";
  }
}

/** Compact visible state copy for narrow workspace tree rows (full copy stays in aria-label / data-tip). */
export function workerWorkspaceShortStateCopy(state: WorkerWorkspaceState | undefined): string {
  switch (state) {
    case "preparing":
      return "Preparing";
    case "recovering":
      return "Recovering";
    case "volume_unavailable":
      return "Not connected";
    case "cleared":
      return "Cleared";
    case "gone":
      return "Unavailable";
    default:
      return "";
  }
}

/** Change summary copy for ready workspace rows. */
export function workerWorkspaceChangeSummaryCopy(
  summary: WorkerWorkspaceChangeSummary | undefined,
  changesUnavailable: boolean | undefined,
): string {
  if (changesUnavailable) return "Changes not shown";
  if (!summary) return "";
  const parts: string[] = [];
  if (summary.changed > 0) parts.push(`${summary.changed} changed`);
  if (summary.deleted > 0) parts.push(`${summary.deleted} deleted`);
  return parts.join(" · ");
}

/** Document chrome change status copy for worker files. */
export function workerDocumentChangeStatusCopy(args: {
  workerChange?: WorkerWorkspaceChangeKind;
  renamedFrom?: string;
  changesUnavailable?: boolean;
}): string {
  if (args.changesUnavailable) return "Change status unavailable";
  if (args.workerChange === "renamed" && args.renamedFrom?.trim()) {
    return `Renamed from ${args.renamedFrom.trim()}`;
  }
  if (args.workerChange) return "Changed in this workspace";
  return "Not changed in this workspace";
}

/** Worker "Copy path" format: `<worker label>: <display_prefix><path>`. */
export function formatWorkerCopyPath(
  workerLabel: string,
  displayPrefix: string | undefined,
  path: string,
): string {
  const prefix = displayPrefix ?? "";
  return `${workerLabel}: ${prefix}${path}`;
}

/** Accessible change kind suffix for tree rows (interaction contract). */
export function workerChangeAccessibleLabel(
  changeKind: WorkerWorkspaceChangeKind | undefined,
  renamedFrom: string | undefined,
  containsChanges: boolean | undefined,
): string {
  if (changeKind === "added") return "added";
  if (changeKind === "changed") return "changed";
  if (changeKind === "renamed") {
    return renamedFrom?.trim() ? `renamed from ${renamedFrom.trim()}` : "renamed";
  }
  if (containsChanges) return "contains changes";
  return "";
}

/** Restore report count copy (aria-label, data-tip, and document banner). */
export function restoreUnavailableCountCopy(count: number): string {
  return count === 1
    ? "1 file couldn't be restored"
    : `${count} files couldn't be restored`;
}

export function restoreSubstitutedCountCopy(count: number): string {
  return count === 1
    ? "1 file uses the project's current copy"
    : `${count} files use the project's current copy`;
}

/** Compact visible restore count copy for workspace tree rows. */
export function restoreUnavailableShortCountCopy(count: number): string {
  return `${count} not restored`;
}

export function restoreSubstitutedShortCountCopy(count: number): string {
  return `${count} use project copy`;
}
