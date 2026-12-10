import { For, Show, createEffect, createMemo, createSignal, createUniqueId } from "solid-js";
import type { GitWorktreeEntry } from "../../api/types.ts";
import { createAnchoredPopoverFocus } from "../../platform/interaction/modal-focus-trap.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import { currentChatId } from "../../store/git-cache-actions.ts";
import { CONTEXT_ACTIONS } from "../context-action-catalog.ts";
import { AnchoredSurface } from "../primitives/AnchoredSurface.tsx";
import { resolveScope } from "../git-repo-scope.ts";
import { GitWorktreeSelector } from "./GitWorktreeSelector.tsx";
import {
  clearRepoWorktreePick,
  formatCheckoutBranchLabel,
  pickRepoWorktree,
  repoWorktreeChoice,
  showDefaultWorktreeAction,
} from "./git-worktree-inspection.ts";
import { worktreeChoiceScope, worktreeInventoryRecord } from "./worktree-inventory.ts";

type FilesCheckoutPickerProps = {
  projectId: string;
  appStore: AppStore;
};

export function FilesCheckoutPicker(props: FilesCheckoutPickerProps) {
  const id = createUniqueId();
  const [open, setOpen] = createSignal(false);
  const [selectedRepoId, setSelectedRepoId] = createSignal("");
  let triggerRef: HTMLButtonElement | undefined;
  let surfaceRef: HTMLDivElement | undefined;

  createAnchoredPopoverFocus(open, () => surfaceRef, {
    trigger: () => triggerRef,
    onEscape: () => setOpen(false),
  });

  const projectId = () => props.projectId.trim();
  const chatId = () => currentChatId(props.appStore.state, projectId());
  const repos = createMemo(() =>
    (props.appStore.state.gitRepos ?? []).filter((r) => r.available && !!r.repo_id?.trim()));

  const activeRepoId = createMemo(() => {
    const manual = selectedRepoId().trim();
    const list = repos();
    if (manual && list.some((r) => r.repo_id === manual)) return manual;
    const scoped = resolveScope(
      list,
      props.appStore.state.gitActiveRepoId ?? "",
      props.appStore.state.gitScopePin ?? null,
    );
    if (scoped.kind === "repo") return scoped.repoId;
    return list[0]?.repo_id?.trim() ?? "";
  });

  createEffect(open, (isOpen) => {
    if (isOpen) void worktreeChoiceScope()?.refresh(projectId());
  });

  const record = () => worktreeInventoryRecord(projectId(), chatId(), activeRepoId());
  const choice = createMemo(() => repoWorktreeChoice(props.appStore, projectId(), activeRepoId(), chatId()));

  const showPicker = createMemo(() => {
    if (!activeRepoId()) return false;
    if (repos().some((r) => r.repo_id && (worktreeInventoryRecord(projectId(), chatId(), r.repo_id).view?.worktrees.length ?? 0) > 1)) {
      return true;
    }
    return choice().picked;
  });

  const buttonLabel = createMemo(() => {
    const shownId = choice().shownWorktreeId;
    const match = shownId ? record().view?.worktrees.find((w) => w.worktree_id === shownId) : undefined;
    if (!match || match.is_project_checkout) return "Project folder";
    return formatCheckoutBranchLabel(match);
  });

  const selectEntry = (entry: GitWorktreeEntry) => {
    if (!projectId() || !activeRepoId()) return;
    pickRepoWorktree(props.appStore, projectId(), chatId(), activeRepoId(), entry.worktree_id);
    setOpen(false);
  };

  const showDefault = () => {
    if (!projectId() || !activeRepoId()) return;
    clearRepoWorktreePick(props.appStore, projectId(), chatId(), activeRepoId());
  };

  const errorMessage = () => {
    const failure = record().error;
    if (failure === undefined) return undefined;
    return failure instanceof Error ? failure.message : "Could not load worktrees.";
  };

  return (
    <Show when={showPicker()}>
      <button
        ref={triggerRef}
        type="button"
        class="den-files-history-button den-files-checkout-trigger"
        data-testid="files-checkout-picker"
        aria-label={`Show worktree: ${buttonLabel()}`}
        aria-haspopup="dialog"
        aria-expanded={open() ? "true" : "false"}
        aria-controls={`${id}-popover`}
        onClick={() => setOpen((v) => !v)}
      >
        <span aria-hidden="true">⎇</span>
        <span class="den-files-checkout-trigger__label">{buttonLabel()}</span>
      </button>
      <Show when={open()}>
        <AnchoredSurface
          ref={(el) => {
            surfaceRef = el;
          }}
          id={`${id}-popover`}
          anchor={() => triggerRef}
          role="dialog"
          ariaLabel="Show worktree"
          testId="files-checkout-popover"
          minWidth={280}
          onDismiss={() => setOpen(false)}
          onEscape={() => setOpen(false)}
        >
          <Show when={repos().length > 1}>
            <div class="git-worktrees__repos" role="group" aria-label="Repository">
              <For each={repos()}>
                {(repo) => (
                  <button
                    type="button"
                    class="git-strip__scope-unpin"
                    data-testid="files-checkout-repo"
                    aria-pressed={repo.repo_id === activeRepoId() ? "true" : "false"}
                    onClick={() => setSelectedRepoId(repo.repo_id ?? "")}
                  >
                    {repo.label}
                  </button>
                )}
              </For>
            </div>
          </Show>
          <GitWorktreeSelector
            worktrees={record().view?.worktrees ?? []}
            shownWorktreeId={choice().shownWorktreeId}
            picked={choice().picked}
            showDefaultLabel={CONTEXT_ACTIONS[showDefaultWorktreeAction(record().view)].label}
            loading={record().loading}
            error={errorMessage()}
            onSelectWorktree={selectEntry}
            onShowDefault={showDefault}
            onRetry={() => void worktreeChoiceScope()?.refresh(projectId())}
          />
        </AnchoredSurface>
      </Show>
    </Show>
  );
}
