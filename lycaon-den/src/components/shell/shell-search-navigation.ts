import { shellSearchTargets } from "./shell-search-targets.ts";
import { type ShellScope } from "./shell-scope.ts";
import { createMemo } from "solid-js";
import { noticeReporterFor } from "../../platform/connection/app-connection.ts";
import { type CrossbarGotoTarget } from "../../search/crossbar-model.ts";
import { isContextNavItemId } from "../../settings/editor/context-nav-prefs.ts";
import { findSettingDefinition } from "../../settings/settings-registry.ts";
import { requestSettingReveal } from "../../settings/settings-reveal.ts";
import { type OpenWorkerOptions } from "../../chat/worker/workers-model.ts";
import { revealChicklet } from "../../chat/transcript/presentation/transcript-reveal.ts";
import { transcriptViewportForSession } from "../../chat/stream/transcript-viewport.tsx";
import { clientNoticeError } from "../../notices/client-notices.ts";
import { sessionScope } from "../../notices/notice-scope.ts";
import { type SearchNavTarget } from "../../search/search-hit-nav.ts";
import { stageSwitchKind } from "./session-creation.ts";
import { type SessionNavigation } from "./session-navigation.ts";
import { type ShellSearchState } from "./shell-search-state.ts";
import { type ShellNavigation } from "./shell-navigation-state.ts";
import { type AttentionStore } from "../../store/attention-store.ts";
import { SETTINGS_SECTION, type ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";
import { type SettingsStore } from "../../store/settings-store.ts";

type SearchNavigationDependencies = Pick<ShellScope, "shell" | "recents" | "showProjects" | "projects" | "activeProject" | "setNav">
  & Partial<Pick<ShellScope, "activeChat">>
  & Pick<ShellSearchState, "closeSearch"> & Pick<SessionNavigation, "openProject" | "resumeSession"> & {
  closeLauncher: () => void;
  settingsStore?: SettingsStore;
  attentionIndex: () => ReturnType<AttentionStore["index"]>;
  securityScannersFeatureOn: () => boolean;
  routeToStage: ShellNavigation["routeToStage"];
  selectSettingsSection: ShellNavigation["selectSettingsSection"];
  openSettings: ShellNavigation["openSettings"];
  openStageWithPlacement: (stage: ContextNavItemId, arrival: "routed" | "deliberate") => void;
  openConfiguration: () => void;
  goHome: () => void;
  openWorkers: (workerId?: string, options?: OpenWorkerOptions) => void;
  openWorklog: () => void;
};

export type ShellSearchNavigation = ReturnType<typeof createShellSearchNavigation>;

export function createShellSearchNavigation({ shell, recents, closeSearch, closeLauncher, settingsStore,
  showProjects, openProject, resumeSession, openWorkers, openWorklog, projects, activeProject, activeChat, setNav,
  attentionIndex, securityScannersFeatureOn, routeToStage, selectSettingsSection, openSettings,
  openStageWithPlacement, openConfiguration, goHome }: SearchNavigationDependencies) {
  let navigationVisit = 0;
  const isChatCurrent = (projectId: string, sessionId: string) => {
    if (!activeChat) return true;
    const chat = activeChat();
    return chat?.projectId === projectId && chat?.sessionId === sessionId;
  };
  const isVisitCurrent = (visit: number, projectId: string, sessionId: string) =>
    visit === navigationVisit && isChatCurrent(projectId, sessionId);

  const crossbarGotoTargets = createMemo(() => shellSearchTargets(
    projects.state.projects, recents.state.recents,
    attentionIndex(), activeProject(), securityScannersFeatureOn,
    settingsStore?.state.providers, settingsStore?.state.providerKinds,
  ));

  /** Opens a setting's section and tab; Settings reveals the row once it renders. */
  const openSettingFromGoto = (settingId: string) => {
    const setting = findSettingDefinition(settingId);
    if (!setting) return;
    routeToStage("settings", () => {
      selectSettingsSection(setting.section, {
        general: setting.section === SETTINGS_SECTION.GENERAL ? setting.tab : undefined,
        advanced: setting.section === SETTINGS_SECTION.DEBUG ? setting.tab : undefined,
      });
      requestSettingReveal(setting);
      setNav("settings");
    });
  };

  const navigateFromCrossbarGoto = (target: CrossbarGotoTarget) => {
    if (target.kind === "session") {
      void navigateFromSearch({
        projectId: target.projectId,
        sessionId: target.sessionId,
      });
      return;
    }
    if (target.kind === "project") {
      navigationVisit += 1;
      openProject(target.projectId);
      return;
    }
    if (target.kind === "setting") {
      navigationVisit += 1;
      openSettingFromGoto(target.settingId);
      return;
    }
    // Go-to jumps retain their routed return target.
    if (isContextNavItemId(target.surface)) {
      navigationVisit += 1;
      openStageWithPlacement(target.surface, "routed");
      return;
    }
    navigationVisit += 1;
    switch (target.surface) {
      case "context":
        routeToStage("context", openConfiguration);
        return;
      case "chats":
        setNav("chats");
        return;
      case "home":
        goHome();
        return;
      case "settings":
        openSettings();
        return;
      default:
        target.surface satisfies never;
        return;
    }
  };

  const navigateFromSearch = async (target: SearchNavTarget): Promise<boolean> => {
    const visit = ++navigationVisit;
    closeSearch();
    if (!target.sessionId) {
      openProject(target.projectId);
      return true;
    }
    const kind = stageSwitchKind(shell, target.projectId);
    shell.beginStageSwitch({
      projectId: target.projectId,
      kind,
    });
    closeLauncher();
    showProjects();
    const row = recents.state.recents.find(
      (r) =>
        r.projectId === target.projectId && r.sessionId === target.sessionId,
    );
    const resumed = await (row
      ? resumeSession(row, { kind, stageSwitchDone: true })
      : resumeSession(
          {
            projectId: target.projectId,
            sessionId: target.sessionId,
            title: "",
          },
          { kind, stageSwitchDone: true },
        ));
    const revealSessionId = target.sessionId;
    if (resumed === false || !isVisitCurrent(visit, target.projectId, revealSessionId)) return false;
    if (target.openWorklog) openWorklog();
    const reveal = target.reveal;
    if (reveal && revealSessionId) {
      queueMicrotask(() => {
        if (!isVisitCurrent(visit, target.projectId, revealSessionId)) return;
        revealFromSearch(
          reveal,
          target.projectId,
          revealSessionId,
          () => isVisitCurrent(visit, target.projectId, revealSessionId),
        );
      });
    }
    return true;
  };

  const revealFromSearch = (
    reveal: NonNullable<SearchNavTarget["reveal"]>,
    projectId: string,
    sessionId: string,
    isCurrent?: () => boolean,
  ) => {
    const stillCurrent = isCurrent ?? (() => isChatCurrent(projectId, sessionId));
    if (!stillCurrent()) return;
    if (reveal.worker) {
      openWorkers(reveal.worker.workerId, { scrollTo: "evidence" });
      return;
    }
    void revealChicklet(
      () => transcriptViewportForSession(sessionId)?.stream() ?? null,
      { sessionId, anchor: reveal },
      { timeoutMs: 6000, isCurrent: stillCurrent },
    ).then(
      (result) => {
        // The chat is open either way; only the row is missing.
        if (result !== "missing" || !stillCurrent()) return;
        noticeReporterFor(sessionScope(projectId, sessionId)).reportError(
          clientNoticeError("transcript_row_gone"),
        );
      },
      (error) => {
        if (!stillCurrent()) return;
        noticeReporterFor(sessionScope(projectId, sessionId)).reportError(error);
      },
    );
  };

  return { navigateFromSearch, revealFromSearch, crossbarGotoTargets, navigateFromCrossbarGoto };
}
