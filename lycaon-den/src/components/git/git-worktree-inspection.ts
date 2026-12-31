// Owns worktree picks and resolves the displayed worktree from the pick and default.
import { flush } from "solid-js";
import { LycaonApiError } from "../../api/http.ts";
import type { GitWorktreeEntry, GitWorktreesView } from "../../api/types.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import {
  currentChatId,
  gitWorktreeTargetKey,
  gitWorktreeTargetVersion,
  resolveGitWorktreeTarget,
} from "../../store/git-cache-actions.ts";
import {
  defaultRepoWorktreeId,
  defaultWorktreeKind,
  findInventoryWorktree,
  loadWorktreeInventory,
  worktreeChoiceScope,
  worktreeInventoryView,
} from "./worktree-inventory.ts";
import { isApiErrorCodeWorktreeMissing } from "../../api/vocab-groups.generated.ts";
import { slashPath } from "../../platform/files/reveal-in-file-manager.ts";

export type WorktreeRowView = {
  entry: GitWorktreeEntry;
  branchLabel: string;
  shortDir: string;
  fullPath: string;
  hasDuplicateBasename: boolean;
  shown: boolean;
  chatWorktree: boolean;
  changeSummary?: string;
};

type GroupedWorktreeRows = {
  project: WorktreeRowView[];
  chat: WorktreeRowView[];
  other: WorktreeRowView[];
};

export type RepoWorktreeChoice = {
  /** The worktree the repository shows: the pick, otherwise the default. */
  shownWorktreeId?: string;
  defaultWorktreeId?: string;
  /** A pick other than the default exists. */
  picked: boolean;
};

function pathSegments(rawPath: string): string[] {
  return slashPath(rawPath).split("/").filter(Boolean);
}

function formatCheckoutBranchLabel(entry: {
  branch?: string;
  detached?: boolean;
  head_short?: string;
}): string {
  const head = entry.head_short?.trim();
  if (entry.detached || !entry.branch?.trim()) {
    return head ? `Detached HEAD (${head})` : "Detached HEAD";
  }
  return entry.branch.trim();
}

/** Product names of a repository's two defaults, keyed by `defaultWorktreeKind`. */
export const WORKTREE_KIND_LABELS = { chatWorktree: "Chat worktree", projectFolder: "Project folder" } as const;

/** How a worktree whose folder is gone is described wherever it is listed. */
export const WORKTREE_NOT_ON_DISK = "Not on disk";

/** A worktree's name where a choice is shown: the project folder by kind, any other worktree by branch. */
export function worktreeEntryLabel(entry: GitWorktreeEntry): string {
  return entry.is_project_checkout ? WORKTREE_KIND_LABELS.projectFolder : formatCheckoutBranchLabel(entry);
}

/** Shortest distinct trailing directory of each worktree path. */
function computeDisambiguatedDirs(entries: readonly GitWorktreeEntry[]): Map<string, { shortDir: string; duplicateBasename: boolean }> {
  const splitById = new Map<string, string[]>();
  const basenameCounts = new Map<string, number>();
  for (const entry of entries) {
    const segs = pathSegments(entry.path);
    splitById.set(entry.worktree_id, segs);
    const base = segs[segs.length - 1] ?? entry.path;
    basenameCounts.set(base, (basenameCounts.get(base) ?? 0) + 1);
  }
  const out = new Map<string, { shortDir: string; duplicateBasename: boolean }>();
  for (const entry of entries) {
    const segs = splitById.get(entry.worktree_id) ?? [];
    const base = segs[segs.length - 1] ?? entry.path;
    const duplicateBasename = (basenameCounts.get(base) ?? 0) > 1;
    let shortDir = base;
    if (duplicateBasename && segs.length > 0) {
      for (let depth = 2; depth <= segs.length; depth++) {
        const candidate = segs.slice(-depth).join("/");
        const collides = entries.some((peer) => {
          if (peer.worktree_id === entry.worktree_id) return false;
          const peerSegs = splitById.get(peer.worktree_id) ?? [];
          return peerSegs.slice(-depth).join("/") === candidate;
        });
        shortDir = candidate;
        if (!collides) break;
      }
    }
    out.set(entry.worktree_id, { shortDir, duplicateBasename });
  }
  return out;
}

