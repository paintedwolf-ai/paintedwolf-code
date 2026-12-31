import type { StoreSetter } from "solid-js";
import {
  appendToTail,
  applyTranscriptPage,
  emptyTranscriptWindow,
  materializeTranscriptWindow,
  patchRowInWindow,
  precedesLiveTail,
  refreshTailWindow,
  resetOlderPages,
  transcriptWindowPage,
} from "../chat/transcript/layout/transcript-window.ts";
import { latestMessageSnapshot, messageLiveFieldsEqual } from "../chat/transcript/projection/messages-equal.ts";
import { WorkerTranscriptRetention } from "../chat/worker/worker-transcript.ts";
import type { AppState, AppStoreActions } from "./app-state-model.ts";

/** Resident transcripts of worker sessions, kept beside the open chat's own transcript. */
export function createWorkerTranscriptActions(
  state: Pick<AppState, "workerTranscripts">,
  setState: StoreSetter<AppState>,
): Pick<AppStoreActions,
  | "applyWorkerTranscriptRows"
  | "installWorkerTranscriptTail"
  | "loadWorkerTranscriptPage"
  | "resetOlderWorkerTranscriptPages"
  | "retainWorkerTranscript"> {
  const workerRetention = new WorkerTranscriptRetention();
  const trimWorkerTranscripts = (childSessionId: string) => {
    const evicted = workerRetention.evictions(state.workerTranscripts, childSessionId);
    if (evicted.length) setState((draft) => {
      for (const id of evicted) delete draft.workerTranscripts[id];
    });
  };
  return {
    applyWorkerTranscriptRows(childSessionId, rows) {
      if (!childSessionId || rows.length === 0) return;
      setState((draft) => {
        const cache = draft.workerTranscripts;
        const entry = cache[childSessionId];
        if (!entry) {
          let window = emptyTranscriptWindow();
          for (const row of rows) window = appendToTail(window, row);
          cache[childSessionId] = { window, rows: materializeTranscriptWindow(window), hydrated: false };
          return;
        }
        const positions = new Map(entry.rows.map((row, index) => [row.id, index]));
        let window = entry.window;
        let appended = false;
        for (const row of rows) {
          const id = row.id?.trim();
          if (!id) continue;
          const index = positions.get(id);
          if (index !== undefined) {
            const existing = entry.rows[index]!;
            if (latestMessageSnapshot(existing, row) === existing) continue;
            if (messageLiveFieldsEqual(existing, row)) continue;
            patchRowInWindow(window, row);
            entry.rows[index] = row;
            continue;
          }
          // Nonresident history stays durable until a page brings it back.
          if (window.hasMoreAfter || precedesLiveTail(window, row)) continue;
          window = appendToTail(window, row);
          appended = true;
        }
        if (!appended) return;
        entry.window = window;
        entry.rows = materializeTranscriptWindow(window);
      });
      trimWorkerTranscripts(childSessionId);
    },
    installWorkerTranscriptTail(childSessionId, page) {
      // An empty page leaves the run eligible for another hydration.
      if (!childSessionId || (page.messages?.length ?? 0) === 0) return;
      setState((draft) => {
        const cache = draft.workerTranscripts;
        const window = refreshTailWindow(cache[childSessionId]?.window ?? emptyTranscriptWindow(), transcriptWindowPage(page));
        cache[childSessionId] = { window, rows: materializeTranscriptWindow(window), hydrated: true };
      });
      trimWorkerTranscripts(childSessionId);
    },
    loadWorkerTranscriptPage(childSessionId, request, page) {
      let applied = false;
      setState((draft) => {
        const cache = draft.workerTranscripts;
        const entry = cache[childSessionId];
        const window = entry && applyTranscriptPage(entry.window, request, transcriptWindowPage(page));
        if (!entry || !window) return;
        entry.window = window;
        entry.rows = materializeTranscriptWindow(window);
        applied = true;
      });
      if (applied) trimWorkerTranscripts(childSessionId);
      return applied;
    },
    resetOlderWorkerTranscriptPages(childSessionId) {
      setState((draft) => {
        const entry = draft.workerTranscripts[childSessionId];
        if (!entry) return;
        entry.window = resetOlderPages(entry.window);
        entry.rows = materializeTranscriptWindow(entry.window);
      });
    },
    retainWorkerTranscript(childSessionId) {
      return workerRetention.retain(childSessionId);
    },
  };
}
