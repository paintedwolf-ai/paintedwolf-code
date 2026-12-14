import { createStore } from "solid-js";
import { SESSION_CREATE_PENDING_ID } from "../chat/session/session-scope.ts";
import type { SidecarConnectionStatus } from "../platform/connection/backend.ts";
import { persistAppStateInBackground } from "./app-state-background-write.ts";
import { getAppStateSnapshot } from "./app-state-snapshot.ts";

export type DraftTarget =
  | { kind: "new-project" }
  | { kind: "new-session"; projectId: string };

type ShellForeground = {
  projectId: string;
  sessionId: string;
  initialPrompt?: true;
} | null;

export type SwitchKind = "same-project" | "cross-project";

/** A workspace opening for a project the sidecar has not named yet. */
export type WorkspaceOpening = {
  /** Ordinal of this open; a stale continuation or abandon with an older token is ignored. */
  token: number;
  /** What the veil calls the workspace until the project record exists. */
  label: string;
};

/** A submitted Home idea shown as its chat before the host names one. */
type LaunchForeground = {
  launchId: string;
  /** The chat the host bound, kept until that chat replaces the launch on screen. */
  bound?: { projectId: string; sessionId: string };
};

export type ShellStoreState = {
  connection: SidecarConnectionStatus;
  activeProjectId: string | null;
  foreground: ShellForeground;
  /** The foreground conversation is a Home launch that has not handed off yet. */
  launch: LaunchForeground | null;
  /** The veil is up ahead of a project id; Home may not paint until the switch lands or the open is abandoned. */
  opening: WorkspaceOpening | null;
};

function persistSelectedScope(scope: { projectId: string; sessionId: string }): void {
  const projectId = scope.projectId.trim();
  const sessionId = scope.sessionId.trim();
  if (!projectId || !sessionId || sessionId === SESSION_CREATE_PENDING_ID) return;
  void persistAppStateInBackground({
    lastActiveProjectId: projectId,
    lastActiveSessionId: sessionId,
  });
}

function clearPersistedSelection(): void {
  void persistAppStateInBackground({
    lastActiveProjectId: undefined,
    lastActiveSessionId: undefined,
    lastSessionSnapshot: undefined,
  });
}

function clearPersistedSessionIfSelected(projectId: string, sessionId: string): void {
  const state = getAppStateSnapshot();
  const matchesSelected =
    state.lastActiveProjectId?.trim() === projectId &&
    state.lastActiveSessionId?.trim() === sessionId;
  const rawSnap = state.lastSessionSnapshot as { scope?: { projectId?: string; sessionId?: string } } | undefined;
  const matchesSnap =
    rawSnap?.scope?.projectId?.trim() === projectId &&
    rawSnap?.scope?.sessionId?.trim() === sessionId;
  if (!matchesSelected && !matchesSnap) return;
  void persistAppStateInBackground({
    ...(matchesSelected ? { lastActiveSessionId: undefined } : {}),
    ...(matchesSnap ? { lastSessionSnapshot: undefined } : {}),
  });
}

export function createShellStore(initialConnection: SidecarConnectionStatus) {
  let current: ShellStoreState = {
    connection: initialConnection,
    activeProjectId: null,
    foreground: null,
    launch: null,
    opening: null,
  };
  const [published, publish] = createStore({ ...current });
  const state: ShellStoreState = {
    get connection() {
      void published.connection;
      return current.connection;
    },
    get activeProjectId() {
      void published.activeProjectId;
      return current.activeProjectId;
    },
    get foreground() {
      void published.foreground;
      return current.foreground;
    },
    get launch() {
      void published.launch;
      return current.launch;
    },
    get opening() {
      void published.opening;
      return current.opening;
    },
  };
  let openingTokens = 0;

  function setState(patch: Partial<ShellStoreState>) {
    // Navigation guards and callers read the new state before Solid flushes effects.
    current = { ...current, ...patch };
    publish((draft) => {
      Object.assign(draft, patch);
    });
  }

  /** A launch outlives navigation only into the chat it was bound to. */
  function launchInto(projectId: string, sessionId?: string): LaunchForeground | null {
    const bound = current.launch?.bound;
    if (!bound || bound.projectId !== projectId) return null;
    return sessionId === undefined || bound.sessionId === sessionId ? current.launch : null;
  }

  function clearToHome(opts?: { preservePersistedSelection?: boolean }) {
    setState({
      activeProjectId: null,
      foreground: null,
      launch: null,
      opening: null,
    });
    if (!opts?.preservePersistedSelection) {
      clearPersistedSelection();
    }
  }

  return {
    state,
    setConnection(connection: SidecarConnectionStatus) {
      setState({ connection });
    },
    beginStageSwitch(opts: { projectId: string; kind: SwitchKind }) {
      if (opts.kind === "cross-project") {
        setState({
          activeProjectId: opts.projectId,
          foreground: null,
          launch: launchInto(opts.projectId),
          opening: null,
        });
      } else {
        setState({
          activeProjectId: opts.projectId,
          launch: launchInto(opts.projectId),
          opening: null,
        });
      }
    },
    /**
     * Leaves the current surface for a workspace whose project does not exist yet.
     * The restore target is untouched, so an open that never lands is not restored.
     */
    beginWorkspaceOpening(opts: { label: string }): number {
      const token = ++openingTokens;
      setState({
        activeProjectId: null,
        foreground: null,
        launch: null,
        opening: { token, label: opts.label },
      });
      return token;
    },
    /** Returns home only if the token matches the current open. */
    abandonWorkspaceOpening(token: number) {
      if (current.opening?.token !== token) return;
      clearToHome();
    },
    /** Shows a Home launch as the foreground conversation. */
    openLaunch(launchId: string) {
      setState({
        activeProjectId: null,
        foreground: null,
        launch: { launchId },
        opening: null,
      });
    },
    /** Names the chat a foreground launch hands off to. */
    bindLaunch(launchId: string, bound: { projectId: string; sessionId: string }) {
      if (current.launch?.launchId !== launchId) return;
      setState({ launch: { launchId, bound } });
    },
    /** Drops a launch unless navigation already moved elsewhere. */
    closeLaunch(launchId: string) {
      if (current.launch?.launchId !== launchId) return;
      setState({ launch: null });
    },
    commitStageScope(opts: {
      projectId: string;
      sessionId: string;
      initialPrompt?: true;
    }) {
      setState({
        activeProjectId: opts.projectId,
        foreground: {
          projectId: opts.projectId,
          sessionId: opts.sessionId,
          ...(opts.initialPrompt ? { initialPrompt: true } : {}),
        },
        launch: launchInto(opts.projectId, opts.sessionId),
        opening: null,
      });
      persistSelectedScope({ projectId: opts.projectId, sessionId: opts.sessionId });
    },
    clearToHome,
    evictConversation(projectId: string, sessionId: string) {
      const fg = current.foreground;
      if (fg?.projectId === projectId && fg.sessionId === sessionId) {
        setState({ foreground: null });
      }
      clearPersistedSessionIfSelected(projectId.trim(), sessionId.trim());
    },
    evictProjectConversations(projectId: string) {
      if (current.activeProjectId === projectId) {
        clearToHome();
      }
    },
  };
}

export type ShellStore = ReturnType<typeof createShellStore>;
