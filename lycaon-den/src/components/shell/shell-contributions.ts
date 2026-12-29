import { CONTRIBUTION_RESULT_TREATMENT } from "../../api/vocab.generated.ts";
import { type Nav } from "./shell-navigation-state.ts";
import { type ShellScope } from "./shell-scope.ts";
import type { createShellPeerWindows } from "./shell-peer-windows.ts";
import { createEffect, createMemo } from "solid-js";
import { isChatActivityLive } from "../../chat/session/session-activity.ts";
import { contributionFrame } from "../../contributions/contribution-store.ts";
import { shellCommandPackaged } from "../../platform/desktop/shell-command.ts";
import { type ShellFactState, setShellFactState } from "../../contributions/shell-facts.ts";
import { outsideFilePickerAvailable } from "../../files/commands/open-outside-file.ts";
import { filesCommandContext } from "../../files/commands/files-command-context.ts";
import { mountedFilesEditorView } from "../../files/editor/files-editor-host.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { isTauriRuntime } from "../../platform/runtime.ts";
import { windowSubject } from "../../platform/windows/window-subject.ts";
import { fileSummariesEnabled, fileSummariesSettingKnown } from "../../settings/editor/file-summary-settings.ts";
import { editorLineLayoutPref } from "../../settings/editor/editor-prefs.ts";
import { filesTreeCollapsed } from "../../files/tree/files-tree-window-state.ts";
import { hiddenSplitPanePref } from "../../shell/workspace-layout.ts";
import { invokeCommand, isComposerFocused, registerHostCommandInvoker } from "../../shortcuts/dispatcher.ts";
import { focusRegionsVersion, mountedFocusRegions } from "../../shortcuts/focus-region.ts";
import { workspaceKindOf, type PeerOpenSubject } from "../../shortcuts/peer-view-subject.ts";
import { selectedFileVersion } from "../../files/history/files-version-selection.ts";
import { projectFilesState } from "../../files/documents/files-buffer-state.ts";
import { stageFeatureEnabled, type StageFeatureFlags } from "../stage/stage-registry.tsx";
import { runComposerPrefillEffect } from "../../chat/composer/add-to-chat.ts";
import { contributionCommand, dispatchContributionCommand, registerUIEffectSink, registerCommandContextProvider, reportDispatchFailure, crossbarCommands, type CrossbarCommandState } from "../../contributions/dispatch.ts";
import { attachAppMenuCommands, invalidateAppMenuProjection, nativeAppMenuProjection, publishNativeAppMenu } from "../../platform/desktop/app-menu.ts";
import { shortcutOverrides } from "../../settings/system/shortcut-prefs.ts";
import { CONTEXT_NAV_CATALOG, CONTEXT_NAV_ITEM_ID, NAVIGATE_DESTINATION, NAVIGATE_DESTINATIONS, type ContextNavItemId, type ShellView } from "../../../shared/shell-vocabulary.generated.ts";

/** The contribution `active_view` each navigation target presents; every target names its view. */
const CONTRIBUTION_SHELL_VIEW = {
  projects: "welcome",
  settings: "settings",
  chats: "chat",
  context: "context",
  files: "files",
  search: "context",
  security: "context",
  cost: "context",
  artifacts: "context",
  blueprints: "context",
  extensions: "context",
  running: "context",
} as const satisfies Record<Nav, ShellView>;

