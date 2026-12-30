import { createEffect, createSignal, onCleanup } from "solid-js";
import type { McpCheckRow, McpProvider, UpdateMcpProviderRequest } from "../../../api/types.ts";
import type { AppNotice } from "../../../notices/notice-model.ts";
import { catalogProviders, providersForScope } from "../../../settings/mcp/mcp-provider-model.ts";
import { MCP_SETTINGS_COPY } from "../../../settings/mcp/mcp-settings-copy.ts";

import { confirmDestructive } from "../../../platform/interaction/confirm-dialog.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";
import { APPROVAL_FIELD_SOURCE } from "../../../api/vocab.generated.ts";
import { createMountedGuard, reportSettingsWriteError } from "../settings-write-error.ts";

export const projectDeviceManaged = (provider: McpProvider) =>
(provider.transport === "stdio" ||
  Boolean(provider.token_present) ||
  Boolean(provider.headers_present));

type McpProviderActionsOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "providers" | "providerWriter" | "beginProviderMutation" | "reloadProviders" | "catchNotice" | "setOperationError">;

export function createMcpProviderActions({ currentClient, projectId, providers, providerWriter, beginProviderMutation, reloadProviders, catchNotice, setOperationError }: McpProviderActionsOptions) {
  const isMounted = createMountedGuard();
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
    const sameScope = () =>
      currentClient() === startClient && projectId() === startProjectId;
    const myToggleToken = ++togglingToken;
    setTogglingId(provider.id);
    setOperationError(undefined);
    try {
      const updated = await startClient.updateMcpProvider(
        provider.id,
        body,
        startProjectId,
      );
      if (!slot.markApplied()) return undefined;
      setProviders((prev) =>
        prev.map((s) => (s.id === updated.id ? updated : s)),
      );
      return updated;
    } catch (err) {
      const notice = catchNotice(err);
      reportSettingsWriteError({
        setting: `MCP provider (${provider.id})`,
        message: notice.message,
        error: err,
        isVisible: () => isMounted() && sameScope(),
        cancelled: currentClient() !== startClient,
        showInline: () => setOperationError(notice),
      });
      return undefined;
    } finally {
      if (togglingToken === myToggleToken) {
        setTogglingId(undefined);
      }
      slot.finish(startClient, setProviders);
    }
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
    const startClient = currentClient();
    const startProjectId = projectId();
    const stillOwned = () =>
      overrideGeneration === generation &&
      currentClient() === startClient &&
      projectId() === startProjectId;
    setProjectOverrideDraft(enabled);
    setBusyOverride(true);
    setOperationError(undefined);
    let mutated = false;
    try {
      const list = providersForScope(catalogProviders(providers()), true);
      if (!enabled) {
        for (const provider of list.filter((s) => s.source === APPROVAL_FIELD_SOURCE.OVERRIDE)) {
          if (!stillOwned()) return;
          await startClient.deleteMcpProvider(
            provider.id,
            startProjectId,
          );
          mutated = true;
        }
      } else {
        for (const provider of list) {
          if (provider.enabled && projectDeviceManaged(provider)) continue;
          if (!stillOwned()) return;
          await startClient.updateMcpProvider(
            provider.id,
            { enabled: provider.enabled },
            startProjectId,
          );
          mutated = true;
        }
      }
      if (!stillOwned()) return;
      await reloadProviders().catch(() => undefined);
    } catch (err) {
      const notice = catchNotice(err);
      if (stillOwned()) {
        setProjectOverrideDraft(undefined);
        if (mutated) {
          try {
            if (stillOwned()) await reloadProviders();
          } catch {
            // Keep the primary override mutation error visible if reconciliation reload also fails.
          }
        }
      }
      reportSettingsWriteError({
        setting: "MCP project override",
        message: notice.message,
        error: err,
        isVisible: () => isMounted() && stillOwned(),
        superseded: isMounted() && overrideGeneration !== generation && currentClient() === startClient && projectId() === startProjectId,
        cancelled: currentClient() !== startClient,
        showInline: () => setOperationError(notice),
      });
    } finally {
      if (stillOwned()) setBusyOverride(false);
    }
  };

  const testConnection = async () => {
    setCheckRunning(true);
    setCheckError(undefined);
    try {
      const rows = await currentClient().checkMcpProviders(projectId());
      setCheckRows(rows);
      await reloadProviders();
    } catch (err) {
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
    const startClient = currentClient();
    const startProjectId = projectId();
    setTogglingId(provider.id);
    setOperationError(undefined);
    try {
      await startClient.deleteMcpProvider(provider.id, startProjectId);
      await reloadProviders().catch(() => undefined);
    } catch (err) {
      const notice = catchNotice(err);
      reportSettingsWriteError({
        setting: `MCP provider removal (${provider.id})`,
        message: notice.message,
        error: err,
        isVisible: () => isMounted() && currentClient() === startClient && projectId() === startProjectId,
        cancelled: currentClient() !== startClient,
        showInline: () => setOperationError(notice),
      });
    } finally {
      if (isMounted()) setTogglingId(undefined);
    }
  };

  return { checkRows, setCheckRows, checkRunning, checkError, togglingId, busyOverride, projectOverrideEnabled, observeOverride, toggleEnabled, toggleAlwaysLoad, applyProjectOverride, testConnection, deleteProvider };
}
