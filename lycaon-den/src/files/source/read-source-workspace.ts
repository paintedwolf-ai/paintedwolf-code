import type { LycaonClient } from "../../api/client.ts";
import type { SourceWorkspace } from "../../api/types.ts";

type InFlightWorkspaceRead = {
  epoch: number;
  promise: Promise<SourceWorkspace>;
};

const inFlightByClient = new WeakMap<LycaonClient, Map<string, InFlightWorkspaceRead>>();
let nextReadEpoch = 0;

export type ReadSourceWorkspaceOptions = {
  /**
   * Starts a new host read and replaces any in-flight entry for the same key.
   * Use for refreshes caused by a change, retries, and explicit watch-coverage refreshes.
   */
  fresh?: boolean;
};

/**
 * Shares concurrent initial getSourceWorkspace reads of the same moment on one client.
 * Any fresh read (change refresh, retry, or explicit refresh) starts anew and replaces
 * the active entry so callers never adopt an answer from a read begun before a change.
 */
export function readSourceWorkspace(
  client: LycaonClient,
  projectId: string,
  sessionId?: string,
  worktreeIds?: readonly string[],
  options?: ReadSourceWorkspaceOptions,
): Promise<SourceWorkspace> {
  const wt = worktreeIds && worktreeIds.length > 0 ? worktreeIds : undefined;
  const key = JSON.stringify([projectId, sessionId ?? "", wt ?? null]);
  let byKey = inFlightByClient.get(client);
  if (!byKey) {
    byKey = new Map();
    inFlightByClient.set(client, byKey);
  }
  if (!options?.fresh) {
    const existing = byKey.get(key);
    if (existing) return existing.promise;
  }

  const epoch = ++nextReadEpoch;
  const promise = (wt
    ? client.getSourceWorkspace(projectId, sessionId, wt)
    : client.getSourceWorkspace(projectId, sessionId)
  ).finally(() => {
    if (byKey.get(key)?.epoch === epoch) {
      byKey.delete(key);
    }
  });
  byKey.set(key, { epoch, promise });
  return promise;
}
