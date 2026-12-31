import { localGenerationView, localModelDisplayName } from "./local-generation-model.ts";
import {
  LOCAL_MODEL_SELECTION_STATE,
  LOCAL_RUNTIME_STATE,
  PROVIDER_PICKER_GROUP,
} from "../../api/vocab.generated.ts";
import type {
  ModelPolicy,
  ModelPolicyPatch,
  ModelRef,
  ProviderKindTemplate,
  ProviderMeta,
  ProviderModelMeta,
  ProviderPickerGroup as DeclaredProviderPickerGroup,
} from "../../api/types.ts";
import { formatModelTokenRates } from "../../cost/cost-format.ts";
import {
  tauriPlatform,
  type TauriPlatform,
} from "../../platform/runtime.ts";
import { MODELS_SETTINGS_COPY } from "./models-settings-copy.ts";
import {
  providerModelsVisibleForRoleSlot,
  modelEligibilityForSlot,
  type ModelRoleSlot,
} from "./models-role-filter.ts";

/** Optional role-layer filter for assignment pickers. */
export type ModelAssignmentRoleFilter = {
  slot: ModelRoleSlot;
  showAll?: boolean;
};

export function shortModelId(id: string): string {
  const slash = id.lastIndexOf("/");
  return slash >= 0 ? id.slice(slash + 1) : id;
}

/** Per-1M rate suffix when both input and output hints are present. */
export function modelTokenRatesLabel(
  model: ProviderModelMeta,
): string | undefined {
  if (model.input_per_1k_nano_usd == null || model.output_per_1k_nano_usd == null) {
    return undefined;
  }
  return formatModelTokenRates(model.input_per_1k_nano_usd / 1e9, model.output_per_1k_nano_usd / 1e9);
}

/** Host-projected assignment readiness. */
export function providerIsReady(provider: ProviderMeta): boolean {
  return provider.ready_to_assign === true;
}

/** Subdued catalog freshness hint; null when nothing to show. */
export function providerCatalogStatusHint(
  provider: ProviderMeta,
): string | null {
  switch (provider.catalog_status) {
    case "unavailable":
      return MODELS_SETTINGS_COPY.catalogUnavailable;
    case "stale":
      return MODELS_SETTINGS_COPY.catalogStale;
    default:
      return null;
  }
}

/** Empty discovery has a hint; failures have a separate error presentation. */
export function providerDiscoveryStatusHint(
  provider: ProviderMeta,
): string | null {
  return provider.discovery_status === "empty"
    ? MODELS_SETTINGS_COPY.discoveryEmpty
    : null;
}

export type ProviderDiscoveryFailure = {
  title: string;
  detail: string;
  nextStep: string;
};

/**
 * A failed model listing, explained from the status axes the host publishes.
 * The provider's own error text is not on the list projection, so the next
 * step points at Test connection, which reports it on demand.
 */
export function providerDiscoveryFailure(
  provider: ProviderMeta,
): ProviderDiscoveryFailure | null {
  if (provider.discovery_status !== "error") return null;
  return {
    title: MODELS_SETTINGS_COPY.discoveryFailed,
    detail: MODELS_SETTINGS_COPY.discoveryFailedDetail(
      providerEndpointHost(provider.base_url),
    ),
    nextStep: discoveryFailureNextStep(provider),
  };
}

function discoveryFailureNextStep(provider: ProviderMeta): string {
  if (providerNeedsApiKey(provider)) {
    return MODELS_SETTINGS_COPY.discoveryFailedNextStepKeyMissing;
  }
  if (!provider.configured) {
    return MODELS_SETTINGS_COPY.discoveryFailedNextStepEndpoint;
  }
  return MODELS_SETTINGS_COPY.discoveryFailedNextStep;
}

/** Compact endpoint disambiguator; a region or derived value passes through. */
export function providerEndpointHost(url: string | undefined): string {
  const raw = url?.trim() ?? "";
  if (!raw) return "";
  try {
    return new URL(raw).host;
  } catch {
    return raw;
  }
}

