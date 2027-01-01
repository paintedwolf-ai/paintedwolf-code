import { createSignal } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type {
  RestoreWorkerWorkspaceResponse,
  SourceTreeRow,
  WorkerWorkspaceChangeKind,
  WorkerWorkspaceChangeSummary,
  WorkerWorkspaceDescriptor,
  WorkerWorkspaceRoot,
  WorkerWorkspaceState,
} from "../../api/types.ts";
import { WORKER_WORKSPACE_CHANGE_KIND, WORKER_WORKSPACE_STATE } from "../../api/vocab.generated.ts";

export type WorkerFileChangeFact = {
  workerChange?: WorkerWorkspaceChangeKind;
  renamedFrom?: string;
  changesUnavailable?: boolean;
};

export type ResolvedWorkerBufferFacts = {
  workerLabel?: string;
  workerDisplayPrefix?: string;
  workerChange?: WorkerWorkspaceChangeKind;
  workerRenamedFrom?: string;
  workerChangesUnavailable?: boolean;
  workerChangeKnown?: boolean;
};

type WorkerRestoreReport = {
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
  fileChanges: Map<string, WorkerFileChangeFact>;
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

/** A worker folder is addressed by its key, even when no job has used it. */
export function workerSourceKeys(
  folders: readonly WorkerWorkspaceDescriptor[],
  event: import("../../api/types.ts").SourceChangesEvent,
): Set<string> {
  const key = event.workspace_id?.trim();
  if (key && folders.some((ws) => ws.workspace_key === key)) return new Set([key]);
  const jobs = new Set(event.changes.map((c) => c.worker_id?.trim()).filter(Boolean));
  return new Set(folders.filter((ws) => ws.binding_job_id && jobs.has(ws.binding_job_id)).map((ws) => ws.workspace_key));
}

/** Routes a worker-kind source event to subscribed tree views and invalidates cached file change facts. */
export function notifyWorkerSourceChanges(
  projectId: string,
  event: import("../../api/types.ts").SourceChangesEvent,
): void {
  const pid = projectId.trim();
  if (pid) {
    const state = byProject.get(pid);
    if (state) {
      let cleared = false;
      const keys = workerSourceKeys([...state.descriptors.values()], event);
      for (const key of keys) {
        cleared = clearWorkspaceFileChanges(state, key) || cleared;
      }
      if (keys.size === 0 && !event.workspace_id && !event.changes.some((c) => c.worker_id) && state.fileChanges.size > 0) {
        state.fileChanges.clear();
        cleared = true;
      }
      if (cleared) bump();
    }
  }
  const listeners = workerSourceListeners.get(pid);
  if (!listeners) return;
  for (const listener of [...listeners]) listener(event);
}

/** Clears cached tree file change facts for a worker binding when its round finishes. */
export function notifyWorkerRoundCompleted(
  workerId: string,
  projectId?: string,
): void {
  const id = workerId.trim();
  if (!id) return;
  const projects = projectId?.trim()
    ? [byProject.get(projectId.trim())].filter((s): s is ProjectWorkerState => s != null)
    : [...byProject.values()];
  let cleared = false;
  for (const state of projects) {
    for (const [wsKey, desc] of state.descriptors) {
      if (desc.binding_job_id === id) {
        cleared = clearWorkspaceFileChanges(state, wsKey) || cleared;
      }
    }
  }
  if (cleared) bump();
}

function projectState(projectId: string): ProjectWorkerState {
  const pid = projectId.trim();
  let state = byProject.get(pid);
  if (!state) {
    state = { descriptors: new Map(), order: [], fileChanges: new Map(), restore: new Map(), inFlightRestore: new Map() };
    byProject.set(pid, state);
  }
  return state;
}

function bump(): void {
  setRevision((value) => value + 1);
}

function workerFileChangeKey(workspaceKey: string, rootId: string, path: string): string {
  return `${workspaceKey}\0${rootId}\0${path}`;
}

function clearWorkspaceFileChanges(state: ProjectWorkerState, workspaceKey: string): boolean {
  const prefix = `${workspaceKey}\0`;
  let removed = false;
  for (const key of [...state.fileChanges.keys()]) {
    if (key.startsWith(prefix)) {
      state.fileChanges.delete(key);
      removed = true;
    }
  }
  return removed;
}

function sameWorkerWorkspaceRoots(
  a: readonly WorkerWorkspaceRoot[],
  b: readonly WorkerWorkspaceRoot[],
): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    const prev = a[i]!;
    const next = b[i]!;
    if (
      prev.captured_root_id !== next.captured_root_id ||
      prev.label !== next.label ||
      prev.is_primary !== next.is_primary ||
      prev.display_prefix !== next.display_prefix
    ) {
      return false;
    }
  }
  return true;
}

