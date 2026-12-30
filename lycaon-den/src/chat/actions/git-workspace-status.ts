import type { LycaonClient } from "../../api/client.ts";
import { isApiErrorCode } from "../../api/http.ts";
import type { GitFileEntry, GitStatusSummary } from "../../api/types.ts";

/** One repository's status summary joined with the changed files of the same revision. */
export type GitWorkspaceStatus = Omit<GitStatusSummary, "revision" | "refreshing"> & {
  refreshing?: boolean;
  /** True while derived only from a board pulse before a full status read lands. */
  provisional?: boolean;
  files: GitFileEntry[];
};

const CHANGES_PAGE_LIMIT = 500;
const READ_ATTEMPTS = 3;
const WORKTREE_LOADING_ATTEMPTS = 30;

/**
 * Reads the status summary and the changed files of one published revision.
 * A published revision answers even while a newer one loads; revision zero
 * means the first snapshot is still loading.
 */
export async function loadGitWorkspaceStatus(
  client: Pick<LycaonClient, "getGitStatus" | "listGitChanges">,
  projectId: string,
  repoId: string,
  sessionId?: string,
  worktreeId?: string,
): Promise<GitWorkspaceStatus> {
  let latest: GitStatusSummary | undefined;
  const targetWorktree = worktreeId?.trim() || undefined;
  const maxAttempts = targetWorktree ? WORKTREE_LOADING_ATTEMPTS : READ_ATTEMPTS;
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    const summary = targetWorktree
      ? await client.getGitStatus(projectId, repoId, sessionId, targetWorktree)
      : await client.getGitStatus(projectId, repoId, sessionId);
    latest = summary;
    if (!summary.available) return workspaceStatus(summary, []);
    if (summary.revision !== 0) {
      // A refresh landing between the two reads expires the requested generation.
      const files = await readChanges(client, projectId, repoId, summary.revision, sessionId, targetWorktree).catch((error: unknown) => {
        if (isApiErrorCode(error, ["cursor_generation_expired"])) return undefined;
        throw error;
      });
      if (files) return workspaceStatus(summary, files);
    }
    if (attempt + 1 >= READ_ATTEMPTS && (summary.revision !== 0 || !summary.refreshing)) {
      break;
    }
    await new Promise((resolve) => setTimeout(resolve, attempt < READ_ATTEMPTS ? 25 : 100));
  }
  throw new GitStatusLoadingError(latest?.revision === 0 ? "loading" : "changed");
}

/** Why no coherent snapshot was read: the first one has not published, or each read raced a newer one. */
export type GitStatusLoadingReason = "loading" | "changed";

export class GitStatusLoadingError extends Error {
  readonly reason: GitStatusLoadingReason;

  constructor(reason: GitStatusLoadingReason) {
    super(reason === "loading"
      ? "Git status is still loading. Try again."
      : "Git status changed while loading its files. Try again.");
    this.name = "GitStatusLoadingError";
    this.reason = reason;
  }
}

async function readChanges(
  client: Pick<LycaonClient, "listGitChanges">,
  projectId: string,
  repoId: string,
  revision: number,
  sessionId?: string,
  worktreeId?: string,
): Promise<GitFileEntry[] | undefined> {
  const files: GitFileEntry[] = [];
  let cursor: string | undefined;
  do {
    const page = await client.listGitChanges(projectId, repoId, {
      session_id: sessionId,
      ...(worktreeId ? { worktree_id: worktreeId } : {}),
      revision,
      limit: CHANGES_PAGE_LIMIT,
      ...(cursor ? { cursor } : {}),
    });
    if (page.revision !== revision) return undefined;
    files.push(...page.files);
    cursor = page.next_cursor;
  } while (cursor);
  return files;
}

function workspaceStatus(summary: GitStatusSummary, files: GitFileEntry[]): GitWorkspaceStatus {
  const { revision: _revision, refreshing, ...status } = summary;
  return refreshing ? { ...status, refreshing: true, files } : { ...status, files };
}
