import { createStore, markRaw } from "solid-js";
import type { SidecarConnectionStatus } from "../platform/connection/backend.ts";
import { persistAppStateInBackground } from "./app-state-background-write.ts";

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

function persistLastActiveProject(projectId: string | undefined): void {
  void persistAppStateInBackground({ lastActiveProjectId: projectId });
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
      for (const [key, value] of Object.entries(patch) as [keyof ShellStoreState, ShellStoreState[keyof ShellStoreState]][]) {
        // `published.foreground` is a replacement-notified token for `current.foreground`, not a leaf-tracked container.
        if (key === "foreground") {
          draft.foreground = value ? markRaw({ ...(value as NonNullable<ShellForeground>) }) : null;
        } else {
          (draft as Record<string, unknown>)[key] = value;
        }
      }
    });
  }

  /** A launch outlives navigation only into the chat it was bound to. */
  function launchInto(projectId: string, sessionId?: string): LaunchForeground | null {
    const bound = current.launch?.bound;
    if (!bound || bound.projectId !== projectId) return null;
    return sessionId === undefined || bound.sessionId === sessionId ? current.launch : null;
  }

  function clearToHome() {
    setState({
      activeProjectId: null,
      foreground: null,
      launch: null,
      opening: null,
    });
    persistLastActiveProject(undefined);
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
      persistLastActiveProject(opts.projectId);
    },
    clearToHome,
    evictConversation(projectId: string, sessionId: string) {
      const fg = current.foreground;
      if (fg?.projectId === projectId && fg.sessionId === sessionId) {
        setState({ foreground: null });
      }
    },
    evictProjectConversations(projectId: string) {
      if (current.activeProjectId === projectId) {
        clearToHome();
      }
    },
  };
}

export type ShellStore = ReturnType<typeof createShellStore>;
