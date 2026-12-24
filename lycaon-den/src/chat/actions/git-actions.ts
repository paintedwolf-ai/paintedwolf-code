import type { LycaonClient } from "../../api/client.ts";
import type { GitRemoteRef } from "../../api/http-capabilities/git.ts";
import type {
  GitBranchEntry,
  GitCommitRequest,
  GitDiscardReview,
  GitMutationResult,
  GitRepoEntry,
  GitStashRequest,
  GitWorktreeLandResult,
  GitWorktreeView,
} from "../../api/types.ts";
import { loadGitWorkspaceStatus, type GitWorkspaceStatus } from "./git-workspace-status.ts";
import {
  refreshGitRepos,
  refreshGitStatus,
  runGitWrite,
  unavailableStatus,
  type GitProjection,
} from "./git-status-reads.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { resolveGitWorktreeTarget } from "../../store/git-cache-actions.ts";
import { invalidateWorkspace } from "../../files/source/workspace-invalidation.ts";
import { recoverPickRefusal } from "../../components/git/git-worktree-inspection.ts";
import { worktreeChoiceScope } from "../../components/git/worktree-inventory.ts";

export type WorktreeLandOutcome = GitWorktreeLandResult & {
  current?: string;
};

function errorDetails(err: unknown): Record<string, unknown> {
  if (typeof err !== "object" || err === null) return {};
  const details = (err as { details?: unknown }).details;
  if (typeof details !== "object" || details === null) return {};
  return details as Record<string, unknown>;
}

function isWorktreeLandBlocked(err: unknown): boolean {
  if (typeof err !== "object" || err === null) return false;
  return (err as { code?: unknown }).code === "worktree_land_blocked";
}

function landBlockedOutcome(err: unknown): WorktreeLandOutcome {
  const d = errorDetails(err);
  const reason = typeof d.reason === "string" ? d.reason : "";
  const base =
    typeof d.base_branch === "string" ? d.base_branch : "";
  const conflicts = Array.isArray(d.conflicts)
    ? d.conflicts.filter((p): p is string => typeof p === "string")
    : [];
  const current = typeof d.current === "string" ? d.current : undefined;
  return {
    landed: false,
    base_branch: base,
    commits: 0,
    reason,
    conflicts,
    ...(current ? { current } : {}),
  };
}

/**
 * A write's projection displaced any read in flight, including the first repository-set load.
 * A failed write re-reads in its place without holding the error, or `busy`, behind that read.
 */
function rereadAfterFailedWrite(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  sessionId: string | undefined,
  projection: GitProjection,
): void {
  void refreshGitStatus(appStore, client, projectId, sessionId, { projection });
}

async function publishGitWrite(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  sessionId: string | undefined,
  projection: GitProjection,
  settle: () => Promise<GitWorkspaceStatus>,
): Promise<GitWorkspaceStatus> {
  let status: GitWorkspaceStatus;
  try {
    status = await settle();
  } catch (err) {
    rereadAfterFailedWrite(appStore, client, projectId, sessionId, projection);
    throw err;
  }
  if (projection.current()) appStore.actions.setGitStatus(status);
  await refreshGitRepos(appStore, client, projectId, sessionId, projection);
  return status;
}

function applyGitWrite(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  sessionId: string | undefined,
  worktreeId: string | undefined,
  projection: GitProjection,
  write: (worktreeId: string | undefined) => Promise<GitMutationResult>,
): Promise<GitWorkspaceStatus> {
  return publishGitWrite(appStore, client, projectId, sessionId, projection, async () => {
    let result: GitMutationResult;
    try {
      result = await recoverPickRefusal("write", { projectId, worktreeIds: worktreeId?.trim() || undefined }, write);
    } finally {
      // A failed write can still change the working tree.
      invalidateWorkspace(client, projectId);
    }
    const resolvedWorktree = worktreeId?.trim() || result.worktree_id?.trim() || undefined;
    return loadGitWorkspaceStatus(client, projectId, result.repo_id || repoId, sessionId, resolvedWorktree);
  });
}

