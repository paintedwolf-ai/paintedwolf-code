import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type { GitWorktreesView } from "../../api/types.ts";
import { bindWorktree, landWorktree, unbindWorktree } from "../../chat/actions/git-actions.ts";
import { activeProjectWorktreeIds } from "../../files/source/files-checkout-scope.ts";
import { createAppStore } from "../../store/app-state.ts";
import { resolveGitWorktreeTarget } from "../../store/git-cache-actions.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { gitStatusReads, gitWorkspaceStatus } from "../../test/git-status-fixture.ts";
import {
  CATALOG_CHATS,
  CATALOG_PROJECT as P,
  WORKTREE_INVENTORY_SHAPES,
  catalogDefault,
  catalogPickSurvives,
  catalogSession,
  type WorktreeInventoryShape,
} from "../../test/worktree-catalog.ts";
import {
  clearRepoWorktreePick,
  pickRepoWorktree,
  recoverPickRefusal,
  repoWorktreeChoice,
} from "./git-worktree-inspection.ts";
import { useGitCheckoutWorktrees } from "./useGitCheckoutWorktrees.ts";
import { createWorktreeChoiceScope, loadWorktreeInventory, resetWorktreeInventoryForTests } from "./worktree-inventory.ts";

type CarriedWorktrees = string | readonly string[] | undefined;

afterEach(() => resetWorktreeInventoryForTests());

function viewOf(shape: WorktreeInventoryShape, repoId: string, chatId: string): GitWorktreesView {
  const v = shape.repos.find((r) => r.repoId === repoId)?.views[chatId];
  if (!v) throw new Error(`no view for ${repoId} in ${chatId}`);
  return v;
}

function inventoryClient(shape: WorktreeInventoryShape) {
  return stubClient({
    listGitWorktrees: vi.fn(async (_p: string, repoId: string, chatId?: string) => viewOf(shape, repoId, chatId ?? "")),
  });
}

