import { createEffect, createSignal, onCleanup } from "solid-js";
import type { McpCheckRow, McpProvider, UpdateMcpProviderRequest } from "../../../api/types.ts";
import { noticeFromInput, type AppNotice } from "../../../notices/notice-model.ts";
import { APP_SCOPE } from "../../../notices/notice-scope.ts";
import { catalogProviders, providersForScope } from "../../../settings/mcp/mcp-provider-model.ts";
import { MCP_SETTINGS_COPY } from "../../../settings/mcp/mcp-settings-copy.ts";

import { confirmDestructive } from "../../../platform/interaction/confirm-dialog.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";
import { APPROVAL_FIELD_SOURCE } from "../../../api/vocab.generated.ts";
import { createSettingsWriter } from "../settings-write-error.ts";

export const projectDeviceManaged = (provider: McpProvider) =>
(provider.transport === "stdio" ||
  Boolean(provider.token_present) ||
  Boolean(provider.headers_present));

type McpProviderActionsOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "providers" | "providerWriter" | "beginProviderMutation" | "reloadProviders" | "catchNotice" | "setOperationError">;

export function createMcpProviderActions({ currentClient, projectId, providers, providerWriter, beginProviderMutation, reloadProviders, catchNotice, setOperationError }: McpProviderActionsOptions) {
  const writer = createSettingsWriter({
    client: currentClient,
    projectId,
    formatError: (err) => catchNotice(err).message,
    showInline: (message, err, phase) =>
      setOperationError(
        phase === "write"
          ? catchNotice(err)
          : noticeFromInput({ severity: "error", title: message, message }, APP_SCOPE),
      ),
  });
  const [checkRows, setCheckRows] = createSignal<McpCheckRow[] | undefined>();
  const [checkRunning, setCheckRunning] = createSignal(false);
  const [checkError, setCheckError] = createSignal<AppNotice | undefined>();
  const [togglingId, setTogglingId] = createSignal<string | undefined>();
  const [busyOverride, setBusyOverride] = createSignal(false);
  const [projectOverrideDraft, setProjectOverrideDraft] = createSignal<
    boolean | undefined
  >();
  let overrideGeneration = 0;
  let togglingToken = 0;
  const projectOverridePersisted = () =>
    providers().some((s) => s.source === APPROVAL_FIELD_SOURCE.OVERRIDE);

  const projectOverrideEnabled = () =>
    projectOverrideDraft() ?? projectOverridePersisted();

  const observeOverride = () => {
    createEffect(
      () => [projectOverrideDraft(), projectOverridePersisted()] as const,
      ([draft, persisted]) => {
        if (draft !== undefined && draft === persisted) setProjectOverrideDraft(undefined);
      },
    );
    createEffect(
      () => [currentClient(), projectId()] as const,
      () => {
        overrideGeneration += 1;
        setProjectOverrideDraft(undefined);
        setBusyOverride(false);
      },
    );
    onCleanup(() => {
      overrideGeneration += 1;
    });
  };

  const applyProviderUpdate = async (
    provider: McpProvider,
    body: UpdateMcpProviderRequest,
  ) => {
    const setProviders = providerWriter();
    const startClient = currentClient();
    const startProjectId = projectId();
    const slot = beginProviderMutation(startProjectId, provider.id);
    const myToggleToken = ++togglingToken;
    setTogglingId(provider.id);
    setOperationError(undefined);
    let applied: McpProvider | undefined;
    await writer.run({
      setting: `MCP provider (${provider.id})`,
      write: async ({ client: c, projectId: pId }) => {
        const updated = await c.updateMcpProvider(
          provider.id,
          body,
          typeof pId === "string" ? pId : undefined,
        );
        if (slot.markApplied()) {
          setProviders((prev) =>
            prev.map((s) => (s.id === updated.id ? updated : s)),
          );
          applied = updated;
        }
        return updated;
      },
      onFinally: () => {
        if (togglingToken === myToggleToken) {
          setTogglingId(undefined);
        }
        slot.finish(startClient, setProviders);
      },
    });
    return applied;
  };

  const toggleEnabled = async (provider: McpProvider, enabled: boolean) => {
    await applyProviderUpdate(provider, { enabled });
  };

  const toggleAlwaysLoad = async (provider: McpProvider, always: boolean) => {
    await applyProviderUpdate(provider, {
      tool_loading: always ? "always" : "auto",
    });
  };

  const applyProjectOverride = async (enabled: boolean) => {
    if (enabled === projectOverrideEnabled()) return;
    const generation = ++overrideGeneration;
    setProjectOverrideDraft(enabled);
    setBusyOverride(true);
    setOperationError(undefined);
    let mutated = false;
    await writer.run({
      setting: "MCP project override",
      isSuperseded: () =>
        writer.isMounted() && overrideGeneration !== generation,
      isVisible: () => writer.isMounted() && overrideGeneration === generation,
      write: async ({ client: startClient, projectId: startProjectId, isCurrent }) => {
        const list = providersForScope(catalogProviders(providers()), true);
        const pId = typeof startProjectId === "string" ? startProjectId : undefined;
        if (!enabled) {
          for (const provider of list.filter((s) => s.source === APPROVAL_FIELD_SOURCE.OVERRIDE)) {
            if (!isCurrent() || overrideGeneration !== generation) return false;
            await startClient.deleteMcpProvider(provider.id, pId);
            mutated = true;
          }
        } else {
          for (const provider of list) {
            if (provider.enabled && projectDeviceManaged(provider)) continue;
            if (!isCurrent() || overrideGeneration !== generation) return false;
            await startClient.updateMcpProvider(
              provider.id,
              { enabled: provider.enabled },
              pId,
            );
            mutated = true;
          }
        }
        return true;
      },
      reload: async (completed) => {
        if (!completed || overrideGeneration !== generation) return;
        await reloadProviders();
      },
      onError: (_err, attempt) => {
        if (attempt.isCurrent() && overrideGeneration === generation) {
          setProjectOverrideDraft(undefined);
          if (mutated) {
            void reloadProviders().catch(() => undefined);
          }
        }
      },
      onFinally: (attempt) => {
        if (attempt.isCurrent() && overrideGeneration === generation) {
          setBusyOverride(false);
        }
      },
    });
  };

  let removalVersion = 0;

  const testConnection = async () => {
    const startVersion = removalVersion;
    setCheckRunning(true);
    setCheckError(undefined);
    try {
      const rows = await currentClient().checkMcpProviders(projectId());
      if (startVersion !== removalVersion) return;
      setCheckRows(rows);
      await reloadProviders();
    } catch (err) {
      if (startVersion !== removalVersion) return;
      setCheckError(catchNotice(err));
    } finally {
      setCheckRunning(false);
    }
  };

  const deleteProvider = async (provider: McpProvider) => {
    const confirmed = await confirmDestructive({
      title: MCP_SETTINGS_COPY.deleteTitle,
      message: MCP_SETTINGS_COPY.deleteConfirm,
      okLabel: MCP_SETTINGS_COPY.delete,
      cancelLabel: MCP_SETTINGS_COPY.cancel,
      destructive: true,
    });
    if (!confirmed) return;
    const setProviders = providerWriter();
    const startClient = currentClient();
    // Provider list reads that began before the removal must not show the provider again.
    const slot = beginProviderMutation(projectId(), provider.id);
    setTogglingId(provider.id);
    setOperationError(undefined);
    await writer.run({
      setting: `MCP provider removal (${provider.id})`,
      write: async ({ client: c, projectId: startProjectId }) => {
        await c.deleteMcpProvider(
          provider.id,
          typeof startProjectId === "string" ? startProjectId : undefined,
        );
        removalVersion += 1;
        if (slot.markApplied()) {
          setProviders((prev) => prev.filter((row) => row.id !== provider.id));
        }
      },
      reload: () => reloadProviders(),
      onFinally: () => {
        if (writer.isMounted()) setTogglingId(undefined);
        slot.finish(startClient, setProviders);
      },
    });
  };

  return { checkRows, setCheckRows, checkRunning, checkError, togglingId, busyOverride, projectOverrideEnabled, observeOverride, toggleEnabled, toggleAlwaysLoad, applyProjectOverride, testConnection, deleteProvider };
}
