import { createEffect, createSignal } from "solid-js";
import type { McpProvider } from "../../../api/types.ts";
import type { AppNotice } from "../../../notices/notice-model.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";
import { createMountedGuard, reportSettingsWriteError } from "../settings-write-error.ts";

type McpSignInOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "live" | "providerWriter" | "reloadProviders" | "catchNotice" | "setOperationError">;

const OAUTH_POLL_MS = 1500;

export function createMcpSignIn({ currentClient, projectId, live,
  providerWriter, reloadProviders, catchNotice, setOperationError }: McpSignInOptions) {
  const isMounted = createMountedGuard();
  const [oauthBusyId, setOauthBusyId] = createSignal<string | undefined>();
  const [oauthPending, setOauthPending] = createSignal<
    { id: string; state: string } | undefined
  >();
  const [oauthCode, setOauthCode] = createSignal("");
  const [oauthError, setOauthError] = createSignal<AppNotice | undefined>();
  // Code entry remains available when loopback does not complete.
  const [oauthManual, setOauthManual] = createSignal(false);
  const startSignIn = async (provider: McpProvider) => {
    const startClient = currentClient();
    setOauthBusyId(provider.id);
    setOauthError(undefined);
    setOauthManual(false);
    try {
      const started = await startClient.startMcpOAuth(provider.id);
      setOauthPending({ id: provider.id, state: started.state });
      setOauthCode("");
      if (typeof window !== "undefined" && started.authorize_url) {
        window.open(started.authorize_url, "_blank", "noopener,noreferrer");
      }
    } catch (err) {
      const notice = catchNotice(err);
      reportSettingsWriteError({
        setting: `MCP sign-in (${provider.id})`,
        message: notice.message,
        error: err,
        isVisible: () => isMounted() && currentClient() === startClient,
        cancelled: currentClient() !== startClient,
        showInline: () => setOperationError(notice),
      });
    } finally {
      if (isMounted()) setOauthBusyId(undefined);
    }
  };

  const cancelSignIn = async () => {
    const pending = oauthPending();
    if (!pending || oauthBusyId()) return;
    const startClient = currentClient();
    setOauthBusyId(pending.id);
    setOauthError(undefined);
    try {
      await startClient.cancelMcpOAuth(pending.id, { state: pending.state });
      if (oauthPending() === pending) {
        setOauthPending(undefined);
        setOauthCode("");
        setOauthManual(false);
      }
    } catch (err) {
      const notice = catchNotice(err);
      reportSettingsWriteError({
        setting: `MCP sign-in cancellation (${pending.id})`,
        message: notice.message,
        error: err,
        isVisible: () => isMounted() && currentClient() === startClient,
        cancelled: currentClient() !== startClient,
        showInline: () => setOauthError(notice),
      });
    } finally {
      if (isMounted()) setOauthBusyId(undefined);
    }
  };

  const completeSignIn = async () => {
    const setProviders = providerWriter();
    const pending = oauthPending();
    if (!pending) return;
    const startClient = currentClient();
    setOauthBusyId(pending.id);
    setOauthError(undefined);
    try {
      const updated = await startClient.completeMcpOAuth(pending.id, {
        code: oauthCode().trim(),
        state: pending.state,
      });
      setProviders((prev) =>
        prev.map((s) => (s.id === updated.id ? updated : s)),
      );
      setOauthPending(undefined);
      setOauthCode("");
    } catch (err) {
      const notice = catchNotice(err);
      reportSettingsWriteError({
        setting: `MCP sign-in completion (${pending.id})`,
        message: notice.message,
        error: err,
        isVisible: () => isMounted() && currentClient() === startClient,
        cancelled: currentClient() !== startClient,
        showInline: () => setOauthError(notice),
      });
    } finally {
      if (isMounted()) setOauthBusyId(undefined);
    }
  };

  const signOut = async (provider: McpProvider) => {
    const startClient = currentClient();
    setOauthBusyId(provider.id);
    setOperationError(undefined);
    try {
      await startClient.revokeMcpOAuth(provider.id);
      await reloadProviders().catch(() => undefined);
    } catch (err) {
      const notice = catchNotice(err);
      reportSettingsWriteError({
        setting: `MCP sign-out (${provider.id})`,
        message: notice.message,
        error: err,
        isVisible: () => isMounted() && currentClient() === startClient,
        cancelled: currentClient() !== startClient,
        showInline: () => setOperationError(notice),
      });
    } finally {
      if (isMounted()) setOauthBusyId(undefined);
    }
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
