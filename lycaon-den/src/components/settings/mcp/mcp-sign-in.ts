import { createEffect, createSignal } from "solid-js";
import type { McpProvider } from "../../../api/types.ts";
import { noticeFromInput, type AppNotice } from "../../../notices/notice-model.ts";
import { APP_SCOPE } from "../../../notices/notice-scope.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";
import { createSettingsWriter } from "../settings-write-error.ts";

type McpSignInOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "live" | "providerWriter" | "reloadProviders" | "catchNotice" | "setOperationError">;

const OAUTH_POLL_MS = 1500;

export function createMcpSignIn({ currentClient, projectId, live,
  providerWriter, reloadProviders, catchNotice, setOperationError }: McpSignInOptions) {
  const writer = createSettingsWriter({
    client: currentClient,
    projectId,
    formatError: (err) => catchNotice(err).message,
  });
  const toNotice = (message: string, err: unknown, phase: string) =>
    phase === "write"
      ? catchNotice(err)
      : noticeFromInput({ severity: "error", title: message, message }, APP_SCOPE);
  const [oauthBusyId, setOauthBusyId] = createSignal<string | undefined>();
  const [oauthPending, setOauthPending] = createSignal<
    { id: string; state: string } | undefined
  >();
  const [oauthCode, setOauthCode] = createSignal("");
  const [oauthError, setOauthError] = createSignal<AppNotice | undefined>();
  // Code entry remains available when loopback does not complete.
  const [oauthManual, setOauthManual] = createSignal(false);
  const startSignIn = async (provider: McpProvider) => {
    setOauthBusyId(provider.id);
    setOauthError(undefined);
    setOauthManual(false);
    await writer.run({
      setting: `MCP sign-in (${provider.id})`,
      write: ({ client: startClient }) => startClient.startMcpOAuth(provider.id),
      onSuccess: (started) => {
        setOauthPending({ id: provider.id, state: started.state });
        setOauthCode("");
        if (typeof window !== "undefined" && started.authorize_url) {
          window.open(started.authorize_url, "_blank", "noopener,noreferrer");
        }
      },
      showInline: (message, err, phase) => setOperationError(toNotice(message, err, phase)),
      onFinally: () => {
        if (writer.isMounted()) setOauthBusyId(undefined);
      },
    });
  };

  const cancelSignIn = async () => {
    const pending = oauthPending();
    if (!pending || oauthBusyId()) return;
    setOauthBusyId(pending.id);
    setOauthError(undefined);
    await writer.run({
      setting: `MCP sign-in cancellation (${pending.id})`,
      write: ({ client: startClient }) =>
        startClient.cancelMcpOAuth(pending.id, { state: pending.state }),
      onSuccess: () => {
        if (oauthPending() === pending) {
          setOauthPending(undefined);
          setOauthCode("");
          setOauthManual(false);
        }
      },
      showInline: (message, err, phase) => setOauthError(toNotice(message, err, phase)),
      onFinally: () => {
        if (writer.isMounted()) setOauthBusyId(undefined);
      },
    });
  };

  const completeSignIn = async () => {
    const setProviders = providerWriter();
    const pending = oauthPending();
    if (!pending) return;
    setOauthBusyId(pending.id);
    setOauthError(undefined);
    await writer.run({
      setting: `MCP sign-in completion (${pending.id})`,
      write: ({ client: startClient }) =>
        startClient.completeMcpOAuth(pending.id, {
          code: oauthCode().trim(),
          state: pending.state,
        }),
      onSuccess: (updated) => {
        setProviders((prev) =>
          prev.map((s) => (s.id === updated.id ? updated : s)),
        );
        setOauthPending(undefined);
        setOauthCode("");
      },
      showInline: (message, err, phase) => setOauthError(toNotice(message, err, phase)),
      onFinally: () => {
        if (writer.isMounted()) setOauthBusyId(undefined);
      },
    });
  };

  const signOut = async (provider: McpProvider) => {
    setOauthBusyId(provider.id);
    setOperationError(undefined);
    await writer.run({
      setting: `MCP sign-out (${provider.id})`,
      write: ({ client: startClient }) => startClient.revokeMcpOAuth(provider.id),
      reload: () => reloadProviders(),
      showInline: (message, err, phase) => setOperationError(toNotice(message, err, phase)),
      onFinally: () => {
        if (writer.isMounted()) setOauthBusyId(undefined);
      },
    });
  };

  const observeSignIn = () => {
    // Close the dialog when the host reports a completed sign-in.
    createEffect(
      () => {
        const pending = oauthPending();
        if (!live() || !pending || typeof window === "undefined") return;
        return [pending, currentClient(), projectId(), providerWriter()] as const;
      },
      (active) => {
        if (!active) return;
        const [pending, client, pid, setProviders] = active;
        let stopped = false;
        const timer = window.setInterval(() => {
          void (async () => {
            if (stopped) return;
            try {
              const list = await client.listMcpProviders(pid);
              if (stopped) return;
              setProviders(list);
              if (list.some((s) => s.id === pending.id && s.signed_in)) {
                setOauthPending(undefined);
                setOauthCode("");
                setOauthManual(false);
              }
            } catch {
              // Retry transient poll failures.
            }
          })();
        }, OAUTH_POLL_MS);
        return () => {
          stopped = true;
          window.clearInterval(timer);
        };
      },
    );
  };

  return { oauthBusyId, oauthPending, oauthCode, setOauthCode, oauthError, oauthManual,
    setOauthManual, startSignIn, cancelSignIn, completeSignIn, signOut, observeSignIn };
}
