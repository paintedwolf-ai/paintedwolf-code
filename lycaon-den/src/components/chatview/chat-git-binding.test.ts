import { afterEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { createRoot, flush } from "solid-js";
import { valueOf } from "../../store/load-state.ts";
import { createChatGitBinding } from "./chat-git-binding.ts";
import { gitStatusRefreshPending, refreshGitRepos } from "../../chat/actions/git-status-reads.ts";
import { maybeRefreshGitAfterBoard } from "../../chat/actions/board-actions.ts";
import { createAppStore } from "../../store/app-state.ts";
import { setLycaonClientForTest } from "../../platform/connection/app-connection.ts";
import { registerOpenFilesSurfaceSink } from "../../platform/navigation/open-files-surface.ts";
import { stubClient } from "../../test/client-fixture.ts";
import type { BoardView, GitMutationResult, GitRepoEntry, GitReposView, GitStatusSummary, Project } from "../../api/types.ts";
import { clearRepoWorktreePick, pickRepoWorktree, repoWorktreeChoice } from "../git/git-worktree-inspection.ts";
import { createWorktreeChoiceScope, loadWorktreeInventory, resetWorktreeInventoryForTests, worktreeInventoryView } from "../git/worktree-inventory.ts";
import { WORKTREE_INVENTORY_SHAPES, catalogDefault, catalogSession } from "../../test/worktree-catalog.ts";
import type { createProjectsStore } from "../../store/projects-store.ts";
import type { LycaonClient } from "../../api/client.ts";

const REPO_ID = "repo-1";
const repo: GitRepoEntry = {
  repo_id: REPO_ID,
  label: "app",
  root_ids: ["root-1"],
  available: true,
  ahead: 1,
  behind: 0,
  dirty: true,
  staged_count: 0,
  unstaged_count: 1,
  changed_count: 1,
};

const project = { id: "project-1", roots: [{ id: "root-1", path: "/work/app" }] } as unknown as Project;
const projects = {
  state: { projects: [project] },
  byId: (id: string) => (id === project.id ? project : undefined),
} as unknown as ReturnType<typeof createProjectsStore>;

afterEach(() => { setLycaonClientForTest(null); resetWorktreeInventoryForTests(); });

function summaryOf(overrides: Partial<GitStatusSummary>): GitStatusSummary {
  return {
    available: true,
    repo_id: REPO_ID,
    root_ids: ["root-1"],
    upstream: "origin/main",
    ahead: 1,
    behind: 0,
    dirty: true,
    staged_count: 0,
    unstaged_count: 1,
    changed_count: 1,
    revision: 1,
    refreshing: false,
    ...overrides,
  };
}

function repoSet(overrides: Partial<GitRepoEntry>): GitReposView {
  return { repos: [{ ...repo, ...overrides }], active_repo_id: REPO_ID };
}

/** Lets queued effects and their reads settle, counted in turns rather than time. */
async function drain() {
  for (let turn = 0; turn < 25; turn += 1) {
    flush();
    await Promise.resolve();
  }
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((r) => { resolve = r; });
  return { promise, resolve };
}

function bindingFor(client: ReturnType<typeof stubClient>, appStore: ReturnType<typeof createAppStore>, reportError: () => void) {
  return createRoot((dispose) => {
    onTestFinished(dispose);
    return createChatGitBinding({
      appStore: () => appStore,
      projects: () => projects,
      projectDir: () => "/work/app",
      projectId: () => project.id,
      sessionId: () => "session-1",
      clientOrThrow: () => client,
      chatNotices: () => ({ reportError }),
      sendWithStreamFollow: vi.fn(),
    })();
  });
}

describe("chat Git binding", () => {
  it("sends a user's pull while a background status read is still in flight", async () => {
    const pullError = Object.assign(new Error("Fixture pull refusal"), { code: "git_pull_failed" });
    const client = stubClient({
      listGitRepos: vi.fn(() => new Promise<never>(() => {})),
      pullGit: vi.fn(async () => {
        throw pullError;
      }),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    const reportError = vi.fn();

    const binding = bindingFor(client, appStore, reportError);

    void binding.onRefreshRepos();
    await vi.waitFor(() => expect(client.listGitRepos).toHaveBeenCalledTimes(1));
    expect(binding.busy()).toBe(false);

    flush(() => binding.onPull());
    expect(binding.busy()).toBe(true);
    await vi.waitFor(() => expect(reportError).toHaveBeenCalledWith(pullError));
    expect(client.pullGit).toHaveBeenCalledWith(project.id, REPO_ID, "session-1");
    expect(binding.busy()).toBe(false);
  });

  it.each([
    { operation: "commit", method: "commitGit" },
    { operation: "stash", method: "stashGit" },
    { operation: "discard", method: "discardGit" },
    { operation: "push", method: "pushGit" },
  ] as const)("reports a refused $operation once and leaves the controls free", async ({ operation, method }) => {
    const refusal = Object.assign(new Error(`Fixture ${operation} refusal`), { code: `git_${operation}_failed` });
    const refuse = () => vi.fn(async () => {
      throw refusal;
    });
    const writes = { commitGit: refuse(), stashGit: refuse(), discardGit: refuse(), pushGit: refuse() };
    const client = stubClient({
      ...writes,
      getGitStatus: vi.fn(async () => summaryOf({})),
      listGitChanges: vi.fn(async () => ({ repo_id: REPO_ID, revision: 1, refreshing: false, files: [] })),
      listGitRepos: vi.fn(async () => repoSet({})),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    const reportError = vi.fn();

    const binding = bindingFor(client, appStore, reportError);
    if (operation === "commit") {
      await expect(binding.onCommit("fixture commit")).resolves.toBe(false);
    } else {
      const run = { stash: binding.onStash, discard: binding.onDiscard, push: binding.onPush }[operation];
      run();
      await vi.waitFor(() => expect(reportError).toHaveBeenCalled());
    }
    expect(reportError).toHaveBeenCalledTimes(1);
    expect(reportError).toHaveBeenCalledWith(refusal);
    for (const [name, write] of Object.entries(writes)) {
      expect(write, name).toHaveBeenCalledTimes(name === method ? 1 : 0);
    }
    expect(binding.busy()).toBe(false);
  });

  it("forwards explicit discard target and guard instead of re-reading a changed worktree pick", async () => {
    const discardGit = vi.fn(async (_p: string, _r: string, _s?: string, wt?: string) => ({
      repo_id: REPO_ID,
      worktree_id: wt,
      revision: 5,
      refreshing: false,
    }));
    const client = stubClient({
      discardGit,
      getGitStatus: vi.fn(async (_p, _r, _s, wt) => summaryOf({ worktree_id: wt, revision: 5 })),
      listGitChanges: vi.fn(async (_p, _r, q) => ({
        repo_id: REPO_ID,
        worktree_id: q?.worktree_id,
        revision: q?.revision ?? 5,
        refreshing: false,
        files: [],
      })),
      listGitRepos: vi.fn(async () => repoSet({})),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    appStore.actions.setGitWorktreeTarget(project.id, "", REPO_ID, "wt-b");
    const binding = bindingFor(client, appStore, vi.fn());

    binding.onDiscard({
      worktreeId: "wt-a",
      guard: { expectedHead: "sha-a", expectedRevision: 4 },
    });

    await vi.waitFor(() => expect(discardGit).toHaveBeenCalledTimes(1));
    expect(discardGit).toHaveBeenCalledWith(
      project.id,
      REPO_ID,
      "session-1",
      "wt-a",
      { expectedHead: "sha-a", expectedRevision: 4 },
    );
  });

  it("keeps an explicit default-checkout discard target without falling back to a live worktree pick", async () => {
    const discardGit = vi.fn(async (_p: string, _r: string, _s?: string, wt?: string) => ({
      repo_id: REPO_ID,
      worktree_id: wt,
      revision: 6,
      refreshing: false,
    }));
    const client = stubClient({
      discardGit,
      getGitStatus: vi.fn(async (_p, _r, _s, wt) => summaryOf({ worktree_id: wt, revision: 6 })),
      listGitChanges: vi.fn(async (_p, _r, q) => ({
        repo_id: REPO_ID,
        worktree_id: q?.worktree_id,
        revision: q?.revision ?? 6,
        refreshing: false,
        files: [],
      })),
      listGitRepos: vi.fn(async () => repoSet({})),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    appStore.actions.setGitWorktreeTarget(project.id, "", REPO_ID, "wt-b");
    const binding = bindingFor(client, appStore, vi.fn());

    binding.onDiscard({
      worktreeId: null,
      guard: { expectedHead: "sha-main" },
    });

    await vi.waitFor(() => expect(discardGit).toHaveBeenCalledTimes(1));
    expect(discardGit).toHaveBeenCalledWith(
      project.id,
      REPO_ID,
      "session-1",
      undefined,
      { expectedHead: "sha-main" },
    );
  });

  it("pulls the repository whose status is shown before the repository set loads", async () => {
    const client = stubClient({
      pullGit: vi.fn(async () => {
        throw new Error("Fixture pull refusal");
      }),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitStatus({
      available: true,
      repo_id: REPO_ID,
      root_ids: repo.root_ids,
      upstream: "origin/main",
      ahead: 1,
      behind: 0,
      dirty: true,
      staged_count: 0,
      unstaged_count: 1,
      changed_count: 1,
      files: [],
    });
    const reportError = vi.fn();

    const binding = bindingFor(client, appStore, reportError);
    flush(() => binding.onPull());
    await vi.waitFor(() => expect(reportError).toHaveBeenCalledTimes(1));
    expect(client.pullGit).toHaveBeenCalledWith(project.id, REPO_ID, "session-1");
  });

  it("keeps a push's fresh status when a background read is requested mid-write", async () => {
    let pushed = false;
    let finishPush: (result: GitMutationResult) => void = () => {};
    const summary = (ahead: number): GitStatusSummary => ({
      available: true,
      repo_id: REPO_ID,
      root_ids: ["root-1"],
      upstream: "origin/main",
      ahead,
      behind: 0,
      dirty: true,
      staged_count: 0,
      unstaged_count: 1,
      changed_count: 1,
      revision: 1,
      refreshing: false,
    });
    const client = stubClient({
      pushGit: vi.fn(() => new Promise<GitMutationResult>((resolve) => {
        finishPush = (result) => {
          pushed = true;
          resolve(result);
        };
      })),
      getGitStatus: vi.fn(async () => summary(pushed ? 0 : 1)),
      listGitChanges: vi.fn(async () => ({ repo_id: REPO_ID, revision: 1, refreshing: false, files: [] })),
      listGitRepos: vi.fn(async () => ({ repos: [{ ...repo, ahead: pushed ? 0 : 1 }], active_repo_id: REPO_ID })),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    const reportError = vi.fn();

    const binding = bindingFor(client, appStore, reportError);
    flush(() => binding.onPush());
    expect(binding.busy()).toBe(true);

    let refreshReturned = false;
    const refresh = binding.onRefreshRepos().then(() => {
      refreshReturned = true;
    });
    try {
      await vi.waitFor(() => expect(refreshReturned).toBe(true));
      expect(client.getGitStatus).not.toHaveBeenCalled();
    } finally {
      finishPush({ repo_id: REPO_ID, revision: 2, refreshing: false });
    }
    await refresh;
    await vi.waitFor(() => {
      expect(binding.busy()).toBe(false);
      expect(valueOf(appStore.state.gitStatus)?.ahead).toBe(0);
    });
    expect(reportError).not.toHaveBeenCalled();
  });

  it("loads the repository set and host status when a pull fails during the first read", async () => {
    const pullError = Object.assign(new Error("Fixture pull refusal"), { code: "git_pull_failed" });
    let pullFailed = false;
    const firstSet = deferred<GitReposView>();
    const client = stubClient({
      listGitRepos: vi.fn()
        .mockImplementationOnce(() => firstSet.promise)
        .mockImplementation(async () => repoSet({ behind: 2 })),
      pullGit: vi.fn(async () => {
        pullFailed = true;
        throw pullError;
      }),
      getGitStatus: vi.fn(async () => summaryOf({ behind: pullFailed ? 2 : 0 })),
      listGitChanges: vi.fn(async () => ({ repo_id: REPO_ID, revision: 1, refreshing: false, files: [] })),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    const { revision: _revision, refreshing: _refreshing, ...shown } = summaryOf({});
    appStore.actions.setGitStatus({ ...shown, files: [] });
    const reportError = vi.fn();

    const binding = bindingFor(client, appStore, reportError);
    const firstRead = binding.onRefreshRepos();
    await vi.waitFor(() => expect(client.listGitRepos).toHaveBeenCalledTimes(1));

    flush(() => binding.onPull());
    await vi.waitFor(() => expect(reportError).toHaveBeenCalledWith(pullError));
    expect(binding.busy()).toBe(false);
    firstSet.resolve(repoSet({ behind: 0 }));
    await firstRead;
    await vi.waitFor(() => expect(gitStatusRefreshPending(appStore)).toBe(false));

    expect(appStore.state.gitRepos).toEqual(repoSet({ behind: 2 }).repos);
    expect(valueOf(appStore.state.gitStatus)?.behind).toBe(2);
    expect(reportError).toHaveBeenCalledTimes(1);
  });

  it.each([
    { settles: "the push's repository set first", writeFirst: true },
    { settles: "the first read's repository set first", writeFirst: false },
  ])("loads the pushed repository set after a board event during the first read, settling $settles", async ({ writeFirst }) => {
    let pushed = false;
    const firstSet = deferred<GitReposView>();
    const pushSet = deferred<GitReposView>();
    const client = stubClient({
      listGitRepos: vi.fn()
        .mockImplementationOnce(() => firstSet.promise)
        .mockImplementationOnce(() => pushSet.promise),
      pushGit: vi.fn(async () => {
        pushed = true;
        return { repo_id: REPO_ID, revision: 2, refreshing: false };
      }),
      getGitStatus: vi.fn(async () => summaryOf({ ahead: pushed ? 0 : 1 })),
      listGitChanges: vi.fn(async () => ({ repo_id: REPO_ID, revision: 1, refreshing: false, files: [] })),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    const { revision: _revision, refreshing: _refreshing, ...shown } = summaryOf({});
    appStore.actions.setGitStatus({ ...shown, files: [] });
    const reportError = vi.fn();

    const binding = bindingFor(client, appStore, reportError);
    const firstRead = binding.onRefreshRepos();
    await vi.waitFor(() => expect(client.listGitRepos).toHaveBeenCalledTimes(1));

    flush(() => binding.onPush());
    await vi.waitFor(() => expect(client.listGitRepos).toHaveBeenCalledTimes(2));
    expect(valueOf(appStore.state.gitStatus)?.ahead).toBe(0);
    // The host publishes a board snapshot after the push lands.
    appStore.actions.setBoard(undefined);
    if (writeFirst) {
      pushSet.resolve(repoSet({ ahead: 0 }));
      await vi.waitFor(() => expect(binding.busy()).toBe(false));
      firstSet.resolve(repoSet({ ahead: 1 }));
      await firstRead;
    } else {
      firstSet.resolve(repoSet({ ahead: 1 }));
      await firstRead;
      pushSet.resolve(repoSet({ ahead: 0 }));
      await vi.waitFor(() => expect(binding.busy()).toBe(false));
    }

    expect(appStore.state.gitRepos).toEqual(repoSet({ ahead: 0 }).repos);
    expect(valueOf(appStore.state.gitStatus)?.ahead).toBe(0);
    expect(reportError).not.toHaveBeenCalled();
  });

  it("keeps a push's status when a board snapshot and its status read arrive mid-push", async () => {
    let pushed = false;
    let finishPush: (result: GitMutationResult) => void = () => {};
    const client = stubClient({
      pushGit: vi.fn(() => new Promise<GitMutationResult>((resolve) => {
        finishPush = (result) => {
          pushed = true;
          resolve(result);
        };
      })),
      getGitStatus: vi.fn(async () => {
        const ahead = pushed ? 0 : 1;
        await Promise.resolve();
        return summaryOf({ ahead, dirty: !pushed });
      }),
      listGitChanges: vi.fn(async () => ({ repo_id: REPO_ID, revision: 1, refreshing: false, files: [] })),
      listGitRepos: vi.fn(async () => repoSet({ ahead: pushed ? 0 : 1 })),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    const { revision: _revision, refreshing: _refreshing, ...shown } = summaryOf({});
    appStore.actions.setGitStatus({ ...shown, files: [] });
    const published = vi.spyOn(appStore.actions, "setGitStatus");
    const reportError = vi.fn();
    // A pre-push pulse: the push itself leaves the tree clean.
    const board = { git: { available: true, repo_id: REPO_ID, label: "app", branch: "main", dirty: true,
      staged_count: 0, unstaged_count: 1, others: [], others_truncated: 0 } } as unknown as BoardView;

    const binding = bindingFor(client, appStore, reportError);
    flush(() => binding.onPush());
    appStore.actions.setBoard(board);
    const boardRefresh = maybeRefreshGitAfterBoard(appStore, client, "/work/app", [project]);
    await new Promise((resolve) => setTimeout(resolve, 0));
    finishPush({ repo_id: REPO_ID, revision: 2, refreshing: false });
    await boardRefresh;
    await vi.waitFor(() => expect(binding.busy()).toBe(false));

    const statuses = published.mock.calls.map(([status]) => status);
    expect(statuses.length).toBeGreaterThan(0);
    expect(statuses.every((status) => status.ahead === 0 && !status.dirty)).toBe(true);
    expect(valueOf(appStore.state.gitStatus)?.ahead).toBe(0);
    expect(reportError).not.toHaveBeenCalled();
  });

  it("threads selected checkout worktree_id through onDraftMessage and onListBranches", async () => {
    const draftErr = new Error("draft failed");
    let failDraft = false;
    const client = stubClient({
      draftGitCommitMessage: vi.fn(async () => {
        if (failDraft) throw draftErr;
        return { worktree_id: "wt-pin", message: "feat: drafted" };
      }),
      listGitBranches: vi.fn(async () => ({
        worktree_id: "wt-pin",
        branches: [{ name: "feat/pin", current: true }],
      })),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    appStore.actions.setGitWorktreeTarget(project.id, "", REPO_ID, "wt-pin");
    const reportError = vi.fn();

    const binding = bindingFor(client, appStore, reportError);
    await expect(binding.onDraftMessage()).resolves.toBe("feat: drafted");
    expect(client.draftGitCommitMessage).toHaveBeenCalledWith(project.id, REPO_ID, "session-1", "wt-pin");

    const branches = await binding.onListBranches();
    expect(branches).toHaveLength(1);
    expect(client.listGitBranches).toHaveBeenCalledWith(project.id, REPO_ID, "session-1", "wt-pin");

    failDraft = true;
    await expect(binding.onDraftMessage()).resolves.toBe("");
    expect(reportError).toHaveBeenCalledWith(draftErr);
  });

  it("loads worktrees into the window inventory for the current chat and opens Files on request", async () => {
    const client = stubClient({
      listGitWorktrees: vi.fn(async () => ({ repo_id: REPO_ID, project_checkout_id: "wt-prim", worktrees: [] })),
    });
    setLycaonClientForTest(client);
    const appStore = createAppStore();
    appStore.actions.setGitRepos([repo], REPO_ID);
    appStore.actions.setCurrentSession(catalogSession("session-1", project.id));
    const openedSurface: unknown[] = [];
    const disposeSurface = registerOpenFilesSurfaceSink((req) => openedSurface.push(req));
    try {
      const binding = bindingFor(client, appStore, vi.fn());
      await binding.onLoadWorktrees?.(REPO_ID);
      flush();
      expect(client.listGitWorktrees).toHaveBeenCalledWith(project.id, REPO_ID, "session-1");
      expect(worktreeInventoryView(project.id, "session-1", REPO_ID)?.project_checkout_id).toBe("wt-prim");

      binding.onOpenInFiles?.();
      expect(openedSurface).toEqual([{ kind: "stage", projectId: project.id }]);
    } finally {
      disposeSurface();
    }
  });

  it("refreshes Git status exactly once each time the active repository's shown worktree changes", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      resetWorktreeInventoryForTests();
      const shapeRepo = shape.repos[0];
      const v = shapeRepo?.views["chat-a"];
      if (!shapeRepo || !v) continue;
      const repoId = shapeRepo.repoId;
      const statusReads: string[] = [];
      const client = stubClient({
        getGitStatus: vi.fn(async (_p: string, rid: string, _s?: string, wt?: string) => {
          statusReads.push(rid);
          return summaryOf({ repo_id: rid, worktree_id: wt });
        }),
        listGitChanges: vi.fn(async (_p: string, rid: string) => ({ repo_id: rid, revision: 1, refreshing: false, files: [] })),
      });
      setLycaonClientForTest(client);
      const appStore = createAppStore();
      appStore.actions.setGitRepos([{ ...repo, repo_id: repoId }], repoId);
      appStore.actions.setCurrentSession(catalogSession("chat-a", project.id));
      // The window scope reconciles picks when an inventory publishes.
      const scope = createWorktreeChoiceScope({ appStore, client: () => null, activeProjectId: () => null, loadRepos: async () => [] });
      const inventory = { listGitWorktrees: async () => v };
      await loadWorktreeInventory(inventory, project.id, "chat-a", repoId);
      flush();
      bindingFor(client, appStore, vi.fn());
      await drain();
      const before = () => statusReads.filter((rid) => rid === repoId).length;
      for (const entry of v.worktrees.filter((e) => e.available && e.worktree_id !== catalogDefault(v))) {
        const start = before();
        pickRepoWorktree(appStore, project.id, "chat-a", repoId, entry.worktree_id);
        await drain();
        expect(before() - start, `${shape.name} pick ${entry.worktree_id}`).toBe(1);

        clearRepoWorktreePick(appStore, project.id, "chat-a", repoId);
        await drain();
        expect(before() - start, `${shape.name} clear ${entry.worktree_id}`).toBe(2);

        pickRepoWorktree(appStore, project.id, "chat-a", repoId, entry.worktree_id);
        await drain();
        const gone = { ...v, worktrees: v.worktrees.map((e) => e.worktree_id === entry.worktree_id ? { ...e, available: false } : e) };
        await loadWorktreeInventory({ listGitWorktrees: async () => gone }, project.id, "chat-a", repoId);
        await drain();
        expect(before() - start, `${shape.name} drop ${entry.worktree_id}`).toBe(4);
        await loadWorktreeInventory(inventory, project.id, "chat-a", repoId);
        await drain();
      }
      scope.dispose();
      setLycaonClientForTest(null);
    }
  });

  const interruptions = [
    { name: "a board event", run: (appStore: ReturnType<typeof createAppStore>) => appStore.actions.setBoard(undefined) },
    { name: "another repository's pick", run: (appStore: ReturnType<typeof createAppStore>) =>
      appStore.actions.setGitWorktreeTarget(project.id, "chat-a", "repo-other", "wt-other") },
    { name: "a repository set load", run: (appStore: ReturnType<typeof createAppStore>, client: LycaonClient) =>
      void refreshGitRepos(appStore, client, project.id, "chat-a") },
    { name: "a board pulse for the chat's own checkout", run: (appStore: ReturnType<typeof createAppStore>, client: LycaonClient) => {
      const repoId = appStore.state.gitActiveRepoId;
      appStore.actions.setBoard({ git: { available: true, repo_id: repoId, label: "app", branch: "main", dirty: false,
        staged_count: 0, unstaged_count: 0, others: [], others_truncated: 0 } } as unknown as BoardView);
      void maybeRefreshGitAfterBoard(appStore, client, "/work/app", [project]);
    } },
  ] as const;

  it("shows only the picked worktree's status whatever lands before, during or after its read", async () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const shapeRepo = shape.repos[0];
      const v = shapeRepo?.views["chat-a"];
      if (!shapeRepo || !v) continue;
      const repoId = shapeRepo.repoId;
      for (const entry of v.worktrees.filter((e) => e.available && e.worktree_id !== catalogDefault(v))) {
        // Hold each host answer so an interruption can land between answers or after the last.
        for (const interruption of interruptions) {
          for (let landsAfter = 0; landsAfter < 3; landsAfter += 1) {
            resetWorktreeInventoryForTests();
            const held: Array<() => void> = [];
            const hold = <T>(answer: () => T) => new Promise<T>((resolve) => { held.push(() => resolve(answer())); });
            const client = stubClient({
              getGitStatus: vi.fn((_p: string, rid: string, _s?: string, wt?: string) =>
                hold(() => summaryOf({ repo_id: rid, worktree_id: wt }))),
              listGitChanges: vi.fn((_p: string, rid: string) =>
                hold(() => ({ repo_id: rid, revision: 1, refreshing: false, files: [] }))),
              listGitRepos: vi.fn(async () => repoSet({ repo_id: repoId })),
            });
            setLycaonClientForTest(client);
            const appStore = createAppStore();
            appStore.actions.setGitRepos([{ ...repo, repo_id: repoId }], repoId);
            appStore.actions.setCurrentSession(catalogSession("chat-a", project.id));
            const scope = createWorktreeChoiceScope({ appStore, client: () => null, activeProjectId: () => null, loadRepos: async () => [] });
            await loadWorktreeInventory({ listGitWorktrees: async () => v }, project.id, "chat-a", repoId);
            flush();
            bindingFor(client, appStore, vi.fn());
            await drain();

            const published = vi.spyOn(appStore.actions, "setGitStatus");
            pickRepoWorktree(appStore, project.id, "chat-a", repoId, entry.worktree_id);
            await drain();
            for (let answers = 0; answers < 20; answers += 1) {
              if (answers === landsAfter) {
                interruption.run(appStore, client);
                await drain();
              }
              const answer = held.shift();
              if (!answer) break;
              answer();
              await drain();
            }

            const label = `${shape.name}, ${entry.worktree_id}, ${interruption.name} after ${landsAfter} answers`;
            expect(held, label).toHaveLength(0);
            expect(gitStatusRefreshPending(appStore), label).toBe(false);
            const shown = repoWorktreeChoice(appStore, project.id, repoId, "chat-a").shownWorktreeId;
            expect(valueOf(appStore.state.gitStatus)?.worktree_id, label).toBe(shown);
            expect(new Set(published.mock.calls.map(([status]) => status.worktree_id)), label).toEqual(new Set([shown]));
            scope.dispose();
            setLycaonClientForTest(null);
          }
        }
      }
    }
  });
});
