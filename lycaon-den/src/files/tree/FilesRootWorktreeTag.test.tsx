// @vitest-environment jsdom
import { cleanup, render } from "@solidjs/testing-library";
import { For, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import type { GitWorktreeEntry, GitWorktreesView } from "../../api/types.ts";
import {
  WORKTREE_KIND_LABELS,
  clearRepoWorktreePick,
  pickRepoWorktree,
  worktreeEntryLabel,
} from "../../components/git/git-worktree-inspection.ts";
import { loadWorktreeInventory, resetWorktreeInventoryForTests } from "../../components/git/worktree-inventory.ts";
import { CATALOG_CHATS, CATALOG_PROJECT as P, WORKTREE_INVENTORY_SHAPES, catalogDefault, type WorktreeInventoryShape } from "../../test/worktree-catalog.ts";
import { catalogView, catalogWindow, survivingPicks } from "../../test/worktree-catalog-window.ts";
import { resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { FilesRootWorktreeTag } from "./FilesRootWorktreeTag.tsx";

afterEach(() => {
  cleanup();
  resetWorktreeInventoryForTests();
  resetProjectFilesForTests();
});

/** Two roots per repository: its top folder and a subfolder. */
function rootsOf(shape: WorktreeInventoryShape) {
  return shape.repos.flatMap((repo) => [
    { id: `${repo.repoId}-top`, repoId: repo.repoId, sub: "" },
    { id: `${repo.repoId}-sub`, repoId: repo.repoId, sub: "/packages/app" },
  ]);
}

/** Publishes the workspace the host resolves when each repository shows the given worktree. */
function publish(shape: WorktreeInventoryShape, chatId: string, shownByRepo: (repoId: string) => string | undefined): void {
  adoptFilesWorkspaceRoots(P, {
    workspace_id: `ws-${chatId}`,
    session_scoped: true,
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
    roots: rootsOf(shape).map((root) => {
      const v = catalogView(shape, root.repoId, chatId);
      const entry = v.worktrees.find((e) => e.worktree_id === shownByRepo(root.repoId));
      return {
        id: root.id,
        path: `${entry?.path ?? "/work/project"}${root.sub}`,
        ...(entry && !entry.is_project_checkout ? { branch_id: `worktree:${entry.worktree_id}` } : {}),
        repo_id: root.repoId,
        ...(entry ? { worktree_id: entry.worktree_id } : {}),
        watch: { state: "live" as const, recursive: true, unwatched_directories: 0 },
      };
    }),
  });
  flush();
}

function mountTags(shape: WorktreeInventoryShape) {
  render(() => (
    <For each={rootsOf(shape)}>
      {(root) => (
        <div data-root={root.id}>
          <FilesRootWorktreeTag projectId={P} rootId={root.id} />
        </div>
      )}
    </For>
  ));
}

function tagOf(rootId: string): HTMLElement | null {
  return document.querySelector<HTMLElement>(`[data-root="${rootId}"] [data-testid="files-root-worktree-tag"]`);
}

/** Expects every root of a repository to describe the displayed worktree. */
function expectTags(shape: WorktreeInventoryShape, repoId: string, displayed: GitWorktreeEntry | undefined, picked: boolean, label: string) {
  for (const root of rootsOf(shape).filter((r) => r.repoId === repoId)) {
    const tag = tagOf(root.id);
    const present = picked || (displayed !== undefined && !displayed.is_project_checkout);
    expect(tag !== null, `${label} ${root.id}`).toBe(present);
    if (!tag || !displayed) continue;
    expect(tag.textContent, `${label} ${root.id}`).toBe(worktreeEntryLabel(displayed));
    expect(tag.dataset.picked === "true", `${label} ${root.id}`).toBe(picked);
    expect(tag.dataset.tip, `${label} ${root.id}`).toContain(`${displayed.path}${root.sub}`);
  }
}

function entryOf(v: GitWorktreesView, id: string | undefined): GitWorktreeEntry | undefined {
  return v.worktrees.find((e) => e.worktree_id === id);
}

describe("root worktree tag", () => {
  it("names the displayed worktree on every root of its repository, before and after the inventory loads", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      for (const chatId of CATALOG_CHATS) {
        resetWorktreeInventoryForTests();
        const w = catalogWindow(shape);
        w.enterChat(chatId);
        const kept = survivingPicks(shape, chatId);
        const shownOf = (repoId: string) => kept.get(repoId) ?? catalogDefault(catalogView(shape, repoId, chatId));
        publish(shape, chatId, shownOf);
        mountTags(shape);
        for (const root of rootsOf(shape)) {
          const displayed = entryOf(catalogView(shape, root.repoId, chatId), shownOf(root.repoId));
          const tag = tagOf(root.id);
          if (displayed?.is_project_checkout && !kept.has(root.repoId)) {
            expect(tag, `${shape.name} ${chatId} ${root.id} unpicked project before load`).toBeNull();
          } else if (displayed?.is_project_checkout) {
            expect(tag, `${shape.name} ${chatId} ${root.id} picked project before load`).not.toBeNull();
            expect(tag!.textContent).toBe(WORKTREE_KIND_LABELS.projectFolder);
          } else if (displayed) {
            expect(tag, `${shape.name} ${chatId} ${root.id} non-project before load`).not.toBeNull();
            expect(tag!.textContent).toBe("Worktree");
            expect(tag!.textContent).not.toBe(worktreeEntryLabel(displayed));
          }
        }
        await w.loadChat(chatId);
        for (const repo of shape.repos) {
          const v = catalogView(shape, repo.repoId, chatId);
          expectTags(shape, repo.repoId, entryOf(v, shownOf(repo.repoId)), kept.has(repo.repoId), `${shape.name} ${chatId}`);
        }
        cleanup();
      }
    }
  });

  it("keeps describing the displayed root until the workspace republishes a pick, a chat switch or a binding", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      resetWorktreeInventoryForTests();
      const w = catalogWindow({ ...shape, picks: [] });
      for (const chatId of CATALOG_CHATS) await w.loadChat(chatId);
      const [chatA, chatB] = CATALOG_CHATS;
      w.enterChat(chatA);
      const defaultOf = (chatId: string) => (repoId: string) => catalogDefault(catalogView(shape, repoId, chatId));
      publish(shape, chatA, defaultOf(chatA));
      mountTags(shape);
      for (const repo of shape.repos) {
        const v = catalogView(shape, repo.repoId, chatA);
        const label = `${shape.name} ${repo.repoId}`;
        const shown = entryOf(v, catalogDefault(v));
        for (const entry of v.worktrees.filter((e) => e.available && e.worktree_id !== catalogDefault(v))) {
          pickRepoWorktree(w.appStore, P, chatA, repo.repoId, entry.worktree_id);
          flush();
          expectTags(shape, repo.repoId, shown, false, `${label} pending ${entry.worktree_id}`);
          publish(shape, chatA, (rid) => (rid === repo.repoId ? entry.worktree_id : defaultOf(chatA)(rid)));
          expectTags(shape, repo.repoId, entry, true, `${label} picked ${entry.worktree_id}`);
          clearRepoWorktreePick(w.appStore, P, chatA, repo.repoId);
          publish(shape, chatA, defaultOf(chatA));
          expectTags(shape, repo.repoId, shown, false, `${label} cleared ${entry.worktree_id}`);
        }
      }

      w.enterChat(chatB);
      publish(shape, chatB, defaultOf(chatB));
      for (const repo of shape.repos) {
        const v = catalogView(shape, repo.repoId, chatB);
        expectTags(shape, repo.repoId, entryOf(v, catalogDefault(v)), false, `${shape.name} ${chatB}`);
      }

      for (const repo of shape.repos) {
        const v = catalogView(shape, repo.repoId, chatB);
        const bindable = v.worktrees.find((e) => e.available && !e.is_project_checkout);
        if (!bindable) continue;
        const bound: GitWorktreesView = {
          ...v,
          bound_worktree_id: bindable.worktree_id,
          worktrees: v.worktrees.map((e) => ({ ...e, bound_to_session: e.worktree_id === bindable.worktree_id })),
        };
        await loadWorktreeInventory({ listGitWorktrees: async () => bound }, P, chatB, repo.repoId);
        publish(shape, chatB, (rid) => (rid === repo.repoId ? bindable.worktree_id : defaultOf(chatB)(rid)));
        expectTags(shape, repo.repoId, bindable, false, `${shape.name} bound ${bindable.worktree_id}`);
        const unbound: GitWorktreesView = { ...v, worktrees: v.worktrees.map((e) => ({ ...e, bound_to_session: false })) };
        delete unbound.bound_worktree_id;
        await loadWorktreeInventory({ listGitWorktrees: async () => unbound }, P, chatB, repo.repoId);
        const projectFolder = v.worktrees.find((e) => e.is_project_checkout);
        publish(shape, chatB, (rid) => (rid === repo.repoId ? projectFolder?.worktree_id : defaultOf(chatB)(rid)));
        expectTags(shape, repo.repoId, projectFolder, false, `${shape.name} unbound`);
      }
      cleanup();
    }
  });
});
