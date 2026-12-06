export type SourceInvalidation = {
  projectId: string;
  /** Absent after an event continuity gap, when every project workspace is stale. */
  workspaceId?: string;
};

const contentListeners = new Set<(scope: SourceInvalidation) => void>();
const historyListeners = new Set<(scope: SourceInvalidation) => void>();

export function subscribeSourceInvalidation(listener: (scope: SourceInvalidation) => void): () => void {
  contentListeners.add(listener);
  return () => { contentListeners.delete(listener); };
}

/** Invalidates derived content queries within the affected workspace. */
export function invalidateSourceQueries(scope: SourceInvalidation): void {
  for (const listener of [...contentListeners]) {
    if (contentListeners.has(listener)) listener(scope);
  }
}

export function subscribeSourceHistoryInvalidation(listener: (scope: SourceInvalidation) => void): () => void {
  historyListeners.add(listener);
  return () => { historyListeners.delete(listener); };
}

/** Invalidates recorded-history readers within the affected workspace. */
export function invalidateSourceHistory(scope: SourceInvalidation): void {
  for (const listener of [...historyListeners]) {
    if (historyListeners.has(listener)) listener(scope);
  }
}
