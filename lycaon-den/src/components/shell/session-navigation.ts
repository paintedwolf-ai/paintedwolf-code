import { navigateFromActivity, navigateSessionFromActivity } from "../../platform/navigation/activity-navigation.ts";
import { createEffect, createMemo, untrack } from "solid-js";
import { chatListSortPref } from "../../settings/chat/chat-list-prefs.ts";
import { type ShellScope } from "./shell-scope.ts";
import { beginSessionSnapshotRead } from "../../api/session-snapshot-refresh.ts";
import { cacheSessionChatFromStore, restoreCachedSessionChat } from "../../chat/session/session-chat-cache.ts";
import { isPendingSessionId, type SessionScope } from "../../chat/session/session-scope.ts";
import { type SessionSwitchDeps, runResumeSession, shellSessionSwitchGeneration } from "../../chat/session/session-switch.ts";
import { completeChatHydrationAndReplay } from "../../chat/transcript/projection/message-events.ts";
import { hasDenTranscriptMessages } from "../../chat/transcript/projection/message-transcript.ts";
import { sessionScope } from "../../notices/notice-scope.ts";
import { getEntityRetire, getLycaonClient, noticeReporterFor, connectAppBackend } from "../../platform/connection/app-connection.ts";
import { sessionSummaryFromSession } from "../../store/project-sessions-store.ts";
import { sidebarChatSections, type SidebarChatRow } from "../../store/projects-sidebar-model.ts";
import { type RecentSession } from "../../../shared/app-state-types.ts";
import { prepareProjectScope } from "../../chat/session/prepare-project.ts";
import { resumeChatSession } from "../../chat/session/session-lifecycle.ts";
import { deleteSession, retireSessionLocally, setSessionArchived, type LocalRetirementDeps, type SessionRetirementDeps } from "../../chat/session/session-retirement.ts";
import { resolveSidebarPick } from "../../chat/session/sidebar-pick.ts";
import { focusItemWindow, itemWindowViews, openItemWindow } from "../../platform/windows/item-windows.ts";
import { workspaceContextIsOpen } from "../../platform/windows/workspace-view-registry.ts";
import {
  confirmChatDeleteWithAdmission,
  deleteSessionAdmissionFor,
} from "../../session/confirm-chat-delete.ts";
import { type SwitchKind } from "../../store/shell-store.ts";
import { assertHydratedForeground, createSessionCreation, stageSwitchKind } from "./session-creation.ts";
import { type ShellPaneVisibility } from "./shell-pane-visibility.ts";
import { type ShellSearchState } from "./shell-search-state.ts";

export type SessionNavigation = ReturnType<typeof createSessionNavigation>;

