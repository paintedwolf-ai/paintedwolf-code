import { For, Show, createMemo, createSignal } from "solid-js";
import type { GitWorktreeEntry } from "../../api/types.ts";
import { DenButton } from "../primitives/DenButton.tsx";
import { Scrollport } from "../primitives/Scrollport.tsx";
import { WORKTREE_KIND_LABELS, WORKTREE_NOT_ON_DISK, groupWorktreeEntries, type WorktreeRowView } from "./git-worktree-inspection.ts";

type GitWorktreeSelectorProps = {
  worktrees: readonly GitWorktreeEntry[];
  shownWorktreeId?: string;
  /** A pick other than the default exists. */
  picked: boolean;
  showDefaultLabel: string;
  loading?: boolean;
  error?: string;
  onSelectWorktree: (entry: GitWorktreeEntry) => void;
  onShowDefault: () => void;
  onRetry?: () => void;
  onOpenInFiles?: () => void;
};

export function GitWorktreeSelector(props: GitWorktreeSelectorProps) {
  const [expandedIds, setExpandedIds] = createSignal<Set<string>>(new Set());

  const toggleExpand = (worktreeId: string) => {
    setExpandedIds((prev) => {
      const next = new Set(prev);
      if (next.has(worktreeId)) next.delete(worktreeId);
      else next.add(worktreeId);
      return next;
    });
  };

  const groups = createMemo(() =>
    groupWorktreeEntries(props.worktrees, props.shownWorktreeId),
  );

  const hasAnyRows = () =>
    groups().project.length > 0 || groups().chat.length > 0 || groups().other.length > 0;

  const renderGroup = (title: string, testId: string, rows: () => readonly WorktreeRowView[]) => (
    <Show when={rows().length > 0}>
      <div class="git-worktrees__group" data-testid={testId}>
        <div class="git-checkout__label">{title}</div>
        <ul class="git-worktrees__list">
          <For each={rows()} keyed={(row) => row.entry.worktree_id}>
            {(row) => {
              const expanded = () => expandedIds().has(row().entry.worktree_id);
              return (
                <li class="git-worktrees__row">
                  <button
                    type="button"
                    class={["git-checkout__branch-option git-worktrees__option", { "git-worktrees__option--inspected": row().shown }]}
                    data-testid="git-worktree-option"
                    data-worktree-id={row().entry.worktree_id}
                    aria-current={row().shown ? "true" : undefined}
                    disabled={!row().entry.available}
                    onClick={() => props.onSelectWorktree(row().entry)}
                  >
                    <span class="git-worktrees__primary">
                      <span class="git-worktrees__branch">{row().branchLabel}</span>
                      <code
                        class="git-worktrees__dir"
                        data-testid="git-worktree-dir"
                      >
                        {expanded() ? row().fullPath : row().shortDir}
                      </code>
                    </span>
                    <span class="git-worktrees__badges">
                      <Show when={row().shown}>
                        <span
                          class="git-checkout__hint"
                          data-testid="git-worktree-badge-shown"
                        >
                          Showing
                        </span>
                      </Show>
                      <Show when={row().chatWorktree}>
                        <span
                          class="git-checkout__hint"
                          data-testid="git-worktree-badge-chat"
                        >
                          {WORKTREE_KIND_LABELS.chatWorktree}
                        </span>
                      </Show>
                      <Show when={row().changeSummary}>
                        {(summary) => (
                          <span
                            class="git-checkout__hint"
                            data-testid="git-worktree-badge-changes"
                          >
                            {summary()}
                          </span>
                        )}
                      </Show>
                      <Show when={!row().entry.available}>
                        <span
                          class="git-checkout__hint"
                          data-testid="git-worktree-badge-unavailable"
                        >
                          {WORKTREE_NOT_ON_DISK}
                        </span>
                      </Show>
                    </span>
                  </button>
                  <Show when={row().hasDuplicateBasename}>
                    <button
                      type="button"
                      class="git-strip__scope-unpin git-worktrees__expand"
                      data-testid="git-worktree-expand-path"
                      aria-expanded={expanded() ? "true" : "false"}
                      aria-label={
                        expanded()
                          ? `Show short path for ${row().branchLabel}`
                          : `Show full path for ${row().branchLabel}`
                      }
                      onClick={() => toggleExpand(row().entry.worktree_id)}
                    >
                      {expanded() ? "Short path" : "Full path"}
                    </button>
                  </Show>
                </li>
              );
            }}
          </For>
        </ul>
      </div>
    </Show>
  );

  return (
    <div class="git-worktrees" data-testid="git-worktree-selector">
      <div class="git-worktrees__header">
        <span class="git-checkout__label">Worktrees</span>
        <span class="git-worktrees__header-actions">
          <Show when={props.picked}>
            <button
              type="button"
              class="git-strip__scope-unpin"
              data-testid="git-worktree-show-default"
              onClick={() => props.onShowDefault()}
            >
              {props.showDefaultLabel}
            </button>
          </Show>
          <Show when={props.onOpenInFiles} keyed>
            {(openInFiles) => (
              <DenButton
                variant="ghost"
                compact
                data-testid="git-open-in-files"
                onClick={() => openInFiles()}
              >
                Open in Files
              </DenButton>
            )}
          </Show>
        </span>
      </div>

      <Show when={props.error}>
        <div class="git-checkout__worktree" data-testid="git-worktrees-error">
          <p>{props.error}</p>
          <Show when={props.onRetry} keyed>
            {(retry) => (
              <DenButton
                variant="link"
                data-testid="retry-worktrees"
                disabled={props.loading}
                onClick={() => retry()}
              >
                Retry worktrees
              </DenButton>
            )}
          </Show>
        </div>
      </Show>

      <Show when={hasAnyRows()}>
        <Scrollport
          class="git-checkout__branches git-worktrees__scroll"
          contentClass="git-checkout__branches-content"
        >
          {renderGroup(WORKTREE_KIND_LABELS.projectFolder, "git-worktrees-group-project", () => groups().project)}
          {renderGroup("Used by this chat", "git-worktrees-group-chat", () => groups().chat)}
          {renderGroup("Other worktrees", "git-worktrees-group-other", () => groups().other)}
        </Scrollport>
      </Show>
    </div>
  );
}
