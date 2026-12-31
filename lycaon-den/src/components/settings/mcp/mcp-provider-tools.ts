import { createEffect, createSignal, onCleanup, untrack } from "solid-js";
import type { McpProvider, McpToolInfo } from "../../../api/types.ts";

import { noticeFromInput } from "../../../notices/notice-model.ts";
import { APP_SCOPE } from "../../../notices/notice-scope.ts";
import { type LoadState, loadFailed, loaded, unloaded } from "../../../store/load-state.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";
import { createSettingsWriter } from "../settings-write-error.ts";

type McpProviderToolsOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "providers" | "providerWriter" | "catchNotice" | "setOperationError">;

export function createMcpProviderTools({ currentClient, projectId, providers, providerWriter, catchNotice, setOperationError }: McpProviderToolsOptions) {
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
  const [toolsOpenId, setToolsOpenId] = createSignal<string | undefined>();
  // Listing failures remain distinct from an empty tool list.
  const [toolsById, setToolsById] = createSignal<Record<string, LoadState<McpToolInfo[]>>>(
    {},
  );
  const [toolsLoadingId, setToolsLoadingId] = createSignal<string | undefined>();
  let toolsGeneration = 0;
  onCleanup(() => { toolsGeneration += 1; });
  const [resyncingId, setResyncingId] = createSignal<string | undefined>();
  const loadTools = async (provider: McpProvider) => {
    const generation = ++toolsGeneration;
    setOperationError(undefined);
    if (!provider.enabled) {
      setToolsLoadingId(undefined);
      setToolsById((prev) => ({ ...prev, [provider.id]: unloaded<McpToolInfo[]>() }));
      return;
    }
    setToolsLoadingId(provider.id);
    try {
      const tools = await currentClient().listMcpProviderTools(
        provider.id,
        projectId(),
      );
      if (generation !== toolsGeneration) return;
      setToolsById((prev) => ({ ...prev, [provider.id]: loaded(tools) }));
    } catch (err) {
      if (generation !== toolsGeneration) return;
      setToolsById((prev) => ({ ...prev, [provider.id]: loadFailed(err) }));
      setOperationError(catchNotice(err));
    } finally {
      if (generation === toolsGeneration) setToolsLoadingId(undefined);
    }
  };

  // Provider changes invalidate cached tool definitions even when reconnecting fails.
  const observeProviderTools = () => createEffect(
    () => [currentClient(), projectId(), providers()] as const,
    (next, previous) => {
      if (!previous) return;
      toolsGeneration += 1;
      setToolsById({});
      setToolsLoadingId(undefined);
      if (next[0] !== previous[0] || next[1] !== previous[1]) {
        setToolsOpenId(undefined);
        return;
      }
      const openedId = untrack(toolsOpenId);
      const opened = next[2].find((provider) => provider.id === openedId);
      if (opened) void loadTools(opened);
    },
  );

  const toggleTools = async (provider: McpProvider) => {
    if (toolsOpenId() === provider.id) {
      setToolsOpenId(undefined);
      return;
    }
    setToolsOpenId(provider.id);
    const known = toolsById()[provider.id];
    // Reopen retries a failed listing; a settled one serves from memory.
    if (known === undefined || known.state === "error") {
      await loadTools(provider);
    }
  };

  const resyncProvider = async (provider: McpProvider) => {
    const setProviders = providerWriter();
    setResyncingId(provider.id);
    setOperationError(undefined);
    await writer.run({
      setting: `MCP resync (${provider.id})`,
      write: ({ client: startClient, projectId: startProjectId }) =>
        startClient.refreshMcpProvider(
          provider.id,
          typeof startProjectId === "string" ? startProjectId : undefined,
        ),
      onSuccess: (updated) => {
        setProviders((prev) =>
          prev.map((s) => (s.id === updated.id ? updated : s)),
        );
      },
      onFinally: () => {
        if (writer.isMounted()) setResyncingId(undefined);
      },
    });
  };

  return { toolsOpenId, setToolsOpenId, toolsById, toolsLoadingId, resyncingId, observeProviderTools, toggleTools, resyncProvider };
}
