/** Load the host's formatting settings for open files. */

import type { LycaonClient } from "../../../api/client.ts";
import { rememberFormatConfigNames, type FormatSources } from "./format-settings.ts";
import { setFilesBufferFormatSettings } from "../../../files/documents/project-files-buffer-io.ts";
import { projectFilesState, type FileBuffer } from "../../../files/documents/files-buffer-state.ts";
import { activeProjectWorktreeIds, bufferCheckoutWorktreeId } from "../../../files/source/files-checkout-scope.ts";
import type { FileBufferKey } from "../../../files/components/project-files-model.ts";
import { recoverPickRefusal } from "../../git/git-worktree-inspection.ts";

let nextFormatRequestId = 0;
const latestBufferRequest = new Map<string, number>();
const latestRootRefresh = new Map<string, number>();

function bufferRequestKey(projectId: string, key: FileBufferKey): string {
  return `${projectId}\0${key}`;
}

function rootRefreshKey(projectId: string, rootId: string): string {
  return `${projectId}\0${rootId}`;
}

type ResolveArgs = {
  client: LycaonClient;
  projectId: string;
  rootId: string;
  path: string;
  sessionId?: string;
  worktreeId?: string | readonly string[];
};

type Resolution = { ok: true; sources: FormatSources } | { ok: false };

/** A failed resolution is reported, not read as "nothing declared". */
async function resolveFormatSettings(args: ResolveArgs): Promise<Resolution> {
  try {
    const resolved = await recoverPickRefusal("read", { projectId: args.projectId, worktreeIds: args.worktreeId }, (wt) => wt
      ? args.client.getProjectSourceFormatSettings(args.projectId, args.path, args.rootId, args.sessionId, wt)
      : args.client.getProjectSourceFormatSettings(args.projectId, args.path, args.rootId, args.sessionId));
    rememberFormatConfigNames(args.projectId, resolved.config_names);
    return { ok: true, sources: resolved.sources };
  } catch {
    return { ok: false };
  }
}

type BufferIdentitySnapshot = {
  rootId: string;
  path: string;
  worktreeId: string | undefined;
  branchId: string | undefined;
  workspaceId: string | undefined;
};

function snapshotBufferIdentity(
  buffer: Pick<FileBuffer, "rootId" | "path"> & Partial<Pick<FileBuffer, "worktreeId" | "branchId" | "workspaceId">>,
): BufferIdentitySnapshot {
  return {
    rootId: buffer.rootId,
    path: buffer.path,
    worktreeId: buffer.worktreeId,
    branchId: buffer.branchId,
    workspaceId: buffer.workspaceId,
  };
}

function matchesBufferIdentity(
  current: FileBuffer | undefined,
  expected: BufferIdentitySnapshot,
): boolean {
  if (!current || current.kind !== "text" || current.jobId || current.checkoutUnavailable) {
    return false;
  }
  return (
    current.rootId === expected.rootId &&
    current.path === expected.path &&
    current.worktreeId === expected.worktreeId &&
    current.branchId === expected.branchId &&
    current.workspaceId === expected.workspaceId
  );
}

