import { loaded } from "../store/load-state.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import {
  GitStrip,
} from "./GitStrip.tsx";
import type { GitScope } from "./git-repo-scope.ts";
import type {
  GitBranchEntry,
  GitRepoEntry,
  GitWorktreeView,
} from "../api/types.ts";
import type { GitWorkspaceStatus } from "../chat/actions/git-workspace-status.ts";

const sessionId = "11111111-1111-4111-8111-111111111111";

const boundWorktree: GitWorktreeView = {
  bound: true,
  session_id: sessionId,
  repo_id: "rtest",
  label: "app",
  branch: `session/${sessionId}`,
  base_branch: "main",
  state: "ready",
  dirty: false,
  ahead_of_base: 2,
  behind_base: 0,
};

const unboundWorktree: GitWorktreeView = {
  bound: false,
  session_id: sessionId,
  dirty: false,
  ahead_of_base: 0,
  behind_base: 0,
};

const dirty: GitWorkspaceStatus = {
  available: true,
  repo_id: "rtest",
  root_ids: ["root-1"],
  branch: "main",
  head_short: "abc12345",
  ahead: 0,
  behind: 0,
  dirty: true,
  staged_count: 1,
  unstaged_count: 1,
  changed_count: 2,
  files: [],
};

const noop = () => {};
const noDraft = () => Promise.resolve("");
const noBranches = (): Promise<GitBranchEntry[]> => Promise.resolve([]);
const onInit = (_rootId: string) => {};
const onScopePin = (_pin: GitScope | null) => {};
const onSelectRepo = (_repoId: string) => {};

function repo(
  overrides: Partial<GitRepoEntry> & Pick<GitRepoEntry, "repo_id" | "label">,
): GitRepoEntry {
  return {
    available: true,
    root_ids: ["root-1"],
    ahead: 0,
    behind: 0,
    dirty: false,
    staged_count: 0,
    unstaged_count: 0,
    changed_count: 0,
    ...overrides,
  };
}

const alpha = repo({
  repo_id: "ra",
  label: "alpha",
  branch: "main",
  staged_count: 1,
  unstaged_count: 2,
  dirty: true,
});
const beta = repo({
  repo_id: "rb",
  label: "beta",
  branch: "develop",
  staged_count: 0,
  unstaged_count: 1,
  dirty: true,
});

describe("git worktree surface contract", () => {
  afterEach(cleanup);

  it.each([
    ["bound", boundWorktree],
    ["unbound", unboundWorktree],
  ] as const)(
    "aggregate hides checkout trigger and worktree controls when session worktree is %s",
    async (_label, worktreeView) => {
      const onRefreshWorktree = vi.fn(async () => worktreeView);
      render(() => (
        <GitStrip
          onInit={onInit}
          onCommit={async () => true}
          onStash={noop}
          onDraftMessage={noDraft}
          onListBranches={noBranches}
          onCheckout={async () => {}}
          onDiscard={noop}
          onPush={noop}
          onPull={noop}
          onGroupCommit={noop}
          onScopePin={onScopePin}
          onSelectRepo={onSelectRepo}
          status={loaded(dirty)}
          repos={[alpha, beta]}
          scopePin={{ kind: "all" }}
          sessionId={sessionId}
          onRefreshWorktree={onRefreshWorktree}
          onBindWorktree={async () => boundWorktree}
          onLandWorktree={async () => ({
            landed: true,
            base_branch: "main",
            commits: 1,
            reason: "",
            conflicts: [],
          })}
          onUnbindWorktree={async () => {}}
        />
      ));
      await waitFor(() => screen.getByTestId("git-repos"));
      await Promise.resolve();
      for (const id of [
        "git-branch",
        "git-branches",
        "git-worktree",
        "git-worktree-bind-open",
        "git-worktree-land",
        "git-worktree-unbind",
      ]) {
        expect(screen.queryByTestId(id)).toBeNull();
      }
    },
  );

  it("single repo with the same unbound session exposes the checkout menu and Create worktree after refresh", async () => {
    const onRefreshWorktree = vi.fn(async () => unboundWorktree);
    render(() => (
      <GitStrip
        onInit={onInit}
        onCommit={async () => true}
        onStash={noop}
        onDraftMessage={noDraft}
        onListBranches={noBranches}
        onCheckout={async () => {}}
        onDiscard={noop}
        onPush={noop}
        onPull={noop}
        onGroupCommit={noop}
        onScopePin={onScopePin}
        onSelectRepo={onSelectRepo}
        status={loaded(dirty)}
        repos={[alpha, beta]}
        scopePin={{ kind: "repo", repoId: "ra" }}
        sessionId={sessionId}
        onRefreshWorktree={onRefreshWorktree}
        onBindWorktree={async () => boundWorktree}
        onLandWorktree={async () => ({
          landed: true,
          base_branch: "main",
          commits: 1,
          reason: "",
          conflicts: [],
        })}
        onUnbindWorktree={async () => {}}
      />
    ));
    await waitFor(() => expect(onRefreshWorktree).toHaveBeenCalled());
    const trigger = await waitFor(() => screen.getByTestId("git-branch"));
    await waitFor(() => expect(trigger.getAttribute("aria-disabled")).toBeNull());
    fireEvent.click(trigger);
    await waitFor(() => screen.getByTestId("git-branches"));
    expect(screen.getByTestId("git-worktree-bind-open")).toBeTruthy();
  });
});
