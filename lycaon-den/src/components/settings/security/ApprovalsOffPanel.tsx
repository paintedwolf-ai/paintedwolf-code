import { For, Show, createEffect, createSignal } from "solid-js";
import type { LycaonClient } from "../../../api/client.ts";
import { NEVER_ASK_COPY } from "../../../settings/security/approvals-settings-copy.ts";
import { createMountedGuard, reportSettingsWriteError } from "../settings-write-error.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenCheckbox } from "../../primitives/DenCheckbox.tsx";
import { settingAnchor, settingLabel } from "../../../settings/settings-registry.ts";

type Props = {
  client: LycaonClient | null | undefined;
};

export function ApprovalsOffPanel(props: Props) {
  // Unread until the host answers; neither state is shown before then.
  const [neverAsk, setNeverAsk] = createSignal<boolean>();
  const [confirming, setConfirming] = createSignal(false);
  const [acknowledged, setAcknowledged] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal<string | undefined>();

  const [verified, setVerified] = createSignal(false);
  const unavailable = "Approval settings are unavailable. Refresh before changing this setting.";
  let generation = 0;
  const reload = async () => {
    const request = ++generation;
    setVerified(false);
    setConfirming(false);
    setAcknowledged(false);
    const c = props.client;
    if (!c) return;
    try {
      const cfg = await c.getApprovalsSettings();
      if (request !== generation) return;
      setNeverAsk(cfg.never_ask);
      setVerified(true);
      setError(undefined);
    } catch {
      if (request !== generation) return;
      setError(unavailable);
    }
  };

  createEffect(() => props.client, () => { void reload(); });
  const isMounted = createMountedGuard();

  const apply = async (next: boolean) => {
    const c = props.client;
    if (!c || !verified() || busy()) return;
    setBusy(true);
    setError(undefined);
    try {
      const request = generation;
      try {
        const current = await c.getApprovalsSettings();
        if (generation !== request) return;
        setNeverAsk(current.never_ask);
      } catch (err) {
        if (generation === request && isMounted()) setVerified(false);
        reportSettingsWriteError({
          setting: "Approvals off",
          message: unavailable,
          error: err,
          isVisible: () => isMounted() && generation === request,
          cancelled: props.client !== c,
          showInline: setError,
        });
        return;
      }
      const cfg = await c.updateApprovalsSettings({ never_ask: next });
      if (generation !== request) return;
      setNeverAsk(cfg.never_ask);
      setConfirming(false);
      setAcknowledged(false);
    } catch (err) {
      const msg = err instanceof Error ? err.message : NEVER_ASK_COPY.saveError;
      reportSettingsWriteError({
        setting: "Approvals off",
        message: msg,
        error: err,
        isVisible: isMounted,
        cancelled: props.client !== c,
        showInline: setError,
      });
    } finally {
      if (isMounted()) setBusy(false);
    }
  };

  return (
    <section
      class="den-settings-section"
      data-testid="approvals-off-panel"
      {...settingAnchor("never-ask")}
    >
      <h3 class="den-settings-subhead">{settingLabel("never-ask")}</h3>

      <Show when={neverAsk() !== true}>
        <p class="den-settings-hint">{NEVER_ASK_COPY.hint}</p>

        <Show
          when={confirming()}
          fallback={
            <div class="den-settings-actions">
              <DenButton
                variant="secondary"
                disabled={busy() || !verified()}
                data-testid="approvals-off-start"
                onClick={() => setConfirming(true)}
              >
                {NEVER_ASK_COPY.label}
              </DenButton>
            </div>
          }
        >
          <div
            class="den-settings-subsection"
            data-testid="approvals-off-confirm"
          >
            <p class="den-settings-warn">{NEVER_ASK_COPY.dangerTitle}</p>
            <For each={NEVER_ASK_COPY.dangerBody}>
              {(line) => <p class="den-settings-hint">{line}</p>}
            </For>

            <DenCheckbox
              checked={acknowledged()}
              disabled={busy() || !verified()}
              data-testid="approvals-off-acknowledge"
              onChange={(e) => setAcknowledged(e.currentTarget.checked)}
            >
              {NEVER_ASK_COPY.acknowledgeLabel}
            </DenCheckbox>

            <div class="den-settings-actions">
              <DenButton
                variant="danger"
                disabled={!acknowledged() || busy() || !verified()}
                data-testid="approvals-off-confirm-button"
                onClick={() => void apply(true)}
              >
                {NEVER_ASK_COPY.confirm}
              </DenButton>
              <DenButton
                variant="secondary"
                disabled={busy() || !verified()}
                data-testid="approvals-off-cancel"
                onClick={() => {
                  setConfirming(false);
                  setAcknowledged(false);
                }}
              >
                {NEVER_ASK_COPY.cancel}
              </DenButton>
            </div>
          </div>
        </Show>
      </Show>

      <Show when={neverAsk() === true}>
        <div
          class="den-settings-subsection"
          data-testid="approvals-off-active"
        >
          <p class="den-settings-warn">{NEVER_ASK_COPY.enabledNotice}</p>
          <div class="den-settings-actions">
            <DenButton
              variant="primary"
              disabled={busy() || !verified()}
              data-testid="approvals-off-restore"
              onClick={() => void apply(false)}
            >
              {NEVER_ASK_COPY.turnBackOn}
            </DenButton>
          </div>
        </div>
      </Show>

      <Show when={error()}>
        <p
          class="den-settings-warn"
          role="alert"
          data-testid="approvals-off-error"
        >
          {error()}
          <Show when={!verified()}><DenButton variant="secondary" onClick={() => void reload()}>Refresh</DenButton></Show>
        </p>
      </Show>
    </section>
  );
}
