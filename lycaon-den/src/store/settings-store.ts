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
  /** Project whose `modelPolicy` this is; undefined for the device. */
  modelPolicyProjectId?: string;
  effectiveModelPolicy?: ModelPolicy;
  approvals?: ApprovalConfigResponse;
  limits?: SettingsLimitsResponse;
  effectiveLimits?: {
    projectId: string;
    limits: SettingsLimitsResponse;
  };
  review?: ReviewSettingsResponse;
  /** Project whose `review` this is; undefined for the device. */
  reviewProjectId?: string;
  pricing?: SettingsPricingResponse;
  /** How often each slice was read from the host; a save's own answer does not count. */
  reads?: Readonly<Partial<Record<SettingsSlice, number>>>;
  error?: string;
}

const SETTINGS_SLICES = [
  "providers", "modelPolicy", "approvals", "limits", "effectiveLimits", "review", "pricing",
] as const satisfies readonly (keyof SettingsState)[];
type SettingsSlice = (typeof SETTINGS_SLICES)[number];

export const INITIAL_SETTINGS_STATE: Readonly<SettingsState> = {
  providers: [],
  providerKinds: [],
};

export type SettingsStoreActions = {
  setError: (error?: string) => void;
  setProviders: (list: ProviderListResponse) => void;
  setModelRuleWarnings: (warnings: ModelRuleWarning[]) => void;
  setProviderKinds: (kinds: ProviderKindTemplate[]) => void;
  setModelPolicy: (policy: ModelPolicy, projectId: string | undefined, effectivePolicy?: ModelPolicy) => void;
  setApprovals: (approvals: ApprovalConfigResponse) => void;
  setLimits: (limits: SettingsLimitsResponse) => void;
  setEffectiveLimits: (
    projectId: string,
    limits: SettingsLimitsResponse,
  ) => void;
  setReview: (review: ReviewSettingsResponse, projectId: string | undefined) => void;
  setPricing: (pricing: SettingsPricingResponse) => void;
};

/** The setters that take the answer of a save. */
export type SettingsAnswers = Pick<
  SettingsStoreActions,
  "setProviders" | "setModelPolicy" | "setApprovals" | "setLimits" | "setEffectiveLimits" | "setReview" | "setPricing"
>;

export type SettingsStore = {
  state: SettingsState;
  actions: SettingsStoreActions;
  /**
   * Call when a save starts and store its answer through the result. A slice that was read
   * from the host since then keeps what was read: the answer can be older, and the host's
   * event for the save itself brings the final value.
   */
  capture: () => SettingsAnswers;
  load: (client: object, panel: string, fetch: () => Promise<Partial<SettingsState>>, refresh?: boolean) => Promise<void>;
  panelReady: (client: object, panel: string) => boolean;
  panelError: (client: object, panel: string) => string | undefined;
  invalidate: () => void;
};

export function createSettingsStore(
  initial: Readonly<SettingsState> = INITIAL_SETTINGS_STATE,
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

  const readsOf = (slice: SettingsSlice) => current.reads?.[slice] ?? 0;
  /** Installs a value read from the host. */
  const setRead = (patch: Partial<SettingsState>) => {
    const reads = { ...current.reads };
    for (const slice of SETTINGS_SLICES) if (slice in patch) reads[slice] = readsOf(slice) + 1;
    setState({ ...patch, reads });
  };

  /** One set of setters for both origins, so an answer and a read never differ in what they store. */
  const settersFor = (
    install: (slice: SettingsSlice, patch: Partial<SettingsState>) => void,
    onDevice: SettingsAnswers | undefined,
  ): SettingsAnswers => ({
    setProviders(list) {
      if (onDevice) return onDevice.setProviders(list);
      invalidate();
      install("providers", { providers: list.providers });
    },
    setModelPolicy(policy, projectId, effectivePolicy) {
      invalidate();
      install("modelPolicy", { modelPolicy: policy, modelPolicyProjectId: projectId, effectiveModelPolicy: effectivePolicy });
    },
    setApprovals(approvals) {
      invalidate();
      install("approvals", { approvals });
    },
    setLimits(limits) {
      if (onDevice) return onDevice.setLimits(limits);
      invalidate();
      install("limits", { limits });
    },
    setEffectiveLimits(projectId, limits) {
      install("effectiveLimits", { effectiveLimits: { projectId, limits } });
    },
    setReview(review, projectId) {
      invalidate();
      install("review", { review, reviewProjectId: projectId });
    },
    setPricing(pricing) {
      if (onDevice) return onDevice.setPricing(pricing);
      invalidate();
      install("pricing", { pricing });
    },
  });

  const actions: SettingsStoreActions = {
    ...settersFor((_slice, patch) => setRead(patch), device?.actions),
    setError(error) {
      setState({ error });
    },
    setModelRuleWarnings(warnings) {
      if (device) return device.actions.setModelRuleWarnings(warnings);
      setState({ modelRuleWarnings: warnings });
    },
    setProviderKinds(kinds) {
      if (device) return device.actions.setProviderKinds(kinds);
      setState({ providerKinds: kinds });
    },
  };

  const capture = (): SettingsAnswers => {
    const started = current.reads;
    return settersFor((slice, patch) => {
      if (readsOf(slice) === (started?.[slice] ?? 0)) setState(patch);
    }, device?.capture());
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
    capture,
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
          setRead({ ...snapshot, error: undefined });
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
