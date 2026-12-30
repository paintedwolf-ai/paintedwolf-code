import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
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
  catalogSession,
} from "../../test/worktree-catalog.ts";
import { catalogView, catalogWindow, survivingPicks } from "../../test/worktree-catalog-window.ts";
import {
  clearRepoWorktreePick,
  pickNavigatedWorktree,
  pickRepoWorktree,
  recoverPickRefusal,
  repoWorktreeChoice,
} from "./git-worktree-inspection.ts";
import { renameSourcePath } from "../../files/commands/project-files-lifecycle.ts";
import { useGitCheckoutWorktrees } from "./useGitCheckoutWorktrees.ts";
import { createWorktreeChoiceScope, loadWorktreeInventory, resetWorktreeInventoryForTests } from "./worktree-inventory.ts";

type CarriedWorktrees = string | readonly string[] | undefined;

afterEach(() => resetWorktreeInventoryForTests());

function ids(carried: CarriedWorktrees): string[] {
  return carried === undefined ? [] : typeof carried === "string" ? [carried] : [...carried];
}

const refusal = () => new LycaonApiError("The worktree is not available.", 409, "worktree_unavailable");

describe("worktree choice per chat", () => {
  it("shows each chat's pick or its default and sends only surviving picks", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const w = catalogWindow(shape);
      for (const chatId of CATALOG_CHATS) {
        await w.loadChat(chatId);
        w.enterChat(chatId);
        const kept = survivingPicks(shape, chatId);
        for (const repo of shape.repos) {
          const v = catalogView(shape, repo.repoId, chatId);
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
          const v = catalogView(shape, repo?.repoId ?? "", chatId);
          expect(v.worktrees.find((e) => e.worktree_id === id)?.available).toBe(true);
          expect(id).not.toBe(catalogDefault(v));
        }
      }
    }
  });

  it("leaves no pick when the default is picked", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const w = catalogWindow(shape);
      for (const chatId of CATALOG_CHATS) {
        await w.loadChat(chatId);
        for (const repo of shape.repos) {
          const v = catalogView(shape, repo.repoId, chatId);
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
        const w = catalogWindow(shape);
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
      const w = catalogWindow(shape);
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
      const w = catalogWindow({ ...shape, picks: [] });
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
        const v = catalogView(shape, repo.repoId, "chat-a");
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
      const client = stubClient({
        listGitWorktrees: vi.fn(async (_p: string, repoId: string, chatId?: string) => catalogView(shape, repoId, chatId ?? "")),
      });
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

  it("attributes delayed pick refusal to the originating chat without clearing another chat or replaying writes", async () => {
    const appStore = createAppStore();
    const client = stubClient({
      listGitWorktrees: vi.fn(async (_p: string, repoId: string) => ({
        repo_id: repoId,
        project_checkout_id: "wt-primary",
        worktrees: [
          {
            worktree_id: "wt-primary",
            kind: "primary" as const,
            path: "/repos/primary",
            branch: "main",
            detached: false,
            locked: false,
            prunable: false,
            available: true,
            managed: false,
            is_project_checkout: true,
            bound_to_session: false,
            created_by_chat: false,
            used_by_chat: false,
            worker_ids: [],
            status_cached: false,
          },
        ],
      })),
    });
    const scope = createWorktreeChoiceScope({ appStore, client: () => client, activeProjectId: () => P, loadRepos: async () => [] });
    onTestFinished(scope.dispose);

    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-shared");
    appStore.actions.setGitWorktreeTarget(P, "chat-b", "repo-1", "wt-shared");
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    flush();

    let rejectWrite!: (err: unknown) => void;
    const run = vi.fn(() => new Promise<string>((_res, rej) => { rejectWrite = rej; }));
    const pending = recoverPickRefusal("write", { projectId: P, worktreeIds: ["wt-shared"] }, run);

    // Switch to chat-b before the refusal settles.
    appStore.actions.setCurrentSession(catalogSession("chat-b"));
    flush();

    rejectWrite(refusal());
    await expect(pending).rejects.toBeInstanceOf(LycaonApiError);
    flush();

    expect(run).toHaveBeenCalledTimes(1);
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBeUndefined();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-b")).toBe("wt-shared");
  });

  it("preserves another chat's pick and never replays renameSourcePath on delayed refusal", async () => {
    const appStore = createAppStore();
    let rejectRename!: (err: unknown) => void;
    const renameProjectSource = vi.fn(() => new Promise<never>((_res, rej) => { rejectRename = rej; }));
    const client = stubClient({
      renameProjectSource,
      listGitWorktrees: vi.fn(async (_p: string, repoId: string) => ({
        repo_id: repoId,
        project_checkout_id: "wt-primary",
        worktrees: [],
      })),
    });
    const scope = createWorktreeChoiceScope({ appStore, client: () => client, activeProjectId: () => P, loadRepos: async () => [] });
    onTestFinished(scope.dispose);

    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-shared");
    appStore.actions.setGitWorktreeTarget(P, "chat-b", "repo-1", "wt-shared");
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    flush();

    const pending = renameSourcePath(
      client,
      P,
      { rootId: "root-1", from: "a.ts", to: "b.ts", isDir: false },
      { guardDirtyUnderPath: async () => "proceed", confirmChange: vi.fn(), rootLabelFor: () => "repo" },
      "chat-a",
    );

    appStore.actions.setCurrentSession(catalogSession("chat-b"));
    flush();

    rejectRename(refusal());
    await expect(pending).rejects.toBeInstanceOf(LycaonApiError);
    flush();

    expect(renameProjectSource).toHaveBeenCalledTimes(1);
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBeUndefined();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-b")).toBe("wt-shared");
  });

  it("preserves a newer pick in the originating chat including A->B->A while a refusal is in flight", async () => {
    const appStore = createAppStore();
    const client = stubClient({
      listGitWorktrees: vi.fn(async (_p: string, repoId: string) => ({
        repo_id: repoId,
        project_checkout_id: "wt-primary",
        worktrees: [],
      })),
    });
    const scope = createWorktreeChoiceScope({ appStore, client: () => client, activeProjectId: () => P, loadRepos: async () => [] });
    onTestFinished(scope.dispose);

    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-a");
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    flush();

    // Case 1: newer distinct pick wt-a -> wt-b in originating chat while write is in flight.
    let rejectFirst!: (err: unknown) => void;
    const runFirst = vi.fn(() => new Promise<string>((_res, rej) => { rejectFirst = rej; }));
    const first = recoverPickRefusal("write", { projectId: P, worktreeIds: ["wt-a"] }, runFirst);

    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-b");
    flush();

    rejectFirst(refusal());
    await expect(first).rejects.toBeInstanceOf(LycaonApiError);
    flush();
    expect(runFirst).toHaveBeenCalledTimes(1);
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBe("wt-b");

    // Case 2: A->B->A re-pick (wt-b -> wt-c -> wt-b) in originating chat while write is in flight.
    let rejectABA!: (err: unknown) => void;
    const runABA = vi.fn(() => new Promise<string>((_res, rej) => { rejectABA = rej; }));
    const aba = recoverPickRefusal("write", { projectId: P, worktreeIds: ["wt-b"] }, runABA);

    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-c");
    flush();
    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-b");
    flush();

    rejectABA(refusal());
    await expect(aba).rejects.toBeInstanceOf(LycaonApiError);
    flush();
    expect(runABA).toHaveBeenCalledTimes(1);
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBe("wt-b");
  });

  it("does not clear a valid pick B when another refused pick A was changed to C during the request", async () => {
    const appStore = createAppStore();
    const client = stubClient({
      listGitWorktrees: vi.fn(async (_p: string, repoId: string) => ({
        repo_id: repoId,
        project_checkout_id: "wt-primary",
        worktrees:
          repoId === "repo-2"
            ? [
                {
                  worktree_id: "wt-b",
                  kind: "managed" as const,
                  path: "/repos/b",
                  branch: "b",
                  detached: false,
                  locked: false,
                  prunable: false,
                  available: true,
                  managed: true,
                  is_project_checkout: false,
                  bound_to_session: false,
                  created_by_chat: false,
                  used_by_chat: false,
                  worker_ids: [],
                  status_cached: false,
                },
              ]
            : [],
      })),
    });
    const scope = createWorktreeChoiceScope({ appStore, client: () => client, activeProjectId: () => P, loadRepos: async () => [] });
    onTestFinished(scope.dispose);

    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-a");
    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-2", "wt-b");
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    flush();

    let rejectWrite!: (err: unknown) => void;
    const run = vi.fn(() => new Promise<string>((_res, rej) => { rejectWrite = rej; }));
    const pending = recoverPickRefusal("write", { projectId: P, worktreeIds: ["wt-a", "wt-b"] }, run);

    // During the request, A (gone) is changed to C while B remains valid.
    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-c");
    flush();

    rejectWrite(refusal());
    await expect(pending).rejects.toBeInstanceOf(LycaonApiError);
    flush();

    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBe("wt-c");
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-2", "chat-a")).toBe("wt-b");
  });

  it("drops stale pickNavigatedWorktree after chat switch, A->B->A navigation, or newer pick during lookup", async () => {
    const appStore = createAppStore();
    let resolveList!: () => void;
    let notifyListStarted!: () => void;
    let listEntered = new Promise<void>((resolve) => { notifyListStarted = resolve; });
    const resetBarrier = () => {
      listEntered = new Promise<void>((resolve) => { notifyListStarted = resolve; });
    };
    const listGitWorktrees = vi.fn(
      (_p: string, repoId: string) =>
        new Promise<{ repo_id: string; project_checkout_id: string; worktrees: Array<Record<string, unknown>> }>((resolve) => {
          resolveList = () =>
            resolve({
              repo_id: repoId,
              project_checkout_id: "wt-primary",
              worktrees: [
                {
                  worktree_id: "wt-primary",
                  kind: "primary",
                  path: "/repos/primary",
                  branch: "main",
                  detached: false,
                  locked: false,
                  prunable: false,
                  available: true,
                  managed: false,
                  is_project_checkout: true,
                  bound_to_session: false,
                  created_by_chat: false,
                  used_by_chat: false,
                  worker_ids: [],
                  status_cached: false,
                },
                {
                  worktree_id: "wt-nav",
                  kind: "linked",
                  path: "/repos/nav",
                  branch: "feat/nav",
                  detached: false,
                  locked: false,
                  prunable: false,
                  available: true,
                  managed: false,
                  is_project_checkout: false,
                  bound_to_session: false,
                  created_by_chat: false,
                  used_by_chat: false,
                  worker_ids: [],
                  status_cached: false,
                },
                {
                  worktree_id: "wt-newer",
                  kind: "linked",
                  path: "/repos/newer",
                  branch: "feat/newer",
                  detached: false,
                  locked: false,
                  prunable: false,
                  available: true,
                  managed: false,
                  is_project_checkout: false,
                  bound_to_session: false,
                  created_by_chat: false,
                  used_by_chat: false,
                  worker_ids: [],
                  status_cached: false,
                },
              ],
            });
          notifyListStarted();
        }),
    );
    const repoEntry = {
      repo_id: "repo-1",
      label: "repo-1",
      root_ids: [],
      available: true,
      ahead: 0,
      behind: 0,
      dirty: false,
      staged_count: 0,
      unstaged_count: 0,
      changed_count: 0,
    };
    const client = stubClient({ listGitWorktrees: listGitWorktrees as never });
    const scope = createWorktreeChoiceScope({
      appStore,
      client: () => client,
      activeProjectId: () => P,
      loadRepos: async () => [repoEntry],
    });
    onTestFinished(scope.dispose);

    // 1. Chat switch A -> B while unknown worktree lookup is pending: must not write onto chat-b.
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    flush();
    const navSwitch = pickNavigatedWorktree(appStore, P, "wt-nav");
    await listEntered;
    appStore.actions.setCurrentSession(catalogSession("chat-b"));
    flush();
    resolveList();
    await navSwitch;
    flush();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBeUndefined();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-b")).toBeUndefined();

    // 2. Chat switch A -> B -> A while lookup is pending: sessionViewEpoch changed, must not write onto chat-a.
    resetWorktreeInventoryForTests();
    resetBarrier();
    const scope2 = createWorktreeChoiceScope({
      appStore,
      client: () => client,
      activeProjectId: () => P,
      loadRepos: async () => [repoEntry],
    });
    onTestFinished(scope2.dispose);
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    flush();
    const navABA = pickNavigatedWorktree(appStore, P, "wt-nav");
    await listEntered;
    appStore.actions.setCurrentSession(catalogSession("chat-b"));
    flush();
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    flush();
    resolveList();
    await navABA;
    flush();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBeUndefined();

    // 3. Newer manual pick in chat-a while lookup is pending: preserves newer pick.
    resetWorktreeInventoryForTests();
    resetBarrier();
    const scope3 = createWorktreeChoiceScope({
      appStore,
      client: () => client,
      activeProjectId: () => P,
      loadRepos: async () => [repoEntry],
    });
    onTestFinished(scope3.dispose);
    const navNewerPick = pickNavigatedWorktree(appStore, P, "wt-nav");
    await listEntered;
    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-newer");
    flush();
    resolveList();
    await navNewerPick;
    flush();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBe("wt-newer");
  });

  it("clears a worktree pick only from an inventory requested after the pick was made", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    let releaseFirst!: () => void;
    let calls = 0;
    const staleView = {
      repo_id: "repo-1",
      project_checkout_id: "wt-main",
      worktrees: [{ worktree_id: "wt-main", branch: "main", available: true }],
    };
    const client = stubClient({
      listGitWorktrees: vi.fn(() => {
        calls += 1;
        if (calls === 1) {
          return new Promise((resolve) => {
            releaseFirst = () => resolve(staleView);
          });
        }
        return Promise.resolve(staleView);
      }) as never,
    });
    const scope = createWorktreeChoiceScope({
      appStore,
      client: () => client,
      activeProjectId: () => null,
      loadRepos: async () => [],
    });
    onTestFinished(scope.dispose);

    // Start inventory load BEFORE the user picks wt-newer.
    const earlierLoad = loadWorktreeInventory(client, P, "chat-a", "repo-1");
    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-1", "wt-newer");
    flush();

    // Earlier list resolves without wt-newer: must NOT clear the newer pick.
    releaseFirst();
    await earlierLoad;
    flush();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBe("wt-newer");

    // A fresh list requested AFTER the pick resolves without wt-newer: DOES clear it.
    await loadWorktreeInventory(client, P, "chat-a", "repo-1");
    flush();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-1", "chat-a")).toBeUndefined();
  });

  it("recovers a refused pick in one repo despite a pick change in another, and never retries unchanged", async () => {
    const appStore = createAppStore();
    appStore.actions.setCurrentSession(catalogSession("chat-a"));
    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-a", "wt-a-dead");
    appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-b", "wt-b-1");
    flush();

    const client = stubClient({
      listGitWorktrees: vi.fn(async (_pid: string, repoId: string) => ({
        repo_id: repoId,
        project_checkout_id: `${repoId}-main`,
        worktrees: [{ worktree_id: `${repoId}-main`, branch: "main", available: true }],
      })) as never,
    });
    const scope = createWorktreeChoiceScope({
      appStore,
      client: () => client,
      activeProjectId: () => null,
      loadRepos: async () => [],
    });
    onTestFinished(scope.dispose);

    // 1. Changing repo-b's pick while repo-a's read fails must NOT block recovery for repo-a.
    const runA = vi.fn(async (sent: CarriedWorktrees) => {
      if (sent === "wt-a-dead") {
        appStore.actions.setGitWorktreeTarget(P, "chat-a", "repo-b", "wt-b-2");
        flush();
        throw refusal();
      }
      return sent ?? "default";
    });
    await expect(
      recoverPickRefusal("read", { projectId: P, worktreeIds: "wt-a-dead", chatId: "chat-a" }, runA),
    ).resolves.toBe("default");
    expect(runA).toHaveBeenCalledTimes(2);
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-a", "chat-a")).toBeUndefined();
    expect(resolveGitWorktreeTarget(appStore.state, P, "repo-b", "chat-a")).toBe("wt-b-2");

    // 2. When no carried pick can be dropped, recoverPickRefusal must not repeat the refused request unchanged.
    const runUnchanged = vi.fn(async () => {
      throw refusal();
    });
    await expect(
      recoverPickRefusal("read", { projectId: P, worktreeIds: "wt-never-stored", chatId: "chat-a" }, runUnchanged),
    ).rejects.toBeInstanceOf(LycaonApiError);
    expect(runUnchanged).toHaveBeenCalledTimes(1);
  });
});
