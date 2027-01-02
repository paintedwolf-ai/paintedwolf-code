import { Show, createEffect, createSignal, untrack } from "solid-js";
import { cn } from "../../shared/cn.ts";
import type { LycaonClient } from "../../api/client.ts";
import { createOverlayScopeFocusTrap } from "../../platform/interaction/modal-focus-trap.ts";
import type { SettingsStore } from "../../store/settings-store.ts";
import { isIncludedProvider } from "../../settings/providers/models-editor-model.ts";
import { MODELS_SETTINGS_COPY } from "../../settings/providers/models-settings-copy.ts";
import { LocalModelSelector } from "../settings/providers/LocalModelSelector.tsx";
import { completeFirstRunSetup, completeLocalModelOnboarding, postponeLocalModelPrompt, firstRunSetupCompletedPref, localModelOnboardingCompletedPref } from "../../settings/system/onboarding-prefs.ts";
import { ChromeDragSurface } from "../shell/ChromeDragSurface.tsx";
import { soleWindowControls } from "../shell/WindowControls.tsx";
import { chromeProps } from "../../styling/ui-chrome.ts";
import { BrandLockup } from "../primitives/BrandLockup.tsx";
import { DenButton } from "../primitives/DenButton.tsx";
import { ShowLatest } from "../primitives/ShowLatest.tsx";
import { Scrollport } from "../primitives/Scrollport.tsx";
import {
  ONBOARDING_GATE_STEP_COUNT,
  onboardingEscapeTarget,
  onboardingGateStep,
  localModelSetup,
  type OnboardingGatePage,
} from "./onboarding-gate-model.ts";
import { ONBOARDING_LAYOUT_COPY } from "./onboarding-layout-copy.ts";
import { setOnboardingWelcomeDismissSink } from "./onboarding-welcome-dismiss.ts";
import { OnboardingLayoutChoices } from "./OnboardingLayoutChoices.tsx";
import { OnboardingSettingsTeachNav } from "./OnboardingSettingsTeachNav.tsx";
import { ModelSetupConnection } from "./ModelSetupConnection.tsx";
import { OnboardingStepPage } from "./OnboardingStepPage.tsx";

type Props = {
  client: LycaonClient | null;
  settingsStore: SettingsStore;
  settingsChecked: boolean;
};