export function createShellContributions(options: Pick<ShellScope, "shell" | "appStore" | "activeChat" | "readyChat" | "nav"> & {
  windowNavCollapsed: () => boolean;
  contextHidden: () => boolean;
  splitLive: () => boolean;
  stageColumnStageId: () => ContextNavItemId | null;
  stageFeatureFlags: () => StageFeatureFlags;
  focusedPeerSubject: () => PeerOpenSubject | null;
  projectPeerViews: () => ReturnType<ReturnType<typeof createShellPeerWindows>["projectPeerViews"]>;
  openStageWithPlacement: (stage: ContextNavItemId, arrival: "routed" | "deliberate") => void;
  openCommand: (commandId: string) => void;
  windowFocused: () => boolean;
}) {
  const { activeChat, readyChat, nav, windowNavCollapsed, contextHidden, splitLive,
    stageColumnStageId, stageFeatureFlags, focusedPeerSubject, projectPeerViews,
    openStageWithPlacement } = options;
  const itemSubject = windowSubject();
  const activeFileBuffer = () => {
    const projectId = options.shell.state.activeProjectId;
    const filesState = projectId != null ? projectFilesState(projectId) : null;
    const activeKey = filesState?.activeKey ?? null;
    return activeKey && filesState ? filesState.byKey[activeKey] ?? null : null;
  };
  // Host-validated destinations run the navigation command of the same name.
  const navigateContributionDestination = (destination: string) => {
    if (destination.startsWith("context.")) {
      invokeCommand(`go.${destination}`);
      return;
    }
    if (destination.startsWith("settings.")) {
      invokeCommand(`settings.section.${destination.slice("settings.".length)}`);
      return;
    }
    const fixed = NAVIGATE_DESTINATIONS.find((known) => known === destination);
    if (fixed == null) return;
    switch (fixed) {
      case NAVIGATE_DESTINATION.FILES:
        openStageWithPlacement("files", "routed");
        return;
      case NAVIGATE_DESTINATION.HOME:
        invokeCommand("go.home");
        return;
      case NAVIGATE_DESTINATION.CHAT:
        invokeCommand("go.chat");
        return;
      case NAVIGATE_DESTINATION.COMPOSER:
        invokeCommand("go.composer");
        return;
      case NAVIGATE_DESTINATION.SIDEBAR:
        invokeCommand("go.sidebar");
        return;
      case NAVIGATE_DESTINATION.ALL_CHATS:
        invokeCommand("go.allChats");
        return;
      default:
        fixed satisfies never;
    }
  };
  // Command availability uses live shell facts; the host revalidates.
  const contributionShellView = (n: Nav): ShellView => CONTRIBUTION_SHELL_VIEW[n];
  const editorCommandTarget = () => {
    const projectId = options.shell.state.activeProjectId;
    const buffer = activeFileBuffer();
    if (!projectId || !buffer || buffer.kind !== "text" || stageColumnStageId() !== CONTEXT_NAV_ITEM_ID.FILES ||
      selectedFileVersion(projectId, buffer.key) != null) return null;
    const view = mountedFilesEditorView(projectId, buffer.key);
    return view ? filesCommandContext(buffer, view) : null;
  };

  /** The Files stage shows a past version of its active buffer. */
  const filesVersionHistorical = (): boolean => {
    const projectId = options.shell.state.activeProjectId;
    const buffer = activeFileBuffer();
    return (
      projectId != null &&
      buffer != null &&
      stageColumnStageId() === CONTEXT_NAV_ITEM_ID.FILES &&
      selectedFileVersion(projectId, buffer.key) != null
    );
  };

  /** The shell's typed state, in the closed fact vocabulary. */
  const currentShellFacts = (): ShellFactState => {
    const frame = contributionFrame();
    focusRegionsVersion();
    const chat = activeChat();
    const projectId = options.shell.state.activeProjectId;
    const subject = itemSubject;
    const regions = mountedFocusRegions();
    const flags = stageFeatureFlags();
    const activityLive = chat
      ? isChatActivityLive(options.appStore, chat.sessionId)
      : false;
    return {
      activeView: contributionShellView(nav()),
      mountedRegions: regions,
      workspaceKind: workspaceKindOf(subject),
      isPeerWorkspace: subject != null,
      contextFeatures: CONTEXT_NAV_CATALOG.filter((id) =>
        stageFeatureEnabled(id, flags),
      ),
      // Real textarea focus: the chat stage always has a composer mounted.
      composerFocused: isComposerFocused(),
      chatNavigable: subject == null && readyChat() != null,
      contextNavigable:
        subject == null ||
        subject.kind === "context" ||
        regions.includes("context"),
      sidebarExpanded: !windowNavCollapsed(),
      contextCollapsed: contextHidden(),
      conversationCollapsed: (hiddenSplitPanePref() === "conversation"),
      splitLive: splitLive(),
      filesStageActive: stageColumnStageId() === CONTEXT_NAV_ITEM_ID.FILES,
      outsideFilePickerAvailable: outsideFilePickerAvailable(),
      filesTreeCollapsed: filesTreeCollapsed(),
      fileSummariesOn: fileSummariesEnabled(),
      fileSummariesKnown: fileSummariesSettingKnown(),
      filesVersionHistorical: filesVersionHistorical(),
      peerOpenAvailable:
        isTauriRuntime() && projectId != null && focusedPeerSubject() != null,
      peerViewsPresent: projectPeerViews().length > 0,
      shellCommandPackaged: shellCommandPackaged(),
      lineLayout: editorLineLayoutPref(),
      projectOpen: projectId != null,
      sessionExists: chat != null,
      sessionIdle: chat != null && !activityLive,
      activityLive,
      editor: editorCommandTarget()?.facts ?? null,
      requirementReady: (id) =>
        frame?.requirements.some((req) => req.id === id && req.ready) ?? false,
      configurationOn: (id) =>
        frame?.configuration.some(
          (property) => property.id === id && property.value === true,
        ) ?? false,
    };
  };

  createEffect(() => undefined, () => {
    const unregisterEffects = registerUIEffectSink({
      navigate: navigateContributionDestination,
      composerPrefill: (text, initiatingProjectId) => {
        const activeProjectId = options.shell.state.activeProjectId;
        if (initiatingProjectId !== undefined) {
          if (!initiatingProjectId || activeProjectId !== initiatingProjectId) {
            return;
          }
          void runComposerPrefillEffect(initiatingProjectId, text);
          return;
        }
        void runComposerPrefillEffect(activeProjectId, text);
      },
    });
    const unregisterContext = registerCommandContextProvider((projectId) =>
      projectId === options.shell.state.activeProjectId ? editorCommandTarget()?.context : undefined,
    );
    return () => {
      unregisterContext();
      unregisterEffects();
    };
  }, { schedule: true });
  createEffect(currentShellFacts, setShellFactState, { schedule: true });
  const crossbarActions = createMemo<CrossbarCommandState>(() => {
    return crossbarCommands();
  });
  createEffect(() => undefined, () => {
    const dispatchDeps = () => ({
      client: getLycaonClient(),
      projectId: options.shell.state.activeProjectId,
      sessionId: activeChat()?.sessionId ?? null,
    });
    const activateContribution = (commandId: string) => {
      const command = contributionCommand(commandId);
      if (command && (command.input?.length || command.interaction || command.result_treatment === CONTRIBUTION_RESULT_TREATMENT.OUTPUT)) {
        options.openCommand(commandId);
        return;
      }
      const projectId = options.shell.state.activeProjectId;
      void dispatchContributionCommand(commandId, dispatchDeps()).then((result) =>
        reportDispatchFailure(result, projectId, command?.title ?? commandId),
      );
    };
    // Menus and shortcuts share command forms and result presentation.
    const detachMenu = attachAppMenuCommands(activateContribution);
    const unregisterInvoker = registerHostCommandInvoker(activateContribution);
    return () => {
      unregisterInvoker();
      detachMenu();
    };
  }, { schedule: true });
  // Track the native menu's live command and shortcut facts in the calculation.
  createEffect(() => {
    if (!options.windowFocused()) return null;
    const overrides = shortcutOverrides();
    return { sections: nativeAppMenuProjection(Object.keys(overrides).length > 0 ? overrides : null) };
  }, (projection) => {
    if (!projection) invalidateAppMenuProjection();
    else if (projection.sections) void publishNativeAppMenu(projection.sections);
  }, { schedule: true });

  return { crossbarActions };
}
