import { createEffect, createSignal, createStore, onCleanup } from "solid-js";
import type { ProviderMeta } from "../../../api/types.ts";
import { nextNumberedProviderLabel, uniqueProviderId } from "../../../settings/providers/models-editor-model.ts";
import { kindOffersCredentialChoice } from "../../../settings/providers/provider-credential-modes.ts";
import { MODELS_SETTINGS_COPY } from "../../../settings/providers/models-settings-copy.ts";
import { providerEndpointError } from "../../../settings/providers/cloudflare-endpoint.ts";
import { type ProviderCardDraft, refreshFailureCopy, emptyCardUI, emptyForm, endpointEditable, endpointStyle, formatConfiguredModels, parseConfiguredModels } from "./provider-form-model.ts";
import type { LycaonClient } from "../../../api/client.ts";
import type { ProviderKindTemplate } from "../../../api/types.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import type { NewProviderForm } from "./provider-form-model.ts";
import { PROVIDER_ENDPOINT_STYLE } from "../../../api/vocab.generated.ts";
import { createMountedGuard, reportSettingsWriteError, useSettingsErrorVisible } from "../settings-write-error.ts";

type ProviderActionsOptions = {
  client: () => LycaonClient;
  providers: () => readonly ProviderMeta[];
  settingsStore: () => SettingsStore;
  form: () => NewProviderForm;
  setForm: (patch: Partial<NewProviderForm>) => unknown;
  kinds: () => readonly ProviderKindTemplate[];
  selectedTemplate: () => ProviderKindTemplate | undefined;
  existingIds: () => Set<string>;
  selectedId: () => string | null;
  setSelectedId: (id: string | null) => unknown;
  setShowAddForm: (visible: boolean) => unknown;
  notifyAddOpenChange: (visible: boolean) => unknown;
  removeProviderFromSettings: (id: string) => void | Promise<void>;
};