export function sameWorkerPreparation(a: WorkerWorkspaceDescriptor, b: WorkerWorkspaceDescriptor): boolean {
  return a.preparation === b.preparation;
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
    const replaced = !prev || !sameWorkerPreparation(prev, ws);
    if (
      state.order[i] !== ws.workspace_key ||
      replaced ||
      prev.state !== ws.state ||
      prev.incarnation !== ws.incarnation ||
      prev.worker_name !== ws.worker_name ||
      prev.binding_job_id !== ws.binding_job_id ||
      prev.changes_unavailable !== ws.changes_unavailable ||
      prev.change_summary?.changed !== ws.change_summary?.changed ||
      prev.change_summary?.deleted !== ws.change_summary?.deleted ||
      !sameWorkerWorkspaceRoots(prev.roots, ws.roots)
    ) {
      changed = true;
    }
    if (replaced || prev.incarnation !== ws.incarnation) {
      // A first opening can reach the tree before its restore response.
      // Once an opened folder changes again, that request cannot apply.
      const restore = state.restore.get(ws.workspace_key);
      if (replaced || prev.incarnation || !restore?.restoring) {
        if (!replaced && restore?.report) state.restore.set(ws.workspace_key, { restoring: false, error: null, report: restore.report });
        else state.restore.delete(ws.workspace_key);
        state.inFlightRestore.delete(ws.workspace_key);
      }
      clearWorkspaceFileChanges(state, ws.workspace_key);
    } else if (
      ws.state !== WORKER_WORKSPACE_STATE.READY ||
      prev.changes_unavailable !== ws.changes_unavailable ||
      prev.change_summary?.changed !== ws.change_summary?.changed ||
      prev.change_summary?.deleted !== ws.change_summary?.deleted
    ) {
      if (clearWorkspaceFileChanges(state, ws.workspace_key)) changed = true;
    }
    state.descriptors.set(ws.workspace_key, ws);
  }
  for (const key of [...state.descriptors.keys()]) {
    if (!nextKeys.has(key)) {
      state.descriptors.delete(key);
      state.restore.delete(key);
      state.inFlightRestore.delete(key);
      clearWorkspaceFileChanges(state, key);
      changed = true;
    }
  }
  state.order = nextOrder;
  if (changed) bump();
}

/** Records file-level worker change facts observed in paged Files tree frames. */
export function recordWorkerTreeRows(
  projectId: string,
  rows: readonly SourceTreeRow[],
): void {
  const pid = projectId.trim();
  if (!pid || rows.length === 0) return;
  const state = projectState(pid);
  let changed = false;
  for (const row of rows) {
    if (row.kind !== "file") continue;
    const workspaceKey = (row.address.workspace_key || row.workspace_key || "").trim();
    const rootId = row.address.root_id?.trim() ?? "";
    const path = row.address.path?.trim() ?? "";
    if (!workspaceKey || !rootId || !path || path === ".") continue;
    const key = workerFileChangeKey(workspaceKey, rootId, path);
    const next: WorkerFileChangeFact = {
      ...(row.worker_change ? { workerChange: row.worker_change } : {}),
      ...(row.renamed_from ? { renamedFrom: row.renamed_from } : {}),
      ...(row.changes_unavailable ? { changesUnavailable: true } : {}),
    };
    const prev = state.fileChanges.get(key);
    if (
      !prev ||
      prev.workerChange !== next.workerChange ||
      prev.renamedFrom !== next.renamedFrom ||
      prev.changesUnavailable !== next.changesUnavailable
    ) {
      state.fileChanges.set(key, next);
      changed = true;
    }
  }
  if (changed) bump();
}

