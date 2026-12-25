import { createEffect, createMemo, createSignal, untrack } from "solid-js";
import { rememberCompanionStage } from "../../shell/workspace-layout.ts";
import { isHomePresentation, type ProjectPresentation } from "../../shell/project-presentation.ts";
import { useStageLayoutPresentation } from "../../shell/stage-layout-presentation.ts";
import type { resolveStageColumn } from "../../shell/stage-placement.ts";
import type { ActiveChat } from "../../shell/stage-scope.ts";
import {
  SURFACE_HOME, SURFACE_SETTINGS, chatSessionKey, chatsSurfaceKey, launchSurfaceKey, projectConfigSurfaceKey,
  retainChatSurface, retainStageSurface, stageSurfaceKey, useResidentStack
} from "../../ui/resident-surfaces.ts";
import { useStageHandoff } from "../../ui/surface-reveal.ts";
import type { ResidentStack } from "../../ui/resident-surfaces.ts";
import type { ShellScope } from "./shell-scope.ts";
import type { ContextNavItemId } from "../../../shared/shell-vocabulary.generated.ts";

type ResidencyDependencies = Pick<ShellScope, "shell" | "activeProjectId" | "nav"> & {
  showHome: () => boolean;
  /** The foreground Home launch's surface, while one is shown. */
  launchSurface: () => string | null;
  placeableStageId: () => ContextNavItemId | null;
  stageColumn: () => ReturnType<typeof resolveStageColumn>;
  showChatTabRail: () => boolean;
  presentedChat: () => ActiveChat | null;
  workspaceMounted: () => boolean;
  /** Every preparation the opening veil waits on has settled. */
  workspaceOpen: () => boolean;
  workspaceRevealed: () => boolean;
  projectPresentation: () => ProjectPresentation;
  focusComposer: () => void;
};

/** Focus was dropped, or sits in the surface that is leaving. */
function focusLeftWith(surfaceKey: string): boolean {
  const active = document.activeElement;
  if (!active || active === document.body) return true;
  return active.closest(`[data-resident-key="${CSS.escape(surfaceKey)}"]`) != null;
}