export function OnboardingGate(props: Props) {
  const upgrade = untrack(firstRunSetupCompletedPref);
  const [page, setPage] = createSignal<OnboardingGatePage | "waiting">("waiting");
  const [checkedHere, setCheckedHere] = createSignal(false);
  const [includesModel, setIncludesModel] = createSignal(false);
  const [dismissing, setDismissing] = createSignal(false);
  const [dismissError, setDismissError] = createSignal<string | null>(null);
  let dismissalActive = false;
  const runDismissal = async (finish: () => Promise<void>) => {
    if (dismissalActive) return;
    dismissalActive = true;
    setDismissing(true);
    setDismissError(null);
    try {
      await finish();
    } catch (err) {
      setDismissError(
        err instanceof Error && err.message
          ? err.message
          : "Could not save setup completion.",
      );
    } finally {
      dismissalActive = false;
      setDismissing(false);
    }
  };
  const localProvider = () => props.settingsStore.state.providers.find(isIncludedProvider);
  const modelSetup = () => {
    const client = props.client;
    const provider = localProvider();
    return client && provider ? { client, provider } : null;
  };
  const refreshProviders = async () => {
    const client = props.client;
    if (!client) return;
    const providers = await client.listProviders();
    if (client !== props.client) return;
    props.settingsStore.actions.setProviders(providers);
    setCheckedHere(true);
  };
  let entryResolved = false;
  const postponeModel = () => {
    entryResolved = true;
    postponeLocalModelPrompt();
    if (!upgrade) setPage("layout");
  };

  const finishModelStep = () => runDismissal(async () => {
    entryResolved = true;
    await completeLocalModelOnboarding();
    if (!upgrade) setPage("layout");
  });

  createEffect(
    () => {
      if (!(props.settingsChecked || checkedHere()) || !props.client) return null;
      return {
        setup: localModelSetup(localProvider()?.local_runtime),
        alreadyCompleted: localModelOnboardingCompletedPref(),
      };
    },
    (entry) => {
      if (entryResolved || !entry || entry.setup === "unknown") return;
      entryResolved = true;
      if (entry.setup === "packaged" || entry.setup === "decided") {
        void finishModelStep();
      } else if (entry.setup === "deferred") {
        setPage("layout");
      } else {
        setIncludesModel(true);
        setPage(entry.alreadyCompleted ? "layout" : "local_model");
      }
    },
  );

  const advance = () => {
    setDismissError(null);
    setPage("welcome");
  };
  const goBack = () => {
    setDismissError(null);
    setPage((p) => p === "welcome" ? "layout" : "local_model");
  };

  const finishOnboarding = () => runDismissal(completeFirstRunSetup);

  createEffect(page, (current) => {
    const target = current === "waiting" ? "finish" : onboardingEscapeTarget(current);
    setOnboardingWelcomeDismissSink(() => {
      if (target === "finish") {
        if (current === "waiting" || current === "local_model") postponeLocalModelPrompt();
        void finishOnboarding();
      }
      else setPage(target);
    });
    return () => setOnboardingWelcomeDismissSink(null);
  });

  const step = () => {
    const current = page();
    return current === "waiting" ? 0 : onboardingGateStep(current) - (includesModel() ? 0 : 1);
  };
  const pageTitleId = () => `onboarding-${page()}-title`;

  let gateRef: HTMLDivElement | undefined;
  // Focus the viewport so keyboard scrolling follows the active step.
  let gateViewport: HTMLDivElement | undefined;
  // Overlay scope leaves Escape available to the dismissal chain.
  createOverlayScopeFocusTrap(() => true, () => gateRef, { autoFocus: false });
  createEffect(page, () => {
    queueMicrotask(() => { if (gateViewport?.isConnected) gateViewport.focus(); });
  });

  return (
    <Scrollport
      ref={(el) => (gateRef = el)}
      viewportRef={(el) => (gateViewport = el)}
      class={cn(
        "onboarding-gate",
        page() === "layout" && "onboarding-gate--layout",
        page() === "welcome" && "onboarding-gate--welcome",
      )}
      contentClass="onboarding-gate__content"
      viewport={{ tabindex: -1 }}
      data-testid="onboarding-gate"
      role="dialog"
      aria-modal="true"
      aria-labelledby={pageTitleId()}
    >
      <Show when={page() === "welcome"}>
        <div
          class="onboarding-gate__wash den-stage-wash-fill"
          aria-hidden="true"
          data-testid="onboarding-welcome-wash"
        />
      </Show>
      <ChromeDragSurface class="onboarding-gate__chrome-drag" />
      <div class="onboarding-gate__window-controls">{soleWindowControls()}</div>
      <main class="onboarding-gate__inner">
        <BrandLockup class="onboarding-gate__brand" />
        <div class="onboarding-gate__stack">
          <Show when={page() !== "waiting"}>
            <p
              class="onboarding-gate__progress"
              aria-hidden="true"
              data-testid="onboarding-progress"
            >
              {step()} / {upgrade ? 1 : ONBOARDING_GATE_STEP_COUNT - (includesModel() ? 0 : 1)}
            </p>
          </Show>
          <Show when={page() === "waiting"}>
            <OnboardingStepPage data-testid="onboarding-waiting" aria-labelledby="onboarding-waiting-title">
              <h1 id="onboarding-waiting-title" class="onboarding-gate__title" {...chromeProps()}>Preparing setup</h1>
              <ModelSetupConnection connected={!!props.client} checked={props.settingsChecked || checkedHere()}
                onRetry={refreshProviders} onContinue={postponeModel} />
            </OnboardingStepPage>
          </Show>
          <Show when={page() === "local_model"}>
            <OnboardingStepPage data-testid="onboarding-local-model" aria-labelledby="onboarding-local_model-title">
              <header class="onboarding-gate__header">
                <h1 class="onboarding-gate__title" id="onboarding-local_model-title" {...chromeProps()}>Local model</h1>
                <p class="onboarding-gate__lede">Run a model on this device. You can change your choice in Settings.</p>
              </header>
              <div class="onboarding-gate__card">
                <ShowLatest when={modelSetup()} fallback={
                  <ModelSetupConnection connected={!!props.client} checked={props.settingsChecked || checkedHere()}
                    onRetry={refreshProviders} onContinue={postponeModel} />
                }>
                  {setup => <LocalModelSelector client={setup().client} provider={setup().provider}
                    onRefresh={refreshProviders}
                    onContinue={() => void finishModelStep()} onPostpone={postponeModel} />}
                </ShowLatest>
              </div>
            </OnboardingStepPage>
          </Show>

          <Show when={page() === "layout"}>
            <OnboardingStepPage
              data-testid="onboarding-layout"
              aria-labelledby="onboarding-layout-title"
            >
              <header class="onboarding-gate__header">
                <h1
                  class="onboarding-gate__title"
                  id="onboarding-layout-title"
                  {...chromeProps()}
                >
                  {ONBOARDING_LAYOUT_COPY.title}
                </h1>
                <p class="onboarding-gate__lede">{ONBOARDING_LAYOUT_COPY.lede}</p>
              </header>
              <OnboardingLayoutChoices labelledBy="onboarding-layout-title" />
              <p class="onboarding-gate__footnote">
                {ONBOARDING_LAYOUT_COPY.settingsHint}
              </p>
              <div class="onboarding-gate__actions onboarding-gate__actions--split">
                <Show when={includesModel()}>
                  <DenButton
                    variant="ghost"
                    data-testid="onboarding-layout-back"
                    onClick={goBack}
                  >
                    {MODELS_SETTINGS_COPY.onboardingBack}
                  </DenButton>
                </Show>
                <DenButton
                  variant="primary"
                  data-testid="onboarding-layout-continue"
                  onClick={advance}
                >
                  {MODELS_SETTINGS_COPY.onboardingContinue}
                </DenButton>
              </div>
            </OnboardingStepPage>
          </Show>

          <Show when={page() === "welcome"}>
            <OnboardingStepPage
              data-testid="onboarding-welcome"
              aria-labelledby="onboarding-welcome-title"
            >
              <header class="onboarding-gate__header">
                <h1
                  class="onboarding-gate__title"
                  id="onboarding-welcome-title"
                  {...chromeProps()}
                >
                  {MODELS_SETTINGS_COPY.onboardingWelcomeTitle}
                </h1>
                <p class="onboarding-gate__lede">
                  {MODELS_SETTINGS_COPY.onboardingWelcomeBody}
                </p>
              </header>
              <div
                class="onboarding-gate__teach"
                data-testid="onboarding-welcome-settings-teach"
              >
                <div class="onboarding-gate__teach-rail">
                  <OnboardingSettingsTeachNav />
                </div>
                <div class="onboarding-gate__teach-callout">
                  <svg
                    class="onboarding-gate__teach-arrow"
                    viewBox="0 0 40 16"
                    aria-hidden="true"
                  >
                    <path
                      class="onboarding-gate__teach-arrow-shaft"
                      d="M38 8H12"
                    />
                    <path
                      class="onboarding-gate__teach-arrow-head"
                      d="M14 2.5 4 8l10 5.5"
                    />
                  </svg>
                  <div class="onboarding-gate__teach-copy">
                    <p class="onboarding-gate__teach-copy-lead">
                      {MODELS_SETTINGS_COPY.onboardingWelcomeSettingsHint}
                    </p>
                    <p class="onboarding-gate__teach-copy-sub">
                      {MODELS_SETTINGS_COPY.onboardingWelcomeSettingsHintSub}
                    </p>
                  </div>
                </div>
              </div>
              <div class="onboarding-gate__actions onboarding-gate__actions--split">
                <DenButton
                  variant="ghost"
                  data-testid="onboarding-welcome-back"
                  disabled={dismissing()}
                  onClick={goBack}
                >
                  {MODELS_SETTINGS_COPY.onboardingBack}
                </DenButton>
                <DenButton
                  variant="primary"
                  data-testid="onboarding-welcome-dismiss"
                  disabled={dismissing()}
                  aria-busy={dismissing() ? "true" : "false"}
                  onClick={() => void finishOnboarding()}
                >
                  {MODELS_SETTINGS_COPY.onboardingWelcomeDismiss}
                </DenButton>
              </div>
            </OnboardingStepPage>
          </Show>
          <Show when={dismissError()}>
            {(message) => (
              <p
                class="den-settings-warn"
                data-testid="onboarding-dismiss-error"
                role="alert"
              >
                {message()}
              </p>
            )}
          </Show>
        </div>
      </main>
    </Scrollport>
  );
}