export async function listBranches(
  client: LycaonClient,
  projectId: string,
  repoId: string,
  sessionId?: string,
  worktreeId?: string,
): Promise<GitBranchEntry[]> {
  if (!projectId.trim() || !repoId.trim()) return [];
  const view = await recoverPickRefusal("read", { projectId, worktreeIds: worktreeId?.trim() || undefined }, (wt) => wt
    ? client.listGitBranches(projectId, repoId, sessionId, wt)
    : client.listGitBranches(projectId, repoId, sessionId));
  return view.branches;
}

export function checkoutBranch(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  branch: string,
  create: boolean,
  sessionId?: string,
  worktreeId?: string,
  expectedHead?: string,
): Promise<GitWorkspaceStatus> {
  const target = worktreeId?.trim() || resolveGitWorktreeTarget(appStore.state, projectId, repoId);
  const req = {
    branch,
    create,
    ...(expectedHead ? { expected_head: expectedHead } : {}),
  };
  return runGitWrite(appStore, (projection) => applyGitWrite(appStore, client, projectId, repoId, sessionId, target,
    projection, (wt) => wt
      ? client.checkoutGit(projectId, repoId, req, sessionId, wt)
      : client.checkoutGit(projectId, repoId, req, sessionId)));
}

/** Reads what a discard would take away now, for the person to confirm. */
export function reviewDiscard(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  sessionId?: string,
): Promise<GitDiscardReview> {
  const target = resolveGitWorktreeTarget(appStore.state, projectId, repoId);
  // A refused pick fails the review: another checkout's work is not the answer.
  return recoverPickRefusal("write", { projectId, worktreeIds: target }, (wt) =>
    client.getGitDiscardReview(projectId, repoId, sessionId, wt));
}

/** Discards the reviewed work; false when it has changed since the review. */
export async function discardAll(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  version: string,
  sessionId?: string,
): Promise<boolean> {
  const target = resolveGitWorktreeTarget(appStore.state, projectId, repoId);
  try {
    await runGitWrite(appStore, (projection) => applyGitWrite(appStore, client, projectId, repoId, sessionId, target,
      projection, (wt) => client.discardGit(projectId, repoId, version, sessionId, wt)));
    return true;
  } catch (err) {
    if ((err as { code?: unknown }).code === "git_state_changed") return false;
    throw err;
  }
}

export function pushChanges(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  sessionId?: string,
  worktreeId?: string,
  remoteRef?: GitRemoteRef,
): Promise<GitWorkspaceStatus> {
  const target = worktreeId?.trim() || resolveGitWorktreeTarget(appStore.state, projectId, repoId);
  return runGitWrite(appStore, (projection) => applyGitWrite(appStore, client, projectId, repoId, sessionId, target,
    projection, (wt) => (wt || remoteRef)
      ? client.pushGit(projectId, repoId, sessionId, wt, remoteRef)
      : client.pushGit(projectId, repoId, sessionId)));
}

export function pullChanges(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  sessionId?: string,
  worktreeId?: string,
  remoteRef?: GitRemoteRef,
): Promise<GitWorkspaceStatus> {
  const target = worktreeId?.trim() || resolveGitWorktreeTarget(appStore.state, projectId, repoId);
  return runGitWrite(appStore, (projection) => applyGitWrite(appStore, client, projectId, repoId, sessionId, target,
    projection, (wt) => (wt || remoteRef)
      ? client.pullGit(projectId, repoId, sessionId, wt, remoteRef)
      : client.pullGit(projectId, repoId, sessionId)));
}

export function initRepo(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  rootId: string,
  sessionId?: string,
): Promise<GitWorkspaceStatus> {
  return runGitWrite(appStore, (projection) => publishGitWrite(appStore, client, projectId, sessionId, projection, async () => {
    let repo: GitRepoEntry;
    try {
      repo = await client.createGitRepo(projectId, { root_id: rootId });
    } finally {
      invalidateWorkspace(client, projectId);
    }
    return repo.available && repo.repo_id
      ? loadGitWorkspaceStatus(client, projectId, repo.repo_id, sessionId)
      : unavailableStatus(repo.root_ids);
  }));
}