export function createShellResidency({ shell, activeProjectId, nav, showHome, launchSurface, placeableStageId,
  stageColumn, showChatTabRail, presentedChat, workspaceMounted, workspaceOpen, workspaceRevealed,
  projectPresentation, focusComposer }: ResidencyDependencies) {
  const splitLive = () => stageColumn().splitLive;
  const stageColumnStageId = () => stageColumn().stageId;
  const requestedStageSurfaceKey = (): string | null => {
    const projectId = activeProjectId();
    const stage = stageColumnStageId();
    if (stage) return stageSurfaceKey(projectId, stage);
    if (nav() === "settings") return SURFACE_SETTINGS;
    if (nav() === "context" && projectId) {
      return projectConfigSurfaceKey(projectId);
    }
    if (nav() === "chats" && projectId) return chatsSurfaceKey(projectId);
    if (showHome()) return SURFACE_HOME;
    return null;
  };
  const [publishedStageSurfaces, setPublishedStageSurfaces] = createSignal<
    ReadonlySet<string>
  >(new Set());
  const stageOpeningOverChat = () => {
    const key = requestedStageSurfaceKey();
    return Boolean(
      key && !splitLive() && !publishedStageSurfaces().has(key),
    );
  };

  createEffect(() => [activeProjectId(), placeableStageId()] as const, ([projectId, stage]) => {
    if (projectId && stage) void untrack(() => rememberCompanionStage(stage));
  });

  const chatActive = createMemo(
    (previous: ActiveChat | null | undefined): ActiveChat | null => {
      if (showChatTabRail()) return presentedChat();
      if (splitLive()) return presentedChat();
      if (
        stageOpeningOverChat() &&
        previous?.projectId === activeProjectId()
      ) {
        return previous;
      }
      return null;
    },
  );
  const chatSurfaceKey = () => {
    const chat = chatActive();
    return chat ? chatSessionKey(chat.projectId, chat.sessionId) : launchSurface();
  };
  const boundLaunchChat = () => {
    const bound = shell.state.launch?.bound;
    return bound ? chatSessionKey(bound.projectId, bound.sessionId) : null;
  };
  /** The companion a launch from Home opens beside, before any project exists. */
  const launchCompanion = () => {
    const stage = stageColumnStageId();
    return launchSurface() != null && activeProjectId() == null && stage ? stageSurfaceKey(null, stage) : null;
  };
  // The stage stack is built below; the chat gate reads it once it exists.
  const stageStackRef: { current?: ResidentStack } = {};
  const chatStack = useResidentStack(chatSurfaceKey, {
    retain: (key) =>
      key === launchSurface() || retainChatSurface(key, activeProjectId()),
    canPublish: (key) => {
      // The launch stays on screen until its chat can paint with the whole workspace.
      if (key === boundLaunchChat()) return workspaceOpen();
      // A launch and its companion replace Home in one frame.
      const companion = key === launchSurface() ? launchCompanion() : null;
      return companion == null || stageStackRef.current?.prepared(companion) === true;
    },
  });
  const launchPresented = () => {
    const launch = launchSurface();
    return launch != null && chatStack.keys().includes(launch);
  };
  /** Home keeps its frame until the launch submitted from it, and its companion, can paint. */
  const holdingHome = () => {
    const launch = launchSurface();
    return launch != null && activeProjectId() == null && chatStack.displayed() !== launch;
  };
  /** The launch whose bound chat has replaced it on screen. */
  const replacedLaunch = () => {
    const launch = shell.state.launch;
    const chat = boundLaunchChat();
    return launch && chat && chatStack.displayed() === chat ? launch.launchId : null;
  };
  // Focus follows the conversation unless the person moved it elsewhere.
  createEffect(replacedLaunch, (launchId) => {
    if (launchId && untrack(() => focusLeftWith(launchSurfaceKey(launchId)))) untrack(focusComposer);
  });
  createEffect(() => (workspaceRevealed() ? replacedLaunch() : null), (launchId) => {
    if (launchId) untrack(() => shell.closeLaunch(launchId));
  });
  const presentedChatCurrent = () => {
    if (!workspaceMounted()) return null;
    const chat = chatActive();
    if (!chat) return null;
    return {
      value: chat,
      pending:
        chatStack.presence(chatSessionKey(chat.projectId, chat.sessionId)) ===
        "pending",
    };
  };
  // The stage remains visible while chat prepares.
  const stageHandoff = useStageHandoff(
    stageColumnStageId,
    () => presentedChatCurrent(),
    showChatTabRail,
  );
  const presentedStageHandoff = () =>
    isHomePresentation(projectPresentation()) || workspaceMounted()
      ? stageHandoff()
      : null;
  const presentedSplitLive = () => presentedStageColumn().splitLive;
  const showNonChatStage = () => !showChatTabRail() && launchSurface() == null;
  const showStageColumn = () =>
    presentedStageHandoff() != null || showNonChatStage() || holdingHome() ||
    (launchSurface() != null && presentedSplitLive());
  const stageSurfaceActiveKey = (): string | null => {
    if (holdingHome() && launchCompanion() == null) return SURFACE_HOME;
    const projectId = activeProjectId();
    const stage = presentedStageHandoff();
    if (stage) return stageSurfaceKey(projectId, stage);
    if (nav() === "settings") return SURFACE_SETTINGS;
    if (nav() === "context" && projectId) {
      return projectConfigSurfaceKey(projectId);
    }
    if (nav() === "chats" && projectId) return chatsSurfaceKey(projectId);
    if (showHome()) return SURFACE_HOME;
    return null;
  };
  const stageStack = useResidentStack(stageSurfaceActiveKey, {
    retain: (key) =>
      retainStageSurface(key, activeProjectId()),
    canPublish: (key) => {
      const launch = launchSurface();
      return key !== launchCompanion() || (launch != null && chatStack.prepared(launch));
    },
  });
  stageStackRef.current = stageStack;
  const presentedStageColumn = useStageLayoutPresentation({
    projectId: () => activeProjectId(),
    mounted: () => workspaceMounted() || (launchSurface() != null && !holdingHome()),
    column: stageColumn,
    requestedSurface: stageSurfaceActiveKey,
    displayedSurface: stageStack.displayed,
  });
  const markStageSurfaceReady = (key: string) => {
    stageStack.markReady(key);
    setPublishedStageSurfaces((current) => {
      if (current.has(key)) return current;
      return new Set(current).add(key);
    });
  };
  const stageColDual = () =>
    !presentedSplitLive() &&
    ((Boolean(chatStack.pending()) &&
      (Boolean(presentedChatCurrent()) || showNonChatStage())) ||
      (presentedStageHandoff() != null && Boolean(presentedChatCurrent())));
  const chatColDual = () => chatStack.pending() != null;

  return {
    chatStack, stageStack, presentedChatCurrent, launchPresented, holdingHome, stageHandoff, stageOpeningOverChat,
    presentedSplitLive, showStageColumn,
    presentedStageColumn, markStageSurfaceReady, stageColDual, chatColDual
  };
}
