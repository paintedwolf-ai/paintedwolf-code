// The window's repository inventories and default rule supply picks, labels, and entry lookups.
import { createEffect, createMemo, createRoot, createSignal, getOwner, onCleanup, runWithOwner, untrack, type Accessor } from "solid-js";
import type { LycaonClient } from "../../api/client.ts";
import type { GitRepoEntry, GitWorktreeEntry, GitWorktreesView } from "../../api/types.ts";
import { subscribeSourceInvalidation } from "../../files/source/source-invalidation.ts";
import { SOURCE_REFRESH_IDLE_MS, SOURCE_REFRESH_MAX_WAIT_MS } from "../../files/source/source-refresh.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { createBoundedDebouncedAsyncScheduler } from "../../store/coalesced-async.ts";
import {
  chatWorktreePicks,
  currentChatId,
  currentWorktreeChoiceSeq,
  gitWorktreeTargetKey,
  gitWorktreeTargetVersion,
} from "../../store/git-cache-actions.ts";

type WorktreeInventoryClient = Pick<LycaonClient, "listGitWorktrees">;

type WorktreeInventoryRecord = {
  view?: GitWorktreesView;
  /** The last load's failure, cleared by the next successful load. */
  error?: unknown;
  loading: boolean;
};

const EMPTY_RECORD: WorktreeInventoryRecord = { loading: false };
const records = new Map<string, WorktreeInventoryRecord>();
const flights = new Map<string, Promise<GitWorktreesView>>();
const publishListeners = new Set<(
  projectId: string,
  chatId: string,
  repoId: string,
  view: GitWorktreesView,
  requestedSeq: number,
) => void>();
const [revision, setRevision] = createSignal(0);

function patchRecord(key: string, next: Partial<WorktreeInventoryRecord>): void {
  records.set(key, { ...(records.get(key) ?? EMPTY_RECORD), ...next });
  setRevision((n) => n + 1);
}

/** Default to the chat's bound worktree or, if unbound, its project folder regardless of availability. */
function repoDefault(view: GitWorktreesView | undefined): { id?: string; kind: "chatWorktree" | "projectFolder" } {
  const bound = view?.bound_worktree_id?.trim();
  if (bound) return { id: bound, kind: "chatWorktree" };
  return { id: view?.project_checkout_id?.trim() || undefined, kind: "projectFolder" };
}

export function defaultRepoWorktreeId(view: GitWorktreesView | undefined): string | undefined {
  return repoDefault(view).id;
}

/** Whether the default is the chat's bound worktree or the project folder. */
export function defaultWorktreeKind(view: GitWorktreesView | undefined): "chatWorktree" | "projectFolder" {
  return repoDefault(view).kind;
}

/** Reactive inventory record for a repository as seen by one chat. */
export function worktreeInventoryRecord(projectId: string, chatId: string, repoId: string): WorktreeInventoryRecord {
  void revision();
  return records.get(gitWorktreeTargetKey(projectId, chatId, repoId)) ?? EMPTY_RECORD;
}

/** Reactive worktree list for a repository as seen by one chat. */
export function worktreeInventoryView(projectId: string, chatId: string, repoId: string): GitWorktreesView | undefined {
  return worktreeInventoryRecord(projectId, chatId, repoId).view;
}

/** The loaded entry with this worktree id in a project, with its repository. */
export function findInventoryWorktree(
  projectId: string,
  worktreeId: string | undefined,
): { repoId: string; entry: GitWorktreeEntry; view: GitWorktreesView } | undefined {
  void revision();
  const wid = worktreeId?.trim() ?? "";
  if (!wid) return undefined;
  const prefix = `${projectId.trim()}\u0000`;
  for (const [key, record] of records) {
    if (!key.startsWith(prefix)) continue;
    const view = record.view;
    const entry = view?.worktrees.find((w) => w.worktree_id === wid);
    if (view && entry) return { repoId: key.slice(key.lastIndexOf("\u0000") + 1), entry, view };
  }
  return undefined;
}

/** Loads a repository's worktrees for a chat; concurrent loads of one key share one request. */
export function loadWorktreeInventory(
  client: WorktreeInventoryClient,
  projectId: string,
  chatId: string,
  repoId: string,
): Promise<GitWorktreesView> {
  const pid = projectId.trim();
  const cid = chatId.trim();
  const rid = repoId.trim();
  const key = gitWorktreeTargetKey(pid, cid, rid);
  const existing = flights.get(key);
  if (existing) return existing;
  const requestedSeq = currentWorktreeChoiceSeq();
  patchRecord(key, { loading: true });
  const flight = client.listGitWorktrees(pid, rid, cid || undefined).then(
    (view) => {
      patchRecord(key, { view, error: undefined, loading: false });
      for (const listener of publishListeners) listener(pid, cid, rid, view, requestedSeq);
      return view;
    },
    (error: unknown) => {
      patchRecord(key, { error, loading: false });
      throw error;
    },
  );
  flights.set(key, flight);
  const settle = () => { if (flights.get(key) === flight) flights.delete(key); };
  flight.then(settle, settle);
  return flight;
}

/** @internal Test isolation: tests share this module-level inventory. */
export function resetWorktreeInventoryForTests(): void {
  records.clear();
  flights.clear();
  setRevision((n) => n + 1);
}

