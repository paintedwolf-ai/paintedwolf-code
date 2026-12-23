import { type ShellScope, type ShellProps } from "./shell-scope.ts";
import { createEffect, createMemo, createSignal, untrack } from "solid-js";
import { isPendingSessionId } from "../../chat/session/session-scope.ts";
import { contributionFrameReady } from "../../contributions/contribution-store.ts";
import { type ProjectSummary } from "../../project/project-summary.ts";
import { isHomePresentation, deriveProjectPresentation, projectScopeSettled, retainMountedProjectPresentation, type ProjectPresentation } from "../../shell/project-presentation.ts";
import { deriveStageScope, holdChatPresence, holdPresentedChat, stabilizeActiveChat, type ActiveChat, type ChatPresence } from "../../shell/stage-scope.ts";
import { workspacePreparation } from "../../shell/workspace-preparation.ts";
import { recordWorkspaceOpen, traceWorkspaceOpening } from "../../shell/workspace-open-diagnostic.ts";
import { isResolved } from "../../store/load-state.ts";
import { useSurfaceReveal } from "../../ui/surface-reveal.ts";
import { launchSurfaceKey } from "../../ui/resident-surfaces.ts";
import { MESSAGE_ROLE, SESSION_STATUS } from "../../api/vocab.generated.ts";

type WorkspacePresentationDependencies =
  Pick<ShellScope, "shell" | "appStore" | "projects" | "recents" | "projectSessions" | "stageScope" | "nav">;

/** Keeps the workspace covered until its regions are ready. */
export function createShellWorkspacePresentation({ shell, appStore, projects, recents,
  projectSessions, stageScope, nav }: WorkspacePresentationDependencies) {
  const sessionListLoaded = (projectId: string) =>
    projectSessions.state.projectId === projectId && projectSessions.state.loaded;

  const workspaceContentSettled = () => {
    const projectId = shell.state.activeProjectId;
    if (!projectId || !sessionListLoaded(projectId)) return false;
    if (appStore.state.chatHydrationLock != null) return false;
    return workspacePreparation(projectId).ready() && workspacePreparation("app").ready();
  };


  const projectPresentation = createMemo<ProjectPresentation>((previous) => {
    const scope = stageScope();
    return retainMountedProjectPresentation(
      previous,
      deriveProjectPresentation({
        projectId: shell.state.activeProjectId,
        projectsLoaded: isResolved(projects.state.registry),
        recentsLoaded: recents.state.loaded,
        contributionsReady: contributionFrameReady(),
        contentSettled: workspaceContentSettled(),
        scope,
      }),
      scope,
    );
  });
  /** Everything the opening veil still waits on, the reveal's paint included. */
  const workspacePending = (): string[] => {
    const projectId = shell.state.activeProjectId;
    if (!projectId) return ["project"];
    const scope = stageScope();
    const blockers = [
      ...(contributionFrameReady() ? [] : ["contributions"]),
      ...(recents.state.loaded ? [] : ["recents"]),
      ...(projectScopeSettled(projectId, scope) ? [] : [`stage-scope:${scope.phase}`]),
      ...(!sessionListLoaded(projectId) ? ["session-list"] : []),
      ...(appStore.state.chatHydrationLock != null ? ["chat-hydration"] : []),
      ...workspacePreparation(projectId).pending(),
      ...workspacePreparation("app").pending().map((name) => `app:${name}`),
    ];
    return blockers.length > 0 || workspaceRevealed() ? blockers : ["paint"];
  };
  const identityReady = () => projectPresentation().ready.identity;
  const workspaceMounted = () => projectPresentation().ready.mounted;
  const workspaceOpen = () => projectPresentation().ready.open;

  /** A new key mounts an opaque cover for each destination. */
  const workspaceVeilKey = (): string | null => {
    if (nav() === "settings") return null;
    const projectId = shell.state.activeProjectId;
    // A project reached through its own launch is already painted.
    if (projectId && shell.state.launch?.bound?.projectId === projectId) return null;
    if (projectId) return `project:${projectId}`;
    const opening = shell.state.opening;
    return opening ? `opening:${opening.token}` : null;
  };
  const workspaceVeilLabel = () => {
    const projectId = shell.state.activeProjectId;
    if (projectId) return projects.summary(projectId)?.displayName?.trim() || "Project";
    return shell.state.opening?.label;
  };
  const workspaceVeilNotice = () => {
    const projectId = shell.state.activeProjectId;
    return projectId ? workspacePreparation(projectId).notice() : undefined;
  };

  const activeProjectId = () => shell.state.activeProjectId;
  const [paintProjectId, setPaintProjectId] = createSignal(untrack(activeProjectId));
  const workspaceReveal = useSurfaceReveal({
    ready: () => paintProjectId() === activeProjectId() && workspaceOpen(),
    deferInitialReveal: true,
  });
  createEffect(activeProjectId, (projectId, previousProjectId) => {
    if (previousProjectId === undefined || projectId === previousProjectId) return;
    workspaceReveal.reset();
    setPaintProjectId(projectId);
  });
  const workspaceRevealed = () => {
    const projectId = activeProjectId();
    return projectId !== null && paintProjectId() === projectId && workspaceReveal.ready();
  };
  // Navigation ends the current diagnostic recording.
  createEffect(workspaceVeilKey, (key) => {
    if (key) return recordWorkspaceOpen(key, workspaceRevealed);
  });
  traceWorkspaceOpening(workspaceVeilKey, workspacePending, workspaceRevealed);
  /** The rail's chat list paints on the workspace's frame. */
  const sidebarChatsPublished = () =>
    workspaceRevealed() &&
    projectSessions.state.projectId === shell.state.activeProjectId &&
    projectSessions.state.loaded;
  /** Status chips prepare after the project mounts. */
  const railStatusProject = createMemo((): string | null =>
    workspaceMounted() ? projectPresentation().projectId : null,
  );

  const showHome = () =>
    nav() === "projects" && !shell.state.launch && isHomePresentation(projectPresentation());

  const launchSurface = () => {
    const launch = shell.state.launch;
    return nav() === "projects" && launch ? launchSurfaceKey(launch.launchId) : null;
  };

  /** A chat replacing a Home launch waits until its admitted user message is in the transcript or the session errors. */
  const chatPayloadAvailable = (chat: ActiveChat): boolean => {
    const bound = shell.state.launch?.bound;
    if (!bound || bound.projectId !== chat.projectId || bound.sessionId !== chat.sessionId) {
      return true;
    }
    void appStore.state.transcript.revision;
    if (appStore.state.chatHydrationLock != null || appStore.state.transcriptSessionId !== chat.sessionId) {
      return false;
    }
    if (appStore.state.currentSession?.id === chat.sessionId && appStore.state.currentSession.status === SESSION_STATUS.ERROR) {
      return true;
    }
    return appStore.state.messages.some((message) => message.role === MESSAGE_ROLE.USER);
  };

  return {
    showHome,
    launchSurface,
    chatPayloadAvailable,
    projectPresentation, identityReady, workspaceMounted, workspaceOpen, workspacePending,
    workspaceRevealed, workspaceVeilKey, workspaceVeilLabel, workspaceVeilNotice,
    sidebarChatsPublished, railStatusProject,
  };
}