export function createProviderActions(options: ProviderActionsOptions) {
  const { client, providers, settingsStore, form, setForm, kinds, selectedTemplate, existingIds,
    selectedId, setSelectedId, setShowAddForm, notifyAddOpenChange, removeProviderFromSettings } = options;
  const cards = new Map<string, ProviderCardDraft>();
  const [publishedCards, publishCard] = createStore<Record<string, ProviderCardDraft>>({});
  const validationVersions = new Map<string, number>();
  const rowMutationVersions = new Map<string, number>();
  let catalogVersion = 0;
  let addAttempt = 0;
  let pendingAdd: {
    id: string;
    client: LycaonClient;
    kind: string;
    label: string;
    baseUrl: string;
    models: Array<{ id: string; priced_as?: string }>;
    requireApiKey: boolean;
    phase: "credential" | "reload";
    committedCredentialHash: number | null;
  } | null = null;
  const [pendingAddStep, setPendingAddStep] = createSignal<"credential" | "reload" | null>(null);
  const clearPendingAdd = () => {
    pendingAdd = null;
    setPendingAddStep(null);
  };
  const sameClient = (a: LycaonClient, b: LycaonClient) =>
    a === b ||
    (a.createProvider === b.createProvider &&
      a.replaceProviderCredential === b.replaceProviderCredential);
  const hashCredentialInput = (value: string): number => {
    let hash = 2166136261;
    for (let i = 0; i < value.length; i += 1) {
      hash ^= value.charCodeAt(i);
      hash = Math.imul(hash, 16777619);
    }
    return hash >>> 0;
  };
  const resetPendingAdd = () => {
    addAttempt += 1;
    clearPendingAdd();
  };
  const bumpRowMutation = (id: string) => {
    rowMutationVersions.set(id, (rowMutationVersions.get(id) ?? 0) + 1);
  };
  const readCard = (id: string) => {
    void publishedCards[id];
    return cards.get(id);
  };
  const card = (id: string): ProviderCardDraft => readCard(id) ?? emptyCardUI();

  const patchCard = (id: string, patch: Partial<ProviderCardDraft>) => {
    const next = { ...(cards.get(id) ?? emptyCardUI()), ...patch };
    cards.set(id, next);
    publishCard(draft => { draft[id] = next; });
  };

  const invalidateValidation = (id: string) => {
    const version = (validationVersions.get(id) ?? 0) + 1;
    validationVersions.set(id, version);
    patchCard(id, { testing: false, refreshing: false, testMessage: undefined, refreshFailure: undefined });
    return version;
  };

  const isMounted = createMountedGuard();
  const isErrorVisible = useSettingsErrorVisible(isMounted);

  const reportError = (err: unknown, setting = "Provider", startClient?: LycaonClient) => {
    const msg = err instanceof Error ? err.message : String(err);
    reportSettingsWriteError({
      setting,
      message: msg,
      error: err,
      isVisible: isErrorVisible,
      cancelled: startClient ? !sameClient(client(), startClient) : false,
      showInline: (m) => settingsStore().actions.setError(m),
    });
  };

  const refreshProviders = async (targetClient: LycaonClient = client()) => {
    const version = ++catalogVersion;
    const list = await targetClient.listProviders();
    if (version === catalogVersion && sameClient(client(), targetClient)) {
      settingsStore().actions.setProviders(list);
    }
  };

  const onKindChange = (kind: string) => {
    resetPendingAdd();
    const tmpl = kinds().find((k) => k.kind === kind);
    setForm({
      kind,
      baseUrl: tmpl?.base_url ?? "",
      models: "",
      apiKey: "",
      error: undefined,
      // Credential-choice kinds start in stored-key mode.
      requireApiKey: kindOffersCredentialChoice(tmpl),
    });
  };

  const sameModels = (
    a: ReadonlyArray<{ id: string; priced_as?: string }>,
    b: ReadonlyArray<{ id: string; priced_as?: string }>,
  ) =>
    a.length === b.length &&
    a.every((item, idx) =>
      item.id === b[idx]?.id && (item.priced_as ?? "") === (b[idx]?.priced_as ?? "")
    );

  const addProvider = async () => {
    const startClient = client();
    const attempt = addAttempt;
    const isCurrentAttempt = () => attempt === addAttempt && sameClient(client(), startClient);
    const currentForm = form();
    const kind = currentForm.kind;
    const baseUrl = currentForm.baseUrl.trim();
    const tmpl = selectedTemplate();
    const style = endpointStyle(tmpl?.endpoint_style);
    if (!tmpl || (style !== PROVIDER_ENDPOINT_STYLE.DERIVED && !(endpointEditable(style) && baseUrl))) return;
    const configuredModels = tmpl.requires_deployments
      ? parseConfiguredModels(currentForm.models)
      : [];
    if (tmpl.requires_deployments && configuredModels.length === 0) return;
    if (providerEndpointError(tmpl.requires_account_id, baseUrl)) return;
    const typedLabel = currentForm.label.trim();
    const ids = existingIds();
    const apiKey = currentForm.apiKey.trim();
    const requireApiKey =
      tmpl?.api_key_optional || kindOffersCredentialChoice(tmpl)
        ? currentForm.requireApiKey
        : (tmpl?.requires_api_key ?? false);

    if (pendingAdd && !sameClient(pendingAdd.client, startClient)) {
      clearPendingAdd();
    }

    const activePending = pendingAdd;
    if (activePending) {
      const configMatches =
        activePending.kind === kind &&
        activePending.label === typedLabel &&
        activePending.baseUrl === baseUrl &&
        activePending.requireApiKey === requireApiKey &&
        sameModels(activePending.models, configuredModels);
      if (!configMatches) {
        setForm({
          busy: false,
          error:
            activePending.phase === "reload"
              ? `Provider "${activePending.id}" is already saved; retry to finish refreshing the provider list, or close this dialog to edit its configuration.`
              : `Provider "${activePending.id}" is already created; finish saving its credential with the original configuration, or close this dialog to edit it.`,
        });
        return;
      }
      if (activePending.phase === "reload" && apiKey.length > 0) {
        const inputHash = hashCredentialInput(apiKey);
        if (inputHash !== activePending.committedCredentialHash) {
          setForm({
            busy: false,
            error: `Provider "${activePending.id}" is already saved; retry without changing the credential to finish refreshing the provider list, or close this dialog to update its credential.`,
          });
          return;
        }
      }
    }

    const resuming = activePending != null;
    let id: string;
    let label: string;
    if (resuming) {
      id = activePending.id;
      label = typedLabel || id;
    } else if (typedLabel) {
      id = uniqueProviderId(typedLabel, ids);
      label = typedLabel;
    } else {
      label = nextNumberedProviderLabel(tmpl?.label || kind, providers());
      id = uniqueProviderId(label, ids);
    }

    setForm({ busy: true, error: undefined });
    try {
      if (!resuming) {
        await startClient.createProvider({
          id,
          ...(style === PROVIDER_ENDPOINT_STYLE.DERIVED ? {} : { base_url: baseUrl }),
          kind,
          label,
          requires_api_key: requireApiKey,
          ...(tmpl?.requires_deployments ? { models: configuredModels } : {}),
        });
        if (!isCurrentAttempt()) {
          if (sameClient(client(), startClient)) {
            try {
              await refreshProviders(startClient);
            } catch {
              // Keep the abandoned attempt away from the active form.
            }
          }
          return;
        }
        const nextPhase = apiKey ? "credential" : "reload";
        pendingAdd = {
          id,
          client: startClient,
          kind,
          label: typedLabel,
          baseUrl,
          models: configuredModels.map((m) => ({ ...m })),
          requireApiKey,
          phase: nextPhase,
          committedCredentialHash: null,
        };
        setPendingAddStep(nextPhase);
      }

      if (pendingAdd && isCurrentAttempt() && pendingAdd.phase === "credential") {
        if (apiKey) {
          try {
            await startClient.replaceProviderCredential(id, apiKey);
          } catch (credErr) {
            if (sameClient(client(), startClient)) {
              try {
                await refreshProviders(startClient);
              } catch {
                // Preserve primary credential failure.
              }
            }
            const msg = credErr instanceof Error ? credErr.message : String(credErr);
            reportSettingsWriteError({
              setting: "Provider API key",
              title: "Provider created, but API key could not be saved",
              message: msg,
              error: credErr,
              isVisible: isCurrentAttempt,
              superseded: attempt !== addAttempt && isMounted(),
              cancelled: !sameClient(client(), startClient),
              showInline: (m) => setForm({ busy: false, error: m }),
            });
            return;
          }
          if (!isCurrentAttempt()) {
            if (sameClient(client(), startClient)) {
              try {
                await refreshProviders(startClient);
              } catch {
                // Keep the abandoned attempt away from the active form.
              }
            }
            return;
          }
          pendingAdd.committedCredentialHash = hashCredentialInput(apiKey);
        }
        pendingAdd.phase = "reload";
        setPendingAddStep("reload");
      }

      if (!isCurrentAttempt()) return;
      try {
        await refreshProviders(startClient);
      } catch (reloadErr) {
        if (!isCurrentAttempt()) return;
        setForm({
          busy: false,
          error: reloadErr instanceof Error ? reloadErr.message : String(reloadErr),
        });
        return;
      }

      if (!isCurrentAttempt()) return;
      clearPendingAdd();
      setForm(emptyForm());
      setShowAddForm(false);
      notifyAddOpenChange?.(false);
      setSelectedId(id);
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      reportSettingsWriteError({
        setting: "Provider",
        message: msg,
        error: err,
        isVisible: isCurrentAttempt,
        superseded: attempt !== addAttempt && isMounted(),
        cancelled: !sameClient(client(), startClient),
        showInline: (m) => setForm({ busy: false, error: m }),
      });
    }
  };

  const saveConcurrency = async (provider: ProviderMeta, limit: number | null) => {
    if (card(provider.id).savingConcurrency || (limit !== null && (!Number.isSafeInteger(limit) || limit < 1))) return;
    const startClient = client();
    patchCard(provider.id, { savingConcurrency: true });
    try {
      await startClient.updateProvider(provider.id, { max_concurrent_requests: limit });
      bumpRowMutation(provider.id);
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      reportSettingsWriteError({
        setting: "Provider concurrency limit",
        message: msg,
        error: err,
        isVisible: isMounted,
        cancelled: !sameClient(client(), startClient),
        showInline: (m) => patchCard(provider.id, { testMessage: m }),
      });
    } finally {
      patchCard(provider.id, { savingConcurrency: false });
    }
  };

  const saveEndpoint = async (provider: ProviderMeta) => {
    const baseUrl = card(provider.id).baseUrl.trim();
    if (!baseUrl) return;
    if (providerEndpointError(kinds().find((kind) => kind.kind === provider.kind)?.requires_account_id, baseUrl)) return;
    const startClient = client();
    patchCard(provider.id, { savingEndpoint: true });
    try {
      await startClient.updateProvider(provider.id, {
        base_url: baseUrl,
      });
      bumpRowMutation(provider.id);
      invalidateValidation(provider.id);
      patchCard(provider.id, { savingEndpoint: false, baseUrl });
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      patchCard(provider.id, { savingEndpoint: false });
      reportError(err, "Provider endpoint", startClient);
    }
  };

  const saveModels = async (provider: ProviderMeta) => {
    const models = parseConfiguredModels(card(provider.id).models);
    const startClient = client();
    patchCard(provider.id, { savingModels: true });
    try {
      await startClient.updateProvider(provider.id, { models });
      bumpRowMutation(provider.id);
      invalidateValidation(provider.id);
      patchCard(provider.id, { savingModels: false });
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      patchCard(provider.id, { savingModels: false });
      reportError(err, "Provider models", startClient);
    }
  };

  /** Switching modes does not delete stored credentials. */
  const setCredentialMode = async (
    provider: ProviderMeta,
    requireApiKey: boolean,
  ) => {
    if (provider.requires_api_key === requireApiKey) return;
    const startClient = client();
    try {
      await startClient.updateProvider(provider.id, {
        requires_api_key: requireApiKey,
      });
      bumpRowMutation(provider.id);
      invalidateValidation(provider.id);
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      reportError(err, "Provider credential mode", startClient);
    }
  };

  /** The host binds the decision to the destination it resolves on save. */
  const setSecretScreenTrust = async (
    provider: ProviderMeta,
    trusted: boolean,
  ) => {
    if ((provider.secret_screen_trusted ?? false) === trusted) return;
    const startClient = client();
    patchCard(provider.id, { savingSecretTrust: true });
    try {
      await startClient.updateProvider(provider.id, {
        secret_screen_trusted: trusted,
      });
      bumpRowMutation(provider.id);
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      reportError(err, "Provider secret screen trust", startClient);
    } finally {
      patchCard(provider.id, { savingSecretTrust: false });
    }
  };

  const renameLabel = async (provider: ProviderMeta, label: string) => {
    const next = label.trim();
    if (!next) return;
    const startClient = client();
    try {
      await startClient.updateProvider(provider.id, {
        label: next,
      });
      bumpRowMutation(provider.id);
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      reportError(err, "Provider label", startClient);
    }
  };

  const saveCredential = async (provider: ProviderMeta) => {
    const key = card(provider.id).apiKey.trim();
    if (!key) return;
    const startClient = client();
    try {
      await startClient.replaceProviderCredential(provider.id, key);
      bumpRowMutation(provider.id);
      invalidateValidation(provider.id);
      patchCard(provider.id, { apiKey: "" });
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      reportError(err, "Provider credential", startClient);
    }
  };

  const clearCredential = async (provider: ProviderMeta) => {
    const startClient = client();
    try {
      await startClient.deleteProviderCredential(provider.id);
      bumpRowMutation(provider.id);
      invalidateValidation(provider.id);
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      reportError(err, "Provider credential", startClient);
    }
  };

  const testProvider = async (provider: ProviderMeta) => {
    const startClient = client();
    const version = invalidateValidation(provider.id);
    const startRowVersion = rowMutationVersions.get(provider.id) ?? 0;
    patchCard(provider.id, { testing: true, testMessage: undefined });
    try {
      const res = await startClient.testProvider(provider.id);
      if (validationVersions.get(provider.id) !== version || !sameClient(client(), startClient)) return;
      patchCard(provider.id, {
        testing: false,
        testMessage: res.ok
          ? `${MODELS_SETTINGS_COPY.testConnectionPassed}${res.latency_ms != null ? ` (${res.latency_ms} ms)` : ""}`
          : res.message ?? "Test failed",
      });
      if (typeof startClient.listProviders === "function") {
        try {
          const list = await startClient.listProviders();
          if (
            validationVersions.get(provider.id) === version &&
            (rowMutationVersions.get(provider.id) ?? 0) === startRowVersion &&
            sameClient(client(), startClient)
          ) {
            const refreshed = list.providers.find((p) => p.id === provider.id);
            if (refreshed) {
              settingsStore().actions.setProviders({
                providers: providers().map((p) => (p.id === refreshed.id ? refreshed : p)),
              });
            }
          }
        } catch {
          // Preserve the primary test outcome if secondary status refresh fails.
        }
      }
    } catch (err) {
      if (validationVersions.get(provider.id) !== version || !sameClient(client(), startClient)) return;
      patchCard(provider.id, {
        testing: false,
        testMessage: err instanceof Error ? err.message : String(err),
      });
    }
  };

  const refreshModels = async (provider: ProviderMeta) => {
    const version = invalidateValidation(provider.id);
    patchCard(provider.id, {
      refreshing: true,
      testMessage: undefined,
      refreshFailure: undefined,
    });
    try {
      const updated = await client().refreshProviderModels(provider.id);
      if (validationVersions.get(provider.id) !== version) return;
      catalogVersion += 1;
      settingsStore().actions.setProviders({
        providers: providers().map((p) => (p.id === updated.id ? updated : p)),
      });
      patchCard(provider.id, {
        refreshing: false,
        testMessage: MODELS_SETTINGS_COPY.modelsFound(updated.models.length),
      });
    } catch (err) {
      if (validationVersions.get(provider.id) !== version) return;
      // Keep the last model list when refresh fails.
      patchCard(provider.id, {
        refreshing: false,
        refreshFailure: refreshFailureCopy(err),
      });
    }
  };

  const toggleModelList = async (provider: ProviderMeta) => {
    const expanded = !card(provider.id).expanded;
    patchCard(provider.id, { expanded });
    if (expanded) {
      await refreshProviders();
    }
  };

  const removeProvider = async (provider: ProviderMeta) => {
    const startClient = client();
    try {
      await removeProviderFromSettings(provider.id);
      await startClient.deleteProvider(provider.id);
      bumpRowMutation(provider.id);
      patchCard(provider.id, { expanded: false, testMessage: undefined });
      if (selectedId() === provider.id) {
        setSelectedId(null);
      }
      await refreshProviders(startClient).catch(() => undefined);
    } catch (err) {
      reportError(err, "Provider removal", startClient);
    }
  };

  const observeProviders = () => {
    createEffect(
      () => client(),
      (current) => {
        if (pendingAdd && !sameClient(pendingAdd.client, current)) {
          resetPendingAdd();
        }
      },
    );
    onCleanup(() => {
      resetPendingAdd();
    });
    createEffect(
      () => providers().map(provider => ({ provider, baseUrl: readCard(provider.id)?.baseUrl })),
      (catalog) => {
        for (const { provider, baseUrl } of catalog) {
          if (baseUrl === undefined) {
            patchCard(provider.id, {
              baseUrl: provider.base_url ?? "",
              models: formatConfiguredModels(provider),
            });
          } else if (!baseUrl.trim() && provider.base_url) {
            patchCard(provider.id, { baseUrl: provider.base_url });
          }
        }
      },
    );
  };
  return { card, patchCard, onKindChange, addProvider, pendingAddStep, resetPendingAdd, saveConcurrency, saveEndpoint, saveModels, setCredentialMode, setSecretScreenTrust, renameLabel, saveCredential, clearCredential, testProvider, refreshModels, toggleModelList, removeProvider, observeProviders };
}