/**
 * Whether the endpoint host names this machine. A fact about the URL only:
 * a local proxy can forward anywhere. Empty and unparsable endpoints report false.
 */
export function providerEndpointIsLoopback(url: string | undefined): boolean {
  const raw = url?.trim() ?? "";
  if (!raw) return false;
  try {
    const host = new URL(raw).hostname.toLowerCase();
    return (
      host === "localhost" ||
      host === "::1" ||
      host === "[::1]" ||
      /^127(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/.test(host)
    );
  } catch {
    return false;
  }
}

/** Describe setup and assignment from the host's status axes. */
export function providerStatusLabel(provider: ProviderMeta): string {
  if (isIncludedProvider(provider)) return localGenerationView(provider).label;
  if (provider.last_connection_test?.status === "credential_rejected") {
    return MODELS_SETTINGS_COPY.statusKeyRejected;
  }
  if (providerIsReady(provider)) return MODELS_SETTINGS_COPY.statusReady;
  if (providerNeedsApiKey(provider)) {
    return MODELS_SETTINGS_COPY.statusNeedsApiKey;
  }
  if (!provider.configured) {
    return provider.requires_api_key && provider.credential_present
      ? MODELS_SETTINGS_COPY.statusNeedsSetup
      : MODELS_SETTINGS_COPY.statusUnavailable;
  }
  switch (provider.discovery_status) {
    case "error":
      return MODELS_SETTINGS_COPY.statusCannotReach;
    case "empty":
      return MODELS_SETTINGS_COPY.statusNoModels;
    case "ok":
      return MODELS_SETTINGS_COPY.statusNoAssignableModel;
    default:
      return MODELS_SETTINGS_COPY.statusNotChecked;
  }
}

function providerUsesCredentials(provider: ProviderMeta): boolean {
  return (
    provider.requires_api_key ||
    Boolean(provider.ambient_auth) ||
    provider.credential_present
  );
}

/** Subdued hints for what the host observed; the key status and readiness label cover the rest. */
export function providerObservedStatusHints(provider: ProviderMeta): string[] {
  const hints: string[] = [];
  const lastTest = provider.last_connection_test;
  const usesCreds = providerUsesCredentials(provider);
  if (lastTest) {
    switch (lastTest.status) {
      case "passed":
        hints.push(
          usesCreds
            ? MODELS_SETTINGS_COPY.observedCredentialsAccepted(lastTest.checked_at)
            : MODELS_SETTINGS_COPY.observedConnectionVerified(lastTest.checked_at),
        );
        break;
      case "credential_rejected":
        hints.push(MODELS_SETTINGS_COPY.observedCredentialRejected(lastTest.checked_at));
        break;
      case "rate_limited":
        hints.push(MODELS_SETTINGS_COPY.observedTestRateLimited(lastTest.checked_at));
        break;
      case "server_error":
        hints.push(MODELS_SETTINGS_COPY.observedTestServerError(lastTest.checked_at));
        break;
      case "unreachable":
        hints.push(MODELS_SETTINGS_COPY.observedTestUnreachable(lastTest.checked_at));
        break;
      default:
        hints.push(MODELS_SETTINGS_COPY.observedTestFailed(lastTest.checked_at));
        break;
    }
  } else if (provider.credential_verified_at) {
    hints.push(
      usesCreds
        ? MODELS_SETTINGS_COPY.observedCredentialsAccepted(provider.credential_verified_at)
        : MODELS_SETTINGS_COPY.observedConnectionVerified(provider.credential_verified_at),
    );
  } else if (provider.configured && !isIncludedProvider(provider)) {
    hints.push(MODELS_SETTINGS_COPY.observedConnectionNotTested);
  }
  return hints;
}

export function readyProviders(
  providers: readonly ProviderMeta[],
): ProviderMeta[] {
  return [...providers]
    .filter(
      (p) => providerIsReady(p) && providerPlatformsSupported(p.platforms),
    )
    .sort((a, b) => a.id.localeCompare(b.id));
}

export type ModelAssignmentOption = {
  provider_id: string;
  model: string;
  /** Provider + model id (no rates) — primary selectable title. */
  title: string;
  /** Muted rate suffix, e.g. `($2.50/$10 per 1M)`. */
  rates?: string;
  disabled?: boolean;
  reason?: string;
  unverified?: boolean;
};

export type ProviderPickerGroup = DeclaredProviderPickerGroup | "other";

/** Deliberate picker display order, compile-time exhaustive over generated ProviderPickerGroup members. */
const PROVIDER_PICKER_GROUP_RANK: Record<DeclaredProviderPickerGroup, number> = {
  [PROVIDER_PICKER_GROUP.LOCAL]: 0,
  [PROVIDER_PICKER_GROUP.CLOUD]: 1,
  [PROVIDER_PICKER_GROUP.CUSTOM]: 2,
};

const PROVIDER_PICKER_GROUP_ORDER: readonly ProviderPickerGroup[] = [
  ...(Object.keys(PROVIDER_PICKER_GROUP_RANK) as DeclaredProviderPickerGroup[]).sort(
    (a, b) => PROVIDER_PICKER_GROUP_RANK[a] - PROVIDER_PICKER_GROUP_RANK[b],
  ),
  "other",
];

export function isIncludedProvider(
  provider: Pick<ProviderMeta, "bundled_runtime">,
): boolean {
  return provider.bundled_runtime === true;
}

/** Empty platforms and unknown hosts allow the provider. */
export function providerPlatformsSupported(
  platforms: readonly string[] | undefined,
  host: TauriPlatform | null = tauriPlatform(),
): boolean {
  if (!platforms || platforms.length === 0) return true;
  if (host == null) return true;
  return platforms.includes(host);
}

export function providerPickerGroup(provider: Pick<ProviderMeta, "picker_group">): ProviderPickerGroup {
  const group = provider.picker_group;
  if (group !== undefined && Object.prototype.hasOwnProperty.call(PROVIDER_PICKER_GROUP_RANK, group)) {
    return group;
  }
  return "other";
}

function providerPickerGroupLabel(group: ProviderPickerGroup): string {
  switch (group) {
    case PROVIDER_PICKER_GROUP.LOCAL:
      return MODELS_SETTINGS_COPY.providerGroupLocal;
    case PROVIDER_PICKER_GROUP.CLOUD:
      return MODELS_SETTINGS_COPY.providerGroupCloud;
    case PROVIDER_PICKER_GROUP.CUSTOM:
      return MODELS_SETTINGS_COPY.providerGroupCustom;
    case "other":
      return MODELS_SETTINGS_COPY.providerGroupOther;
  }
}

export type ModelAssignmentOptionGroup = {
  group: ProviderPickerGroup;
  label: string;
  options: ModelAssignmentOption[];
};

export function modelAssignmentOptionCount(
  groups: readonly ModelAssignmentOptionGroup[],
): number {
  let n = 0;
  for (const group of groups) {
    n += group.options.length;
  }
  return n;
}

export function modelRefKey(ref: ModelRef): string {
  return `${ref.provider_id}\0${ref.model}`;
}

export function parseModelRefKey(key: string): ModelRef | null {
  const idx = key.indexOf("\0");
  if (idx <= 0 || idx >= key.length - 1) return null;
  return {
    provider_id: key.slice(0, idx),
    model: key.slice(idx + 1),
  };
}

function modelPoliciesEqual(a: ModelPolicy, b: ModelPolicy): boolean {
  return JSON.stringify(a) === JSON.stringify(b);
}

export function cloneModelPolicy(policy: ModelPolicy): ModelPolicy {
  return JSON.parse(JSON.stringify(policy)) as ModelPolicy;
}

export function policyHasModelAssignments(policy: ModelPolicy): boolean {
  const refs = [
    policy.coordinator,
    policy.lite,
    ...policy.agent_pool.models,
  ];
  return refs.some((ref) => Boolean(ref?.provider_id && ref.model));
}

function installedMLXAssignmentModel(provider: ProviderMeta): string | undefined {
  const local = provider.local_runtime;
  if (
    !isIncludedProvider(provider) ||
    provider.discovery_status !== "ok" ||
    local?.memory_kind !== "system" ||
    local.selection_state !== LOCAL_MODEL_SELECTION_STATE.SELECTED
  ) {
    return undefined;
  }
  switch (local.state) {
    case LOCAL_RUNTIME_STATE.IDLE:
    case LOCAL_RUNTIME_STATE.LOADING:
    case LOCAL_RUNTIME_STATE.INSUFFICIENT_MEMORY:
      return local.selected_model;
    case LOCAL_RUNTIME_STATE.READY:
    case LOCAL_RUNTIME_STATE.REPAIRING:
    case LOCAL_RUNTIME_STATE.UNAVAILABLE:
    case LOCAL_RUNTIME_STATE.REPAIR_REQUIRED:
    case LOCAL_RUNTIME_STATE.DOWNLOADING:
    case LOCAL_RUNTIME_STATE.OPTED_OUT:
    case LOCAL_RUNTIME_STATE.STOPPED:
      return undefined;
    default:
      local.state satisfies never;
      return undefined;
  }
}

/** Flat list of provider models available for assignment. */
export function modelAssignmentOptions(
  providers: readonly ProviderMeta[],
  filter?: ModelAssignmentRoleFilter,
): ModelAssignmentOption[] {
  const out: ModelAssignmentOption[] = [];
  for (const provider of providers) {
    if (!providerPlatformsSupported(provider.platforms)) continue;
    const installed = provider.configured && isIncludedProvider(provider)
      ? provider.local_runtime?.selected_model
      : installedMLXAssignmentModel(provider);
    if (!provider.configured && !installed) continue;
    const models = filter
      ? providerModelsVisibleForRoleSlot(
          provider,
          filter.slot,
          filter.showAll === true,
        )
      : provider.models;
    for (const model of models) {
      if (installed && model.id !== installed) continue;
      const name = localModelDisplayName(provider, model.id) ?? shortModelId(model.id);
      const state = installed && provider.local_runtime?.state !== LOCAL_RUNTIME_STATE.READY ? localGenerationView(provider).label : "";
      out.push({
        provider_id: provider.id,
        model: model.id,
        title: `${providerDisplayName(provider)} — ${name}${state ? ` (${state})` : ""}`,
        rates: modelTokenRatesLabel(model),
        disabled: filter ? !modelEligibilityForSlot(model, filter.slot).selectable : false,
        reason: filter ? modelEligibilityForSlot(model, filter.slot).reason : undefined,
        unverified: filter ? modelEligibilityForSlot(model,filter.slot).state === "unverified" : false,
      });
    }
  }
  return out;
}

/** Model options grouped under local vs cloud provider sections. */
export function modelAssignmentOptionGroups(
  providers: readonly ProviderMeta[],
  filter?: ModelAssignmentRoleFilter,
): ModelAssignmentOptionGroup[] {
  const flat = modelAssignmentOptions(providers, filter);
  const byGroup = new Map<ProviderPickerGroup, ModelAssignmentOption[]>();
  for (const option of flat) {
    const provider = providers.find((p) => p.id === option.provider_id);
    const group = provider ? providerPickerGroup(provider) : "other";
    const bucket = byGroup.get(group) ?? [];
    bucket.push(option);
    byGroup.set(group, bucket);
  }
  return PROVIDER_PICKER_GROUP_ORDER.flatMap((group) => {
    const options = byGroup.get(group);
    if (!options || options.length === 0) return [];
    return [{ group, label: providerPickerGroupLabel(group), options }];
  });
}

/** Grouped dropdown options including the current assignment when it is not otherwise listed. */
export function modelAssignmentOptionGroupsForPicker(
  providers: readonly ProviderMeta[],
  value: ModelRef,
  filter?: ModelAssignmentRoleFilter,
): ModelAssignmentOptionGroup[] {
  const base = modelAssignmentOptionGroups(providers, filter);
  if (!value.provider_id || !value.model) return base;
  const key = modelRefKey(value);
  if (
    base.some((group) =>
      group.options.some((option) => modelRefKey(option) === key),
    )
  ) {
    return base;
  }
  const provider = providers.find((p) => p.id === value.provider_id);
  const modelName = localModelDisplayName(provider, value.model);
  const orphan: ModelAssignmentOption = {
    ...value,
    title: modelName && provider ? `${providerDisplayName(provider)} — ${modelName}` : formatModelAssignmentLabel(value),
    disabled: true,
    reason: "This assignment is no longer available for this role.",
  };
  const group = provider
    ? providerPickerGroup(provider)
    : "other";
  const label = providerPickerGroupLabel(group);
  const existing = base.find((entry) => entry.group === group);
  if (existing) {
    return base.map((entry) =>
      entry.group === group
        ? { ...entry, options: [orphan, ...entry.options] }
        : entry,
    );
  }
  return [{ group, label, options: [orphan] }, ...base];
}

export function formatModelAssignmentLabel(ref: ModelRef): string {
  if (!ref.provider_id || !ref.model) {
    return MODELS_SETTINGS_COPY.unsetModel;
  }
  return `${ref.provider_id} — ${shortModelId(ref.model)}`;
}

export function workerModelRef(policy: ModelPolicy): ModelRef {
  return (
    policy.agent_pool.models[0] ?? { provider_id: "", model: "" }
  );
}

export function usesWorkerPool(policy: ModelPolicy): boolean {
  return policy.agent_pool.models.length > 1;
}

export function setWorkerModel(policy: ModelPolicy, ref: ModelRef): ModelPolicy {
  if (usesWorkerPool(policy)) {
    const models = [...policy.agent_pool.models];
    models[0] = ref;
    return {
      ...policy,
      agent_pool: { ...policy.agent_pool, models },
    };
  }
  return {
    ...policy,
    agent_pool: { ...policy.agent_pool, models: [ref] },
  };
}

export function setWorkerPoolEnabled(
  policy: ModelPolicy,
  enabled: boolean,
): ModelPolicy {
  if (enabled) {
    if (usesWorkerPool(policy)) return policy;
    const worker = workerModelRef(policy);
    const firstRow =
      worker.provider_id && worker.model ? worker : { ...EMPTY_MODEL_REF };
    return addPoolRow({
      ...policy,
      agent_pool: {
        ...policy.agent_pool,
        selection: "random",
        models: [firstRow],
      },
    });
  }
  return {
    ...policy,
    agent_pool: {
      ...policy.agent_pool,
      models: [workerModelRef(policy)],
    },
  };
}

const EMPTY_MODEL_REF: ModelRef = { provider_id: "", model: "" };

function isAssigned(ref: ModelRef | undefined): ref is ModelRef {
  return Boolean(ref?.provider_id && ref.model);
}

/** A slot the host omits or an empty picker value both mean unassigned. */
function assignedOrNull(ref: ModelRef): ModelRef | null {
  return isAssigned(ref) ? ref : null;
}

function clearRefIfProvider(ref: ModelRef | undefined, providerId: string): ModelRef | undefined {
  return ref === undefined || ref.provider_id === providerId ? undefined : { ...ref };
}

/** Drop every policy slot that points at a removed provider instance. */
export function clearProviderFromModelPolicy(
  policy: ModelPolicy,
  providerId: string,
): ModelPolicy {
  const models = policy.agent_pool.models
    .map((ref) => clearRefIfProvider(ref, providerId))
    .filter(isAssigned);
  const next: ModelPolicy = {
    ...policy,
	...(policy.thinking_overrides ? { thinking_overrides: policy.thinking_overrides.filter((override) => override.provider_id !== providerId) } : {}),
    agent_pool: {
      ...policy.agent_pool,
      models,
    },
  };
  const coordinator = clearRefIfProvider(policy.coordinator, providerId);
  const lite = clearRefIfProvider(policy.lite, providerId);
  if (coordinator) next.coordinator = coordinator;
  else delete next.coordinator;
  if (lite) next.lite = lite;
  else delete next.lite;
  return next;
}

export function hasReadyProvider(providers: readonly ProviderMeta[]): boolean {
  return providers.some(providerIsReady);
}

/** Supported live instances for Settings lists. */
export function listedProviders(
  providers: readonly ProviderMeta[],
): ProviderMeta[] {
  return [...providers]
    .filter((provider) => providerPlatformsSupported(provider.platforms))
    .sort((a, b) => a.id.localeCompare(b.id));
}

export function providerNeedsApiKey(provider: ProviderMeta): boolean {
  return providerUsesApiKey(provider) && !provider.credential_present;
}

/** Keeps stored credentials reachable across authentication modes. */
export function providerShowsApiKeyControls(
  provider: ProviderMeta,
  kind: Pick<ProviderKindTemplate, "api_key_optional"> | undefined,
): boolean {
  return (
    providerUsesApiKey(provider) ||
    provider.credential_present ||
    kind?.api_key_optional === true
  );
}

export function providerUsesApiKey(provider: ProviderMeta): boolean {
  return provider.requires_api_key;
}

/** Human-facing name for an AI provider instance. */
export function providerDisplayName(provider: ProviderMeta): string {
  return provider.label?.trim() || provider.id;
}

/** Resolves a catalog kind label before instance labels. */
export function providerLabelForId(
  id: string | undefined,
  providers: readonly ProviderMeta[] | undefined,
  kinds: readonly ProviderKindTemplate[] | undefined,
): string | undefined {
  const wanted = id?.trim();
  if (!wanted) return undefined;
  const match = providers?.find((p) => p.id === wanted);
  if (!match) return wanted;
  const kind = providerKind(match);
  const template = kinds?.find((t) => t.kind === kind);
  return template?.label?.trim() || providerDisplayName(match);
}

export type ProviderToolCallSupport =
  ProviderModelMeta["capabilities"]["tools"]["state"];

/** Unsupported requires every model to report it; missing evidence remains unknown. */
export function providerToolCallSupport(
  provider: ProviderMeta,
): ProviderToolCallSupport {
  if (provider.models.length === 0) return "unknown";
  let allUnsupported = true;
  for (const model of provider.models) {
    const state = model.capabilities?.tools.state;
    if (state === "supported") return "supported";
    if (state !== "unsupported") allUnsupported = false;
  }
  return allUnsupported ? "unsupported" : "unknown";
}

export type ProviderContextWindowState = "known" | "unknown";

/** Reports whether the provider's listed models declare a positive context window. */
export function providerContextWindowState(
  provider: ProviderMeta,
): ProviderContextWindowState {
  if (provider.models.length === 0) return "unknown";
  for (const model of provider.models) {
    if (!model.context_length || model.context_length <= 0) {
      return "unknown";
    }
  }
  return "known";
}

export type ProviderKindTemplateGroup = {
  group: ProviderPickerGroup;
  label: string;
  templates: ProviderKindTemplate[];
};

/** Add-AI-provider picker kinds grouped under local, cloud, or custom sections. */
export function providerKindTemplateGroups(
  kinds: readonly ProviderKindTemplate[],
): ProviderKindTemplateGroup[] {
  const byGroup = new Map<ProviderPickerGroup, ProviderKindTemplate[]>();
  const sorted = [...kinds]
    .filter((t) => providerPlatformsSupported(t.platforms))
    .sort((a, b) => a.label.localeCompare(b.label));
  for (const template of sorted) {
    const group = providerPickerGroup(template);
    const bucket = byGroup.get(group) ?? [];
    bucket.push(template);
    byGroup.set(group, bucket);
  }
  return PROVIDER_PICKER_GROUP_ORDER.flatMap((group) => {
    const templates = byGroup.get(group);
    if (!templates || templates.length === 0) return [];
    return [{ group, label: providerPickerGroupLabel(group), templates }];
  });
}

/** The kind a provider instance belongs to (falls back to its own id). */
export function providerKind(provider: ProviderMeta): string {
  return provider.kind?.trim() || provider.id;
}

/** Visible instances grouped under a canonical kind name. */
export type ProviderKindGroup = {
  kind: string;
  label: string;
  providers: ProviderMeta[];
};

/** Groups instances by kind and sorts the canonical instance first. */
export function groupProvidersByKind(
  providers: readonly ProviderMeta[],
  kinds: readonly ProviderKindTemplate[] = [],
): ProviderKindGroup[] {
  const canonicalLabel = new Map<string, string>();
  for (const template of kinds) {
    canonicalLabel.set(template.kind, template.label);
  }
  const groups = new Map<string, ProviderKindGroup>();
  for (const provider of listedProviders(providers)) {
    const kind = providerKind(provider);
    let group = groups.get(kind);
    if (group === undefined) {
      group = {
        kind,
        label: canonicalLabel.get(kind) ?? providerDisplayName(provider),
        providers: [],
      };
      groups.set(kind, group);
    }
    group.providers.push(provider);
  }
  for (const group of groups.values()) {
    group.providers.sort((a, b) => {
      const aCanonical = a.id === group.kind ? 0 : 1;
      const bCanonical = b.id === group.kind ? 0 : 1;
      if (aCanonical !== bCanonical) return aCanonical - bCanonical;
      return providerDisplayName(a).localeCompare(providerDisplayName(b));
    });
  }
  return [...groups.values()].sort((a, b) => {
    const aIncluded = a.providers.some(isIncludedProvider) ? 0 : 1;
    const bIncluded = b.providers.some(isIncludedProvider) ? 0 : 1;
    if (aIncluded !== bIncluded) return aIncluded - bIncluded;
    return a.label.localeCompare(b.label);
  });
}

export function slugifyProviderId(raw: string): string {
  return raw
    .toLowerCase()
    .trim()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
}

/** An AI provider id that does not collide with an existing instance. */
export function uniqueProviderId(
  base: string,
  existing: ReadonlySet<string>,
): string {
  const root = slugifyProviderId(base) || "provider";
  if (!existing.has(root)) return root;
  for (let n = 2; ; n++) {
    const candidate = `${root}-${n}`;
    if (!existing.has(candidate)) return candidate;
  }
}

/** Returns the first unused numbered instance label. */
export function nextNumberedProviderLabel(
  base: string,
  providers: readonly ProviderMeta[],
): string {
  const used = new Set(
    providers.map((p) => providerDisplayName(p).trim().toLowerCase()),
  );
  for (let n = 1; ; n++) {
    const candidate = `${base} ${n}`;
    if (!used.has(candidate.toLowerCase())) return candidate;
  }
}

export function addPoolRow(policy: ModelPolicy): ModelPolicy {
  return {
    ...policy,
    agent_pool: {
      ...policy.agent_pool,
      models: [...policy.agent_pool.models, { provider_id: "", model: "" }],
    },
  };
}

export function removePoolRow(policy: ModelPolicy, index: number): ModelPolicy {
  const models = policy.agent_pool.models.filter((_, i) => i !== index);
  return {
    ...policy,
    agent_pool: {
      ...policy.agent_pool,
      models: models.length > 0 ? models : policy.agent_pool.models.slice(0, 1),
    },
  };
}

export const POOL_SELECTION_LABELS: Record<
  ModelPolicy["agent_pool"]["selection"],
  string
> = {
  round_robin: "Round robin",
  random: "Random",
  first: "Always first",
};

/** Coordinator slot; Settings labels this the default model. */
export function defaultModelRef(policy: ModelPolicy): ModelRef {
  return policy.coordinator ?? EMPTY_MODEL_REF;
}

/** Lite slot; empty inherits the default model. */
export function summarizerOverrideRef(policy: ModelPolicy): ModelRef {
  return policy.lite ?? EMPTY_MODEL_REF;
}

export function defaultModelPatch(ref: ModelRef): ModelPolicyPatch {
  const coordinator = assignedOrNull(ref);
  return {
    coordinator,
    agent_pool: {
      selection: "first",
      models: coordinator ? [coordinator] : [],
    },
  };
}

export function summarizerPatch(ref: ModelRef): ModelPolicyPatch {
  return { lite: assignedOrNull(ref) };
}

function normalizeAssignedRef(ref: ModelRef | undefined): ModelRef | null {
  return ref ? assignedOrNull(ref) : null;
}

function normalizeAgentPool(pool: ModelPolicy["agent_pool"]): ModelPolicy["agent_pool"] {
  return { ...pool, models: pool.models.filter(isAssigned) };
}

/** Send only edited roles. Empty slots restore inheritance. */
export function assignmentPatch(policy: ModelPolicy, stored?: ModelPolicy): ModelPolicyPatch {
  const patch: ModelPolicyPatch = {};
  const nextCoordinator = normalizeAssignedRef(policy.coordinator);
  const prevCoordinator = stored ? normalizeAssignedRef(stored.coordinator) : undefined;
  if (!stored || !modelRefsEqual(nextCoordinator ?? undefined, prevCoordinator ?? undefined)) {
    patch.coordinator = nextCoordinator;
  }
  const nextLite = normalizeAssignedRef(policy.lite);
  const prevLite = stored ? normalizeAssignedRef(stored.lite) : undefined;
  if (!stored || !modelRefsEqual(nextLite ?? undefined, prevLite ?? undefined)) {
    patch.lite = nextLite;
  }
  const nextPool = normalizeAgentPool(policy.agent_pool);
  const prevPool = stored ? normalizeAgentPool(stored.agent_pool) : undefined;
  if (!stored || JSON.stringify(nextPool) !== JSON.stringify(prevPool)) {
    patch.agent_pool = nextPool;
  }
  return patch;
}

/**
 * Puts the roles edited between `from` and `policy` on `onto`. A role that differs only by
 * unfinished rows is no edit yet: the rows stay until the role is changed elsewhere.
 */
export function rebaseAssignments(policy: ModelPolicy, from: ModelPolicy, onto: ModelPolicy): ModelPolicy {
  const mine = assignmentPatch(policy, from);
  const theirs = assignmentPatch(onto, from);
  const keeps = (role: "coordinator" | "lite" | "agent_pool") => role in mine || !(role in theirs);
  return {
    ...onto,
    coordinator: keeps("coordinator") ? policy.coordinator : onto.coordinator,
    lite: keeps("lite") ? policy.lite : onto.lite,
    agent_pool: keeps("agent_pool") ? policy.agent_pool : onto.agent_pool,
  };
}

/** Whether the cleaned assignment payload differs from stored settings. */
export function hasAssignmentChanges(policy: ModelPolicy, stored: ModelPolicy): boolean {
  return Object.keys(assignmentPatch(policy, stored)).length > 0;
}

function modelRefsEqual(a: ModelRef | undefined, b: ModelRef | undefined): boolean {
  return a?.provider_id === b?.provider_id && a?.model === b?.model;
}

/** Slots that differ after removing a provider instance. */
export function providerRemovalPatch(
  policy: ModelPolicy,
  providerId: string,
): ModelPolicyPatch | null {
  const next = clearProviderFromModelPolicy(policy, providerId);
  if (modelPoliciesEqual(policy, next)) return null;
  const patch: ModelPolicyPatch = {};
	if (JSON.stringify(policy.thinking_overrides) !== JSON.stringify(next.thinking_overrides)) patch.thinking_overrides = next.thinking_overrides ?? [];
  if (!modelRefsEqual(policy.coordinator, next.coordinator)) {
    patch.coordinator = next.coordinator ?? null;
  }
  if (!modelRefsEqual(policy.lite, next.lite)) {
    patch.lite = next.lite ?? null;
  }
  if (JSON.stringify(policy.agent_pool) !== JSON.stringify(next.agent_pool)) {
    patch.agent_pool = next.agent_pool;
  }
  return Object.keys(patch).length > 0 ? patch : null;
}

export function hasDefaultModel(policy: ModelPolicy | undefined): boolean {
  return isAssigned(policy?.coordinator);
}
