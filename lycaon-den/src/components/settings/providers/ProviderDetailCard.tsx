import { For, Show, type Accessor } from "solid-js";
import type { JSX } from "@solidjs/web";
import type { ProviderKindTemplate, ProviderMeta } from "../../../api/types.ts";
import { providerEndpointError } from "../../../settings/providers/cloudflare-endpoint.ts";
import {
  providerDiscoveryFailure,
  providerContextWindowState,
  providerDisplayName,
  providerIsReady,
  providerShowsApiKeyControls,
  providerStatusLabel,
  providerToolCallSupport,
} from "../../../settings/providers/models-editor-model.ts";
import { MODELS_SETTINGS_COPY } from "../../../settings/providers/models-settings-copy.ts";
import {
  ambientAuthCopy,
  kindOffersCredentialChoice,
  templateForProvider,
} from "../../../settings/providers/provider-credential-modes.ts";
import { InlineRenameInput } from "../../inline-rename/InlineRenameInput.tsx";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenField } from "../../primitives/DenField.tsx";
import { DenInput } from "../../primitives/DenInput.tsx";
import { DenNumberInput } from "../../primitives/DenNumberInput.tsx";
import { DenRadio } from "../../primitives/DenRadio.tsx";
import { ProviderSecretTrust } from "./ProviderSecretTrust.tsx";
import { CloudflareAccountField } from "./CloudflareAccountField.tsx";
import {
  ENDPOINT_STYLE_UNKNOWN,
  PROVIDER_LABEL_MAX,
  contextWindowStateCopy,
  endpointLabel,
  editableEndpointStyle,
  endpointStyle,
  providerFeedStatusHints,
  toolCallStateCopy,
  type ProviderCardDraft,
} from "./provider-form-model.ts";
import { PROVIDER_ENDPOINT_STYLE, THINKING_CAPABILITY_STATE } from "../../../api/vocab.generated.ts";

export type ProviderDetailCardProps = {
  provider: Accessor<ProviderMeta>;
  kinds: () => readonly ProviderKindTemplate[];
  renaming: () => boolean;
  setRenaming: (renaming: boolean) => void;
  card: (id: string) => ProviderCardDraft;
  patchCard: (id: string, patch: Partial<ProviderCardDraft>) => void;
  onRenameLabel: (provider: ProviderMeta, next: string) => void;
  onRemoveProvider: (provider: ProviderMeta) => void;
  onSaveConcurrency: (provider: ProviderMeta, limit: number | null) => void;
  onSaveEndpoint: (provider: ProviderMeta) => void;
  onSaveModels: (provider: ProviderMeta) => void;
  onSetCredentialMode: (provider: ProviderMeta, requireApiKey: boolean) => void;
  onSaveCredential: (provider: ProviderMeta) => void;
  onClearCredential: (provider: ProviderMeta) => void;
  onSetSecretScreenTrust: (provider: ProviderMeta, trusted: boolean) => void;
  onToggleModelList: (provider: ProviderMeta) => void;
  onTestProvider: (provider: ProviderMeta) => void;
  onRefreshModels: (provider: ProviderMeta) => void;
  renderDiscoveryFailure: (providerId: string, failure: NonNullable<ReturnType<typeof providerDiscoveryFailure>>) => JSX.Element;
  renderEndpointError: (providerId: string, error: string) => JSX.Element;
  renderRefreshFailure: (
    provider: ProviderMeta,
    failure: NonNullable<ProviderCardDraft["refreshFailure"]>,
  ) => JSX.Element;
};