/** Returns the last observed tree change status for a worker file, if known. */
export function workerFileChangeFact(
  projectId: string,
  workspaceKey: string | undefined,
  rootId: string | undefined,
  path: string | undefined,
): WorkerFileChangeFact | undefined {
  revision();
  const wsKey = workspaceKey?.trim();
  const rid = rootId?.trim();
  const rel = path?.trim();
  if (!wsKey || !rid || !rel) return undefined;
  return byProject.get(projectId.trim())?.fileChanges.get(workerFileChangeKey(wsKey, rid, rel));
}

/**
 * Resolves worker document chrome facts from caller overrides, the workspace
 * descriptor, and any observed tree row so every open path stays consistent.
 */
export function resolveWorkerBufferFacts(
  projectId: string,
  args: {
    workspaceKey: string;
    rootId: string;
    path: string;
    workerLabel?: string;
    workerDisplayPrefix?: string;
    workerChange?: WorkerWorkspaceChangeKind;
    workerRenamedFrom?: string;
    workerChangesUnavailable?: boolean;
    workerChangeKnown?: boolean;
  },
): ResolvedWorkerBufferFacts {
  const wsKey = args.workspaceKey.trim();
  const desc = workerWorkspaceDescriptor(projectId, wsKey);
  const root = workerWorkspaceRoot(projectId, wsKey, args.rootId);
  const rowFact = workerFileChangeFact(projectId, wsKey, args.rootId, args.path);

  const workerLabel = args.workerLabel?.trim() || (desc ? workerWorkspaceLabel(desc) : undefined);
  const workerDisplayPrefix = args.workerDisplayPrefix ?? root?.display_prefix;
  const workerChange = args.workerChange ?? rowFact?.workerChange;
  const workerRenamedFrom = args.workerRenamedFrom ?? rowFact?.renamedFrom;
  const workerChangesUnavailable =
    args.workerChangesUnavailable ?? rowFact?.changesUnavailable ?? desc?.changes_unavailable;
  const workerChangeKnown =
    args.workerChangeKnown === true ||
    args.workerChange !== undefined ||
    rowFact !== undefined;

  return {
    ...(workerLabel ? { workerLabel } : {}),
    ...(workerDisplayPrefix !== undefined ? { workerDisplayPrefix } : {}),
    ...(workerChange !== undefined ? { workerChange } : {}),
    ...(workerRenamedFrom !== undefined ? { workerRenamedFrom } : {}),
    ...(workerChangesUnavailable !== undefined ? { workerChangesUnavailable } : {}),
    ...(workerChangeKnown ? { workerChangeKnown: true } : {}),
  };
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
    (ws) => recordId ? ws.worker_record_id === recordId : Boolean(jobId) && ws.binding_job_id === jobId,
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

/** The tree and banner share a restore and its report for one preparation. */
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
  const requested = state.descriptors.get(workspaceKey);
  const current = state.restore.get(workspaceKey);
  const pending = {
    restoring: true,
    error: null,
    report: current?.report ?? null,
  };
  state.restore.set(workspaceKey, pending);
  bump();
  const observedOpening = () => {
    const latest = state.descriptors.get(workspaceKey);
    return latest?.incarnation && latest.incarnation !== requested?.incarnation ? latest : undefined;
  };
  const abortRestore = () => {
    if (state.restore.get(workspaceKey) === pending) {
      state.restore.set(workspaceKey, { ...pending, restoring: false });
      bump();
    }
    return new DOMException("Workspace changed", "AbortError");
  };
  const promise = (async () => {
    try {
      const response = await client.restoreWorkerWorkspace(sessionId, workspaceKey);
      if (state.restore.get(workspaceKey) !== pending) throw abortRestore();
      const restored = response.descriptor;
      const opening = observedOpening();
      if (restored.workspace_key !== workspaceKey || restored.incarnation !== response.incarnation ||
          (requested && !sameWorkerPreparation(requested, restored)) ||
          (opening && opening.incarnation !== response.incarnation)) {
        requestWorkerWorkspacesRefresh();
        throw abortRestore();
      }
      // Keep the tree's metadata when a job joined or Files already saw this opening.
      const latest = state.descriptors.get(workspaceKey);
      const descriptor = opening ?? (latest && latest !== requested
        ? { ...latest, state: restored.state, incarnation: restored.incarnation, roots: restored.roots }
        : restored);
      state.descriptors.set(workspaceKey, descriptor);
      if (!state.order.includes(workspaceKey)) state.order.push(workspaceKey);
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
      return { ...response, descriptor };
    } catch (error: unknown) {
      if (state.restore.get(workspaceKey) !== pending || observedOpening()) throw abortRestore();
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

/** The host's label for a worker workspace; `fallback` names it before its descriptor arrives. */
export function workerWorkspaceLabel(
  descriptor: Pick<WorkerWorkspaceDescriptor, "label"> | undefined,
  fallback?: string,
): string {
  return descriptor?.label.trim() || fallback?.trim() || "Worker";
}

/** Full state copy for non-ready workspace rows (aria-label, data-tip, and banner). */
export function workerWorkspaceStateCopy(state: WorkerWorkspaceState | undefined): string {
  switch (state) {
    case WORKER_WORKSPACE_STATE.PREPARING:
      return "Preparing workspace";
    case WORKER_WORKSPACE_STATE.RECOVERING:
      return "Recovering workspace";
    case WORKER_WORKSPACE_STATE.VOLUME_UNAVAILABLE:
      return "Drive not connected";
    case WORKER_WORKSPACE_STATE.CLEARED:
      return "Cleared to save space";
    case WORKER_WORKSPACE_STATE.GONE:
      return "No longer available";
    case WORKER_WORKSPACE_STATE.NONE:
    case WORKER_WORKSPACE_STATE.READY:
    case undefined:
      return "";
    default:
      state satisfies never;
      return "Workspace state unknown";
  }
}

/** Compact visible state copy for narrow workspace tree rows (full copy stays in aria-label / data-tip). */
export function workerWorkspaceShortStateCopy(state: WorkerWorkspaceState | undefined): string {
  switch (state) {
    case WORKER_WORKSPACE_STATE.PREPARING:
      return "Preparing";
    case WORKER_WORKSPACE_STATE.RECOVERING:
      return "Recovering";
    case WORKER_WORKSPACE_STATE.VOLUME_UNAVAILABLE:
      return "Not connected";
    case WORKER_WORKSPACE_STATE.CLEARED:
      return "Cleared";
    case WORKER_WORKSPACE_STATE.GONE:
      return "Unavailable";
    case WORKER_WORKSPACE_STATE.NONE:
    case WORKER_WORKSPACE_STATE.READY:
    case undefined:
      return "";
    default:
      state satisfies never;
      return "Unknown";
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
  changeStatusKnown?: boolean;
  workspaceState?: WorkerWorkspaceState;
  hasFault?: boolean;
}): string {
  if (args.hasFault || (args.workspaceState && args.workspaceState !== WORKER_WORKSPACE_STATE.READY)) {
    return "";
  }
  if (args.changesUnavailable) return "Change status unavailable";
  if (args.workerChange === WORKER_WORKSPACE_CHANGE_KIND.RENAMED && args.renamedFrom?.trim()) {
    return `Renamed from ${args.renamedFrom.trim()}`;
  }
  if (args.workerChange) return "Changed in this workspace";
  if (args.changeStatusKnown) return "Not changed in this workspace";
  return "";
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
  if (changeKind === WORKER_WORKSPACE_CHANGE_KIND.ADDED) return "added";
  if (changeKind === WORKER_WORKSPACE_CHANGE_KIND.CHANGED) return "changed";
  if (changeKind === WORKER_WORKSPACE_CHANGE_KIND.RENAMED) {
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
