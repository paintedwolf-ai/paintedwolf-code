import { createEffect, createRoot, untrack } from "solid-js";

/**
 * Marks a session read while its conversation is on screen in a focused
 * window: a stamp is sent when reading starts and when the status changes
 * while reading, never after reading stops.
 *
 * Each session has at most one stamp in flight. Changes during a post collapse
 * into one trailing post, sent only if the session is still readable.
 */
type SeenMarkerDeps = {
  /** Session whose conversation is readable right now; null when none is. */
  readable: () => string | null;
  /** Any value that changes when a turn may have completed; compared for equality. */
  revision: () => string;
  /** Posts the stamp. Failures are dropped: the next change re-marks. */
  mark: (sessionId: string) => Promise<unknown>;
  /** Runs as a session becomes readable, before this visit's stamp posts. */
  onReadable?: (sessionId: string) => void;
};

/** Starts the marker and returns its disposer. */
export function createSeenMarker(deps: SeenMarkerDeps): () => void {
  return createRoot((dispose) => {
    let marked = "";
    let readableBefore: string | null = null;
    let disposed = false;
    const inFlight = new Set<string>();
    const trailing = new Set<string>();

    const post = (sessionId: string) => {
      if (inFlight.has(sessionId)) {
        trailing.add(sessionId);
        return;
      }
      inFlight.add(sessionId);
      let pending: Promise<unknown>;
      try {
        pending = Promise.resolve(deps.mark(sessionId));
      } catch {
        // A synchronous failure follows the same completion path as a rejected post.
        pending = Promise.resolve();
      }
      void pending
        .catch(() => undefined)
        .finally(() => {
          inFlight.delete(sessionId);
          if (!trailing.delete(sessionId) || disposed) return;
          if (untrack(deps.readable) === sessionId) post(sessionId);
        });
    };

    createEffect(() => [deps.readable(), deps.revision()] as const, ([sessionId, revision]) => {
      const becameReadable = sessionId !== null && sessionId !== readableBefore;
      readableBefore = sessionId;
      if (!sessionId) {
        marked = "";
        return;
      }
      if (becameReadable) untrack(() => deps.onReadable?.(sessionId));
      const key = `${sessionId}:${revision}`;
      if (!becameReadable && key === marked) return;
      marked = key;
      post(sessionId);
    }, { schedule: true });
    return () => {
      disposed = true;
      trailing.clear();
      dispose();
    };
  });
}
