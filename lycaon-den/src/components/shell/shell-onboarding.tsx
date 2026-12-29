import { Show, createEffect, createSignal, untrack } from "solid-js";
import type { JSX } from "@solidjs/web";
import { contributionFrameReady } from "../../contributions/contribution-store.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { OnboardingGate } from "../onboarding/OnboardingGate.tsx";
import { ChromeDragSurface } from "./ChromeDragSurface.tsx";
import { ProjectLoadingStage } from "./ProjectLoadingStage.tsx";
import { type AppStore } from "../../store/app-state-model.ts";
import { type ProjectsStore } from "../../store/projects-store.ts";
import { type SettingsStore } from "../../store/settings-store.ts";
import { dismissBootFallback } from "../../platform/connection/boot-fallback.ts";
import { providerConfigGap } from "../../notices/no-provider-card.ts";
import { hasDefaultModel, isIncludedProvider, readyProviders } from "../../settings/providers/models-editor-model.ts";
import { firstRunSetupCompletedPref, localModelPromptHandled, onboardingPrefsReady } from "../../settings/system/onboarding-prefs.ts";
import { loadSettingsPanel } from "../../settings/settings-actions.ts";
import { needsOnboardingConfig, shouldShowOnboardingHardGate } from "../onboarding/onboarding-gate-model.ts";

export function createShellOnboarding(appStore: AppStore, projects: ProjectsStore, settingsStore: SettingsStore) {
  const [modelsChecked, setModelsChecked] = createSignal(false);
  // Onboarding depends on provider policy.
  const observeProviders = () => createEffect(
    () => appStore.state.sidecarStatus === "connected" ? getLycaonClient() : null,
    (client) => {
      if (!client) {
        setModelsChecked(false);
        return;
      }
      let active = true;
      void untrack(() => loadSettingsPanel(
        settingsStore,
        client,
        projects.state.projects,
        "providers",
      )).finally(() => {
        if (active && !settingsStore.panelError(client, "providers")) {
          setModelsChecked(true);
        }
      });
      return () => { active = false; };
    },
  );

  const needsConfig = () =>
    needsOnboardingConfig({
      readyProviderCount: readyProviders(settingsStore.state.providers).length,
      hasDefaultModel: hasDefaultModel(settingsStore.state.effectiveModelPolicy ?? settingsStore.state.modelPolicy),
    });

  const showOnboardingGate = () =>
    shouldShowOnboardingHardGate({
      prefsReady: onboardingPrefsReady(),
      localModelOnboardingCompleted: localModelPromptHandled(),
      firstRunSetupCompleted: firstRunSetupCompletedPref(),
      runtime: settingsStore.state.providers.find(isIncludedProvider)?.local_runtime,
    });

  const suppressShellForFirstRun = () => !onboardingPrefsReady() || showOnboardingGate();

  // Home and chat share one missing-provider condition.
  const providerGap = () =>
    providerConfigGap({
      needsConfig: needsConfig(),
      hasReadyProvider:
        readyProviders(settingsStore.state.providers).length > 0,
      sidecarConnected: appStore.state.sidecarStatus === "connected",
      modelsChecked: modelsChecked(),
      firstRunSetupCompleted: firstRunSetupCompletedPref(),
    });
  const showNoProviderBanner = () => providerGap() != null;

  const observeBootFallback = () => createEffect(
    () => showOnboardingGate() ||
      (suppressShellForFirstRun() && appStore.state.sidecarStatus === "disconnected"),
    (dismiss) => { if (dismiss) void dismissBootFallback(); },
  );

  return {
    modelsChecked, showOnboardingGate, suppressShellForFirstRun,
    providerGap, showNoProviderBanner, observeProviders, observeBootFallback
  };
}

export function ShellOnboardingGate(props: {
  appStore: AppStore;
  settingsStore: SettingsStore;
  gate: Pick<ReturnType<typeof createShellOnboarding>, "modelsChecked" | "showOnboardingGate" | "suppressShellForFirstRun">;
  children: JSX.Element;
}) {
  const { modelsChecked, showOnboardingGate, suppressShellForFirstRun } = props.gate;
  return (
    <Show
      when={!showOnboardingGate()}
      fallback={
        <Show
          when={contributionFrameReady()}
          fallback={
            <ProjectLoadingStage
              label="Painted Wolf Code"
              hint="Loading commands…"
            />
          }
        >
          <OnboardingGate
            client={
              // Client lookup is not reactive.
              props.appStore.state.sidecarStatus === "connected"
                ? getLycaonClient()
                : null
            }
            settingsStore={props.settingsStore}
            settingsChecked={modelsChecked()}
          />
        </Show>
      }
    >
    <Show
      when={!suppressShellForFirstRun()}
      fallback={
        <div
          class="onboarding-first-run-pending"
          data-testid="onboarding-first-run-pending"
          aria-busy="true"
        >
          <ChromeDragSurface class="onboarding-first-run-pending__chrome-drag" />
        </div>
      }
    >
    {props.children}
    </Show>
    </Show>
  );
}
