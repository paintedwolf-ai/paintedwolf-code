import type { LycaonClient } from "../../api/client.ts";
import type { SettingsArea } from "../../api/types.ts";
import type { Project } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { SettingsStore } from "../../store/settings-store.ts";
import { refreshPreflight } from "../persistence/preflight-store.ts";
import { invalidateContributionFrame } from "../../contributions/contribution-store.ts";
import type { StoreInvalidation } from "../../api/events.ts";
import { createSettingsInvalidationScheduler, type SettingsInvalidationScheduler } from "../../settings/settings-invalidation.ts";
import type { SettingsInvalidationSlice } from "../../settings/settings-actions.ts";
import { refreshFileSummariesSetting } from "../../settings/editor/file-summary-settings.ts";
import { invalidateApprovalGrantsCache } from "../../settings/security/approval-grants-cache.ts";
import { refreshModelPolicy, refreshProviders, refreshProviderKinds, refreshPricing } from "../../settings/settings-actions.ts";
import { costTrackingEnabled } from "../../cost/cost-tracking.ts";
import type { CostStore } from "../../store/cost-store.ts";
import { refreshWorkflowState } from "../../chat/workflow/workflow-actions.ts";
import { progressOwed, refreshProgress } from "../../chat/progress/progress-actions.ts";
import { createSessionInvalidationSchedulers } from "../../chat/session/session-invalidation.ts";
import type { EventSubscriptionOptions } from "../../api/events.ts";
import type { EventScope } from "../../api/types.ts";
import { EVENT_SCOPE_KIND } from "../../api/vocab.generated.ts";
type SettingsAreaEffect = {
  slices?: readonly SettingsInvalidationSlice[];
  apply?: (appStore: AppStore, client: LycaonClient) => void;
};

const SETTINGS_AREA_EFFECTS: Readonly<Record<SettingsArea, SettingsAreaEffect>> = {
  approvals: {
    slices: ["approvals"],
    apply: (appStore) => {
      invalidateApprovalGrantsCache();
      appStore.actions.bumpApprovalsRevision();
    },
  },
  extensions: {
    apply: (appStore) => {
      appStore.actions.bumpExtensionsRevision();
      void invalidateContributionFrame();
    },
  },
  file_summaries: {
    apply: (_appStore, client) => void refreshFileSummariesSetting(client).catch(() => undefined),
  },
  limits: { slices: ["limits"] },
  mcp: { apply: () => void invalidateContributionFrame() },
  power: {},
  pricing: { slices: ["pricing"] },
  project_trust: { apply: (appStore) => appStore.actions.bumpProjectTrustRevision() },
  review: { slices: ["review"], apply: (appStore) => appStore.actions.bumpReviewSettingsRevision() },
  security_scanners: {},
  verify: { apply: (appStore) => appStore.actions.bumpVerifyDetectRevision() },
  web_research: {},
};

