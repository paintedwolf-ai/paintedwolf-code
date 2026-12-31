import { settingAnchor, settingLabel } from "../../../settings/settings-registry.ts";
import { For, Show, createSignal, snapshot } from "solid-js";
import { LatestOperation } from "../../../shared/latest-operation.ts";
import type { LycaonClient } from "../../../api/client.ts";
import { createSettingsWriter } from "../settings-write-error.ts";
import type {
  PricingSourceMeta,
  SettingsPricing,
  SettingsPricingResponse,
  SettingsPricingSource,
} from "../../../api/types.ts";
import { COST_SETTINGS_COPY as C } from "../../../settings/budgets/cost-settings-copy.ts";
import {
  freshnessLabel,
  hasSelectedSource,
  selectPricingSource,
  statusBadge,
  withPendingPricing,
} from "../../../settings/budgets/cost-sources-model.ts";
import type { SettingsStore } from "../../../store/settings-store.ts";
import { DenButton } from "../../primitives/DenButton.tsx";
import { DenCheckbox } from "../../primitives/DenCheckbox.tsx";
import { DenRadio } from "../../primitives/DenRadio.tsx";
import { CostIcon, SettingsEditorTitle } from "../SettingsEditorTitle.tsx";
import { chromeProps } from "../../../styling/ui-chrome.ts";
import { PRICING_SOURCE_STATUS } from "../../../api/vocab.generated.ts";

type Props = {
  client: LycaonClient;
  settingsStore: SettingsStore;
};

function metaFor(
  pricing: SettingsPricingResponse,
  src: SettingsPricingSource,
): PricingSourceMeta {
  return (
    pricing.available_sources.find((s) => s.id === src.id) ?? {
      id: src.id,
      label: src.id,
      kind: src.id,
      enabled: src.enabled,
      status: "offline",
    }
  );
}

type PricingSaveState = {
  saves: Promise<void>;
  saveOp: LatestOperation;
  pendingSaves: number;
  confirmed: SettingsPricingResponse | undefined;
  /** Errors shown by a choice and by a feed refresh; each operation clears only its own. */
  lastError: string | undefined;
  refreshError: string | undefined;
};

const pricingSaveStates = new WeakMap<SettingsStore, PricingSaveState>();

function pricingSaveStateFor(store: SettingsStore): PricingSaveState {
  let state = pricingSaveStates.get(store);
  if (!state) {
    state = {
      saves: Promise.resolve(),
      saveOp: new LatestOperation(),
      pendingSaves: 0,
      confirmed: undefined,
      lastError: undefined,
      refreshError: undefined,
    };
    pricingSaveStates.set(store, state);
  }
  return state;
}

/**
 * Settings → Cost. Main toggle plus one selected pricing feed; estimates only.
 * Choices apply immediately and save in order; the host fetches feeds in the
 * background and reports progress through `refreshing`.
 */
