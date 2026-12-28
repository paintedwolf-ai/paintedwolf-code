// @vitest-environment jsdom
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { GitStrip } from "./GitStrip.tsx";
import { discardAll } from "../chat/actions/git-actions.ts";
import { type GitWorkspaceStatus } from "../chat/actions/git-workspace-status.ts";
import { createAppStore } from "../store/app-state.ts";
import { type LoadState, loaded, loading } from "../store/load-state.ts";
import { stubClient } from "../test/client-fixture.ts";
import { gitWorkspaceStatus } from "../test/git-status-fixture.ts";

const PROJECT_ID = "proj-1";
const REPO_ID = "repo-1";
const SESSION_ID = "sess-1";

function asButton(el: HTMLElement): HTMLButtonElement {
  if (!(el instanceof HTMLButtonElement)) {
    throw new Error(`Expected HTMLButtonElement, got ${el.tagName}`);
  }
  return el;
}

function makeHarness() {
  const store = createAppStore();
  const discardGit = vi.fn(async (_p: string, _r: string, _s?: string, wt?: string) => ({
    repo_id: REPO_ID,
    worktree_id: wt,
    revision: 99,
    refreshing: false,
  }));
  const getGitStatus = vi.fn(async (_p: string, _r: string, _s?: string, wt?: string) => ({
    available: true,
    repo_id: REPO_ID,
    worktree_id: wt,
    root_ids: ["root-1"],
    revision: 99,
    refreshing: false,
    ahead: 0,
    behind: 0,
    dirty: false,
    staged_count: 0,
    unstaged_count: 0,
    changed_count: 0,
  }));
  const listGitChanges = vi.fn(async (_p: string, _r: string, q?: { worktree_id?: string; revision?: number }) => ({
    repo_id: REPO_ID,
    worktree_id: q?.worktree_id,
    revision: q?.revision ?? 99,
    refreshing: false,
    files: [],
  }));
  const client = stubClient({ discardGit, getGitStatus, listGitChanges });

  const [statusOverride, setStatusOverride] = createSignal<LoadState<GitWorkspaceStatus> | undefined>(undefined);

  const view = render(() => (
    <GitStrip
      appStore={store}
      projectId={PROJECT_ID}
      sessionId={SESSION_ID}
      activeRepoId={REPO_ID}
      status={statusOverride() ?? store.state.gitStatus}
      onScopePin={vi.fn()}
      onSelectRepo={vi.fn()}
      onInit={vi.fn()}
      onCommit={async () => true}
      onStash={vi.fn()}
      onDraftMessage={async () => ""}
      onDiscard={(target) => {
        void discardAll(store, client, PROJECT_ID, REPO_ID, SESSION_ID, target?.worktreeId, target?.guard);
      }}
      onPush={vi.fn()}
      onPull={vi.fn()}
      onListBranches={async () => []}
      onCheckout={async () => undefined}
    />
  ));

  return { store, client, discardGit, view, setStatusOverride };
}

function dirtyStatus(overrides: {
  worktree_id?: string;
  head_sha: string;
  refreshing?: boolean;
  file?: string;
}) {
  const path = overrides.file ?? "changed.txt";
  return gitWorkspaceStatus({
    repo_id: REPO_ID,
    worktree_id: overrides.worktree_id,
    head_sha: overrides.head_sha,
    refreshing: overrides.refreshing ?? false,
    dirty: true,
    unstaged_count: 1,
    changed_count: 1,
    files: [{ path, status: " M", root_id: "root-1", root_relative_path: path }],
  });
}

