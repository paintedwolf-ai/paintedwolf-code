import { localModelWaitingForMemory } from "../../../settings/providers/local-generation-model.ts";
import { Show, createEffect, createMemo, createSignal, onCleanup } from "solid-js";
import type { SettingsClient } from "../../../api/http-capabilities/settings.ts";
import type { LocalGenerationStatus, LocalModelSelectionRequest, ProviderMeta } from "../../../api/types.ts";
import { isLocalRuntimeStateUsable } from "../../../api/vocab-groups.generated.ts";
import { hostSharesDevice } from "../../../platform/connection/host-identity.ts";
import { ShowLatest } from "../../primitives/ShowLatest.tsx";
import { DenButton } from "../../primitives/DenButton.tsx";
import { LocalModelChoices } from "./LocalModelChoices.tsx";
import { LocalModelTransfer } from "./LocalModelTransfer.tsx";
import { OfflineModelImport } from "./OfflineModelImport.tsx";
import { createSettingsWriter } from "../settings-write-error.ts";
import { formatModelBytes } from "./model-size.ts";
import { LOCAL_MODEL_SELECTION_STATE, LOCAL_RUNTIME_STATE } from "../../../api/vocab.generated.ts";

type Props = {
  client: SettingsClient;
  provider: ProviderMeta;
  onRefresh: () => Promise<void>;
  onContinue?: () => void;
  onPostpone?: () => void;
};

function usable(status?: LocalGenerationStatus) {
  return isLocalRuntimeStateUsable(status?.state);
}

