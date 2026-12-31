import { render, screen, waitFor } from "@solidjs/testing-library";
import { createEffect, flush } from "solid-js";
import type { ComponentProps } from "@solidjs/web";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { createShellOnboarding, ShellOnboardingGate } from "./shell-onboarding.tsx";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { loadSettingsPanel } from "../../settings/settings-actions.ts";
import { createAppStore } from "../../store/app-state.ts";
import { createSettingsStore } from "../../store/settings-store.ts";
import type { OnboardingGate } from "../onboarding/OnboardingGate.tsx";
import { includedProvider, publishedTier } from "../../test/local-generation-fixture.ts";
const seams = vi.hoisted(() => ({ completed: true, modelCompleted: true, prefsReady: true, frameReady: true, dismiss: vi.fn(async () => undefined),
  gate: null as unknown as ComponentProps<typeof OnboardingGate>, providers: vi.fn(async () => ({ providers: [] })), policy: vi.fn(async () => ({})) }));
vi.mock("../../settings/system/onboarding-prefs.ts", () => ({ localModelPromptHandled: () => seams.modelCompleted, firstRunSetupCompletedPref: () => seams.completed, onboardingPrefsReady: () => seams.prefsReady }));
vi.mock("../../contributions/contribution-store.ts", () => ({ contributionFrameReady: () => seams.frameReady }));
vi.mock("../../platform/connection/boot-fallback.ts", () => ({ dismissBootFallback: seams.dismiss }));
vi.mock("../../platform/connection/app-connection.ts", () => { const client = { listProviders: seams.providers, listModelRuleWarnings: async () => [], getModelPolicySettings: seams.policy }; return { getLycaonClient: () => client }; });
vi.mock("../onboarding/OnboardingGate.tsx", () => ({ OnboardingGate: (p: typeof seams.gate) => { createEffect(() => ({ ...p }), (next) => { seams.gate = next; }); return <div data-testid="setup-gate" />; } }));

function mountGate() {
  const appStore = createAppStore(); const settingsStore = createSettingsStore();
  let controller!: ReturnType<typeof createShellOnboarding>;
  const view = render(() => {
    controller = createShellOnboarding(appStore, { state: { projects: [] } } as never, settingsStore);
    controller.observeProviders(); controller.observeBootFallback();
    return <ShellOnboardingGate appStore={appStore} settingsStore={settingsStore} gate={controller}><div data-testid="workspace" /></ShellOnboardingGate>;
  });
  return { ...view, controller, appStore, settingsStore };
}