describe("GitStrip discard target guard", () => {
  it("disables discard while a newly picked worktree status is still pending", () => {
    const { store, discardGit, view } = makeHarness();
    const statusA = dirtyStatus({ worktree_id: "wt-a", head_sha: "sha-a-1", file: "a.txt" });

    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-a");
    store.actions.setGitStatus(statusA);
    flush();

    // Pick wt-b before its status settles; stale wt-a status remains in store.
    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-b");
    flush();

    const discardBtn = asButton(view.getByTestId("git-discard"));
    expect(discardBtn.disabled).toBe(true);
    fireEvent.click(discardBtn);
    flush();

    expect(screen.queryByTestId("git-discard-modal")).toBeNull();
    expect(discardGit).not.toHaveBeenCalled();
  });

  it("invalidates an open discard dialog on A -> B -> A worktree pick changes", () => {
    const { store, discardGit, view } = makeHarness();
    const statusA = dirtyStatus({ worktree_id: "wt-a", head_sha: "sha-a-1", file: "a.txt" });

    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-a");
    store.actions.setGitStatus(statusA);
    flush();

    fireEvent.click(asButton(view.getByTestId("git-discard")));
    flush();
    const staleConfirm = asButton(screen.getByTestId("git-discard-confirm"));
    expect(screen.queryByTestId("git-discard-modal")).not.toBeNull();

    // Switch pick to B and back to A while the modal is open.
    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-b");
    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-a");
    flush();

    expect(screen.queryByTestId("git-discard-modal")).toBeNull();
    fireEvent.click(staleConfirm);
    flush();
    expect(discardGit).not.toHaveBeenCalled();
  });

  it("disables discard and closes an open dialog when status refresh fails or is refreshing", () => {
    const { store, discardGit, view, setStatusOverride } = makeHarness();
    const statusA = dirtyStatus({ worktree_id: "wt-a", head_sha: "sha-a-1", file: "a.txt" });

    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-a");
    store.actions.setGitStatus(statusA);
    store.actions.setGitStatusLoadFailed(new Error("refresh failed"));
    flush();

    const discardBtn = asButton(view.getByTestId("git-discard"));
    expect(discardBtn.disabled).toBe(true);
    fireEvent.click(discardBtn);
    flush();
    expect(screen.queryByTestId("git-discard-modal")).toBeNull();

    // Loading with retained prior status also disables discard.
    setStatusOverride(loading(loaded(statusA)));
    flush();
    expect(asButton(view.getByTestId("git-discard")).disabled).toBe(true);
    setStatusOverride(undefined);

    // Loaded with refreshing: true disables discard.
    store.actions.setGitStatus(dirtyStatus({ worktree_id: "wt-a", head_sha: "sha-a-1", refreshing: true }));
    flush();
    expect(asButton(view.getByTestId("git-discard")).disabled).toBe(true);

    // Open while settled, then fail refresh while modal is open.
    store.actions.setGitStatus(statusA);
    flush();
    fireEvent.click(asButton(view.getByTestId("git-discard")));
    flush();
    const staleConfirm = asButton(screen.getByTestId("git-discard-confirm"));
    expect(screen.queryByTestId("git-discard-modal")).not.toBeNull();

    store.actions.setGitStatusLoadFailed(new Error("refresh failed"));
    flush();
    expect(screen.queryByTestId("git-discard-modal")).toBeNull();
    fireEvent.click(staleConfirm);
    flush();
    expect(discardGit).not.toHaveBeenCalled();
  });

  it("invalidates an open discard dialog when HEAD changes for the same worktree", () => {
    const { store, discardGit, view } = makeHarness();
    const statusA1 = dirtyStatus({ worktree_id: "wt-a", head_sha: "sha-a-1", file: "a.txt" });
    const statusA2 = dirtyStatus({ worktree_id: "wt-a", head_sha: "sha-a-2", file: "a.txt" });

    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-a");
    store.actions.setGitStatus(statusA1);
    flush();

    fireEvent.click(asButton(view.getByTestId("git-discard")));
    flush();
    const staleConfirm = asButton(screen.getByTestId("git-discard-confirm"));
    expect(screen.queryByTestId("git-discard-modal")).not.toBeNull();

    store.actions.setGitStatus(statusA2);
    flush();

    expect(screen.queryByTestId("git-discard-modal")).toBeNull();
    fireEvent.click(staleConfirm);
    flush();
    expect(discardGit).not.toHaveBeenCalled();
  });

  it("forwards the confirmed worktree target and guard when the picked worktree has settled", () => {
    const { store, discardGit, view } = makeHarness();
    const statusB = dirtyStatus({ worktree_id: "wt-b", head_sha: "sha-b-222", file: "b.txt" });

    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-b");
    store.actions.setGitStatus(statusB);
    flush();

    const discardBtn = asButton(view.getByTestId("git-discard"));
    expect(discardBtn.disabled).toBe(false);
    fireEvent.click(discardBtn);
    flush();

    const confirmBtn = asButton(screen.getByTestId("git-discard-confirm"));
    expect(confirmBtn.disabled).toBe(false);
    fireEvent.click(confirmBtn);
    flush();

    expect(discardGit).toHaveBeenCalledTimes(1);
    expect(discardGit).toHaveBeenCalledWith(
      PROJECT_ID,
      REPO_ID,
      SESSION_ID,
      "wt-b",
      { expectedHead: "sha-b-222" },
    );
  });

  it("preserves discard with guard on a valid default project checkout without a worktree pick", () => {
    const { store, discardGit, view } = makeHarness();
    const defaultStatus = dirtyStatus({ worktree_id: undefined, head_sha: "sha-main", file: "main.txt" });

    store.actions.setGitStatus(defaultStatus);
    flush();

    const discardBtn = asButton(view.getByTestId("git-discard"));
    expect(discardBtn.disabled).toBe(false);
    fireEvent.click(discardBtn);
    flush();

    fireEvent.click(asButton(screen.getByTestId("git-discard-confirm")));
    flush();

    expect(discardGit).toHaveBeenCalledTimes(1);
    expect(discardGit).toHaveBeenCalledWith(
      PROJECT_ID,
      REPO_ID,
      SESSION_ID,
      undefined,
      { expectedHead: "sha-main" },
    );
  });

  it("disables discard on reverse transition from picked B back to default while status still shows B", () => {
    const { store, discardGit, view } = makeHarness();
    const statusB = dirtyStatus({ worktree_id: "wt-b", head_sha: "sha-b-222", file: "b.txt" });
    const defaultStatus = dirtyStatus({ worktree_id: undefined, head_sha: "sha-main", file: "main.txt" });

    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, "wt-b");
    store.actions.setGitStatus(statusB);
    flush();
    expect(asButton(view.getByTestId("git-discard")).disabled).toBe(false);

    // Clear pick back to default checkout before status refreshes away from wt-b.
    store.actions.setGitWorktreeTarget(PROJECT_ID, "", REPO_ID, null);
    flush();

    const discardBtn = asButton(view.getByTestId("git-discard"));
    expect(discardBtn.disabled).toBe(true);
    fireEvent.click(discardBtn);
    flush();
    expect(screen.queryByTestId("git-discard-modal")).toBeNull();
    expect(discardGit).not.toHaveBeenCalled();

    // Once default checkout status settles, discard is enabled again and targets default checkout.
    store.actions.setGitStatus(defaultStatus);
    flush();
    expect(asButton(view.getByTestId("git-discard")).disabled).toBe(false);
    fireEvent.click(asButton(view.getByTestId("git-discard")));
    flush();
    fireEvent.click(asButton(screen.getByTestId("git-discard-confirm")));
    flush();

    expect(discardGit).toHaveBeenCalledTimes(1);
    expect(discardGit).toHaveBeenCalledWith(
      PROJECT_ID,
      REPO_ID,
      SESSION_ID,
      undefined,
      { expectedHead: "sha-main" },
    );
  });

  it("reads the active session chat pick matching the git binding", () => {
    const { store, discardGit, view } = makeHarness();
    const statusA = dirtyStatus({ worktree_id: "wt-a", head_sha: "sha-a-1", file: "a.txt" });

    store.actions.setCurrentSession({
      id: SESSION_ID,
      root_session_id: SESSION_ID,
      project_id: PROJECT_ID,
      owner_person_id: "00000000-0000-4000-8000-000000000002",
      workspace_path: "/tmp/proj",
      mode: "agent",
      started: true,
      posture: "build",
      status: "idle",
      created_at: "t",
      activity_at: "t",
      updated_at: "t",
    });
    store.actions.setGitWorktreeTarget(PROJECT_ID, SESSION_ID, REPO_ID, "wt-b");
    store.actions.setGitStatus(statusA);
    flush();

    const discardBtn = asButton(view.getByTestId("git-discard"));
    expect(discardBtn.disabled).toBe(true);
    fireEvent.click(discardBtn);
    flush();
    expect(screen.queryByTestId("git-discard-modal")).toBeNull();
    expect(discardGit).not.toHaveBeenCalled();
  });
});
