import type { SourceIndexCoverageEvent } from "../../api/types.ts";
import { SOURCE_INDEX_STATE } from "../../api/vocab.generated.ts";

const listeners = new Set<(event: SourceIndexCoverageEvent) => void>();
const generationListeners = new Set<(event: SourceIndexCoverageEvent) => void>();
const revisions = new Map<string, number>();

/** Hears each root's file index coverage change; the host publishes no batches. */
export function subscribeSourceIndexCoverage(listener: (event: SourceIndexCoverageEvent) => void): () => void {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

/** Hears changes that can alter what the index answers: a new generation or a failure. */
export function subscribeSourceIndexGenerations(listener: (event: SourceIndexCoverageEvent) => void): () => void {
  generationListeners.add(listener);
  return () => { generationListeners.delete(listener); };
}

// A pass start republishes the readable revision. A root first heard mid-pass
// waits for its final generation.
function changesReadableIndex(event: SourceIndexCoverageEvent, previous: number | undefined): boolean {
  if (event.state === SOURCE_INDEX_STATE.FAILED || event.error) return true;
  return previous === undefined ? !event.refreshing : previous !== event.revision;
}

export function applySourceIndexCoverageEvent(event: SourceIndexCoverageEvent): void {
  const previous = revisions.get(event.root_id);
  revisions.set(event.root_id, event.revision);
  for (const listener of [...listeners]) {
    if (listeners.has(listener)) listener(event);
  }
  if (!changesReadableIndex(event, previous)) return;
  for (const listener of [...generationListeners]) {
    if (generationListeners.has(listener)) listener(event);
  }
}
