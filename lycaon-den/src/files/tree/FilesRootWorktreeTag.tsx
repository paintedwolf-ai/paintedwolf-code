// Names the worktree a Files root shows whenever that is not the project folder by default.
import { Show, createMemo } from "solid-js";
import {
  WORKTREE_KIND_LABELS,
  repoWorktreeChoice,
  worktreeEntryLabel,
} from "../../components/git/git-worktree-inspection.ts";
import { defaultWorktreeKind, worktreeChoiceScope, worktreeInventoryView } from "../../components/git/worktree-inventory.ts";
import { currentChatId } from "../../store/git-cache-actions.ts";
import { workspaceRootCheckout } from "../source/files-checkout-scope.ts";

type RootWorktreeTag = { text: string; tooltip: string; picked: boolean };

/** Describes the displayed root; a pick waiting for the workspace to republish does not change it. */
function rootWorktreeTag(projectId: string, rootId: string): RootWorktreeTag | undefined {
  const scope = worktreeChoiceScope();
  const root = workspaceRootCheckout(projectId, rootId);
  if (!scope || !root?.repoId) return undefined;
  const chatId = currentChatId(scope.appStore.state, projectId);
  const view = worktreeInventoryView(projectId, chatId, root.repoId);
  const choice = repoWorktreeChoice(scope.appStore, projectId, root.repoId, chatId);
  const picked = choice.picked && root.worktreeId !== undefined && choice.shownWorktreeId === root.worktreeId;
  if (root.branchId === "" && !picked) return undefined;
  const entry = root.worktreeId ? view?.worktrees.find((w) => w.worktree_id === root.worktreeId) : undefined;
  const projectFolder = entry ? entry.is_project_checkout : root.branchId === "";
  const text = entry ? worktreeEntryLabel(entry) : projectFolder ? WORKTREE_KIND_LABELS.projectFolder : "Worktree";
  const departs = picked || (choice.defaultWorktreeId !== undefined && root.worktreeId !== choice.defaultWorktreeId);
  if (!departs) return { text, tooltip: `${WORKTREE_KIND_LABELS.chatWorktree} · ${root.path}`, picked };
  const shown = projectFolder ? WORKTREE_KIND_LABELS.projectFolder.toLowerCase() : text;
  const instead = WORKTREE_KIND_LABELS[defaultWorktreeKind(view)].toLowerCase();
  return { text, tooltip: `Showing ${shown} instead of ${instead} · ${root.path} · Git uses it too`, picked };
}

export function FilesRootWorktreeTag(props: { projectId: string; rootId: string }) {
  const tag = createMemo(() => rootWorktreeTag(props.projectId, props.rootId));
  return (
    <Show when={tag()}>
      {(current) => (
        <span
          class="den-files-tree__worktree-tag"
          data-testid="files-root-worktree-tag"
          data-picked={current().picked ? "true" : undefined}
          data-tip={current().tooltip}
        >
          {current().text}
        </span>
      )}
    </Show>
  );
}
