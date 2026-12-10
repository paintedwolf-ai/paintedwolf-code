// Builds a Files root's worktree actions from its repository's inventory and the chat's choice.
import type { GitWorktreesView } from "../../api/types.ts";
import type { ContextMenuItem } from "../../components/ContextMenu.tsx";
import { bindContextAction, contextAction } from "../../components/context-actions.ts";
import {
  WORKTREE_KIND_LABELS,
  WORKTREE_NOT_ON_DISK,
  clearRepoWorktreePick,
  groupWorktreeEntries,
  pickRepoWorktree,
  repoWorktreeChoice,
  showDefaultWorktreeAction,
  worktreeEntryLabel,
  type RepoWorktreeChoice,
  type WorktreeRowView,
} from "../../components/git/git-worktree-inspection.ts";
import {
  defaultRepoWorktreeId,
  defaultWorktreeKind,
  worktreeChoiceScope,
  worktreeInventoryView,
} from "../../components/git/worktree-inventory.ts";
import { currentChatId } from "../../store/git-cache-actions.ts";
import { workspaceRootCheckout } from "../source/files-checkout-scope.ts";

/** Project folder first, then the chat's worktree, then the rest by latest activity. */
function menuRows(view: GitWorktreesView, chatWorktreeId: string | undefined): WorktreeRowView[] {
  const grouped = groupWorktreeEntries(view.worktrees);
  const rows = [...grouped.project, ...grouped.chat, ...grouped.other];
  const rank = (row: WorktreeRowView) =>
    row.entry.is_project_checkout ? 0 : row.entry.worktree_id === chatWorktreeId ? 1 : 2;
  return rows.sort((a, b) =>
    rank(a) - rank(b) || (b.entry.last_activity_at ?? "").localeCompare(a.entry.last_activity_at ?? ""));
}

function worktreeItems(
  view: GitWorktreesView,
  choice: RepoWorktreeChoice,
  pick: (worktreeId: string) => void,
): ContextMenuItem[] {
  const chatWorktreeId = defaultWorktreeKind(view) === "chatWorktree" ? defaultRepoWorktreeId(view) : undefined;
  return menuRows(view, chatWorktreeId).map((row): ContextMenuItem => {
    const id = row.entry.worktree_id;
    const label = worktreeEntryLabel(row.entry);
    const checked = id === choice.shownWorktreeId;
    const testId = "files-ctx-worktree-option";
    if (!row.entry.available) return { label, description: WORKTREE_NOT_ON_DISK, checked, disabled: true, testId };
    const description = row.entry.is_project_checkout
      ? row.branchLabel
      : id === chatWorktreeId
        ? `${WORKTREE_KIND_LABELS.chatWorktree} · ${row.shortDir}`
        : row.shortDir;
    return bindContextAction({ label, description, checked, testId, onSelect: () => pick(id) });
  });
}

/** The worktree actions of a project root: choose among two or more worktrees, and return to the default after a pick. */
export function rootWorktreeMenuItems(projectId: string, rootId: string): ContextMenuItem[] {
  const scope = worktreeChoiceScope();
  const repoId = workspaceRootCheckout(projectId, rootId)?.repoId;
  if (!scope || !repoId) return [];
  const { appStore } = scope;
  const chatId = currentChatId(appStore.state, projectId);
  const view = worktreeInventoryView(projectId, chatId, repoId);
  const choice = repoWorktreeChoice(appStore, projectId, repoId, chatId);
  const items: ContextMenuItem[] = [];
  if (view && view.worktrees.length >= 2) {
    items.push(contextAction("showWorktree", {
      testId: "files-ctx-show-worktree",
      submenu: worktreeItems(view, choice, (worktreeId) => pickRepoWorktree(appStore, projectId, chatId, repoId, worktreeId)),
    }));
  }
  if (choice.picked) {
    items.push(contextAction(showDefaultWorktreeAction(view), {
      testId: "files-ctx-show-default-worktree",
      onSelect: () => clearRepoWorktreePick(appStore, projectId, chatId, repoId),
    }));
  }
  return items;
}