type InvalidationPorts = {
  client(): LycaonClient | null;
  projects(): readonly Project[];
  settings(): SettingsStore | null;
  costs(): CostStore | null;
};
export class ConnectionInvalidation {
  private settingsInvalidation: SettingsInvalidationScheduler | null = null;
  private sessionInvalidation: ReturnType<typeof createSessionInvalidationSchedulers> | null = null;
  constructor(private readonly ports: InvalidationPorts) {}
  resetSettings(): void {
    this.settingsInvalidation?.cancel();
    this.settingsInvalidation = null;
  }
  cancel(): void {
    this.resetSettings();
    this.sessionInvalidation?.cancel();
    this.sessionInvalidation = null;
  }
  bind(appStore: AppStore): void {
    this.cancel();
    this.sessionInvalidation = createSessionInvalidationSchedulers(
      appStore,
      () => this.ports.client(),
      this.ports.projects,
      () => (this.ports.costs()?.state.liveConsumers ?? 0) > 0,
    );

    const settings = this.ports.settings();
    if (settings) {
      this.settingsInvalidation = createSettingsInvalidationScheduler(
        settings,
        this.ports.client,
        this.ports.projects,
        () => appStore.state.currentSession?.workspace_path,
      );
    }

  }
  settingsEvent(appStore: AppStore, event: Parameters<NonNullable<EventSubscriptionOptions["onSettingsEvent"]>>[0]): void {
    const currentClient = this.ports.client();
    if (!currentClient) return;
    const effect = SETTINGS_AREA_EFFECTS[event.area];
    if (effect.slices) this.settingsInvalidation?.schedule(effect.slices);
    effect.apply?.(appStore, currentClient);
  }
  scheduleProgress(appStore: AppStore, sessionId = appStore.state.currentSession?.id): void {
    if (!sessionId || !this.ports.client() || !progressOwed(appStore)) return;
    const epoch = appStore.state.sessionViewEpoch;
    this.sessionInvalidation?.scheduleProgress(async () => {
      const client = this.ports.client();
      if (
        !client ||
        appStore.state.sessionViewEpoch !== epoch ||
        appStore.state.currentSession?.id !== sessionId ||
        !progressOwed(appStore)
      ) {
        return;
      }
      try {
        await refreshProgress(appStore, client, sessionId);
      } catch {
        // A failed read leaves the revision owed for the next routed event.
      }
    });
  }
  invalidate(appStore: AppStore, keys: readonly StoreInvalidation[], scope: EventScope): void {
    const sessionId = appStore.state.currentSession?.id;
    const projectDir = appStore.state.currentSession?.workspace_path;
    const currentClient = this.ports.client();
    if (!currentClient) return;
    if (sessionId && progressOwed(appStore)) {
      this.scheduleProgress(appStore, sessionId);
    }
    if (
      this.settingsInvalidation &&
      (keys.includes("providers") || keys.includes("model_policy"))
    ) {
      const slices: SettingsInvalidationSlice[] = [];
      if (keys.includes("providers")) slices.push("providers");
      if (keys.includes("model_policy")) slices.push("model_policy");
      this.settingsInvalidation.schedule(slices);
    }
    // Readiness invalidations refresh one coherent report.
    if (keys.includes("providers") || keys.includes("readiness")) {
      void refreshPreflight();
    }
    if (keys.includes("providers") || keys.includes("model_policy")) {
      appStore.actions.bumpModelPolicyRevision();
    }
    if (keys.includes("cost")) this.scheduleCost(currentClient, scope, sessionId);
    if (scope.kind === EVENT_SCOPE_KIND.SESSION && scope.session_id !== sessionId) return;
    if (!projectDir) return;
    if (keys.includes("workers") && sessionId) {
      this.sessionInvalidation?.scheduleWorkers(projectDir, sessionId);
    }
    if (keys.includes("workflows") && sessionId) {
      const client = currentClient;
      this.sessionInvalidation?.scheduleWorkflow(() =>
        refreshWorkflowState(
          appStore,
          client,
          sessionId,
          projectDir,
          this.ports.projects(),
        ).catch(() => undefined),
      );
    }
    if (keys.includes("board") && sessionId) {
      this.sessionInvalidation?.scheduleBoard(
        projectDir,
        sessionId,
        keys.includes("cost"),
      );
    }
  }
  /** Refreshes the session the cost store presents, which can trail the foreground session during a switch. */
  private scheduleCost(client: LycaonClient, scope: EventScope, foregroundId: string | undefined): void {
    const costStore = this.ports.costs();
    const settings = this.ports.settings();
    if (!costStore || !settings || !costTrackingEnabled(settings)) return;
    const shownId = costStore.state.sessionId ?? foregroundId;
    if (scope.kind === EVENT_SCOPE_KIND.SESSION && scope.session_id !== shownId && scope.session_id !== foregroundId) return;
    this.sessionInvalidation?.scheduleCost(async () => {
      // The coalesced run refreshes whichever session is presented by then.
      const target = costStore.state.sessionId ?? shownId;
      if (target) {
        await costStore.refreshSession(client, target).catch(() => undefined);
      }
      // Self-fetching surfaces refetch here.
      costStore.emitInvalidated();
    });
  }
  async hydrate(client: LycaonClient, shouldApply: () => boolean): Promise<void> {
    const settings = this.ports.settings();
    if (!settings) return;
    try {
      await Promise.all([
        refreshProviders(settings, client, shouldApply),
        refreshProviderKinds(settings, client, shouldApply),
        refreshModelPolicy(settings, client, this.ports.projects(), shouldApply),
        refreshPricing(settings, client, shouldApply),
      ]);
    } catch { /* Settings hydration is best-effort. */ }
  }
}