beforeEach(() => { seams.completed = true; seams.modelCompleted = true; seams.prefsReady = true; seams.frameReady = true; vi.clearAllMocks(); });
describe("shell onboarding authority", () => {
  it("loads provider policy before presenting a provider gap in an established workspace", async () => {
    const { controller, appStore } = mountGate();
    expect(screen.getByTestId("workspace")).toBeTruthy(); expect(controller.modelsChecked()).toBe(false);
    appStore.actions.setSidecarStatus("connected");
    await waitFor(() => expect(controller.modelsChecked()).toBe(true));
    expect(seams.providers).toHaveBeenCalledOnce(); expect(seams.policy).toHaveBeenCalledTimes(2);
    expect(controller.providerGap()).toBeTruthy(); expect(controller.showNoProviderBanner()).toBe(true);
  });

  it("offers deferred setup once the host publishes a download", () => {
    seams.modelCompleted = false;
    const { settingsStore } = mountGate();
    expect(screen.getByTestId("workspace")).toBeTruthy();
    const runtime = { state: "idle", recovery_action: "none" } as const;
    flush(() => settingsStore.actions.setProviders({ providers: [includedProvider({...runtime, available_models: []})] }));
    expect(screen.getByTestId("workspace")).toBeTruthy();
    flush(() => settingsStore.actions.setProviders({ providers: [includedProvider({...runtime, available_models: [{...publishedTier, download_available: false}]})] }));
    expect(screen.queryByTestId("setup-gate")).toBeNull();
    flush(() => settingsStore.actions.setProviders({ providers: [includedProvider({...runtime, available_models: [{...publishedTier, eligible:false}]})] }));
    expect(screen.getByTestId("workspace")).toBeTruthy();
    flush(() => settingsStore.actions.setProviders({ providers: [includedProvider({...runtime, selected_model: "from-cli", available_models: [publishedTier]})] }));
    expect(screen.queryByTestId("setup-gate")).toBeNull();
    flush(() => settingsStore.actions.setProviders({ providers: [includedProvider({...runtime, state:"unavailable", selection_state:"opted_out", available_models:[publishedTier]})] }));
    expect(screen.queryByTestId("setup-gate")).toBeNull();
    flush(() => settingsStore.actions.setProviders({ providers: [includedProvider({...runtime, available_models: [publishedTier]})] }));
    expect(screen.getByTestId("setup-gate")).toBeTruthy();
  });

  it("holds the first-run gate behind contribution readiness and releases boot fallback", () => {
    seams.completed = false; seams.frameReady = false;
    const loading = mountGate();
    expect(screen.getByTestId("project-loading-stage")).toBeTruthy(); expect(screen.queryByTestId("workspace")).toBeNull();
    expect(seams.dismiss).toHaveBeenCalled(); loading.unmount();
    seams.frameReady = true;
    mountGate(); expect(screen.getByTestId("setup-gate")).toBeTruthy(); expect(screen.queryByTestId("workspace")).toBeNull();
  });

  it("keeps the workspace covered while first-run preferences are unresolved", () => {
    seams.prefsReady = false; seams.completed = false;
    const { appStore } = mountGate(); flush(() => appStore.actions.setSidecarStatus("disconnected")); expect(screen.getByTestId("onboarding-first-run-pending")).toBeTruthy();
    expect(screen.queryByTestId("workspace")).toBeNull(); expect(seams.dismiss).toHaveBeenCalled();
  });

  it("keeps provider status unknown on a failed read and classifies after a retried read succeeds", async () => {
    seams.providers.mockRejectedValueOnce(new Error("host read failed"));
    const { controller, appStore } = mountGate();
    appStore.actions.setSidecarStatus("connected");
    await waitFor(() => expect(seams.providers).toHaveBeenCalledTimes(1));
    await new Promise((r) => setTimeout(r, 0));
    flush();

    expect(controller.modelsChecked()).toBe(false);
    expect(controller.providerGap()).toBeUndefined();
    expect(controller.showNoProviderBanner()).toBe(false);

    // Reconnect retries the failed read and classifies confirmed empty configuration
    seams.providers.mockResolvedValueOnce({ providers: [] });
    flush(() => appStore.actions.setSidecarStatus("disconnected"));
    flush(() => appStore.actions.setSidecarStatus("connected"));
    await waitFor(() => expect(controller.modelsChecked()).toBe(true));
    expect(seams.providers).toHaveBeenCalledTimes(2);
    expect(controller.providerGap()).toBe("no_provider");
    expect(controller.showNoProviderBanner()).toBe(true);
  });

  it("enables the provider gap after a same-client reload succeeds following an initial failure", async () => {
    seams.providers.mockRejectedValueOnce(new Error("host read failed"));
    const { controller, appStore, settingsStore } = mountGate();
    appStore.actions.setSidecarStatus("connected");
    await waitFor(() => expect(seams.providers).toHaveBeenCalledTimes(1));
    await new Promise((r) => setTimeout(r, 0));
    flush();

    expect(controller.modelsChecked()).toBe(false);
    expect(controller.providerGap()).toBeUndefined();
    expect(controller.showNoProviderBanner()).toBe(false);

    // A later reload on the same connection (for example from Settings) settles empty providers.
    seams.providers.mockResolvedValueOnce({ providers: [] });
    await loadSettingsPanel(settingsStore, getLycaonClient()!, [], "providers");
    flush();

    expect(seams.providers).toHaveBeenCalledTimes(2);
    expect(controller.modelsChecked()).toBe(true);
    expect(controller.providerGap()).toBe("no_provider");
    expect(controller.showNoProviderBanner()).toBe(true);

    const reload = () => {
      settingsStore.invalidate();
      return loadSettingsPanel(settingsStore, getLycaonClient()!, [], "providers");
    };
    // A confirmed answer stays valid while a later read runs.
    let answer!: (value: { providers: [] }) => void;
    seams.providers.mockReturnValueOnce(new Promise((resolve) => { answer = resolve; }));
    const running = reload();
    await waitFor(() => expect(seams.providers).toHaveBeenCalledTimes(3));
    flush();
    expect(controller.providerGap()).toBe("no_provider");
    answer({ providers: [] });
    await running;

    // It also stays valid when a later read fails.
    seams.providers.mockRejectedValueOnce(new Error("host read failed"));
    await reload();
    flush();
    expect(settingsStore.panelError(getLycaonClient()!, "providers")).toBeTruthy();
    expect(controller.providerGap()).toBe("no_provider");
  });
});
