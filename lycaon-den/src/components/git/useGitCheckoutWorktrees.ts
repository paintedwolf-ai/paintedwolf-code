import { createEffect, createMemo, onCleanup, untrack } from "solid-js";
import type { GitWorktreeEntry } from "../../api/types.ts";
import type { GitWorkspaceStatus } from "../../chat/actions/git-workspace-status.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { currentChatId } from "../../store/git-cache-actions.ts";
import { CONTEXT_ACTIONS } from "../context-action-catalog.ts";
import {
  clearRepoWorktreePick,
  groupWorktreeEntries,
  pickRepoWorktree,
  repoWorktreeChoice,
  showDefaultWorktreeAction,
  WORKTREE_KIND_LABELS,
  type RepoWorktreeChoice,
  type WorktreeRowView,
} from "./git-worktree-inspection.ts";
import { worktreeInventoryRecord } from "./worktree-inventory.ts";

type UseGitCheckoutWorktreesOptions = {
  appStore?: AppStore;
  projectId: () => string | undefined;
  repoId: () => string;
  status: () => GitWorkspaceStatus | undefined;
  scopedWorktree: () => boolean;
  boundBranch: () => string | undefined;
  menuOpen: () => boolean;
  onLoadWorktrees?: (repoId: string) => Promise<void>;
  onInspectedTargetChange?: (
    target: { branchLabel: string; shortDir: string; isProjectCheckout: boolean } | undefined,
  ) => void;
};

/** The Git panel's view of the window's worktree inventory and the current chat's pick for one repository. */
export function useGitCheckoutWorktrees(options: UseGitCheckoutWorktreesOptions) {
  const projectId = () => options.projectId()?.trim() ?? "";
  const repoId = () => options.repoId().trim();
  const chatId = () => (options.appStore ? currentChatId(options.appStore.state, projectId()) : "");
  const enabled = () => Boolean(options.appStore && options.onLoadWorktrees && projectId() && repoId());
  let disposed = false;
  onCleanup(() => { disposed = true; });

  const refreshList = async () => {
    const load = options.onLoadWorktrees;
    if (disposed || !enabled() || !load) return;
    await load(repoId()).catch(() => undefined);
  };

  createEffect(
    () => [projectId(), chatId(), repoId(), enabled()].join("\0"),
    () => untrack(() => void refreshList()),
  );
  createEffect(
    () => ({ status: options.status() }),
    (_, previous) => { if (previous) untrack(() => void refreshList()); },
  );
  createEffect(
    options.menuOpen,
    (open, previous) => { if (open && previous !== undefined) untrack(() => void refreshList()); },
  );

  const record = () => (enabled() ? worktreeInventoryRecord(projectId(), chatId(), repoId()) : undefined);
  const choice = createMemo((): RepoWorktreeChoice =>
    enabled() && options.appStore
      ? repoWorktreeChoice(options.appStore, projectId(), repoId(), chatId())
      : { picked: false });
  const worktrees = () => record()?.view?.worktrees ?? [];
  const loading = () => record()?.loading === true;
  const error = () => {
    const failure = record()?.error;
    if (failure === undefined) return undefined;
    return failure instanceof Error ? failure.message : "Could not load worktrees.";
  };
  const showDefaultLabel = () => CONTEXT_ACTIONS[showDefaultWorktreeAction(record()?.view)].label;

  const rowsByGroup = createMemo(() => groupWorktreeEntries(worktrees(), choice().shownWorktreeId));
  const shownRow = createMemo((): WorktreeRowView | undefined => {
    const g = rowsByGroup();
    return [...g.project, ...g.chat, ...g.other].find((row) => row.shown);
  });

  const selectWorktree = (entry: GitWorktreeEntry) => {
    if (!options.appStore || !enabled()) return;
    pickRepoWorktree(options.appStore, projectId(), chatId(), repoId(), entry.worktree_id);
  };
  const showDefault = () => {
    if (!options.appStore || !enabled()) return;
    clearRepoWorktreePick(options.appStore, projectId(), chatId(), repoId());
  };

  const modeInfo = createMemo(() => {
    const row = shownRow();
    if (row) {
      if (row.entry.is_project_checkout) return { label: WORKTREE_KIND_LABELS.projectFolder, testId: "git-checkout-mode-project" };
      if (row.chatWorktree) return { label: WORKTREE_KIND_LABELS.chatWorktree, testId: "git-checkout-mode-worktree" };
      return { label: "Linked worktree", testId: "git-checkout-mode-linked" };
    }
    return options.scopedWorktree()
      ? { label: WORKTREE_KIND_LABELS.chatWorktree, testId: "git-checkout-mode-worktree" }
      : { label: WORKTREE_KIND_LABELS.projectFolder, testId: "git-checkout-mode-project" };
  });

  const displayBranch = createMemo(() => {
    const row = shownRow();
    if (row) return row.branchLabel;
    const raw = options.scopedWorktree() ? options.boundBranch() : options.status()?.branch;
    if (raw) return raw;
    const headShort = options.status()?.head_short?.trim();
    if (options.status()?.detached || headShort) {
      return headShort ? `Detached HEAD (${headShort})` : "Detached HEAD";
    }
    return "No branch";
  });

  const directoryLabel = () => shownRow()?.shortDir;

  createEffect(() => {
    const row = shownRow();
    return row
      ? { branchLabel: row.branchLabel, shortDir: row.shortDir, isProjectCheckout: row.entry.is_project_checkout }
      : undefined;
  }, (target) => {
    untrack(() => options.onInspectedTargetChange?.(target));
  });

  return {
    enabled,
    worktrees,
    loading,
    error,
    choice,
    shownRow,
    showDefaultLabel,
    modeInfo,
    displayBranch,
    directoryLabel,
    refreshList,
    selectWorktree,
    showDefault,
  };
}