export function groupWorktreeEntries(
  entries: readonly GitWorktreeEntry[],
  shownWorktreeId?: string,
): GroupedWorktreeRows {
  const dirs = computeDisambiguatedDirs(entries);
  const project: WorktreeRowView[] = [];
  const chat: WorktreeRowView[] = [];
  const other: WorktreeRowView[] = [];
  const seen = new Set<string>();

  const toRow = (entry: GitWorktreeEntry): WorktreeRowView => {
    const dirInfo = dirs.get(entry.worktree_id) ?? { shortDir: entry.path, duplicateBasename: false };
    const changed = entry.changed_count ?? ((entry.staged_count ?? 0) + (entry.unstaged_count ?? 0));
    const changeSummary = entry.status_cached
      ? entry.dirty
        ? `${changed} changed`
        : "Clean"
      : undefined;
    return {
      entry,
      branchLabel: formatCheckoutBranchLabel(entry),
      shortDir: dirInfo.shortDir,
      fullPath: entry.path,
      hasDuplicateBasename: dirInfo.duplicateBasename,
      shown: Boolean(shownWorktreeId && entry.worktree_id === shownWorktreeId),
      chatWorktree: entry.bound_to_session === true,
      changeSummary,
    };
  };

  for (const entry of entries) {
    if (!entry.is_project_checkout || seen.has(entry.worktree_id)) continue;
    seen.add(entry.worktree_id);
    project.push(toRow(entry));
  }
  for (const entry of entries) {
    if (seen.has(entry.worktree_id)) continue;
    if (entry.bound_to_session || entry.used_by_chat || entry.created_by_chat) {
      seen.add(entry.worktree_id);
      chat.push(toRow(entry));
    }
  }
  for (const entry of entries) {
    if (seen.has(entry.worktree_id)) continue;
    seen.add(entry.worktree_id);
    other.push(toRow(entry));
  }
  return { project, chat, other };
}

function resolveRepoWorktree(view: GitWorktreesView | undefined, pick: string | undefined): RepoWorktreeChoice {
  const defaultWorktreeId = defaultRepoWorktreeId(view);
  const pickId = pick?.trim() || undefined;
  const picked = Boolean(pickId && pickId !== defaultWorktreeId);
  return { shownWorktreeId: picked ? pickId : defaultWorktreeId, defaultWorktreeId, picked };
}

/** The action that returns a repository to its default: the chat worktree when bound, otherwise the project folder. */
export function showDefaultWorktreeAction(view: GitWorktreesView | undefined): "showChatWorktree" | "showProjectFolder" {
  return defaultWorktreeKind(view) === "chatWorktree" ? "showChatWorktree" : "showProjectFolder";
}

/** Reactive worktree choice of a repository for a chat, the window's current chat by default. */
export function repoWorktreeChoice(
  appStore: AppStore,
  projectId: string,
  repoId: string,
  chatId: string = currentChatId(appStore.state, projectId),
): RepoWorktreeChoice {
  return resolveRepoWorktree(
    worktreeInventoryView(projectId, chatId, repoId),
    resolveGitWorktreeTarget(appStore.state, projectId, repoId, chatId),
  );
}

/** Picks a worktree for a repository in a chat; picking the default removes the pick. */
export function pickRepoWorktree(
  appStore: AppStore,
  projectId: string,
  chatId: string,
  repoId: string,
  worktreeId: string,
): void {
  const wid = worktreeId.trim();
  const defaultId = defaultRepoWorktreeId(worktreeInventoryView(projectId, chatId, repoId));
  appStore.actions.setGitWorktreeTarget(projectId, chatId, repoId, wid && wid !== defaultId ? wid : null);
}

export function clearRepoWorktreePick(appStore: AppStore, projectId: string, chatId: string, repoId: string): void {
  appStore.actions.setGitWorktreeTarget(projectId, chatId, repoId, null);
}

/** Picks a worktree named by navigation, resolving its repository from the inventory; an unknown id changes nothing. */
export async function pickNavigatedWorktree(appStore: AppStore, projectId: string, worktreeId: string): Promise<void> {
  const pid = projectId.trim();
  const wid = worktreeId.trim();
  if (!pid || !wid) return;
  const originChatId = currentChatId(appStore.state, pid);
  const originSessionEpoch = appStore.state.sessionViewEpoch;
  const originWorktreeEpoch = appStore.state.gitWorktreeEpoch;
  let found = findInventoryWorktree(pid, wid);
  if (!found) {
    await worktreeChoiceScope()?.refresh(pid).catch(() => undefined);
    if (
      currentChatId(appStore.state, pid) !== originChatId ||
      appStore.state.sessionViewEpoch !== originSessionEpoch ||
      appStore.state.gitWorktreeEpoch !== originWorktreeEpoch
    ) {
      return;
    }
    found = findInventoryWorktree(pid, wid);
  }
  if (found) pickRepoWorktree(appStore, pid, originChatId, found.repoId, wid);
}

type CarriedWorktrees = string | readonly string[] | undefined;

function carriedList(ids: CarriedWorktrees): string[] {
  if (!ids) return [];
  return (typeof ids === "string" ? [ids] : [...ids]).map((id) => id.trim()).filter(Boolean);
}

