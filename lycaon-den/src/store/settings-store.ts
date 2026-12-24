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

/** What the device holds once for every project. A project's store keeps these in the device's store. */
const DEVICE_SETTINGS = [
  "providers",
  "modelRuleWarnings",
  "providerKinds",
  "limits",
  "pricing",
] as const satisfies readonly (keyof SettingsState)[];

function isDeviceSetting(key: PropertyKey): key is (typeof DEVICE_SETTINGS)[number] {
  return (DEVICE_SETTINGS as readonly PropertyKey[]).includes(key);
}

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
  /** Puts each value into the store that shows it. */
  receive: (values: Partial<SettingsState>) => void;
  reads: SettingsReads;
  load: (client: object, panel: string, fetch: () => Promise<Partial<SettingsState>>) => Promise<void>;
  panelReady: (client: object, panel: string) => boolean;
  panelError: (client: object, panel: string) => string | undefined;
  invalidate: () => void;
};

/** Settings of one project. Whatever reads or writes through it can reach no other. */
export type ProjectSettingsStore = SettingsStore & { readonly projectId: string };

/** Host reads of one connection, shared by the device's store and every project's. */
function createSettingsReads() {
  let currentClient: object | undefined;
  let cache = createProjectionStore<Partial<SettingsState>>();
  return {
    for(client: object) {
      if (client !== currentClient) {
        cache.clear();
        cache = createProjectionStore<Partial<SettingsState>>();
        currentClient = client;
      }
      return cache;
    },
    isCurrent: (requested: typeof cache) => requested === cache,
    /** A read under way when a setting changes is repeated in whichever store it runs. */
    invalidate: () => cache.invalidate(),
  };
}

type SettingsReads = ReturnType<typeof createSettingsReads>;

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
  return { ...buildSettingsStore(initial, { projectId, device }), projectId };
}

function buildSettingsStore(
  initial: Readonly<SettingsState>,
  project?: { projectId: string; device: SettingsStore },
): SettingsStore {
  const device = project?.device;
  const reads = device?.reads ?? createSettingsReads();
  const readKey = (panel: string) => JSON.stringify([project?.projectId, panel]);
  let current: SettingsState = { ...initial };
  const [published, publish] = createStore({ ...current });

  const receive = (values: Partial<SettingsState>): void => {
    const shared = Object.entries(values).filter(([key]) => device && isDeviceSetting(key));
    const own = Object.entries(values).filter(([key]) => !device || !isDeviceSetting(key));
    if (shared.length > 0) device?.receive(Object.fromEntries(shared));
    if (own.length === 0) return;
    const patch: Partial<SettingsState> = Object.fromEntries(own);
    // Commands can read a host projection again before Solid flushes.
    current = { ...current, ...patch };
    publish(draft => { Object.assign(draft, patch); });
  };
  const change = (values: Partial<SettingsState>): void => {
    reads.invalidate();
    receive(values);
  };

  const actions: SettingsStoreActions = {
    setError: (error) => receive({ error }),
    setProviders: ({ providers }) => change({ providers }),
    setModelRuleWarnings: (modelRuleWarnings) => change({ modelRuleWarnings }),
    setProviderKinds: (providerKinds) => receive({ providerKinds }),
    setModelPolicy: (modelPolicy, effectiveModelPolicy) => change({ modelPolicy, effectiveModelPolicy }),
    setApprovals: (approvals) => change({ approvals }),
    setLimits: (limits) => change({ limits }),
    setEffectiveLimits: (projectId, limits) => receive({ effectiveLimits: { projectId, limits } }),
    setReview: (review) => change({ review }),
    setPricing: (pricing) => change({ pricing }),
  };

  const view = new Proxy(published, {
    get(target, key, receiver) {
      if (device && isDeviceSetting(key)) return device.state[key];
      Reflect.get(target, key, receiver);
      return Reflect.get(current, key);
    },
  });
  return {
    state: view,
    actions,
    receive,
    reads,
    invalidate: reads.invalidate,
    panelReady: (client, panel) => isResolved(reads.for(client).get(readKey(panel)).state()),
    panelError: (client, panel) => errorOf(reads.for(client).get(readKey(panel)).state()),
    async load(client, panel, fetch) {
      const requested = reads.for(client);
      const record = requested.get(readKey(panel));
      const release = record.retain();
      let asked = false;
      try {
        const snapshot = await record.read(() => {
          asked = true;
          return fetch();
        });
        if (!reads.isCurrent(requested)) return;
        const result = record.state();
        // A remembered answer may be older than what another store has read since.
        if (snapshot) receive({ ...(asked ? snapshot : undefined), error: undefined });
        else if (result.state === "error") receive({ error: result.message });
      } finally {
        release();
        requested.trim();
      }
    },
  };
}
