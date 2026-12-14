export type WatchSnapshotState = {
  hydrated: boolean;
  loading: boolean;
  error: string | null;
  request?: Set<string>;
  refreshAfterReconnect?: boolean;
};

export function invalidateWatchRead(state: WatchSnapshotState, watchId: string) {
  state.request?.add(watchId);
}

export async function readWatchSnapshot<T>(
  state: WatchSnapshotState,
  current: () => boolean,
  read: () => Promise<T>,
  apply: (snapshot: T, changed: ReadonlySet<string>) => void,
  publish: () => void,
) {
  const changed = new Set<string>();
  state.request = changed;
  state.loading = true;
  state.error = null;
  publish();
  try {
    let snapshot: T;
    try {
      snapshot = await read();
    } catch (error) {
      if (!changed.size && !state.refreshAfterReconnect) throw error;
    }
    if (!current() || state.request !== changed) return;
    if (changed.size || state.refreshAfterReconnect) {
      // The transport can share a pending GET across reconnects.
      state.refreshAfterReconnect = false;
      // Coalesce the burst into one replacement. If events continue, merge
      // untouched rows from that read so a busy project can still hydrate.
      changed.clear();
      snapshot = await read();
    }
    if (!current() || state.request !== changed) return;
    apply(snapshot!, changed);
    state.hydrated = true;
  } catch (error) {
    if (!current() || state.request !== changed) return;
    state.error = error instanceof Error ? error.message : String(error);
  }
  state.request = undefined;
  state.loading = false;
  publish();
}