/** A window scope that loads nothing on its own, with the shape's picks made before any inventory loaded. */
function windowFor(shape: WorktreeInventoryShape, client = inventoryClient(shape)) {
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

function shapePick(shape: WorktreeInventoryShape, chatId: string, repoId: string): string | undefined {
  return shape.picks.find((p) => p.chatId === chatId && p.repoId === repoId)?.worktreeId;
}

/** The picks a chat keeps once each repository's inventory has loaded. */
function survivingPicks(shape: WorktreeInventoryShape, chatId: string): Map<string, string> {
  const out = new Map<string, string>();
  for (const repo of shape.repos) {
    const pick = shapePick(shape, chatId, repo.repoId);
    if (pick && catalogPickSurvives(viewOf(shape, repo.repoId, chatId), pick)) out.set(repo.repoId, pick);
  }
  return out;
}

function ids(carried: CarriedWorktrees): string[] {
  return carried === undefined ? [] : typeof carried === "string" ? [carried] : [...carried];
}

const refusal = () => new LycaonApiError("The worktree is not available.", 409, "worktree_unavailable");

describe("worktree choice per chat", () => {
  it("shows each chat's pick or its default and sends only surviving picks", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const w = windowFor(shape);
      for (const chatId of CATALOG_CHATS) {
        await w.loadChat(chatId);
        w.enterChat(chatId);
        const kept = survivingPicks(shape, chatId);
        for (const repo of shape.repos) {
          const v = viewOf(shape, repo.repoId, chatId);
          const pick = kept.get(repo.repoId);
          expect(repoWorktreeChoice(w.appStore, P, repo.repoId, chatId), `${shape.name} ${chatId}`).toEqual({
            shownWorktreeId: pick ?? catalogDefault(v),
            defaultWorktreeId: catalogDefault(v),
            picked: pick !== undefined,
          });
        }
        const sent = activeProjectWorktreeIds(P) ?? [];
        expect(sent, `${shape.name} ${chatId}`).toEqual([...kept.values()].sort());
        for (const id of sent) {
          const repo = shape.repos.find((r) => r.views[chatId]?.worktrees.some((e) => e.worktree_id === id));
          const v = viewOf(shape, repo?.repoId ?? "", chatId);
          expect(v.worktrees.find((e) => e.worktree_id === id)?.available).toBe(true);
          expect(id).not.toBe(catalogDefault(v));
        }
      }
    }
  });

  it("leaves no pick when the default is picked", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const w = windowFor(shape);
      for (const chatId of CATALOG_CHATS) {
        await w.loadChat(chatId);
        for (const repo of shape.repos) {
          const v = viewOf(shape, repo.repoId, chatId);
          for (const entry of v.worktrees) {
            pickRepoWorktree(w.appStore, P, chatId, repo.repoId, entry.worktree_id);
            flush();
            const stored = resolveGitWorktreeTarget(w.appStore.state, P, repo.repoId, chatId);
            expect(stored, `${shape.name} ${entry.worktree_id}`).toBe(
              entry.worktree_id === catalogDefault(v) ? undefined : entry.worktree_id,
            );
          }
          const fallback = catalogDefault(v);
          if (fallback) {
            pickRepoWorktree(w.appStore, P, chatId, repo.repoId, fallback);
            flush();
            expect(resolveGitWorktreeTarget(w.appStore.state, P, repo.repoId, chatId)).toBeUndefined();
          }
        }
      }
    }
  });

  it("clears only the acting chat's picks on bind and unbind and keeps every pick on land", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      for (const action of ["bind", "unbind", "land"] as const) {
        const appStore = createAppStore();
        // The window scope has no client here, so nothing reconciles behind the action.
        const scope = createWorktreeChoiceScope({ appStore, client: () => null, activeProjectId: () => null, loadRepos: async () => [] });
        onTestFinished(scope.dispose);
        for (const pick of shape.picks) appStore.actions.setGitWorktreeTarget(P, pick.chatId, pick.repoId, pick.worktreeId);
        appStore.actions.setCurrentSession(catalogSession("chat-a"));
        flush();
        const client = stubClient({
          ...gitStatusReads((repoId) => gitWorkspaceStatus({ repo_id: repoId })),
          listGitRepos: async () => ({ repos: [], active_repo_id: "" }),
          bindGitWorktree: async () => ({ bound: true, session_id: "chat-a" }),
          deleteGitWorktree: async () => undefined,
          landGitWorktree: async () => ({ landed: true, base_branch: "main", commits: 1 }),
        });
        const repoId = shape.repos[0]?.repoId ?? "";
        if (action === "bind") await bindWorktree(appStore, client, P, "chat-a", repoId);
        if (action === "unbind") await unbindWorktree(appStore, client, P, "chat-a");
        if (action === "land") await landWorktree(appStore, client, P, "chat-a");
        flush();
        for (const pick of shape.picks) {
          const cleared = action !== "land" && pick.chatId === "chat-a";
          expect(resolveGitWorktreeTarget(appStore.state, P, pick.repoId, pick.chatId), `${shape.name} ${action}`)
            .toBe(cleared ? undefined : pick.worktreeId);
        }
      }
    }
  });

  it("drops refused picks: a read retries once without them and a write runs once", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      for (const kind of ["read", "write"] as const) {
        const w = windowFor(shape);
        w.enterChat("chat-a");
        const carried = activeProjectWorktreeIds(P);
        const live = (id: string) => shape.repos.some((r) => r.views["chat-a"]?.worktrees.some((e) => e.worktree_id === id && e.available));
        const run = vi.fn(async (sent: CarriedWorktrees) => {
          if (ids(sent).some((id) => !live(id))) throw refusal();
          return ids(sent);
        });
        const outcome = recoverPickRefusal(kind, { projectId: P, worktreeIds: carried }, run);
        const refused = ids(carried).some((id) => !live(id));
        const kept = [...survivingPicks(shape, "chat-a").values()].sort();
        if (!refused) {
          await expect(outcome).resolves.toEqual(ids(carried));
          expect(run).toHaveBeenCalledTimes(1);
          continue;
        }
        if (kind === "write") {
          await expect(outcome, shape.name).rejects.toBeInstanceOf(LycaonApiError);
          expect(run).toHaveBeenCalledTimes(1);
        } else {
          await expect(outcome, shape.name).resolves.toEqual(kept);
          expect(run).toHaveBeenCalledTimes(2);
          expect(ids(run.mock.calls[1]?.[0]).every(live)).toBe(true);
        }
        flush();
        expect(activeProjectWorktreeIds(P) ?? [], shape.name).toEqual(kept);
      }
    }
  });

  it("clears every carried pick when the inventory shows no change, and a read retries once without picks", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const w = windowFor(shape);
      await w.loadChat("chat-a");
      w.enterChat("chat-a");
      const carried = activeProjectWorktreeIds(P);
      if (!carried) continue;
      const run = vi.fn(async (sent: CarriedWorktrees) => {
        if (ids(sent).length > 0) throw refusal();
        return "read";
      });
      await expect(recoverPickRefusal("read", { projectId: P, worktreeIds: carried }, run)).resolves.toBe("read");
      expect(run).toHaveBeenCalledTimes(2);
      expect(run.mock.calls[1]?.[0]).toBeUndefined();
      flush();
      expect(activeProjectWorktreeIds(P)).toBeUndefined();
    }
  });

  it("publishes a pick made in the Git panel to every request while Files is not mounted", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const w = windowFor({ ...shape, picks: [] });
      w.enterChat("chat-a");
      for (const repo of shape.repos) {
        const panel = createRoot((dispose) => {
          onTestFinished(dispose);
          const [repoId] = createSignal(repo.repoId);
          return useGitCheckoutWorktrees({
            appStore: w.appStore,
            projectId: () => P,
            repoId,
            status: () => undefined,
            scopedWorktree: () => false,
            boundBranch: () => undefined,
            menuOpen: () => true,
            onLoadWorktrees: async (rid) => { await loadWorktreeInventory(w.client, P, "chat-a", rid); },
          });
        });
        await loadWorktreeInventory(w.client, P, "chat-a", repo.repoId);
        flush();
        const v = viewOf(shape, repo.repoId, "chat-a");
        for (const entry of v.worktrees.filter((e) => e.available)) {
          panel.selectWorktree(entry);
          flush();
          const sent = activeProjectWorktreeIds(P) ?? [];
          expect(sent.includes(entry.worktree_id), `${shape.name} ${entry.worktree_id}`)
            .toBe(entry.worktree_id !== catalogDefault(v));
          panel.showDefault();
          flush();
          expect(activeProjectWorktreeIds(P)).toBeUndefined();
        }
        clearRepoWorktreePick(w.appStore, P, "chat-a", repo.repoId);
      }
    }
  });

  it("reloads inventories when the window's repositories or chat change, never on a publish of the same repositories", async () => {
    const drain = async () => {
      for (let turn = 0; turn < 25; turn += 1) {
        flush();
        await Promise.resolve();
      }
    };
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      resetWorktreeInventoryForTests();
      const client = inventoryClient(shape);
      const appStore = createAppStore();
      appStore.actions.setCurrentSession(catalogSession("chat-a"));
      const entries = shape.repos.map((r) => ({ repo_id: r.repoId, label: r.repoId, root_ids: [], available: true,
        ahead: 0, behind: 0, dirty: false, staged_count: 0, unstaged_count: 0, changed_count: 0 }));
      const publish = (repos: typeof entries) => appStore.actions.setGitRepos(repos, repos[0]?.repo_id ?? "");
      publish(entries);
      const scope = createWorktreeChoiceScope({ appStore, client: () => client, activeProjectId: () => P, loadRepos: async () => [] });
      await drain();
      const loads = () => client.listGitWorktrees.mock.calls.length;
      expect(loads(), shape.name).toBe(entries.length);

      for (let changed = 1; changed <= 3; changed += 1) {
        publish(entries.map((e) => ({ ...e, dirty: true, unstaged_count: changed, changed_count: changed })));
        await drain();
      }
      expect(loads(), `${shape.name}: same repositories`).toBe(entries.length);

      publish(entries.map((e, i) => (i === 0 ? { ...e, available: false } : e)));
      await drain();
      expect(loads(), `${shape.name}: one repository unavailable`).toBe(2 * entries.length - 1);

      appStore.actions.setCurrentSession(catalogSession("chat-b"));
      await drain();
      expect(loads(), `${shape.name}: another chat`).toBe(3 * entries.length - 2);
      scope.dispose();
    }
  });
});
