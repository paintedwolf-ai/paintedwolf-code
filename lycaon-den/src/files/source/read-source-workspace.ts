import type { LycaonClient } from "../../api/client.ts";
import type { SourceWorkspace } from "../../api/types.ts";

const inFlightByClient = new WeakMap<LycaonClient, Map<string, Promise<SourceWorkspace>>>();

/**
 * Coalesces identical concurrent in-flight getSourceWorkspace reads on the same client.
 * Entries are removed as soon as the promise settles so retries and later refreshes always read fresh.
 */
export function readSourceWorkspace(
  client: LycaonClient,
  projectId: string,
  sessionId?: string,
  worktreeIds?: readonly string[],
): Promise<SourceWorkspace> {
  const wt = worktreeIds && worktreeIds.length > 0 ? worktreeIds : undefined;
  const key = JSON.stringify([projectId, sessionId ?? "", wt ?? null]);
  let byKey = inFlightByClient.get(client);
  if (!byKey) {
    byKey = new Map();
    inFlightByClient.set(client, byKey);
  }
  const existing = byKey.get(key);
  if (existing) return existing;

  const flight = (wt
    ? client.getSourceWorkspace(projectId, sessionId, wt)
    : client.getSourceWorkspace(projectId, sessionId)
  ).finally(() => {
    if (byKey.get(key) === flight) {
      byKey.delete(key);
    }
  });
  byKey.set(key, flight);
  return flight;
}