export function ProviderDetailCard(props: ProviderDetailCardProps) {
  const provider = () => props.provider();
  const template = () => templateForProvider(provider(), props.kinds());

  // The live accessor updates fields without remounting the card.
  return (
    <article
      class="den-settings-provider-card"
      data-testid={`provider-card-${provider().id}`}
    >
      <header class="den-settings-provider-head">
        <div class="den-settings-provider-title">
          <Show
            when={!props.renaming()}
            fallback={
              <InlineRenameInput
                class="den-settings-provider-rename-input"
                testId="provider-rename-input"
                initialValue={providerDisplayName(provider())}
                maxLength={PROVIDER_LABEL_MAX}
                ariaLabel={MODELS_SETTINGS_COPY.renameDisplayName}
                onCommit={(next) => {
                  props.setRenaming(false);
                  props.onRenameLabel(provider(), next);
                }}
                onCancel={() => props.setRenaming(false)}
              />
            }
          >
            <button
              type="button"
              class="den-settings-provider-rename-trigger"
              data-testid="provider-rename-trigger"
              aria-label={MODELS_SETTINGS_COPY.renameDisplayName}
              data-tip={MODELS_SETTINGS_COPY.renameDisplayName}
              onClick={() => props.setRenaming(true)}
            >
              {providerDisplayName(provider())}
            </button>
          </Show>
          <code
            class="den-settings-provider-id"
            data-testid={`provider-id-${provider().id}`}
          >
            {provider().id}
          </code>
        </div>
        <span
          class="den-settings-provider-status"
          data-configured={String(providerIsReady(provider()))}
        >
          {providerStatusLabel(provider())}
        </span>
        <DenButton
          variant="link"
          class="den-settings-provider-remove"
          data-testid={`provider-remove-${provider().id}`}
          onClick={() => props.onRemoveProvider(provider())}
        >
          {MODELS_SETTINGS_COPY.removeProvider}
        </DenButton>
      </header>
      <p class="den-settings-provider-label-hint">
        {MODELS_SETTINGS_COPY.providerLabelRenameHint}
      </p>

      <Show when={providerFeedStatusHints(provider()).length > 0}>
        <p
          class="den-settings-hint"
          data-testid={`provider-feed-status-${provider().id}`}
        >
          {providerFeedStatusHints(provider()).join(" · ")}
        </p>
      </Show>

      <Show when={provider().usage_quota}>
        {(quota) => (
          <p
            class="den-settings-hint"
            data-testid={`provider-usage-quota-${provider().id}`}
          >
            {MODELS_SETTINGS_COPY.usageQuota(
              quota().used,
              quota().limit,
              quota().unit,
            )}
            <Show when={(quota().overage_nano_usd ?? 0) > 0}>
              {" "}
              ({MODELS_SETTINGS_COPY.usageQuotaOverage((quota().overage_nano_usd ?? 0) / 1e9)})
            </Show>
          </p>
        )}
      </Show>

      <Show when={providerDiscoveryFailure(provider())} keyed>
        {(failure) => <>{props.renderDiscoveryFailure(provider().id, failure)}</>}
      </Show>

      <Show when={providerToolCallSupport(provider()) !== THINKING_CAPABILITY_STATE.SUPPORTED}>
        <p
          class={["den-settings-hint", {
            "den-settings-warn":
              providerToolCallSupport(provider()) === THINKING_CAPABILITY_STATE.UNSUPPORTED,
          }]}
          data-testid={`provider-tool-calls-${provider().id}`}
          data-tool-calls={providerToolCallSupport(provider())}
        >
          {toolCallStateCopy(provider())}
        </p>
      </Show>

      <form class="den-settings-actions" onSubmit={(event) => {
        event.preventDefault();
        const value = new FormData(event.currentTarget).get("concurrency");
        props.onSaveConcurrency(provider(), value === "" ? null : Number(value));
      }}>
        <label>Concurrent model requests
          <DenNumberInput name="concurrency" min="1" step="1"
            value={provider().max_concurrent_requests ?? ""} placeholder="Provider default" />
        </label>
        <button type="submit" disabled={props.card(provider().id).savingConcurrency}>Save</button>
      </form>

      <Show when={providerContextWindowState(provider()) === "unknown"}>
        <p class="den-settings-hint" data-testid={`provider-context-window-${provider().id}`} data-context-window="unknown">{contextWindowStateCopy(provider())}</p>
      </Show>

      <Show when={endpointStyle(provider().endpoint_style) === ENDPOINT_STYLE_UNKNOWN}>
        <p class="den-settings-hint">{MODELS_SETTINGS_COPY.providerEndpointUnknownHint}</p>
      </Show>
      <Show when={editableEndpointStyle(provider().endpoint_style)} keyed>
        {(style) => <>
        <Show when={template()?.requires_account_id}>
          <CloudflareAccountField
            baseUrl={props.card(provider().id).baseUrl}
            testId={`provider-account-id-${provider().id}`}
            onInput={(baseUrl) => props.patchCard(provider().id, { baseUrl })}
          />
        </Show>
        <DenField label={endpointLabel(style)}>
          <DenInput
            type="text"
            autocomplete="off"
            data-testid={`provider-endpoint-${provider().id}`}
            aria-invalid={!!providerEndpointError(template()?.requires_account_id, props.card(provider().id).baseUrl)}
            aria-describedby={
              providerEndpointError(template()?.requires_account_id, props.card(provider().id).baseUrl)
                ? `provider-endpoint-error-${provider().id}`
                : undefined
            }
            placeholder={
              endpointStyle(provider().endpoint_style) === PROVIDER_ENDPOINT_STYLE.REGION
                ? "us-east-1"
                : (provider().base_url ?? "https://…")
            }
            value={props.card(provider().id).baseUrl}
            onInput={(e) =>
              props.patchCard(provider().id, { baseUrl: e.currentTarget.value })
            }
          />
        </DenField>
        <Show when={providerEndpointError(template()?.requires_account_id, props.card(provider().id).baseUrl)}>
          {(error) => <>{props.renderEndpointError(provider().id, error())}</>}
        </Show>
        <div class="den-settings-provider-actions">
          <DenButton
            variant="secondary"
            data-testid={`provider-save-endpoint-${provider().id}`}
            disabled={
              props.card(provider().id).savingEndpoint ||
              !!providerEndpointError(template()?.requires_account_id, props.card(provider().id).baseUrl) ||
              !props.card(provider().id).baseUrl.trim()
            }
            onClick={() => props.onSaveEndpoint(provider())}
          >
            {MODELS_SETTINGS_COPY.saveEndpoint}
          </DenButton>
        </div>
        </>}
      </Show>
      <Show when={endpointStyle(provider().endpoint_style) === PROVIDER_ENDPOINT_STYLE.DERIVED}>
        <p class="den-settings-hint">
          {MODELS_SETTINGS_COPY.providerDerivedEndpointHint}
        </p>
      </Show>
      <Show when={template()?.requires_deployments}>
        <DenField label={MODELS_SETTINGS_COPY.providerDeploymentsLabel}>
          <DenInput
            type="text"
            autocomplete="off"
            data-testid={`provider-models-${provider().id}`}
            placeholder={MODELS_SETTINGS_COPY.providerDeploymentsPlaceholder}
            value={props.card(provider().id).models}
            onInput={(e) =>
              props.patchCard(provider().id, { models: e.currentTarget.value })
            }
          />
        </DenField>
        <p class="den-settings-hint">
          {MODELS_SETTINGS_COPY.providerDeploymentsHint}
        </p>
        <div class="den-settings-provider-actions">
          <DenButton
            variant="secondary"
            data-testid={`provider-save-models-${provider().id}`}
            disabled={props.card(provider().id).savingModels}
            onClick={() => props.onSaveModels(provider())}
          >
            {MODELS_SETTINGS_COPY.saveDeployments}
          </DenButton>
        </div>
      </Show>

      <Show
        when={kindOffersCredentialChoice(template())}
      >
        <DenField label={MODELS_SETTINGS_COPY.providerCredentialLabel}>
          <div
            class="den-settings-credential-modes"
            role="radiogroup"
            aria-label={MODELS_SETTINGS_COPY.providerCredentialLabel}
            data-testid={`provider-credential-mode-${provider().id}`}
          >
            <DenRadio
              name={`provider-credential-mode-${provider().id}`}
              data-testid={`provider-credential-mode-api-key-${provider().id}`}
              checked={provider().requires_api_key}
              onChange={() => props.onSetCredentialMode(provider(), true)}
            >
              {MODELS_SETTINGS_COPY.providerApiKeyLabel}
            </DenRadio>
            <DenRadio
              name={`provider-credential-mode-${provider().id}`}
              data-testid={`provider-credential-mode-ambient-${provider().id}`}
              checked={!provider().requires_api_key}
              onChange={() => props.onSetCredentialMode(provider(), false)}
            >
              {ambientAuthCopy(provider().ambient_auth)?.label ?? ""}
            </DenRadio>
          </div>
        </DenField>
      </Show>
      <Show
        when={
          !provider().requires_api_key &&
          ambientAuthCopy(provider().ambient_auth)
        }
      >
        {(copy) => (
          <p
            class="den-settings-hint"
            data-testid={`provider-ambient-hint-${provider().id}`}
            data-ambient-resolved={String(
              provider().credential_source === "ambient"
            )}
          >
            {copy().detail}{" "}
            {provider().credential_source === "ambient"
              ? MODELS_SETTINGS_COPY.ambientCredentialsActive
              : MODELS_SETTINGS_COPY.ambientCredentialsMissing}
          </p>
        )}
      </Show>

      <Show when={providerShowsApiKeyControls(provider(), template())}>
        <DenField
          label={
            <span class="den-settings-provider-key-label">
              <span>{MODELS_SETTINGS_COPY.providerApiKeyLabel}</span>
              <span
                class={["den-settings-provider-status", {
                  "den-settings-warn":
                    provider().credential_source === "none" &&
                    provider().requires_api_key,
                }]}
                data-configured={String(
                  provider().credential_source !== "none"
                )}
                data-source={provider().credential_source}
                data-testid={`provider-key-status-${provider().id}`}
              >
                {provider().credential_source === "stored"
                  ? MODELS_SETTINGS_COPY.apiKeyStoredStatus
                  : MODELS_SETTINGS_COPY.apiKeyMissingStatus}
              </span>
            </span>
          }
        >
          <DenInput
            type="password"
            autocomplete="off"
            class="den-settings-api-key-input"
            data-testid={`provider-api-key-${provider().id}`}
            data-credential={
              provider().credential_present ? "stored" : "missing"
            }
            data-required={
              provider().requires_api_key ? "true" : "false"
            }
            placeholder={
              provider().credential_present
                ? MODELS_SETTINGS_COPY.providerApiKeyPlaceholderStored
                : MODELS_SETTINGS_COPY.providerApiKeyPlaceholder
            }
            value={props.card(provider().id).apiKey}
            onInput={(e) =>
              props.patchCard(provider().id, {
                apiKey: e.currentTarget.value,
              })
            }
          />
        </DenField>
        <div class="den-settings-provider-actions">
          <DenButton
            variant="secondary"
            data-testid={`provider-save-key-${provider().id}`}
            onClick={() => props.onSaveCredential(provider())}
          >
            {MODELS_SETTINGS_COPY.saveApiKey}
          </DenButton>
          <Show when={provider().credential_present}>
            <DenButton
              variant="secondary"
              data-testid={`provider-clear-key-${provider().id}`}
              onClick={() => props.onClearCredential(provider())}
            >
              {MODELS_SETTINGS_COPY.clearApiKey}
            </DenButton>
          </Show>
        </div>
      </Show>

      <ProviderSecretTrust
        provider={provider}
        saving={() => props.card(provider().id).savingSecretTrust}
        onChange={props.onSetSecretScreenTrust}
      />

      <Show when={provider().models.length > 0}>
        <p class="den-settings-hint">
          {provider().models.length} model
          {provider().models.length === 1 ? "" : "s"}
          {" · "}
          <DenButton
            variant="link"
            data-testid={`provider-toggle-models-${provider().id}`}
            onClick={() => props.onToggleModelList(provider())}
          >
            {props.card(provider().id).expanded ? "Hide list" : "Show list"}
          </DenButton>
        </p>
        <Show when={props.card(provider().id).expanded}>
          <ul class="den-settings-provider-models" data-testid={`provider-model-list-${provider().id}`}>
            <For each={provider().models}>{model => <li><code>{model.id}</code><p class="den-settings-hint">{model.eligibility.coordinator.reason}</p></li>}</For>
          </ul>
        </Show>
      </Show>

      <Show when={provider().configured}>
        <p class="den-settings-hint" data-testid={`provider-test-scope-${provider().id}`}>
          {MODELS_SETTINGS_COPY.testConnectionScopeHint}
          <Show when={template()?.requires_account_id}>
            {" "}{MODELS_SETTINGS_COPY.cloudflareModelAccessHint}
          </Show>
        </p>
        <div class="den-settings-provider-actions">
          <DenButton
            variant="secondary"
            data-testid={`provider-test-${provider().id}`}
            disabled={props.card(provider().id).testing}
            onClick={() => props.onTestProvider(provider())}
          >
            {props.card(provider().id).testing
              ? MODELS_SETTINGS_COPY.testingConnection
              : MODELS_SETTINGS_COPY.testConnection}
          </DenButton>
          <DenButton
            variant="secondary"
            data-testid={`provider-refresh-${provider().id}`}
            disabled={props.card(provider().id).refreshing}
            onClick={() => props.onRefreshModels(provider())}
          >
            {props.card(provider().id).refreshing
              ? MODELS_SETTINGS_COPY.refreshingModels
              : MODELS_SETTINGS_COPY.refreshModels}
          </DenButton>
        </div>
        <Show when={props.card(provider().id).testMessage}>
          <p
            class="den-settings-hint"
            data-testid={`provider-test-result-${provider().id}`}
          >
            {props.card(provider().id).testMessage}
          </p>
        </Show>
        {/* Keep refresh errors below the retained model list. */}
        <Show when={props.card(provider().id).refreshFailure} keyed>
          {(failure) => <>{props.renderRefreshFailure(provider(), failure)}</>}
        </Show>
      </Show>
    </article>
  );
}
