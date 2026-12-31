import { loadFailed, loaded, unloaded } from "./load-state.ts";
import type { StoreSetter } from "solid-js";
import type { AppState, AppStoreActions } from "./app-state-model.ts";

let worktreeChoiceSeq = 0;

/** Monotonic sequence of the most recent worktree choice mutation in this window. */
export function currentWorktreeChoiceSeq(): number {
  return worktreeChoiceSeq;
}

/** Sequence at which this repository's pick last changed, or 0 if untouched. */
export function gitWorktreeTargetVersion(
  state: Pick<AppState, "gitWorktreeTargetVersions">,
  projectId: string,
  chatId: string,
  repoId: string,
): number {
  return state.gitWorktreeTargetVersions?.[gitWorktreeTargetKey(projectId, chatId, repoId)] ?? 0;
}

// All worktree picks use this key and the window's chat for the project.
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

export function clearGitView(draft: AppState): void {
  draft.gitProjectId = undefined;
  draft.gitStatus = unloaded();
  draft.gitRepos = undefined;
  draft.gitActiveRepoId = undefined;
  draft.gitScopePin = undefined;
}

/** Repository ids belong to one project, so a chat of another project starts without them. */
export function enterGitProject(draft: AppState, projectId: string | undefined): void {
  const pid = projectId?.trim();
  if (!pid || draft.gitProjectId === pid) return;
  if (draft.gitProjectId) clearGitView(draft);
  draft.gitProjectId = pid;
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
    setGitRepos(repos, activeRepoId, projectId) {
      setState((s) => {
        enterGitProject(s, projectId);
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
        if (!s.gitWorktreeTargetVersions) s.gitWorktreeTargetVersions = {};
        const prev = s.gitWorktreeTargets[key] ?? "";
        if (prev === next) return;
        if (next) {
          s.gitWorktreeTargets[key] = next;
        } else {
          delete s.gitWorktreeTargets[key];
        }
        worktreeChoiceSeq += 1;
        s.gitWorktreeTargetVersions[key] = worktreeChoiceSeq;
        s.gitWorktreeEpoch = (s.gitWorktreeEpoch ?? 0) + 1;
      });
    },
    clearGitWorktreeTargets(projectId, chatId) {
      const prefix = projectChatPrefix(projectId, chatId);
      setState((s) => {
        if (!s.gitWorktreeTargets) return;
        if (!s.gitWorktreeTargetVersions) s.gitWorktreeTargetVersions = {};
        let changed = false;
        for (const key of Object.keys(s.gitWorktreeTargets)) {
          if (key.startsWith(prefix)) {
            delete s.gitWorktreeTargets[key];
            worktreeChoiceSeq += 1;
            s.gitWorktreeTargetVersions[key] = worktreeChoiceSeq;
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
