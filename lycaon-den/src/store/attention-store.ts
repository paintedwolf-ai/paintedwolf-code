import { createSignal } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type { AttentionRow, AttentionView } from "../api/types.ts";
import { indexAttention, type AttentionIndex } from "../attention/attention-model.ts";

export type AttentionStoreState = {
  /** Non-idle sessions across every project, worst class first (host order). */
  readonly rows: readonly AttentionRow[];
  readonly loaded: boolean;
};

export type AttentionSseBus = {
  onAttentionEvent: (cb: (view: AttentionView) => void) => () => void;
};

/** Device-wide events replace the complete attention view. */
export function createAttentionStore(
  getClient: () => LycaonClient | null,
  sse: AttentionSseBus,
) {
  let current: AttentionStoreState = { rows: [], loaded: false };
  const [published, publish] = createSignal(current);
  const state: AttentionStoreState = {
    get rows() {
      published();
      return current.rows;
    },
    get loaded() {
      published();
      return current.loaded;
    },
  };

  function replace(rows: readonly AttentionRow[], loaded = current.loaded): void {
    // SSE and retirement callers can read the replacement before Solid flushes.
    current = { rows, loaded };
    publish(current);
  }

  let revision = 0;

  function apply(view: AttentionView | null | undefined): void {
    revision++;
    replace([...(view?.rows ?? [])], true);
  }

  sse.onAttentionEvent(apply);

  // Reading rows keeps cached index consumers reactive.
  let cachedRows: readonly AttentionRow[] | null = null;
  let cachedIndex: AttentionIndex = indexAttention([]);

  return {
    state,
    /** Session-id lookup for row decoration. Reactive on state.rows. */
    index: (): AttentionIndex => {
      const rows = state.rows;
      if (rows !== cachedRows) {
        cachedRows = rows;
        cachedIndex = indexAttention(rows);
      }
      return cachedIndex;
    },
    /** Refresh after reconnect because attention events only fire on changes. */
    async load(): Promise<void> {
      const client = getClient();
      if (!client) return;
      const startedAt = ++revision;
      try {
        const view = await client.getAttention();
        if (revision === startedAt && client === getClient()) apply(view);
      } catch {
        // Preserve the last view when the background read fails.
      }
    },
    /** Apply a view directly — SSE path and tests. */
    apply,
    dropSession(sessionId: string): void {
      const id = sessionId.trim();
      if (!id) return;
      revision++;
      replace(current.rows.filter((row) => row.session_id !== id));
    },
    dropProject(projectId: string): void {
      const id = projectId.trim();
      if (!id) return;
      revision++;
      replace(current.rows.filter((row) => row.project_id !== id));
    },
    clear(): void {
      revision++;
      replace([], false);
    },
  };
}

export type AttentionStore = ReturnType<typeof createAttentionStore>;