export function createSessionNavigation(options: Pick<ShellScope,
  "shell" | "appStore" | "projects" | "recents" | "projectSessions" | "activeChat" | "showProjects" | "nav">
  & Pick<ShellPaneVisibility, "revealConversation"> & Pick<ShellSearchState, "closeSearch" | "closeCrossbar"> & {
  conversationInLayout: () => boolean;
  closeLauncher: () => void;
  focusComposer: () => void;
  openRunning?: () => void;
}) {
  // Keep the sidebar inventory bound to the current project and order.
  createEffect(() => options.shell.state.activeProjectId, (projectId) => {
    untrack(() => options.projectSessions.setProject(projectId));
  });
  createEffect(chatListSortPref, (sort) => {
    untrack(() => options.projectSessions.setSort(sort));
  });

  const activeChatScope = createMemo(() => {
    const chat = options.activeChat();
    return chat ? { projectId: chat.projectId, sessionId: chat.sessionId } : null;
  });

  /** The sidebar's groups; a selected chat outside them is listed last. */
  const sidebarSections = createMemo(() => {
    const chat = options.activeChat();
    const current = options.appStore.state.currentSession;
    const selected =
      chat && current && current.id === chat.sessionId &&
      current.project_id === options.projectSessions.state.projectId &&
      current.archived_at == null && !current.parent_session_id
        ? { ...sessionSummaryFromSession(current), message_count: options.appStore.state.messages.length }
        : null;
    return sidebarChatSections(
      options.projectSessions.state.rows,
      options.projectSessions.state.sort,
      selected,
    );
  });

  // Internal-only rows leave the chat fresh.
  const onFreshSession = createMemo(
    () =>
      options.nav() === "projects" &&
      options.activeChat() != null &&
      !hasDenTranscriptMessages(options.appStore.state.messages),
  );

  const sessionSwitchDeps = (): SessionSwitchDeps => ({
    // Failed session transitions return to Home.
    returnToHome: () => {
      options.shell.clearToHome();
      options.showProjects();
    },
    clearChatForSessionSwitch: (hydrationLock, projectId) =>
      options.appStore.actions.clearChatForSessionSwitch(hydrationLock, projectId),
    beginSessionResumeSwitch: (hydrationLock, projectId) =>
      options.appStore.actions.beginSessionResumeSwitch(hydrationLock, projectId),
    completeChatSessionHydration: () =>
      completeChatHydrationAndReplay(options.appStore),
    resetChat: () => options.appStore.actions.resetChatForSessionSwitch(),
    reportError: (err, scope) => noticeReporterFor(scope).reportError(err),
    openSession: (scope) =>
      options.shell.commitStageScope({
        projectId: scope.projectId,
        sessionId: scope.sessionId,
        initialPrompt: scope.initialPrompt,
      }),
    setConnected: () => options.shell.setConnection("connected"),
    snapshotSessionChat: () => cacheSessionChatFromStore(options.appStore),
    restoreCachedSessionChat: (scope) =>
      restoreCachedSessionChat(options.appStore, {
        projectId: scope.projectId,
        sessionId: scope.sessionId,
      }),
  });

  const renameSession = async (
    row: { projectId: string; sessionId: string },
    title: string,
  ) => {
    const client = getLycaonClient();
    if (!client) return;
    const read = beginSessionSnapshotRead(options.appStore, row.sessionId);
    try {
      const updated = await client.updateSession(row.sessionId, { title });
      const nextTitle = updated.title?.trim() || title.trim();
      if (read.isCurrent()) {
        options.appStore.actions.setSessionTitle(row.sessionId, nextTitle);
      }
      await options.recents.registerSession({
        projectId: row.projectId,
        sessionId: row.sessionId,
        title: nextTitle,
      });
      void options.projectSessions.refresh();
    } catch (err) {
      noticeReporterFor(sessionScope(row.projectId, row.sessionId)).reportError(err);
    } finally {
      read.finish();
    }
  };

  const openProject = (projectId: string) => navigateFromActivity(() => {
    options.closeSearch();
    const kind = stageSwitchKind(options.shell, projectId);
    enterProject(projectId, kind, { stageSwitchDone: true });
  });

  const enterProject = (
    projectId: string,
    kind: SwitchKind,
    opts?: { stageSwitchDone?: boolean; recent?: RecentSession },
  ) => {
    options.shell.beginStageSwitch({
      projectId,
      kind,
    });
    options.closeLauncher();
    options.showProjects();
    const recent =
      opts?.recent ??
      options.recents.state.recents.find((r) => r.projectId === projectId);
    if (recent) {
      void resumeSession(recent, { kind, stageSwitchDone: opts?.stageSwitchDone });
    } else {
      void startEmptySession(
        { kind: "new-session", projectId },
        { switchKind: kind, stageSwitchDone: opts?.stageSwitchDone },
      );
    }
  };

  const newProject = () => navigateFromActivity(() => {
    options.closeSearch();
    options.closeCrossbar();
    options.closeLauncher();
    options.showProjects();
    // Only focus the composer when this creation still owns the active chat.
    void startEmptySession({ kind: "new-project" }).then((created) => {
      if (created && options.activeChat()) options.focusComposer();
    });
  });

  const goHome = () => navigateFromActivity(() => {
    options.closeSearch();
    options.shell.clearToHome();
    options.closeLauncher();
    options.showProjects();
  });

  const localRetirementDeps = (): LocalRetirementDeps => ({
    activeChat: activeChatScope,
    recents: options.recents,
    retireEntity: (scope, retireOptions) => getEntityRetire()?.session(scope, retireOptions),
    resumeSession: async (next, opts) => { await resumeSession(next, opts); },
    evictConversation: (projectId, sessionId) => {
      options.shell.evictConversation(projectId, sessionId);
      if (options.appStore.state.currentSession?.id === sessionId) {
        options.appStore.actions.clearChatForSessionSwitch("*");
        options.appStore.actions.resetChatForSessionSwitch();
      }
    },
  });

  const sidebarRowAsRecent = (row: SidebarChatRow): RecentSession => ({
    projectId: row.projectId,
    sessionId: row.sessionId,
    title: row.title,
  });

  const sessionRetirementDeps = (): SessionRetirementDeps => ({
    client: getLycaonClient,
    reportError: (error, target) =>
      noticeReporterFor(sessionScope(target.projectId, target.sessionId)).reportError(error),
    removeProjectRow: options.projectSessions.removeRow,
    applyProjectRowPatches: options.projectSessions.applyRowPatches,
    nextPinRank: options.projectSessions.nextPinRank,
    pinnedIds: options.projectSessions.pinnedIds,
    refreshProjectRows: () => void options.projectSessions.refresh(),
    retireLocally: async (target, retireOptions) => {
      if (options.appStore.state.currentSession?.id === target.sessionId) {
        options.appStore.actions.markSessionArchived(target.sessionId, true);
      }
      await retireSessionLocally(localRetirementDeps(), target, retireOptions);
    },
  });

  const archiveSidebarSession = async (row: SidebarChatRow) => {
    await setSessionArchived(sessionRetirementDeps(), sidebarRowAsRecent(row), true);
  };

  const deleteSidebarSession = async (row: SidebarChatRow) => {
    for (;;) {
      const admission = await confirmChatDeleteWithAdmission({
        count: 1,
        projectId: row.projectId,
        chats: [{ sessionId: row.sessionId, title: row.title }],
        client: getLycaonClient(),
        onOpenRunning: options.openRunning,
      });
      if (!admission) return;
      let backgroundChanged = false;
      const deleted = await deleteSession(
        sessionRetirementDeps(),
        sidebarRowAsRecent(row),
        {
          admission: deleteSessionAdmissionFor(admission, row.sessionId),
          onBackgroundChanged: () => {
            backgroundChanged = true;
          },
        },
      );
      if (deleted || !backgroundChanged) return;
    }
  };

  const resumeSession = async (
    row: RecentSession,
    opts?: { kind?: SwitchKind; stageSwitchDone?: boolean; keepStage?: boolean },
  ): Promise<boolean | void> => navigateSessionFromActivity(async () => {
    const navigationGeneration = shellSessionSwitchGeneration.next();
    // A conversation column keeps its split companion during navigation.
    const keepStage = opts?.keepStage ?? options.conversationInLayout();
    if (!keepStage) {
      options.closeSearch();
      options.showProjects();
    }
    const kind = opts?.kind ?? stageSwitchKind(options.shell, row.projectId);
    if (!opts?.stageSwitchDone) {
      options.shell.beginStageSwitch({ projectId: row.projectId, kind });
    }
    // The current session needs no rehydration.
    const fg = activeChatScope();
    const currentId = options.appStore.state.currentSession?.id?.trim();
    if (
      fg &&
      fg.projectId === row.projectId &&
      fg.sessionId === row.sessionId &&
      !options.appStore.state.chatHydrationLock &&
      currentId === row.sessionId
    ) {
      return true;
    }
    let client = getLycaonClient();
    if (!client) {
      try {
        client = await connectAppBackend(options.appStore);
      } catch {
        client = null;
      }
    }
    if (!shellSessionSwitchGeneration.isLatest(navigationGeneration)) return false;
    const hadClient = Boolean(client);
    const scope: SessionScope = {
      projectId: row.projectId,
      sessionId: row.sessionId,
    };
    const applied = await runResumeSession({
      generation: shellSessionSwitchGeneration,
      claimedGeneration: navigationGeneration,
      scope,
      kind,
      deps: {
        ...sessionSwitchDeps(),
        prepareProject: (projectId) =>
          prepareProjectScope(options.appStore, options.projects, projectId),
      },
      hasClient: hadClient,
      hydrate: async ({ shouldApply, signal }) => {
        const activeClient = getLycaonClient();
        if (!activeClient) throw new Error("The app is still starting. Try again in a moment.");
        await resumeChatSession(
          options.appStore,
          activeClient,
          scope.sessionId,
          options.projects.state.projects,
          options.recents,
          { projectId: scope.projectId, shouldApply, signal },
        );
        assertHydratedForeground(options.appStore, scope.sessionId, shouldApply);
      },
      onSessionNotFound: (gone) => {
        getEntityRetire()?.session(gone);
        options.shell.evictConversation(gone.projectId, gone.sessionId);
      },
    });
    if (!hadClient && !keepStage) {
      options.showProjects();
    }
    if (!applied || !shellSessionSwitchGeneration.isLatest(navigationGeneration)) return false;
    const settled = activeChatScope();
    return settled?.projectId === scope.projectId && settled.sessionId === scope.sessionId;
  }, (opts?.keepStage ?? options.conversationInLayout()) ? row.projectId : undefined);

  /** Resolve a sidebar pick from local and peer visibility. */
  const selectSidebarSession = async (row: SidebarChatRow) => navigateSessionFromActivity(async () => {
    void options.revealConversation();
    const subject = activeChatScope();
    const peer = itemWindowViews().find(
      (view) => view.kind === "session" && view.sessionId === row.sessionId,
    );
    const outcome = resolveSidebarPick({
      onScreen: workspaceContextIsOpen({
        kind: "session",
        projectId: row.projectId,
        sessionId: row.sessionId,
      }),
      conversationInLayout: options.conversationInLayout(),
      hasPeerWindow: peer != null,
      isSubject:
        subject?.projectId === row.projectId &&
        subject?.sessionId === row.sessionId,
    });
    switch (outcome) {
      case "reveal":
        await resumeSession(sidebarRowAsRecent(row));
        return;
      case "raise-peer":
        if (peer) void focusItemWindow(peer.label);
        await resumeSession(sidebarRowAsRecent(row), { keepStage: true });
        return;
      case "show-subject":
        options.showProjects();
        return;
      case "select-only":
        await resumeSession(sidebarRowAsRecent(row), { keepStage: true });
        return;
    }
  }, options.conversationInLayout() ? row.projectId : undefined);

  const openSessionInNewWindow = (row: SidebarChatRow) => {
    void openItemWindow({
      kind: "session",
      projectId: row.projectId,
      sessionId: row.sessionId,
      title: row.title || "Chat",
    }).catch((err) => console.debug("[item-window] open session failed", err));
  };

  /** The outgoing chat stays cached until its replacement is addressable. */
  const beginWorkspaceOpening = (label: string): number => {
    if (options.shell.state.activeProjectId) {
      cacheSessionChatFromStore(options.appStore);
      options.appStore.actions.clearChatForSessionSwitch("*");
    }
    return options.shell.beginWorkspaceOpening({ label });
  };

  /** Failed opens release only their own navigation token. */
  const abandonWorkspaceOpening = (token: number) => {
    if (options.shell.state.opening?.token !== token) return;
    options.appStore.actions.resetChatForSessionSwitch();
    options.shell.abandonWorkspaceOpening(token);
    options.showProjects();
  };

  const startEmptySession = createSessionCreation({
    shell: options.shell, appStore: options.appStore, projects: options.projects, recents: options.recents,
    projectSessions: options.projectSessions,
    showProjects: () => options.showProjects(), beginWorkspaceOpening,
    conversationInLayout: () => options.conversationInLayout(), sessionSwitchDeps: sessionSwitchDeps,
  });

  const startNewChat = async (projectId: string) => navigateSessionFromActivity(async () => {
    options.closeSearch();
    void options.revealConversation();
    if (!options.conversationInLayout()) options.showProjects();
    const active = options.activeChat();
    const { chatHydrationLock, currentSession, transcriptSessionId, messages } = options.appStore.state;
    const hasFreshChat =
      active != null &&
      active.projectId === projectId &&
      !chatHydrationLock &&
      currentSession?.id === active.sessionId &&
      transcriptSessionId === active.sessionId &&
      !hasDenTranscriptMessages(messages);
    if (hasFreshChat) {
      options.focusComposer();
      return;
    }
    // Repeated opens share pending session creation.
    const fg = options.shell.state.foreground;
    if (
      fg?.projectId === projectId &&
      fg.sessionId &&
      isPendingSessionId(fg.sessionId)
    ) {
      options.focusComposer();
      return;
    }
    const created = await startEmptySession({ kind: "new-session", projectId });
    if (!created) return false;
    void options.projectSessions.refresh();
    options.focusComposer();
    return true;
  }, options.conversationInLayout() ? projectId : undefined);

  return {
    onFreshSession, sidebarSections, renameSession, openProject, newProject, goHome, sidebarRowAsRecent, sessionRetirementDeps,
    archiveSidebarSession, deleteSidebarSession, resumeSession, selectSidebarSession,
    openSessionInNewWindow, beginWorkspaceOpening, abandonWorkspaceOpening,
    startEmptySession, startNewChat,
  };
}
