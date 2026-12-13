export type WatchSnapshotState = {
  hydrated: boolean;
  loading: boolean;
  error: string | null;
  request?: { invalid: boolean };
};

// One in-flight list can span many events. Discard that response and
// replace it once, even when the invalidated read itself failed.
export function invalidateWatchRead(state: WatchSnapshotState) {
  if (state.request) state.request.invalid = true;
}

export async function readWatchSnapshot<T>(
  state: WatchSnapshotState,
  current: () => boolean,
  read: () => Promise<T>,
  apply: (snapshot: T) => void,
  publish: () => void,
) {
  const request = { invalid: false };
  state.request = request;
  state.loading = true;
  state.error = null;
  publish();
  while (current() && state.request === request) {
    request.invalid = false;
    try {
      const snapshot = await read();
      if (!current() || state.request !== request) return;
      if (request.invalid) continue;
      apply(snapshot);
      state.hydrated = true;
    } catch (error) {
      if (!current() || state.request !== request) return;
      if (request.invalid) continue;
      state.error = error instanceof Error ? error.message : String(error);
    }
    state.request = undefined;
    state.loading = false;
    publish();
    return;
  }
}
