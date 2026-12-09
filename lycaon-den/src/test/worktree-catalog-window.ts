// A window over the worktree catalog: an app store and choice scope holding a shape's picks, loading each chat's inventories on request.
import { flush } from "solid-js";
import { onTestFinished, vi } from "vitest";
import type { GitWorktreesView } from "../api/types.ts";
import { createWorktreeChoiceScope, loadWorktreeInventory } from "../components/git/worktree-inventory.ts";
import { createAppStore } from "../store/app-state.ts";
import { stubClient } from "./client-fixture.ts";
import { CATALOG_PROJECT as P, catalogPickSurvives, catalogSession, type WorktreeInventoryShape } from "./worktree-catalog.ts";

export function catalogView(shape: WorktreeInventoryShape, repoId: string, chatId: string): GitWorktreesView {
  const v = shape.repos.find((r) => r.repoId === repoId)?.views[chatId];
  if (!v) throw new Error(`no view for ${repoId} in ${chatId}`);
  return v;
}

export function catalogInventoryClient(shape: WorktreeInventoryShape) {
  return stubClient({
    listGitWorktrees: vi.fn(async (_p: string, repoId: string, chatId?: string) => catalogView(shape, repoId, chatId ?? "")),
  });
}

/** A window scope that loads nothing on its own, with the shape's picks made before any inventory loaded. */
export function catalogWindow(shape: WorktreeInventoryShape, client = catalogInventoryClient(shape)) {
  const appStore = createAppStore();
  const scope = createWorktreeChoiceScope({ appStore, client: () => client, activeProjectId: () => null, loadRepos: async () => [] });
  onTestFinished(scope.dispose);
  for (const pick of shape.picks) appStore.actions.setGitWorktreeTarget(P, pick.chatId, pick.repoId, pick.worktreeId);
  const enterChat = (chatId: string) => { appStore.actions.setCurrentSession(catalogSession(chatId)); flush(); };
  const loadChat = async (chatId: string) => {
    await Promise.all(shape.repos.map((r) => loadWorktreeInventory(client, P, chatId, r.repoId)));
    flush();
  };
  return { appStore, scope, client, enterChat, loadChat };
}

/** The picks a chat keeps once each repository's inventory has loaded. */
export function survivingPicks(shape: WorktreeInventoryShape, chatId: string): Map<string, string> {
  const out = new Map<string, string>();
  for (const repo of shape.repos) {
    const pick = shape.picks.find((p) => p.chatId === chatId && p.repoId === repo.repoId)?.worktreeId;
    if (pick && catalogPickSurvives(catalogView(shape, repo.repoId, chatId), pick)) out.set(repo.repoId, pick);
  }
  return out;
}
