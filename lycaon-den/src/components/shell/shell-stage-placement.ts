import { type ShellScope } from "./shell-scope.ts";
import { createEffect, createSignal, untrack } from "solid-js";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { companionPref, layoutViewportWidthPx, stagePlacementMode, preferredChatWidthPx, preferredNavWidthPx, saveStagePlacementMode, startupCompanionPref } from "../../shell/workspace-layout.ts";
import { resolveSplitCompanion, startupPlacementDecision } from "../../shell/stage-placement.ts";
import { workspacePreparation } from "../../shell/workspace-preparation.ts";
import { sidebarNavigationOrder, type SidebarChatRow } from "../../store/projects-sidebar-model.ts";
import { stageFeatureEnabled, type StageFeatureFlags } from "../stage/stage-registry.tsx";
import { widenWindowBy } from "../../platform/windows/window-chrome.ts";
import { stageOpenWindowDeficitPx, workspaceStageFloorPx } from "../../shell/responsive-collapse.ts";
import { runShellLayoutTransaction } from "../../shell/shell-layout-busy.ts";
import { type SessionNavigation } from "./session-navigation.ts";
import { type ShellNavigation } from "./shell-navigation-state.ts";
import { type ShellPaneVisibility } from "./shell-pane-visibility.ts";
import { type ShellSearchState } from "./shell-search-state.ts";
import { CONTEXT_NAV_ITEM_ID, type ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

type StagePlacementDependencies = Pick<ShellScope, "shell" | "isPeerWindow" | "activeProjectId" | "readyChat" | "nav" | "stageAvailable">
  & Pick<ShellPaneVisibility, "windowNavUserCollapsed"> & Pick<ShellNavigation, "navigationIntent">
  & Pick<ShellSearchState, "ensureSearch"> & Pick<SessionNavigation, "startNewChat"> & {
  sidebarSections: SessionNavigation["sidebarSections"];
  resumeConversation: (row: SidebarChatRow) => Promise<void>;
  openStage: (stage: ContextNavItemId) => void;
  suppressShellForFirstRun: () => boolean;
  chatReady: () => boolean;
};

export type ShellStagePlacement = ReturnType<typeof createShellStagePlacement>;

export function createShellStagePlacement({ shell, isPeerWindow, activeProjectId, windowNavUserCollapsed,
  readyChat, sidebarSections, resumeConversation, startNewChat, nav, openStage,
  ensureSearch, navigationIntent, suppressShellForFirstRun, chatReady, stageAvailable }: StagePlacementDependencies) {
  /** Peer windows keep the size the person set. */
  const stageChromeDeficitPx = (
    splitLive: boolean,
    stageId: ContextNavItemId,
  ) => {
    if (isPeerWindow) return 0;
    return stageOpenWindowDeficitPx({
      viewportWidthPx: layoutViewportWidthPx(),
      navWidthPx: preferredNavWidthPx(),
      // Opening a stage restores chrome the width folded, but not a person's hide.
      countNavWidth: !windowNavUserCollapsed(),
      stageMinWidthPx: workspaceStageFloorPx({ splitLive, stageId }),
      // Choosing a placement shows both split columns.
      splitColumns: splitLive,
      chatWidthPx: preferredChatWidthPx(),
    });
  };

  const claimStageChrome = (
    splitLive: boolean,
    stageId: ContextNavItemId,
  ) => widenWindowBy(stageChromeDeficitPx(splitLive, stageId));

  const applyStagePlacement = async (
    stageId: ContextNavItemId,
    placement: "inline" | "split",
  ) => {
    const projectId = activeProjectId();
    // A foreground launch is a conversation too; placement is a window preference.
    if (!projectId && !shell.state.launch) return;
    const intent = navigationIntent.begin();
    const current = () => intent.current() && projectId === activeProjectId();
    const activeConversation = readyChat();
    const conversation = activeConversation
      ? null
      : sidebarNavigationOrder(sidebarSections())[0] ?? null;
    await runShellLayoutTransaction(async () => {
      // Pending width prevents automatic collapse; immediate placement keeps repeated presses consistent.
      const widening = claimStageChrome(placement === "split", stageId);
      await Promise.all([
        saveStagePlacementMode(
          placement === "split"
            ? { mode: "split", companion: stageId }
            : { mode: "inline" },
        ),
        widening,
      ]);
    });
    if (!projectId || !current() || placement !== "split") return;
    if (stageId === CONTEXT_NAV_ITEM_ID.SEARCH) ensureSearch(projectId);
    if (conversation) {
      await resumeConversation(conversation);
      return;
    }
    // Split needs a conversation in the other column.
    if (!activeConversation) {
      await startNewChat(projectId);
      return;
    }
    if (nav() !== stageId && nav() !== "projects") openStage(stageId);
  };

  // Startup width is claimed before the workspace becomes visible.
  let startupWidthClaimed = isPeerWindow;
  createEffect(() => {
    if (startupWidthClaimed) return null;
    const projectId = activeProjectId();
    if (!projectId || suppressShellForFirstRun()) return null;
    const launch = startupCompanionPref();
    const stage = launch || stagePlacementMode() === "split"
      ? resolveSplitCompanion(launch ?? companionPref(), stageAvailable)
      : null;
    return { projectId, stage };
  }, (request) => {
    if (!request || startupWidthClaimed) return;
    startupWidthClaimed = true;
    const { projectId, stage } = request;
    if (stage) {
      void workspacePreparation(projectId).run("launch-layout-width", () =>
        untrack(() => claimStageChrome(true, stage)));
    }
  });

  // Peer views open inline; the primary window uses its launch preference.
  let startupPlacementSettled = isPeerWindow;
  createEffect(() => {
    if (startupPlacementSettled) return null;
    const decision = startupPlacementDecision({
      firstRunPending: suppressShellForFirstRun(),
      chatLive: chatReady(),
      launchCompanion: startupCompanionPref(),
      splitMode: stagePlacementMode() === "split",
      persistedCompanion: companionPref(),
      isAvailable: stageAvailable,
    });
    return decision.settled ? { projectId: activeProjectId(), stage: decision.openStage } : null;
  }, (request) => {
    if (!request || startupPlacementSettled) return;
    startupPlacementSettled = true;
    const { projectId, stage } = request;
    if (stage && projectId) {
      // The window claim for the launch layout lands under the veil.
      void workspacePreparation(projectId).run("launch-layout", () =>
        untrack(() => applyStagePlacement(stage, "split")));
    }
  });

  return { claimStageChrome, applyStagePlacement, stageChromeDeficitPx };
}

export function createStageAvailability(props: Pick<ShellScope, "appStore" | "shell" | "nav" | "setNav">) {
  const { nav, setNav } = props;
  const [securityScannersFeatureOn, setSecurityScannersFeatureOn] = createSignal(true);
  const stageFeatureFlags = (): StageFeatureFlags => ({
    securityScannersEnabled: securityScannersFeatureOn(),
  });
  const stageAvailable = (id: ContextNavItemId): boolean =>
    stageFeatureEnabled(id, stageFeatureFlags());
  const featureRequest = () => {
    const client = getLycaonClient();
    const projectId = props.shell.state.activeProjectId;
    const revision = props.appStore.state.extensionsRevision;
    return client ? { client, projectId, revision } : null;
  };
  createEffect(featureRequest, (request) => {
    if (!request) return;
    const { client, projectId, revision } = request;
    let active = true;
    void workspacePreparation(projectId ?? "app").run(
      "project-stage-features",
      () => client.getSecurityScannersSettings(),
    ).then((res) => {
      if (!active) return;
      const current = featureRequest();
      if (current?.client === client && current.projectId === projectId && current.revision === revision) {
        setSecurityScannersFeatureOn(res.enabled);
      }
    }, () => undefined);
    return () => { active = false; };
  });

  const setSecurityScannersFeature = (enabled: boolean) => {
    setSecurityScannersFeatureOn(enabled);
    if (!enabled && nav() === CONTEXT_NAV_ITEM_ID.SECURITY) {
      setNav("projects");
    }
  };

  return { securityScannersFeatureOn, stageFeatureFlags, stageAvailable, setSecurityScannersFeature };
}
