import { createSignal } from "solid-js";
import type { McpProvider } from "../../../api/types.ts";
import { noticeFromInput, type AppNotice } from "../../../notices/notice-model.ts";
import { APP_SCOPE } from "../../../notices/notice-scope.ts";
import { providerLocksCredentialWire } from "../../../settings/mcp/mcp-provider-model.ts";

import { classifyMcpHttpUrl } from "../../../settings/mcp/mcp-http-url.ts";

import { type ConnectionDraft, emptyConnectionDraft, draftFromProvider, connectionBodyFromDraft } from "./mcp-connection-draft.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";
import { createSettingsWriter } from "../settings-write-error.ts";

type McpConnectionEditorOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "projectLocal" | "providerWriter" | "beginProviderMutation" | "catchNotice" | "operationError" | "setOperationError">;

export function createMcpConnectionEditor({ currentClient, projectId, projectLocal, providerWriter, beginProviderMutation, catchNotice, operationError, setOperationError }: McpConnectionEditorOptions) {
  const writer = createSettingsWriter({
    client: currentClient,
    projectId,
    formatError: (err) => catchNotice(err).message,
  });
  const [connectionDraft, setConnectionDraftSignal] = createSignal<ConnectionDraft>(
    emptyConnectionDraft(),
  );
  const [connectionBusy, setConnectionBusy] = createSignal(false);
  const [connectionError, setConnectionError] = createSignal<
    AppNotice | undefined
  >();
  let draftEpoch = 0;
  let activeSaveEpoch: number | null = null;
  /** The panel-level notice a save left behind after its draft had changed. */
  let lateFailure: { providerId: string; notice: AppNotice } | undefined;

  const setConnectionDraft = (
    next: ConnectionDraft | ((prev: ConnectionDraft) => ConnectionDraft),
  ) => {
    draftEpoch += 1;
    setConnectionDraftSignal(next);
  };

  const resetConnectionDraft = (provider?: McpProvider) => {
    draftEpoch += 1;
    activeSaveEpoch = null;
    setConnectionBusy(false);
    setConnectionError(undefined);
    if (provider) {
      setConnectionDraftSignal(draftFromProvider(provider));
    }
  };

  const saveConnection = async (provider: McpProvider) => {
    const setProviders = providerWriter();
    const draft = connectionDraft();
    let httpURL: string | undefined;
    if (draft.transport === "http") {
      const classified = classifyMcpHttpUrl(draft.url, projectLocal());
      if (!classified.ok) {
        return;
      }
      httpURL = classified.url;
    }
    const startClient = currentClient();
    const startProjectId = projectId();
    const slot = beginProviderMutation(startProjectId, provider.id);
    const saveEpoch = draftEpoch;
    activeSaveEpoch = saveEpoch;
    setConnectionBusy(true);
    setConnectionError(undefined);
    if (lateFailure?.providerId === provider.id) {
      if (operationError() === lateFailure.notice) setOperationError(undefined);
      lateFailure = undefined;
    }
    await writer.run({
      setting: `MCP connection (${provider.id})`,
      write: ({ client: c, projectId: pId }) =>
        c.updateMcpProvider(
          provider.id,
          connectionBodyFromDraft(
            draft,
            httpURL,
            providerLocksCredentialWire(provider),
          ),
          typeof pId === "string" ? pId : undefined,
        ),
      onSuccess: (updated, attempt) => {
        if (!slot.markApplied()) return;
        setProviders((prev) =>
          prev.map((s) => (s.id === updated.id ? updated : s)),
        );
        if (attempt.isCurrent() && draftEpoch === saveEpoch) {
          setConnectionDraftSignal(draftFromProvider(updated));
        }
      },
      showInline: (message, err, phase) => {
        const notice =
          phase === "write"
            ? catchNotice(err)
            : noticeFromInput(
                { severity: "error", title: message, message },
                APP_SCOPE,
              );
        if (draftEpoch === saveEpoch) {
          setConnectionError(notice);
        } else {
          const late = { ...notice, title: `${provider.id}: ${notice.title}` };
          lateFailure = { providerId: provider.id, notice: late };
          setOperationError(late);
        }
      },
      onFinally: () => {
        if (activeSaveEpoch === saveEpoch) {
          activeSaveEpoch = null;
          setConnectionBusy(false);
        }
        slot.finish(startClient, setProviders);
      },
    });
  };

  return { connectionDraft, setConnectionDraft, resetConnectionDraft, connectionBusy, connectionError, saveConnection };
}