/** A host refusal naming a carried worktree that is no longer live; matched on the error code only. */
export function isPickRefusal(error: unknown): boolean {
  return error instanceof LycaonApiError && isApiErrorCodeWorktreeMissing(error.code);
}

/**
 * After a pick refusal, refreshes each carried pick's inventory, which drops picks it no longer offers; when it
 * drops none, clears every carried pick. Resolves the dropped ids, or undefined when the request carried no pick.
 */
export async function dropRefusedPicks(carried: {
  projectId: string;
  worktreeIds: CarriedWorktrees;
  chatId?: string;
  originVersions?: ReadonlyMap<string, number>;
}): Promise<ReadonlySet<string> | undefined> {
  const scope = worktreeChoiceScope();
  const ids = carriedList(carried.worktreeIds);
  if (!scope || ids.length === 0) return undefined;
  const pid = carried.projectId.trim();
  const { appStore } = scope;
  const chatId = carried.chatId !== undefined ? carried.chatId.trim() : currentChatId(appStore.state, pid);
  const prefix = gitWorktreeTargetKey(pid, chatId, "");
  const carriedPicks = Object.entries(appStore.state.gitWorktreeTargets ?? {})
    .filter(([key, id]) => key.startsWith(prefix) && ids.includes(id.trim()))
    .map(([key, id]) => {
      const repoId = key.slice(prefix.length);
      return {
        repoId,
        id: id.trim(),
        version: gitWorktreeTargetVersion(appStore.state, pid, chatId, repoId),
      };
    })
    .filter((pick) =>
      carried.originVersions === undefined ||
      carried.originVersions.get(pick.repoId) === pick.version,
    );
  if (carriedPicks.length === 0) return undefined;
  const uniqueIds = new Set(ids);
  const allRequestPicksUnchanged =
    carriedPicks.length === uniqueIds.size &&
    (carried.originVersions === undefined || carriedPicks.length === carried.originVersions.size);
  const client = scope.client();
  if (client) {
    await Promise.all(carriedPicks.map(({ repoId }) =>
      loadWorktreeInventory(client, pid, chatId, repoId).catch(() => undefined)));
  }
  flush();
  const stillPicked = (pick: { repoId: string; id: string; version: number }) =>
    resolveGitWorktreeTarget(appStore.state, pid, pick.repoId, chatId) === pick.id &&
    gitWorktreeTargetVersion(appStore.state, pid, chatId, pick.repoId) === pick.version;
  if (allRequestPicksUnchanged && carriedPicks.every(stillPicked)) {
    for (const { repoId } of carriedPicks) clearRepoWorktreePick(appStore, pid, chatId, repoId);
    flush();
  }
  return new Set(carriedPicks.filter((pick) => !stillPicked(pick)).map((pick) => pick.id));
}

/**
 * Runs a request that carries picked worktree ids. On a pick refusal the refused picks are dropped; a read then
 * retries once without them, and a write never retries.
 */
export async function recoverPickRefusal<T, W extends string | readonly string[]>(
  kind: "read" | "write",
  carried: { projectId: string; worktreeIds: W | undefined; chatId?: string },
  run: (worktreeIds: W | undefined) => Promise<T>,
): Promise<T> {
  const scope = worktreeChoiceScope();
  const pid = carried.projectId.trim();
  const originChatId = carried.chatId !== undefined
    ? carried.chatId.trim()
    : (scope ? currentChatId(scope.appStore.state, pid) : undefined);
  const originVersions = new Map<string, number>();
  if (scope && originChatId !== undefined) {
    const ids = carriedList(carried.worktreeIds);
    const prefix = gitWorktreeTargetKey(pid, originChatId, "");
    for (const [key, id] of Object.entries(scope.appStore.state.gitWorktreeTargets ?? {})) {
      if (key.startsWith(prefix) && ids.includes(id.trim())) {
        const repoId = key.slice(prefix.length);
        originVersions.set(
          repoId,
          gitWorktreeTargetVersion(scope.appStore.state, pid, originChatId, repoId),
        );
      }
    }
  }
  try {
    return await run(carried.worktreeIds);
  } catch (error) {
    if (!isPickRefusal(error)) throw error;
    const dropped = await dropRefusedPicks({
      ...carried,
      chatId: originChatId,
      originVersions,
    });
    if (!dropped || dropped.size === 0 || kind === "write") throw error;
    const remaining = carriedList(carried.worktreeIds).filter((id) => !dropped.has(id));
    const retryIds = typeof carried.worktreeIds === "string"
      ? remaining[0]
      : remaining.length > 0 ? remaining : undefined;
    return run(retryIds as W | undefined);
  }
}