/** Resolve formatting settings for a loaded buffer and store them on the buffer. */
export async function loadFormatSettingsForBuffer(args: {
  client: LycaonClient;
  projectId: string;
  key: FileBufferKey;
  buffer: Pick<FileBuffer, "rootId" | "path" | "kind" | "jobId"> & Partial<Pick<FileBuffer, "worktreeId" | "branchId" | "checkoutUnavailable">>;
  isOutside?: boolean;
  sessionId?: string;
}): Promise<void> {
  const bKey = bufferRequestKey(args.projectId, args.key);
  const requestId = ++nextFormatRequestId;
  latestBufferRequest.set(bKey, requestId);
  try {
    if (args.buffer.kind !== "text" || args.buffer.jobId || args.buffer.checkoutUnavailable || args.isOutside) {
      setFilesBufferFormatSettings(args.projectId, args.key, undefined);
      return;
    }
    const expected = snapshotBufferIdentity(args.buffer);
    const hadTrackedBuffer = Boolean(projectFilesState(args.projectId).byKey[args.key]);
    const worktreeId = bufferCheckoutWorktreeId(args.projectId, args.buffer, activeProjectWorktreeIds(args.projectId));
    const resolution = await resolveFormatSettings({
      client: args.client,
      projectId: args.projectId,
      rootId: expected.rootId,
      path: expected.path,
      sessionId: args.sessionId,
      worktreeId,
    });
    if (latestBufferRequest.get(bKey) !== requestId) return;
    const current = projectFilesState(args.projectId).byKey[args.key];
    if (hadTrackedBuffer ? !matchesBufferIdentity(current, expected) : current && !matchesBufferIdentity(current, expected)) {
      return;
    }
    // A failed resolution keeps the buffer's current settings.
    if (resolution.ok) setFilesBufferFormatSettings(args.projectId, args.key, resolution.sources);
  } finally {
    if (latestBufferRequest.get(bKey) === requestId) {
      latestBufferRequest.delete(bKey);
    }
  }
}

/** Re-resolve open root buffers after a configuration change. */
export async function refreshOpenFormatSettings(args: {
  client: LycaonClient;
  projectId: string;
  rootId: string;
  isOutside?: boolean;
  sessionId?: string;
}): Promise<void> {
  if (args.isOutside) return;
  const rKey = rootRefreshKey(args.projectId, args.rootId);
  const refreshId = ++nextFormatRequestId;

  const state = projectFilesState(args.projectId);
  const eligible = state.order
    .map((key) => ({ key, buffer: state.byKey[key] }))
    .filter(
      (row): row is { key: FileBufferKey; buffer: FileBuffer } =>
        row.buffer?.rootId === args.rootId &&
        row.buffer.kind === "text" &&
        !row.buffer.jobId &&
        !row.buffer.checkoutUnavailable,
    )
    .map(({ key, buffer }) => ({
      key,
      bKey: bufferRequestKey(args.projectId, key),
      expected: snapshotBufferIdentity(buffer),
    }));

  // Establish ownership for all eligible buffers before the first await so a
  // newer direct load on a later buffer is never clobbered when this refresh resumes.
  latestRootRefresh.set(rKey, refreshId);
  for (const entry of eligible) {
    latestBufferRequest.set(entry.bKey, refreshId);
  }

  try {
    for (const { key, bKey, expected } of eligible) {
      if (latestRootRefresh.get(rKey) !== refreshId) return;
      if (latestBufferRequest.get(bKey) !== refreshId) continue;
      const beforeAwait = projectFilesState(args.projectId).byKey[key];
      if (!matchesBufferIdentity(beforeAwait, expected)) continue;

      const worktreeId = bufferCheckoutWorktreeId(args.projectId, beforeAwait!, activeProjectWorktreeIds(args.projectId));
      const resolution = await resolveFormatSettings({
        client: args.client,
        projectId: args.projectId,
        rootId: expected.rootId,
        path: expected.path,
        sessionId: args.sessionId,
        worktreeId,
      });
      if (latestRootRefresh.get(rKey) !== refreshId) return;
      if (latestBufferRequest.get(bKey) !== refreshId) continue;
      if (!resolution.ok) continue;
      const current = projectFilesState(args.projectId).byKey[key];
      if (!matchesBufferIdentity(current, expected)) continue;
      setFilesBufferFormatSettings(args.projectId, key, resolution.sources);
    }
  } finally {
    if (latestRootRefresh.get(rKey) === refreshId) {
      latestRootRefresh.delete(rKey);
    }
    for (const entry of eligible) {
      if (latestBufferRequest.get(entry.bKey) === refreshId) {
        latestBufferRequest.delete(entry.bKey);
      }
    }
  }
}