export function createWorkspaceIdentity(props: Pick<ShellProps, "shell" | "appStore" | "projects">) {
  const activeProject = createMemo(() => {
    const id = props.shell.state.activeProjectId;
    return id ? props.projects.byId(id) : undefined;
  });

  const stageScope = createMemo(() =>
    deriveStageScope(props.shell.state, props.appStore.state),
  );

  const activeChat = (): ActiveChat | null => {
    const fg = props.shell.state.foreground;
    if (!fg?.projectId || !fg.sessionId || isPendingSessionId(fg.sessionId)) {
      return null;
    }
    return { projectId: fg.projectId, sessionId: fg.sessionId };
  };

  // Stable scope ids retain chat identity.
  const readyChat = createMemo((prev: ActiveChat | null | undefined): ActiveChat | null => {
    const scope = stageScope();
    return stabilizeActiveChat(
      prev,
      scope.project_id,
      scope.session_id,
      scope.phase === "ready" &&
        contributionFrameReady(),
    );
  });

  const presentedChat = createMemo(
    (prev: ActiveChat | null | undefined): ActiveChat | null =>
      holdPresentedChat(prev, readyChat(), {
        currentSessionId: props.appStore.state.currentSession?.id,
        transcriptSessionId: props.appStore.state.transcriptSessionId,
        hydrationLock: props.appStore.state.chatHydrationLock,
        projectId: props.shell.state.activeProjectId,
      }),
  );

  // Same-project switches retain the outgoing chat.
  const chatPresence = createMemo((prev: ChatPresence | undefined) =>
    holdChatPresence(prev, stageScope()),
  );

  const homeSummaries = createMemo<ProjectSummary[]>(() => props.projects.summaries());

  return { activeProject, activeChat, stageScope, readyChat, presentedChat, chatPresence, homeSummaries };
}