/** Drops a chat's picks that its repository's inventory no longer offers or that equal the default. */
function reconcilePicks(
  appStore: AppStore,
  projectId: string,
  chatId: string,
  repoId: string,
  view: GitWorktreesView,
  requestedSeq: number,
): void {
  const key = gitWorktreeTargetKey(projectId, chatId, repoId);
  const pick = appStore.state.gitWorktreeTargets?.[key]?.trim();
  if (!pick) return;
  if (gitWorktreeTargetVersion(appStore.state, projectId, chatId, repoId) > requestedSeq) return;
  const entry = view.worktrees.find((w) => w.worktree_id === pick);
  if (!entry || !entry.available || pick === defaultRepoWorktreeId(view)) {
    appStore.actions.setGitWorktreeTarget(projectId, chatId, repoId, null);
  }
}

type WorktreeChoiceScope = {
  /** Picked worktree ids of the project for the window's current chat; derived from the store's picks. */
  pickedWorktreeIds: (projectId: string) => readonly string[] | undefined;
  /** Reloads every repository inventory of the project for the window's current chat; never rejects. */
  refresh: (projectId: string) => Promise<void>;
  appStore: AppStore;
  client: () => LycaonClient | null;
  dispose: () => void;
};

let windowScope: WorktreeChoiceScope | undefined;

/** The window's worktree choice scope, once `createWorktreeChoiceScope` has run. */
export function worktreeChoiceScope(): WorktreeChoiceScope | undefined {
  return windowScope;
}

function sameIds(a: readonly string[] | undefined, b: readonly string[] | undefined): boolean {
  return (a?.join("\u0000") ?? "") === (b?.join("\u0000") ?? "");
}

function availableRepoIds(repos: readonly GitRepoEntry[] | undefined): string[] {
  return (repos ?? []).flatMap((r) => (r.available && r.repo_id?.trim() ? [r.repo_id.trim()] : []));
}

/** Load the active project's inventories and reconcile the window's picks on each publication. */
export function createWorktreeChoiceScope(options: {
  appStore: AppStore;
  client: () => LycaonClient | null;
  activeProjectId: () => string | null | undefined;
  /** Loads a project's repositories when the store does not hold the current chat's set. */
  loadRepos: (client: LycaonClient, projectId: string, chatId: string) => Promise<readonly GitRepoEntry[]>;
}): WorktreeChoiceScope {
  const { appStore, client } = options;
  return createRoot((dispose) => {
    const owner = getOwner();
    const pickedByProject = new Map<string, Accessor<readonly string[] | undefined>>();
    const pickedWorktreeIds = (projectId: string) => {
      const pid = projectId.trim();
      let memo = pickedByProject.get(pid);
      if (!memo) {
        const created = runWithOwner(owner, () => createMemo((): readonly string[] | undefined => {
          const ids = chatWorktreePicks(appStore.state, pid, currentChatId(appStore.state, pid));
          return ids.length > 0 ? ids : undefined;
        }, { equals: sameIds }));
        if (!created) return undefined;
        memo = created;
        pickedByProject.set(pid, memo);
      }
      return memo();
    };

    const projectRepoIds = async (c: LycaonClient, projectId: string, chatId: string): Promise<string[]> => {
      // The store's repository set belongs to the current chat's project.
      if (chatId && appStore.state.gitRepos !== undefined) return availableRepoIds(appStore.state.gitRepos);
      return availableRepoIds(await options.loadRepos(c, projectId, chatId));
    };

    const refresh = async (projectId: string): Promise<void> => {
      const c = untrack(client);
      const pid = projectId.trim();
      if (!c || !pid) return;
      const chatId = untrack(() => currentChatId(appStore.state, pid));
      const repoIds = await untrack(() => projectRepoIds(c, pid, chatId)).catch(() => []);
      await Promise.all(repoIds.map((rid) => loadWorktreeInventory(c, pid, chatId, rid).catch(() => undefined)));
    };

    const onPublish = (
      projectId: string,
      chatId: string,
      repoId: string,
      view: GitWorktreesView,
      requestedSeq: number,
    ) => reconcilePicks(appStore, projectId, chatId, repoId, view, requestedSeq);
    publishListeners.add(onPublish);
    onCleanup(() => publishListeners.delete(onPublish));

    // Repository-set publishes that keep the same repositories leave the inventories as they are.
    const scopeKey = createMemo(() => {
      const pid = options.activeProjectId()?.trim() ?? "";
      const chatId = pid ? currentChatId(appStore.state, pid) : "";
      const repos = chatId ? availableRepoIds(appStore.state.gitRepos).join("\u0000") : "";
      return { c: client(), pid, chatId, repos };
    }, { equals: (a, b) => a.c === b.c && a.pid === b.pid && a.chatId === b.chatId && a.repos === b.repos });
    createEffect(scopeKey, ({ c, pid }) => {
      if (c && pid) void refresh(pid);
    });

    const invalidated = new Set<string>();
    const invalidationRefresh = createBoundedDebouncedAsyncScheduler(async () => {
      const pids = [...invalidated];
      invalidated.clear();
      await Promise.all(pids.map(refresh));
    }, SOURCE_REFRESH_IDLE_MS, SOURCE_REFRESH_MAX_WAIT_MS);
    onCleanup(invalidationRefresh.cancel);
    onCleanup(subscribeSourceInvalidation((scope) => {
      const pid = untrack(() => options.activeProjectId()?.trim() ?? "");
      if (!pid || scope.projectId !== pid) return;
      invalidated.add(pid);
      invalidationRefresh.schedule();
    }));

    const scope: WorktreeChoiceScope = {
      pickedWorktreeIds,
      refresh,
      appStore,
      client,
      dispose: () => {
        if (windowScope === scope) windowScope = undefined;
        dispose();
      },
    };
    windowScope = scope;
    return scope;
  });
}
