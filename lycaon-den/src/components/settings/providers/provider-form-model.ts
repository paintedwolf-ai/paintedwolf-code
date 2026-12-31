import { LycaonApiError } from "../../../api/http.ts";
import type { ProviderEndpointStyle, ProviderKindTemplate, ProviderMeta, UpdateProviderRequest } from "../../../api/types.ts";
import { CLIENT_NOTICES } from "../../../notices/client-notices.generated.ts";
import {
  groupProvidersByKind,
  providerCatalogStatusHint,
  providerDiscoveryStatusHint,
  providerEndpointIsLoopback,
  providerKindTemplateGroups,
  providerObservedStatusHints,
  providerToolCallSupport,
} from "../../../settings/providers/models-editor-model.ts";
import { kindIsAmbientOnly, kindOffersCredentialChoice } from "../../../settings/providers/provider-credential-modes.ts";
import { MODELS_SETTINGS_COPY } from "../../../settings/providers/models-settings-copy.ts";
import { PROVIDER_ENDPOINT_STYLE } from "../../../api/vocab.generated.ts";
import { SCHEMA_BOUNDS } from "../../../api/schema-bounds.generated.ts";

/** Provider display-name max length from the API schema. */
export const PROVIDER_LABEL_MAX = SCHEMA_BOUNDS.UpdateProviderRequest.label.maxLength;

export type ProviderCardDraft = {
  apiKey: string;
  baseUrl: string;
  models: string;
  expanded: boolean;
  testing: boolean;
  refreshing: boolean;
  savingEndpoint: boolean;
  savingConcurrency: boolean;
  savingModels: boolean;
  savingSecretTrust: boolean;
  testMessage?: string;
  refreshFailure?: ProviderRefreshFailure;
};

type ProviderRefreshFailure = {
  title: string;
  message: string;
  suggestedAction?: string;
};

/** Preserves structured error copy. */

export function refreshFailureCopy(err: unknown): ProviderRefreshFailure {
  if (err instanceof LycaonApiError) {
    const fallback = CLIENT_NOTICES.model_catalog_refresh_failed;
    return {
      title: err.title?.trim() || fallback.title,
      message: err.message.trim() || fallback.message,
      suggestedAction: err.suggestedAction?.trim() || undefined,
    };
  }
  return { ...CLIENT_NOTICES.model_catalog_refresh_failed };
}

export type NewProviderForm = {
  kind: string;
  label: string;
  baseUrl: string;
  models: string;
  apiKey: string;
  requireApiKey: boolean;
  busy: boolean;
  error?: string;
};

export function emptyCardUI(): ProviderCardDraft {
  return {
    apiKey: "",
    baseUrl: "",
    models: "",
    expanded: false,
    testing: false,
    refreshing: false,
    savingEndpoint: false,
    savingConcurrency: false,
    savingModels: false,
    savingSecretTrust: false,
  };
}

export function emptyForm(): NewProviderForm {
  return {
    kind: "",
    label: "",
    baseUrl: "",
    models: "",
    apiKey: "",
    requireApiKey: false,
    busy: false,
    error: undefined,
  };
}

const ENDPOINT_STYLES = {
  url: true,
  region: true,
  derived: true,
} as const satisfies Record<ProviderEndpointStyle, true>;

export const ENDPOINT_STYLE_UNKNOWN = "unknown" as const;

/** The host omits the catalog default `url`; a style this version does not know stays unknown. */
export function endpointStyle(value: string | undefined): ProviderEndpointStyle | "unknown" {
  if (!value) return "url";
  return Object.hasOwn(ENDPOINT_STYLES, value) ? value as ProviderEndpointStyle : "unknown";
}

/** Only URL and region styles take a typed endpoint. */
export function endpointEditable(style: ProviderEndpointStyle | "unknown"): style is "url" | "region" {
  return style === PROVIDER_ENDPOINT_STYLE.URL || style === PROVIDER_ENDPOINT_STYLE.REGION;
}

/** The endpoint style a person types a value for; undefined for derived and unknown styles. */
export function editableEndpointStyle(value: string | undefined): "url" | "region" | undefined {
  const style = endpointStyle(value);
  return endpointEditable(style) ? style : undefined;
}