export function commitChanges(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  message: string,
  sessionId?: string,
  worktreeId?: string,
  options?: Omit<GitCommitRequest, "message">,
): Promise<GitWorkspaceStatus> {
  const target = worktreeId?.trim() || resolveGitWorktreeTarget(appStore.state, projectId, repoId);
  const req: GitCommitRequest = { message, ...options };
  return runGitWrite(appStore, (projection) => applyGitWrite(appStore, client, projectId, repoId, sessionId, target,
    projection, (wt) => wt
      ? client.commitGit(projectId, repoId, req, sessionId, wt)
      : client.commitGit(projectId, repoId, req, sessionId)));
}

export function stashChanges(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  repoId: string,
  sessionId?: string,
  worktreeId?: string,
  req: GitStashRequest = {},
): Promise<GitWorkspaceStatus> {
  const target = worktreeId?.trim() || resolveGitWorktreeTarget(appStore.state, projectId, repoId);
  return runGitWrite(appStore, (projection) => applyGitWrite(appStore, client, projectId, repoId, sessionId, target,
    projection, (wt) => wt
      ? client.stashGit(projectId, repoId, req, sessionId, wt)
      : client.stashGit(projectId, repoId, req, sessionId)));
}

export async function draftCommitMessage(
  client: LycaonClient,
  projectId: string,
  repoId: string,
  sessionId?: string,
  worktreeId?: string,
): Promise<string> {
  const resp = await recoverPickRefusal("read", { projectId, worktreeIds: worktreeId?.trim() || undefined }, (wt) => wt
    ? client.draftGitCommitMessage(projectId, repoId, sessionId, wt)
    : client.draftGitCommitMessage(projectId, repoId, sessionId));
  return resp.message;
}

export async function refreshWorktree(
  client: LycaonClient,
  projectId: string,
  sessionId: string,
): Promise<GitWorktreeView | undefined> {
  if (!projectId.trim() || !sessionId.trim()) return undefined;
  return client.getGitWorktree(sessionId);
}

export function bindWorktree(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  sessionId: string,
  repoId: string,
  branch?: string,
): Promise<GitWorktreeView> {
  // Binding changes the chat's default, so its picks go before the write's projection begins.
  appStore.actions.clearGitWorktreeTargets(projectId, sessionId);
  return runGitWrite(appStore, async (projection) => {
    let view: GitWorktreeView;
    try {
      view = await client.bindGitWorktree(sessionId, {
        repo_id: repoId,
        branch: branch?.trim() || `session/${sessionId}`,
      });
    } catch (err) {
      rereadAfterFailedWrite(appStore, client, projectId, sessionId, projection);
      throw err;
    } finally {
      // A failed create can retain a recoverable binding on the host.
      invalidateWorkspace(client, projectId, sessionId);
      void worktreeChoiceScope()?.refresh(projectId);
    }
    await refreshGitStatus(appStore, client, projectId, sessionId, { projection });
    return view;
  });
}

export function landWorktree(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  sessionId: string,
): Promise<WorktreeLandOutcome> {
  return runGitWrite(appStore, async (projection) => {
    try {
      return await client.landGitWorktree(sessionId);
    } catch (err) {
      if (isWorktreeLandBlocked(err)) {
        return landBlockedOutcome(err);
      }
      throw err;
    } finally {
      invalidateWorkspace(client, projectId);
      void worktreeChoiceScope()?.refresh(projectId);
      await refreshGitStatus(appStore, client, projectId, sessionId, { projection }).catch(
        () => undefined,
      );
    }
  });
}

export function unbindWorktree(
  appStore: AppStore,
  client: LycaonClient,
  projectId: string,
  sessionId: string,
): Promise<void> {
  appStore.actions.clearGitWorktreeTargets(projectId, sessionId);
  return runGitWrite(appStore, async (projection) => {
    try {
      await client.deleteGitWorktree(sessionId);
    } catch (err) {
      rereadAfterFailedWrite(appStore, client, projectId, sessionId, projection);
      throw err;
    } finally {
      invalidateWorkspace(client, projectId, sessionId);
      void worktreeChoiceScope()?.refresh(projectId);
    }
    await refreshGitStatus(appStore, client, projectId, sessionId, { projection });
  });
}
