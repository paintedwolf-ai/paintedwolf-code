import { createEffect, createSignal } from "solid-js";
import type { McpProvider, McpSignIn } from "../../../api/types.ts";
import { MCP_SIGN_IN_OUTCOME } from "../../../api/vocab.generated.ts";
import { noticeFromCopy, type AppNotice } from "../../../notices/notice-model.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";

type McpSignInOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "live" | "providers" | "providerWriter" | "reloadProviders" | "catchNotice" | "noticeScope" | "setOperationError">;

/** Whether the dialog goes on waiting, closes, or says how the attempt ended. */
function signInStep(attempt: string, signIn: McpSignIn | undefined): "wait" | "close" | "tell" {
  // Another window began a newer attempt, or the engine restarted without this one.
  if (signIn?.attempt_id !== attempt) return "close";
  switch (signIn.outcome) {
    case MCP_SIGN_IN_OUTCOME.WAITING:
      return "wait";
    case MCP_SIGN_IN_OUTCOME.SIGNED_IN:
    case MCP_SIGN_IN_OUTCOME.CANCELED:
      return "close";
    case MCP_SIGN_IN_OUTCOME.DECLINED:
    case MCP_SIGN_IN_OUTCOME.FAILED:
    case MCP_SIGN_IN_OUTCOME.NOT_REDEEMED:
    case MCP_SIGN_IN_OUTCOME.EXPIRED:
      return "tell";
  }
}

export const OAUTH_POLL_MS = 1500;

export function createMcpSignIn({ currentClient, projectId, live,
  providers, providerWriter, reloadProviders, catchNotice, noticeScope, setOperationError }: McpSignInOptions) {
  const [oauthBusyId, setOauthBusyId] = createSignal<string | undefined>();
  const [oauthPending, setOauthPending] = createSignal<
    { id: string; state: string; attempt: string } | undefined
  >();
  const [oauthEnded, setOauthEnded] = createSignal<{ notice?: AppNotice } | undefined>();
  const [oauthCode, setOauthCode] = createSignal("");
  const [oauthError, setOauthError] = createSignal<AppNotice | undefined>();
  // Code entry remains available when loopback does not complete.
  const [oauthManual, setOauthManual] = createSignal(false);
  const closeSignIn = () => {
    setOauthPending(undefined);
    setOauthEnded(undefined);
    setOauthError(undefined);
    setOauthCode("");
    setOauthManual(false);
  };
  const startSignIn = async (provider: McpProvider) => {
    setOauthBusyId(provider.id);
    setOauthError(undefined);
    setOauthManual(false);
    try {
      const started = await currentClient().startMcpOAuth(provider.id);
      setOauthEnded(undefined);
      setOauthPending({ id: provider.id, state: started.state, attempt: started.attempt_id });
      setOauthCode("");
      if (typeof window !== "undefined" && started.authorize_url) {
        window.open(started.authorize_url, "_blank", "noopener,noreferrer");
      }
    } catch (err) {
      // A second try starts from the dialog, which covers the panel.
      if (oauthPending()) setOauthError(catchNotice(err));
      else setOperationError(catchNotice(err));
    } finally {
      setOauthBusyId(undefined);
    }
  };

  const signInAgain = async () => {
    const provider = providers().find((s) => s.id === oauthPending()?.id);
    if (provider) await startSignIn(provider);
    else closeSignIn();
  };

  const cancelSignIn = async () => {
    const pending = oauthPending();
    if (!pending || oauthBusyId()) return;
    if (oauthEnded()) {
      closeSignIn();
      return;
    }
    setOauthBusyId(pending.id);
    setOauthError(undefined);
    try {
      await currentClient().cancelMcpOAuth(pending.id, { state: pending.state });
      if (oauthPending() === pending) closeSignIn();
    } catch (err) {
      setOauthError(catchNotice(err));
    } finally {
      setOauthBusyId(undefined);
    }
  };

  const completeSignIn = async () => {
    const setProviders = providerWriter();
    const pending = oauthPending();
    if (!pending) return;
    setOauthBusyId(pending.id);
    setOauthError(undefined);
    try {
      const updated = await currentClient().completeMcpOAuth(pending.id, {
        code: oauthCode().trim(),
        state: pending.state,
      });
      setProviders((prev) =>
        prev.map((s) => (s.id === updated.id ? updated : s)),
      );
      closeSignIn();
    } catch (err) {
      setOauthError(catchNotice(err));
    } finally {
      setOauthBusyId(undefined);
    }
  };

  const signOut = async (provider: McpProvider) => {
    setOauthBusyId(provider.id);
    setOperationError(undefined);
    try {
      await currentClient().revokeMcpOAuth(provider.id);
      await reloadProviders();
    } catch (err) {
      setOperationError(catchNotice(err));
    } finally {
      setOauthBusyId(undefined);
    }
  };

  const observeSignIn = () => {
    // The host records how each attempt ended; the dialog follows its own.
    createEffect(
      () => {
        const pending = oauthPending();
        if (!live() || !pending || oauthEnded() || typeof window === "undefined") return;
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
              const signIn = list.find((s) => s.id === pending.id)?.sign_in;
              const step = signInStep(pending.attempt, signIn);
              if (step === "close") closeSignIn();
              if (step === "tell") {
                setOauthError(undefined);
                setOauthEnded({ notice: noticeFromCopy(signIn?.notice, signIn?.code, noticeScope()) });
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

  return { oauthBusyId, oauthPending, oauthCode, setOauthCode, oauthError, oauthEnded, oauthManual,
    setOauthManual, startSignIn, signInAgain, cancelSignIn, completeSignIn, signOut, observeSignIn };
}