export function endpointLabel(style: "url" | "region"): string {
  return style === "region"
    ? MODELS_SETTINGS_COPY.providerRegionLabel
    : MODELS_SETTINGS_COPY.providerBaseUrlLabel;
}

export function formatConfiguredModels(provider: ProviderMeta): string {
  return (provider.configured_models ?? [])
    .map((model) =>
      model.priced_as ? `${model.id}=${model.priced_as}` : model.id,
    )
    .join("\n");
}

export function parseConfiguredModels(
  raw: string,
): NonNullable<UpdateProviderRequest["models"]> {
  const seen = new Set<string>();
  const models: NonNullable<UpdateProviderRequest["models"]> = [];
  for (const token of raw.split(/[\n,]/)) {
    const [idPart, pricedAsPart] = token.split("=", 2);
    const id = idPart?.trim() ?? "";
    if (!id || seen.has(id)) continue;
    seen.add(id);
    const pricedAs = pricedAsPart?.trim();
    models.push({ id, ...(pricedAs ? { priced_as: pricedAs } : {}) });
  }
  return models;
}

/** Resolves key visibility from kind and authentication mode. */

export function formShowsApiKeyField(
  tmpl: ProviderKindTemplate | undefined,
  requireApiKey: boolean,
): boolean {
  if (kindOffersCredentialChoice(tmpl)) return requireApiKey;
  if (kindIsAmbientOnly(tmpl)) return false;
  return tmpl?.api_key_optional === true || (tmpl?.requires_api_key ?? false);
}

/** Copy for a provider whose tool-call support is not `supported`. */

export function toolCallStateCopy(provider: ProviderMeta): string {
  if (providerToolCallSupport(provider) === "unsupported") {
    return MODELS_SETTINGS_COPY.noToolCallsWarning;
  }
  if (provider.models.length === 0) {
    const discovery = provider.discovery_status;
    if (discovery === "ok") return MODELS_SETTINGS_COPY.toolCallsUnknownFilteredModels;
    if (discovery === "empty") return MODELS_SETTINGS_COPY.toolCallsUnknownEmptyModels;
  }
  return provider.models.length === 0
    ? MODELS_SETTINGS_COPY.toolCallsUnknownNoModels
    : MODELS_SETTINGS_COPY.toolCallsUnknownNoEvidence;
}

/** Copy for a provider whose context window is not reported. */
export function contextWindowStateCopy(_provider: ProviderMeta): string {
  return MODELS_SETTINGS_COPY.contextWindowUnknown;
}

/** Only an explicit URL supplies an endpoint host. */

export function secretScreenTrustEndpointNote(
  provider: ProviderMeta,
): string | undefined {
  if (endpointStyle(provider.endpoint_style) !== PROVIDER_ENDPOINT_STYLE.URL) return undefined;
  return providerEndpointIsLoopback(provider.base_url)
    ? MODELS_SETTINGS_COPY.secretScreenTrustLoopbackNote
    : MODELS_SETTINGS_COPY.secretScreenTrustRemoteNote;
}

export function providerFeedStatusHints(provider: ProviderMeta): string[] {
  const hints: string[] = [...providerObservedStatusHints(provider)];
  const catalog = providerCatalogStatusHint(provider);
  if (catalog) hints.push(catalog);
  const discovery = providerDiscoveryStatusHint(provider);
  if (discovery) hints.push(discovery);
  return hints;
}

export function flattenGroupedProviders(
  grouped: ReturnType<typeof groupProvidersByKind>,
): ProviderMeta[] {
  return grouped.flatMap((group) => group.providers);
}

export function filterProviderKindGroups(
  groups: ReturnType<typeof providerKindTemplateGroups>,
  query: string,
): ReturnType<typeof providerKindTemplateGroups> {
  const q = query.trim().toLowerCase();
  if (!q) return groups;
  return groups
    .map((group) => ({
      ...group,
      templates: group.templates.filter(
        (t) =>
          t.label.toLowerCase().includes(q) ||
          t.kind.toLowerCase().includes(q),
      ),
    }))
    .filter((group) => group.templates.length > 0);
}
