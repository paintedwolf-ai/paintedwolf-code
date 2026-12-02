import { createStore } from "solid-js";
import type { LycaonClient } from "../api/client.ts";
import type { CostSummary } from "../api/types.ts";

export type CostStoreState = {
  session?: CostSummary;
  sessionId?: string;
  loading: boolean;
  liveConsumers: number;
};

export type CostStore = {
  state: CostStoreState;
  actions: {
    clear: () => void;
  };
  refreshSession: (
    client: LycaonClient,
    sessionId: string,
  ) => Promise<CostSummary | undefined>;
  holdLiveRefresh: () => () => void;
  /** Registers an external refresh listener. */
  onInvalidated: (listener: () => void) => () => void;
  /** Notifies external refresh listeners. */
  emitInvalidated: () => void;
};

export function createCostStore(): CostStore {
  let current: CostStoreState = { loading: false, liveConsumers: 0 };
  const [published, publish] = createStore({ ...current });
  const state: CostStoreState = {
    get session() {
      void published.session;
      return current.session;
    },
    get sessionId() {
      void published.sessionId;
      return current.sessionId;
    },
    get loading() {
      void published.loading;
      return current.loading;
    },
    get liveConsumers() {
      void published.liveConsumers;
      return current.liveConsumers;
    },
  };

  function setState(patch: Partial<CostStoreState>): void {
    // Requests and live-refresh leases read their writes before Solid flushes.
    current = { ...current, ...patch };
    publish(draft => { Object.assign(draft, patch); });
  }

  const listeners = new Set<() => void>();
  let requestVersion = 0;

  return {
    state,
    actions: {
      clear() {
        requestVersion += 1;
        // Live consumers have independent lifetimes.
        setState({
          session: undefined,
          sessionId: undefined,
          loading: false,
        });
      },
    },
    async refreshSession(client, sessionId) {
      const normalizedSessionId = sessionId.trim();
      if (!normalizedSessionId) return undefined;
      const version = ++requestVersion;
      // Read the current request without subscribing the calling effect.
      if (current.sessionId !== normalizedSessionId) {
        setState({
          session: undefined,
          sessionId: normalizedSessionId,
          loading: true,
        });
      } else {
        setState({ loading: true });
      }
      try {
        const summary = await client.getCostSummary(normalizedSessionId);
        if (version !== requestVersion || current.sessionId !== normalizedSessionId) {
          return undefined;
        }
        setState({ session: summary, sessionId: normalizedSessionId, loading: false });
        return summary;
      } catch {
        return undefined;
      } finally {
        if (version === requestVersion && current.sessionId === normalizedSessionId) {
          setState({ loading: false });
        }
      }
    },
    holdLiveRefresh() {
      setState({ liveConsumers: current.liveConsumers + 1 });
      let released = false;
      return () => {
        if (released) return;
        released = true;
        setState({ liveConsumers: Math.max(0, current.liveConsumers - 1) });
      };
    },
    onInvalidated(listener) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    emitInvalidated() {
      for (const listener of [...listeners]) listener();
    },
  };
}
