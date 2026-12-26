import { createStore } from "solid-js";
import { createProjectionStore } from "./projection-store.ts";
import { errorOf, isResolved } from "./load-state.ts";
import type {
  ModelPolicy,
  ApprovalConfigResponse,
  ProviderKindTemplate,
  ModelRuleWarning,
  ProviderMeta,
  ProviderListResponse,
  ReviewSettingsResponse,
  SettingsLimitsResponse,
  SettingsPricingResponse,
} from "../api/types.ts";

export interface SettingsState {
  providers: ProviderMeta[];
  /** Device model rules the host skipped until repaired. */
  modelRuleWarnings?: ModelRuleWarning[];
  /** Canonical labels for provider instances. */
  providerKinds?: ProviderKindTemplate[];
  modelPolicy?: ModelPolicy;
  effectiveModelPolicy?: ModelPolicy;
  approvals?: ApprovalConfigResponse;
  limits?: SettingsLimitsResponse;
  effectiveLimits?: {
    projectId: string;
    limits: SettingsLimitsResponse;
  };
  review?: ReviewSettingsResponse;
  pricing?: SettingsPricingResponse;
  error?: string;
}

export const INITIAL_SETTINGS_STATE: Readonly<SettingsState> = {
  providers: [],
  providerKinds: [],
};

export type SettingsStoreActions = {
  setError: (error?: string) => void;
  setProviders: (list: ProviderListResponse) => void;
  setModelRuleWarnings: (warnings: ModelRuleWarning[]) => void;
  setProviderKinds: (kinds: ProviderKindTemplate[]) => void;
  setModelPolicy: (policy: ModelPolicy, effectivePolicy?: ModelPolicy) => void;
  setApprovals: (approvals: ApprovalConfigResponse) => void;
  setLimits: (limits: SettingsLimitsResponse) => void;
  setEffectiveLimits: (
    projectId: string,
    limits: SettingsLimitsResponse,
  ) => void;
  setReview: (review: ReviewSettingsResponse) => void;
  setPricing: (pricing: SettingsPricingResponse) => void;
};

export type SettingsStore = {
  /** The project whose settings these are; absent for the device's own. */
  readonly projectId?: string;
  state: SettingsState;
  actions: SettingsStoreActions;
  load: (client: object, panel: string, fetch: () => Promise<Partial<SettingsState>>, refresh?: boolean) => Promise<void>;
  panelReady: (client: object, panel: string) => boolean;
  panelError: (client: object, panel: string) => string | undefined;
  invalidate: () => void;
};

/** Settings of one project. Whatever reads or writes through it can reach no other. */
export type ProjectSettingsStore = SettingsStore & { readonly projectId: string };

export function createSettingsStore(
  initial: Readonly<SettingsState> = INITIAL_SETTINGS_STATE,
): SettingsStore {
  return buildSettingsStore(initial);
}

export function createProjectSettingsStore(
  projectId: string,
  device: SettingsStore,
  initial: Readonly<SettingsState> = INITIAL_SETTINGS_STATE,
): ProjectSettingsStore {
  return { ...buildSettingsStore(initial, device), projectId };
}

function buildSettingsStore(
  initial: Readonly<SettingsState>,
  device?: SettingsStore,
): SettingsStore {
  let current: SettingsState = { ...initial };
  const [published, publish] = createStore({ ...current });
  function setState(patch: Partial<SettingsState>): void {
    // Commands can read a host projection again before Solid flushes.
    current = { ...current, ...patch };
    publish(draft => { Object.assign(draft, patch); });
  }

  let currentClient: object | undefined;
  let cache = createProjectionStore<Partial<SettingsState>>();
  const cacheFor = (client: object) => {
    if (client !== currentClient) {
      cache.clear();
      cache = createProjectionStore<Partial<SettingsState>>();
      currentClient = client;
    }
    return cache;
  };
  const invalidate = () => cache.invalidate();

  const actions: SettingsStoreActions = {
    setError(error) {
      setState({ error });
    },
    setProviders(providers) {
      if (device) return device.actions.setProviders(providers);
      invalidate();
      setState({ providers: providers.providers });
    },
    setModelRuleWarnings(warnings) {
      if (device) return device.actions.setModelRuleWarnings(warnings);
      setState({ modelRuleWarnings: warnings });
    },
    setProviderKinds(kinds) {
      if (device) return device.actions.setProviderKinds(kinds);
      setState({ providerKinds: kinds });
    },
    setModelPolicy(policy, effectivePolicy) {
      invalidate();
      setState({ modelPolicy: policy, effectiveModelPolicy: effectivePolicy });
    },
    setApprovals(approvals) {
      invalidate();
      setState({ approvals });
    },
    setLimits(limits) {
      if (device) return device.actions.setLimits(limits);
      invalidate();
      setState({ limits });
    },
    setEffectiveLimits(projectId, limits) {
      setState({ effectiveLimits: { projectId, limits } });
    },
    setReview(review) {
      invalidate();
      setState({ review });
    },
    setPricing(pricing) {
      if (device) return device.actions.setPricing(pricing);
      invalidate();
      setState({ pricing });
    },
  };

  const view = new Proxy(published, {
    get(target, key, receiver) {
      if (device) {
        switch (key) {
          case "providers": case "modelRuleWarnings": case "providerKinds": case "limits": case "pricing":
            return device.state[key];
        }
      }
      Reflect.get(target, key, receiver);
      return Reflect.get(current, key);
    },
  });
  const store: SettingsStore = {
    state: view,
    actions,
    invalidate,
    panelReady: (client, panel) => isResolved(cacheFor(client).get(panel).state()),
    panelError: (client, panel) => errorOf(cacheFor(client).get(panel).state()),
    async load(client, panel, fetch, refresh = false) {
      const requestedCache = cacheFor(client);
      const record = requestedCache.get(panel);
      if (refresh) record.invalidate();
      const release = record.retain();
      try {
        const snapshot = await record.read(fetch);
        if (requestedCache !== cache) return;
        const result = record.state();
        if (snapshot) {
          // Every supplied field is a complete host projection.
          setState({ ...snapshot, error: undefined });
          if (device && snapshot.providers) device.actions.setProviders({ providers: snapshot.providers });
          if (device && snapshot.modelRuleWarnings) device.actions.setModelRuleWarnings(snapshot.modelRuleWarnings);
        } else if (result.state === "error") setState({ error: result.message });
      } finally {
        release();
        requestedCache.trim();
      }
    },
  };
  return store;
}
