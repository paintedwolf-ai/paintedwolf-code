import { loadFailed, loaded } from "./load-state.ts";
import type { StoreSetter } from "solid-js";
import type { AppState, AppStoreActions } from "./app-state-model.ts";

// Single definition of the worktree pick key and the window's chat for a project; every pick read and write derives from these.
export function gitWorktreeTargetKey(projectId: string, chatId: string, repoId: string): string {
  return `${projectId.trim()}\u0000${chatId.trim()}\u0000${repoId.trim()}`;
}

function projectChatPrefix(projectId: string, chatId: string): string {
  return `${projectId.trim()}\u0000${chatId.trim()}\u0000`;
}

/** The window's current chat when it belongs to the project, otherwise empty. */
export function currentChatId(state: Pick<AppState, "currentSession">, projectId: string): string {
  const session = state.currentSession;
  return session && session.project_id?.trim() === projectId.trim() ? session.id?.trim() ?? "" : "";
}

/** The worktree picked for a repository in a chat; the chat defaults to the window's current chat. */
export function resolveGitWorktreeTarget(
  state: Pick<AppState, "gitWorktreeTargets" | "currentSession">,
  projectId: string,
  repoId: string,
  chatId: string = currentChatId(state, projectId),
): string | undefined {
  const pid = projectId.trim();
  const rid = repoId.trim();
  if (!pid || !rid) return undefined;
  const target = state.gitWorktreeTargets?.[gitWorktreeTargetKey(pid, chatId, rid)]?.trim();
  return target || undefined;
}

/** Picked worktree ids of one chat in a project, sorted. */
export function chatWorktreePicks(
  state: Pick<AppState, "gitWorktreeTargets">,
  projectId: string,
  chatId: string,
): string[] {
  const prefix = projectChatPrefix(projectId, chatId);
  const out = new Set<string>();
  for (const [key, value] of Object.entries(state.gitWorktreeTargets ?? {})) {
    if (key.startsWith(prefix) && value.trim()) out.add(value.trim());
  }
  return [...out].sort();
}

export function createGitCacheActions(setState: StoreSetter<AppState>): Pick<AppStoreActions,
  | "setGitStatus"
  | "setGitStatusLoadFailed"
  | "setGitRepos"
  | "setGitScopePin"
  | "clearGitScopePin"
  | "setGitWorktreeTarget"
  | "clearGitWorktreeTargets"> {
  return {
    setGitStatus(status) {
      setState((s) => {
        s.gitStatus = loaded(status);
      });
    },
    setGitStatusLoadFailed(err) {
      setState((s) => {
        // A failed refresh preserves the displayed repository status.
        s.gitStatus = loadFailed(err, s.gitStatus);
      });
    },
    setGitRepos(repos, activeRepoId) {
      setState((s) => {
        s.gitRepos = repos;
        s.gitActiveRepoId = activeRepoId;
      });
    },
    setGitScopePin(pin) {
      setState((s) => {
        s.gitScopePin = pin;
      });
    },
    clearGitScopePin() {
      setState((s) => {
        s.gitScopePin = null;
      });
    },
    setGitWorktreeTarget(projectId, chatId, repoId, worktreeId) {
      const key = gitWorktreeTargetKey(projectId, chatId, repoId);
      const next = worktreeId?.trim() ?? "";
      setState((s) => {
        if (!s.gitWorktreeTargets) s.gitWorktreeTargets = {};
        const prev = s.gitWorktreeTargets[key] ?? "";
        if (prev === next) return;
        if (next) {
          s.gitWorktreeTargets[key] = next;
        } else {
          delete s.gitWorktreeTargets[key];
        }
        s.gitWorktreeEpoch = (s.gitWorktreeEpoch ?? 0) + 1;
      });
    },
    clearGitWorktreeTargets(projectId, chatId) {
      const prefix = projectChatPrefix(projectId, chatId);
      setState((s) => {
        if (!s.gitWorktreeTargets) return;
        let changed = false;
        for (const key of Object.keys(s.gitWorktreeTargets)) {
          if (key.startsWith(prefix)) {
            delete s.gitWorktreeTargets[key];
            changed = true;
          }
        }
        if (changed) {
          s.gitWorktreeEpoch = (s.gitWorktreeEpoch ?? 0) + 1;
        }
      });
    },
  };
}
