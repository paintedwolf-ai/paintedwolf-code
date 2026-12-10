// @vitest-environment jsdom
import { flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import type { GitWorktreeEntry, GitWorktreesView } from "../../api/types.ts";
import type { ContextMenuItem } from "../../components/ContextMenu.tsx";
import { WORKTREE_NOT_ON_DISK, repoWorktreeChoice, worktreeEntryLabel } from "../../components/git/git-worktree-inspection.ts";
import { resetWorktreeInventoryForTests } from "../../components/git/worktree-inventory.ts";
import { CATALOG_CHATS, CATALOG_PROJECT as P, WORKTREE_INVENTORY_SHAPES, catalogDefault, type WorktreeInventoryShape } from "../../test/worktree-catalog.ts";
import { catalogView, catalogWindow, survivingPicks } from "../../test/worktree-catalog-window.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { rootWorktreeMenuItems } from "./root-worktree-menu.ts";

afterEach(() => {
  resetWorktreeInventoryForTests();
  resetProjectFilesForTests();
});

const rootOf = (repoId: string) => `root-${repoId}`;

function publishRoots(shape: WorktreeInventoryShape): void {
  adoptFilesWorkspaceRoots(P, {
    workspace_id: "ws",
    session_scoped: true,
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
    roots: shape.repos.map((repo) => ({
      id: rootOf(repo.repoId),
      path: `/work/${repo.repoId}`,
      branch_id: "",
      repo_id: repo.repoId,
      watch: { state: "live", recursive: true, unwatched_directories: 0 },
    })),
  });
}

/** Project folder, then the chat's bound worktree, then the rest newest first. */
function expectedOrder(v: GitWorktreesView): GitWorktreeEntry[] {
  const project = v.worktrees.filter((e) => e.is_project_checkout);
  const chat = v.worktrees.filter((e) => !e.is_project_checkout && e.worktree_id === v.bound_worktree_id);
  const rest = v.worktrees
    .filter((e) => !project.includes(e) && !chat.includes(e))
    .sort((a, b) => (b.last_activity_at ?? "").localeCompare(a.last_activity_at ?? ""));
  return [...project, ...chat, ...rest];
}

function menuFor(repoId: string) {
  const items = rootWorktreeMenuItems(P, rootOf(repoId));
  return {
    showWorktree: items.find((item) => item.testId === "files-ctx-show-worktree"),
    showDefault: items.find((item) => item.testId === "files-ctx-show-default-worktree"),
  };
}

function optionFor(items: readonly ContextMenuItem[] | undefined, entry: GitWorktreeEntry): ContextMenuItem | undefined {
  return items?.find((item) => item.label === worktreeEntryLabel(entry));
}

describe("root worktree menu", () => {
  it("lists a repository's worktrees in order with the shown one checked and missing folders disabled", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      for (const chatId of CATALOG_CHATS) {
        resetWorktreeInventoryForTests();
        const w = catalogWindow(shape);
        publishRoots(shape);
        w.enterChat(chatId);
        for (const repo of shape.repos) {
          const pick = shape.picks.find((p) => p.chatId === chatId && p.repoId === repo.repoId);
          const before = menuFor(repo.repoId);
          expect(before.showWorktree, `${shape.name} ${chatId} before load`).toBeUndefined();
          expect(before.showDefault !== undefined, `${shape.name} ${chatId} before load`).toBe(pick !== undefined);
        }
        await w.loadChat(chatId);
        const kept = survivingPicks(shape, chatId);
        for (const repo of shape.repos) {
          const v = catalogView(shape, repo.repoId, chatId);
          const label = `${shape.name} ${chatId} ${repo.repoId}`;
          const { showWorktree, showDefault } = menuFor(repo.repoId);
          expect(showDefault !== undefined, label).toBe(kept.has(repo.repoId));
          expect(showWorktree !== undefined, label).toBe(v.worktrees.length >= 2);
          const options = showWorktree?.submenu ?? [];
          if (!showWorktree) continue;
          expect(options.map((item) => item.label), label).toEqual(expectedOrder(v).map(worktreeEntryLabel));
          const shown = kept.get(repo.repoId) ?? catalogDefault(v);
          expect(options.filter((item) => item.checked).map((item) => item.label), label)
            .toEqual(v.worktrees.filter((e) => e.worktree_id === shown).map(worktreeEntryLabel));
          for (const entry of v.worktrees) {
            const option = optionFor(options, entry);
            expect(option?.disabled === true, `${label} ${entry.worktree_id}`).toBe(!entry.available);
            if (!entry.available) {
              expect(option?.description, `${label} ${entry.worktree_id}`).toBe(WORKTREE_NOT_ON_DISK);
              expect(option?.onSelect).toBeUndefined();
            }
          }
        }
      }
    }
  });

  it("picks the chosen worktree for this chat and returns to the default", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      for (const chatId of CATALOG_CHATS) {
        resetWorktreeInventoryForTests();
        const w = catalogWindow({ ...shape, picks: [] });
        publishRoots(shape);
        w.enterChat(chatId);
        await w.loadChat(chatId);
        for (const repo of shape.repos) {
          const v = catalogView(shape, repo.repoId, chatId);
          if (v.worktrees.length < 2) continue;
          for (const entry of v.worktrees.filter((e) => e.available)) {
            const label = `${shape.name} ${chatId} ${entry.worktree_id}`;
            optionFor(menuFor(repo.repoId).showWorktree?.submenu, entry)?.onSelect?.();
            flush();
            const choice = repoWorktreeChoice(w.appStore, P, repo.repoId, chatId);
            expect(choice.shownWorktreeId, label).toBe(entry.worktree_id);
            expect(optionFor(menuFor(repo.repoId).showWorktree?.submenu, entry)?.checked, label).toBe(true);
            const showDefault = menuFor(repo.repoId).showDefault;
            expect(showDefault !== undefined, label).toBe(entry.worktree_id !== catalogDefault(v));
            showDefault?.onSelect?.();
            flush();
            expect(repoWorktreeChoice(w.appStore, P, repo.repoId, chatId).picked, label).toBe(false);
            expect(menuFor(repo.repoId).showDefault, label).toBeUndefined();
          }
          for (const other of CATALOG_CHATS.filter((c) => c !== chatId)) {
            expect(repoWorktreeChoice(w.appStore, P, repo.repoId, other).picked).toBe(false);
          }
        }
      }
    }
  });
});
