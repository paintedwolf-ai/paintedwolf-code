import { createEffect, createSignal, Show, type Accessor } from "solid-js";
import type { ProviderMeta } from "../../../api/types.ts";
import { localGenerationView, localModelDisplayName } from "../../../settings/providers/local-generation-model.ts";
import { providerDisplayName } from "../../../settings/providers/models-editor-model.ts";
import { MODELS_SETTINGS_COPY } from "../../../settings/providers/models-settings-copy.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { ProviderSecretTrust } from "./ProviderSecretTrust.tsx";

import { LocalModelSelector } from "./LocalModelSelector.tsx";
import type { SettingsClient } from "../../../api/http-capabilities/settings.ts";
import { LOCAL_RUNTIME_STATE } from "../../../api/vocab.generated.ts";
import { createMountedGuard, reportSettingsWriteError } from "../settings-write-error.ts";

type Props = {
  client: SettingsClient;
  onRefresh: () => Promise<void>;
  provider: Accessor<ProviderMeta>;
  busy: Accessor<boolean>;
  failure: Accessor<string | undefined>;
  savingSecretTrust: Accessor<boolean>;
  onRecover: (provider: ProviderMeta, action: "retry" | "repair") => void;
  onSetSecretScreenTrust: (provider: ProviderMeta, trusted: boolean) => void;
};

export function LocalGenerationCard(props: Props) {
  const view = () => localGenerationView(props.provider());
  const status = () => props.provider().local_runtime;
  const memoryBlocked = () => status()?.state === LOCAL_RUNTIME_STATE.INSUFFICIENT_MEMORY;
  const [canceling, setCanceling] = createSignal(false);
  const [cancelError, setCancelError] = createSignal("");
  const failure = () => cancelError() || (memoryBlocked() ? undefined : props.failure());
  const isMounted = createMountedGuard();
  const cancelLoad = async () => {
    const c = props.client;
    setCanceling(true);
    setCancelError("");
    try {
      await c.cancelLocalModelTransfer(props.provider().id);
      await props.onRefresh().catch(() => undefined);
    } catch (error) {
      const msg = error instanceof Error ? error.message : String(error);
      reportSettingsWriteError({
        setting: "Local model transfer cancellation",
        message: msg,
        error,
        isVisible: isMounted,
        cancelled: props.client !== c,
        showInline: setCancelError,
      });
    } finally {
      if (isMounted()) setCanceling(false);
    }
  };
  const detail = () => failure() || status()?.detail;
  createEffect(view, (currentView) => {
    if (!currentView.waitingForMemory && !currentView.ready) return;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      try {
        const current = status();
        const next = await props.client.getLocalModelStatus(props.provider().id);
        if (!stopped && (next.state !== current?.state || next.recovery_action !== current?.recovery_action ||
            next.revision !== current?.revision || next.context_tokens !== current?.context_tokens)) {
          await props.onRefresh();
        }
      } finally {
        if (!stopped) timer = setTimeout(() => void poll().catch(() => undefined), 5000);
      }
    };
    timer = setTimeout(() => void poll().catch(() => undefined), 5000);
    return () => { stopped = true; clearTimeout(timer); };
  });
  const recover = () => {
    const action = view().action;
    if (action === "retry" || action === "repair") props.onRecover(props.provider(), action);
  };
  return (
    <article class="den-settings-provider-card" data-testid={`provider-card-${props.provider().id}`}>
      <header class="den-settings-provider-head">
        <div class="den-settings-provider-title">
          <span class="den-settings-provider-name" data-testid={`provider-name-${props.provider().id}`}>{providerDisplayName(props.provider())}</span>
          <span class="den-activity-span-count">{MODELS_SETTINGS_COPY.includedProviderBadge}</span>
        </div>
        <span class="den-settings-provider-status" data-configured={String(view().ready)} role="status">
          {view().label}
        </span>
      </header>
      <div class="den-activity-span" data-testid={`provider-included-summary-${props.provider().id}`}>
        <div class="den-activity-span-chicklet">
          <span class="den-activity-span-chip">
            <span class="den-activity-span-name">{localModelDisplayName(props.provider(), status()?.selected_model) ?? "Local generation"}</span>
          </span>
          <span class="den-activity-span-hint">{MODELS_SETTINGS_COPY.includedProviderHint}</span>
        </div>
      </div>
      <p class="den-settings-hint">{view().detail}</p>
      <Show when={view().ready && (status()?.context_tokens ?? 0) > 0}>
        <p class="den-settings-hint" data-testid="local-model-context">
          Context window: {(status()?.context_tokens ?? 0).toLocaleString()} tokens
        </p>
      </Show>
      <Show when={view().reinstall}>
        <p class="den-settings-hint">Reinstall Painted Wolf Code to restore its local runtime.</p>
      </Show>
      <Show when={view().action === "retry" || view().action === "repair"}>
        <div class="den-settings-provider-actions">
          <DenButton variant="secondary" disabled={props.busy() || view().busy} onClick={recover}>
            {props.busy() ? "Working…" : view().actionLabel}
          </DenButton>
        </div>
      </Show>
      <Show when={view().waitingForMemory}>
        <div class="den-settings-provider-actions">
          <DenButton variant="secondary" disabled={canceling()} onClick={() => void cancelLoad()}>
            Cancel load
          </DenButton>
        </div>
      </Show>
      <Show when={failure()}>
        <p class="den-settings-warn" role="alert">The last request did not finish successfully.</p>
      </Show>
      <Show when={detail() || status()?.revision}>
        <details class="den-settings-hint">
          <summary><span class="den-disclosure-caret" aria-hidden="true" />Model details</summary>
          <Show when={status()?.revision}>{revision => <p>Version: {revision()}</p>}</Show>
          <Show when={detail()}>{message => <p>{message()}</p>}</Show>
        </details>
      </Show>
      <LocalModelSelector client={props.client} provider={props.provider()} onRefresh={props.onRefresh} />
      <ProviderSecretTrust
        provider={props.provider}
        saving={props.savingSecretTrust}
        onChange={props.onSetSecretScreenTrust}
      />
    </article>
  );
}