export function CostSourcesPanel(props: Props) {
  const writer = createSettingsWriter({
    client: () => props.client,
    surface: "stage",
    showInline: (m) => {
      pricingSaveStateFor(props.settingsStore).lastError = m;
      props.settingsStore.actions.setError(m);
    },
    formatError: (err) => (err instanceof Error ? err.message : C.saveError),
  });
  const [refreshingId, setRefreshingId] = createSignal<string | undefined>();
  const [needsSource, setNeedsSource] = createSignal(false);

  const pricing = () => props.settingsStore.state.pricing;

  const clearOwnError = (saveState: PricingSaveState, owner: "lastError" | "refreshError") => {
    if (
      saveState[owner] !== undefined &&
      props.settingsStore.state.error === saveState[owner]
    ) {
      props.settingsStore.actions.setError(undefined);
    }
    saveState[owner] = undefined;
  };

  const save = (next: SettingsPricing) => {
    const cur = pricing();
    if (!cur) return;
    const saveState = pricingSaveStateFor(props.settingsStore);
    // The store reconciles in place, so a snapshot must not alias its objects.
    if (saveState.pendingSaves === 0) saveState.confirmed = snapshot(cur);
    saveState.pendingSaves++;
    const token = saveState.saveOp.begin();
    setNeedsSource(false);
    clearOwnError(saveState, "lastError");
    // A choice not yet saved is no host read, so it does not outdate a running refresh.
    props.settingsStore.capture().setPricing(withPendingPricing(cur, next));
    saveState.saves = saveState.saves.then(async () => {
      const answer = props.settingsStore.capture();
      await writer.run({
        setting: "Pricing source",
        isSuperseded: () => !token.isCurrent(),
        write: ({ client: c }) => c.updatePricingSettings(next),
        onSuccess: (updated) => {
          saveState.confirmed = structuredClone(updated);
          if (token.isCurrent()) {
            answer.setPricing(updated);
            clearOwnError(saveState, "lastError");
          }
        },
        rollback: () => {
          if (token.isCurrent() && saveState.confirmed) {
            answer.setPricing(saveState.confirmed);
          }
        },
        onFinally: () => {
          token.finish();
          saveState.pendingSaves--;
        },
      });
    });
  };

  const onMainChange = (target: HTMLInputElement) => {
    const cur = pricing();
    if (!cur) return;
    const enabled = target.checked;
    if (enabled && !hasSelectedSource(cur.sources)) {
      setNeedsSource(true);
      target.checked = false;
      return;
    }
    save({ cost_tracking_enabled: enabled, sources: cur.sources });
  };

  const onSelect = (id: string) => {
    const cur = pricing();
    if (!cur) return;
    save({
      cost_tracking_enabled: cur.cost_tracking_enabled,
      sources: selectPricingSource(cur.sources, id),
    });
  };

  const onRefresh = async (id: string) => {
    const saveState = pricingSaveStateFor(props.settingsStore);
    const withMeta = (base: SettingsPricingResponse, meta: PricingSourceMeta) => ({
      ...base,
      available_sources: base.available_sources.map((s) => (s.id === id ? meta : s)),
    });
    setRefreshingId(id);
    clearOwnError(saveState, "refreshError");
    // Refreshes and choices answer with the same source rows, so they run in one order.
    saveState.saves = saveState.saves.then(async () => {
      const answer = props.settingsStore.capture();
      await writer.run({
        setting: "Pricing source refresh",
        write: ({ client: c }) => c.refreshPricingSource(id),
        showInline: (m) => {
          saveState.refreshError = m;
          props.settingsStore.actions.setError(m);
        },
        onSuccess: (meta) => {
          // A later choice that fails goes back to the confirmed state; keep the new row there too.
          if (saveState.confirmed) saveState.confirmed = withMeta(saveState.confirmed, meta);
          const cur = pricing();
          if (cur) answer.setPricing(withMeta(snapshot(cur), meta));
        },
        onFinally: () => {
          setRefreshingId((cur) => (cur === id ? undefined : cur));
        },
      });
    });
    await saveState.saves;
  };

  return (
    <div class="den-settings-editor" data-testid="cost-sources">
      <SettingsEditorTitle icon={<CostIcon />}>{C.title}</SettingsEditorTitle>

      <p class="den-settings-hint" data-testid="cost-sources-intro">
        {C.intro}
      </p>

      <Show when={pricing()}>
        {(cfg) => {
          const trackingOn = () => cfg().cost_tracking_enabled;
          return (
            <>
              <div class="den-settings-prefs-band">
                <div
                  class="den-settings-pref-row"
                  data-testid="cost-tracking-main-row"
                  {...settingAnchor("cost-tracking")}
                >
                  <div class="den-settings-pref-copy">
                    <span class="den-settings-pref-label">{settingLabel("cost-tracking")}</span>
                    <p class="den-settings-hint">{C.mainHint}</p>
                  </div>
                  <DenCheckbox
                    checked={trackingOn()}
                    data-testid="cost-tracking-toggle"
                    onChange={(e) => onMainChange(e.currentTarget)}
                  >
                    <span class="sr-only">{settingLabel("cost-tracking")}</span>
                  </DenCheckbox>
                </div>

                <Show when={needsSource()}>
                  <p
                    class="den-settings-warn"
                    data-testid="cost-tracking-needs-source"
                    role="status"
                  >
                    {C.needsSource}
                  </p>
                </Show>

                <Show when={!trackingOn()}>
                  <p
                    class="den-settings-hint"
                    data-testid="cost-tracking-off-hint"
                  >
                    {C.mainOffSourcesHint}
                  </p>
                </Show>
              </div>

              <h3
                id="cost-sources-heading"
                class="den-settings-pref-group-title"
                {...chromeProps()}
              >
                {C.sourcesHeading}
              </h3>
              <p class="den-settings-hint">{C.sourcesHint}</p>

              <div
                class={["den-settings-pref-list", { "den-cost-sources--idle": !trackingOn() }]}
                role="radiogroup"
                aria-labelledby="cost-sources-heading"
                data-testid="cost-sources-list"
              >
                {/* Rows key on id: saves replace source objects, and a rebuilt radio loses focus. */}
                <For each={cfg().sources.map((s) => s.id)}>
                  {(id) => {
                    const src = () =>
                      cfg().sources.find((s) => s.id === id) ?? { id, enabled: false };
                    const meta = () => metaFor(cfg(), src());
                    const badge = () => statusBadge(meta());
                    const fetching = () =>
                      meta().refreshing === true || refreshingId() === id;
                    const hint = () =>
                      fetching() && meta().status === PRICING_SOURCE_STATUS.OFFLINE
                        ? C.fetching
                        : C.statusHint[badge().tone];
                    return (
                      <div
                        class={["den-settings-pref-row den-cost-source-card", {
                          "den-cost-source-card--idle": !trackingOn(),
                        }]}
                        data-testid={`cost-source-card-${id}`}
                      >
                        <div class="den-settings-pref-copy">
                          <div class="den-settings-pref-label-row">
                            <DenRadio
                              name="cost-pricing-source"
                              value={id}
                              checked={src().enabled}
                              data-testid={`cost-source-select-${id}`}
                              onChange={() => onSelect(id)}
                            >
                              <span class="den-settings-pref-label">
                                {meta().label || id}
                              </span>
                            </DenRadio>
                            <span
                              class="den-settings-pref-badge"
                              data-tone={badge().tone}
                              data-testid={`cost-source-status-${id}`}
                            >
                              {badge().label}
                            </span>
                          </div>
                          <p
                            class="den-settings-hint"
                            data-testid={`cost-source-hint-${id}`}
                          >
                            {hint()} {C.freshnessPrefix}:{" "}
                            {freshnessLabel(meta())}
                          </p>
                        </div>
                        <Show when={src().enabled}>
                          <div class="den-settings-pref-control">
                            <div class="den-cost-source-actions">
                              <DenButton
                                variant="secondary"
                                compact
                                disabled={!trackingOn() || fetching()}
                                data-testid={`cost-source-refresh-${id}`}
                                onClick={() => void onRefresh(id)}
                              >
                                {fetching() ? C.refreshing : C.refresh}
                              </DenButton>
                            </div>
                          </div>
                        </Show>
                      </div>
                    );
                  }}
                </For>
              </div>
            </>
          );
        }}
      </Show>
    </div>
  );
}