export function LocalModelSelector(props: Props) {
  const [snapshot, setSnapshot] = createSignal<LocalGenerationStatus>();
  const [choice, setChoice] = createSignal<string>();
  const [working, setWorking] = createSignal(false);
  const [error, setError] = createSignal("");
  const [readError, setReadError] = createSignal("");
  const [retry, setRetry] = createSignal<LocalModelSelectionRequest>();
  let pending: LocalModelSelectionRequest | undefined;
  let version = 0;
  let alive = true;
  onCleanup(() => { alive = false; version++; });

  const status = () => snapshot() ?? props.provider.local_runtime;
  const tiers = () => status()?.available_models ?? [];
  const suggested = () => {
    const recommended = tiers().find(t => t.eligible && t.recommended);
    if (props.onContinue && !recommended?.download_available) {
      return tiers().find(t => t.eligible && t.download_available)?.id ?? "";
    }
    return recommended?.id ?? "";
  };
  const optedOut = () => status()?.selection_state === LOCAL_MODEL_SELECTION_STATE.OPTED_OUT || status()?.state === LOCAL_RUNTIME_STATE.OPTED_OUT;
  const selected = () => choice() ?? status()?.selected_model
    ?? (optedOut() ? "" : suggested());
  const tier = () => tiers().find(t => t.id === selected());
  const seedTier = () => status()?.seed_available ? tiers().find(t => t.id === status()?.seed_model) : undefined;
  const transfer = () => status()?.state === LOCAL_RUNTIME_STATE.DOWNLOADING ? status() : undefined;
  const installed = () => !!selected() && selected() === status()?.selected_model;
  const current = () => installed() && usable(status());
  const problem = () => error() || readError();
  const retryImport = () => !!(retry()?.bundle_path || retry()?.packaged_seed);
  const canApply = () => {
    if (working() || (installed() && localModelWaitingForMemory(status()))) return false;
    if (retryImport()) return !!tier()?.eligible;
    if (current() || (!selected() && optedOut())) return !!props.onContinue;
    return !selected() || (tier()?.eligible && tier()?.download_available);
  };
  const applyLabel = () => {
    if (installed() && localModelWaitingForMemory(status())) return "Waiting for memory";
    if (retryImport()) return "Retry import";
    if (current()) return props.onContinue ? "Continue with installed model" : "Installed";
    if (selected()) {
      if (!tier()?.download_available) return "Download unavailable";
      const size = tier()?.download_bytes;
      const action = retry() ? "Retry download" : "Download";
      return action + (size ? ` ${formatModelBytes(size)}` : "") + (props.onContinue ? " and continue" : "");
    }
    if (status()?.selected_model) return "Remove local model";
    return props.onContinue ? "Continue without a local model" : "Use no local model";
  };

  const choose = (id: string) => { setChoice(id); setError(""); setRetry(undefined); };

  const accept = async (next: LocalGenerationStatus, ticket: number) => {
    if (!alive || version !== ticket) return;
    const waiting = localModelWaitingForMemory(next);
    const wasWaiting = localModelWaitingForMemory(status());
    setSnapshot(next);
    setReadError("");
    if (next.state === LOCAL_RUNTIME_STATE.DOWNLOADING) return;
    setWorking(false);
    if (waiting && wasWaiting) return;
    const request = waiting ? undefined : pending;
    if (!waiting) pending = undefined;
    if (request) {
      if (next.selected_model === request.model && usable(next)) {
        setRetry(undefined);
        setChoice(undefined);
        setError("");
        props.onContinue?.();
      } else {
        setRetry(request);
        setError(next.detail || "Installation did not finish. Try again.");
      }
    }
    try {
      await props.onRefresh();
      if (!alive || version !== ticket) return;
      const refreshed = props.provider.local_runtime;
      if (refreshed?.state === next.state && refreshed.selected_model === next.selected_model) setSnapshot(undefined);
    } catch (err) {
      if (alive && version === ticket) setReadError(err instanceof Error ? err.message : String(err));
    }
  };

  createEffect(() => [status(), props.onContinue] as const, ([currentStatus, onContinue]) => {
    const waiting = localModelWaitingForMemory(currentStatus);
    if (currentStatus?.state !== LOCAL_RUNTIME_STATE.DOWNLOADING && !(waiting && (onContinue || pending))) return;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout>;
    const interval = waiting ? 5000 : 750;
    let delay = interval;
    const poll = async () => {
      const ticket = version;
      try {
        const next = await props.client.getLocalModelStatus(props.provider.id);
        if (!stopped && ticket === version && !working()) {
          delay = interval;
          await accept(next, ticket);
        }
      } catch (err) {
        if (!stopped && ticket === version) {
          delay = Math.min(delay * 2, 15_000);
          setReadError(err instanceof Error ? err.message : String(err));
        }
      }
      if (!stopped) timer = setTimeout(() => void poll(), delay);
    };
    timer = setTimeout(() => void poll(), interval);
    return () => { stopped = true; clearTimeout(timer); };
  });

  const currentClient = createMemo(() => props.client);
  const writer = createSettingsWriter({
    client: currentClient,
    showInline: setError,
  });

  const run = async (action: "apply" | "import" | "seed" | "cancel", path?: string) => {
    if (working() || !alive) return;
    const seed = seedTier();
    if (action === "seed" && !seed?.eligible) return;
    const model = action === "seed" && seed ? seed.id : selected();
    const ticket = ++version;
    setWorking(true);
    setError("");
    const needsRefresh = action !== "cancel" && !model && !(action === "apply" && (current() || optedOut()));
    await writer.run({
      setting: "Local model",
      isSuperseded: () => version !== ticket,
      write: async ({ client }) => {
        if (action === "cancel") {
          const interrupted = localModelWaitingForMemory(status()) ? undefined : pending;
          const next = await client.cancelLocalModelTransfer(props.provider.id);
          pending = undefined;
          if (next.state !== LOCAL_RUNTIME_STATE.DOWNLOADING) {
            setRetry(interrupted);
            setChoice(interrupted?.model);
          }
          await accept(next, ticket);
          return;
        }
        if (action === "apply" && (current() || (!model && optedOut()))) {
          props.onContinue?.();
          return;
        }
        if (!model) {
          await client.deleteLocalModel(props.provider.id);
          if (alive) props.onContinue?.();
          return;
        }
        pending = action === "seed" ? { model, packaged_seed: true }
          : action === "import" ? { model, bundle_path: path } : retry() ?? { model };
        choose(model);
        await accept(await client.selectLocalModel(props.provider.id, pending), ticket);
        if (alive && version === ticket) setWorking(false);
      },
      ...(needsRefresh ? { reload: () => props.onRefresh() } : {}),
      onError: () => {
        if (alive && action !== "cancel" && pending) {
          setRetry(pending);
          pending = undefined;
        }
      },
      onFinally: () => {
        if (alive && version === ticket) setWorking(false);
      },
    });
  };

  return (
    <div class="onboarding-gate__card--stack">
      <ShowLatest when={transfer()} fallback={
        <>
          <LocalModelChoices tiers={tiers()} selected={selected()} installed={status()?.selected_model} memoryKind={status()?.memory_kind} busy={working()} onChoose={choose} />
          <Show when={status()?.selected_model && !installed()}>
            <p class="den-settings-hint">{selected() ? "Switching replaces your installed local model." : "Continuing removes your installed local model."}</p>
          </Show>
          <Show when={tier()?.eligible && hostSharesDevice()}>
            <OfflineModelImport busy={working()} onImport={path => run("import", path)} onFailure={setError} />
          </Show>
          <div class="den-settings-provider-actions">
            <Show when={seedTier()} keyed>{seed => (
              <DenButton variant="secondary" disabled={working() || !seed.eligible}
                onClick={() => void run("seed")}>Install packaged {seed.display_name}</DenButton>
            )}</Show>
            <DenButton variant="primary" disabled={!canApply()} onClick={() => void run("apply")}>{applyLabel()}</DenButton>
          </div>
        </>
      }>{active =>
        <LocalModelTransfer status={active()} busy={working()} onCancel={() => void run("cancel")} />
      }</ShowLatest>
      <Show when={problem()}><p role="alert" class="den-settings-warn">{problem()}</p></Show>
      <Show when={props.onContinue && localModelWaitingForMemory(status())}>
        <p class="den-settings-hint" role="status">The installed model will load when enough memory is available.</p>
        <DenButton variant="secondary" disabled={working()} onClick={() => void run("cancel")}>Cancel load</DenButton>
      </Show>
      <Show when={props.onPostpone && (problem() || transfer() || working() || localModelWaitingForMemory(status()))}>
        <DenButton variant="secondary" onClick={() => props.onPostpone?.()}>Finish model setup later</DenButton>
      </Show>
    </div>
  );
}
