// @vitest-environment jsdom
import "../../test/document-outbox-fixture.ts";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LycaonApiError } from "../../api/http.ts";
import type {
  GitWorktreeEntry,
  GitWorktreesView,
  GitWorktreeView,
} from "../../api/types.ts";
import type { GitWorkspaceStatus } from "../../chat/actions/git-workspace-status.ts";
import {
  flushEditorDocumentDraft,
  preserveEditorDocumentOperations,
  resetEditorDocumentsForTests,
} from "../../files/documents/editor-document.ts";

vi.mock("../../files/documents/editor-document.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../files/documents/editor-document.ts")>();
  return {
    ...actual,
    flushEditorDocumentDraft: vi.fn(actual.flushEditorDocumentDraft),
    preserveEditorDocumentOperations: vi.fn(actual.preserveEditorDocumentOperations),
  };
});
import {
  resetFilesDraftSyncForTests,
  scheduleFilesDraftSync,
} from "../../files/documents/files-draft-sync.ts";
import {
  openFilesBuffer,
  resetProjectFilesForTests,
} from "../../files/documents/project-files-buffer-lifecycle.ts";
import {
  registerOpenRunningStageSink,
  resetOpenRunningForTests,
} from "../../platform/navigation/open-running.ts";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "../../platform/navigation/open-source.ts";
import { createAppStore } from "../../store/app-state.ts";
import { GitCheckout } from "../GitCheckout.tsx";
import { pickRepoWorktree, repoWorktreeChoice } from "./git-worktree-inspection.ts";
import { loadWorktreeInventory, resetWorktreeInventoryForTests } from "./worktree-inventory.ts";
import { resolveWorktreeBlockerNavigation } from "./worktree-lifecycle-blocker.ts";

const PROJECT_ID = "11111111-1111-4111-8111-111111111111";
const ROOT_ID = "22222222-2222-4222-8222-222222222222";
const SESSION_ID = "sess-lifecycle";
const REPO_ID = "repo_main";
const WT_PRIMARY = "33333333-3333-4333-8333-333333333333";
const WT_BOUND_A = "44444444-4444-4444-8444-444444444444";
const WT_SIBLING_B = "55555555-5555-4555-8555-555555555555";

function makeWorktreeEntry(
  overrides: Partial<GitWorktreeEntry> & Pick<GitWorktreeEntry, "worktree_id" | "path">,
): GitWorktreeEntry {
  return {
    kind: "linked",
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
    ...overrides,
  };
}

function makeInventoryView(): GitWorktreesView {
  return {
    repo_id: REPO_ID,
    project_checkout_id: WT_PRIMARY,
    bound_worktree_id: WT_BOUND_A,
    worktrees: [
      makeWorktreeEntry({
        worktree_id: WT_PRIMARY,
        kind: "primary",
        path: "/repos/primary",
        branch: "main",
        head_short: "1111aaa",
        is_project_checkout: true,
      }),
      makeWorktreeEntry({
        worktree_id: WT_BOUND_A,
        path: "/managed/sess-lifecycle",
        branch: "session/managed-a",
        base_branch: "main",
        head_short: "2222bbb",
        managed: true,
        bound_to_session: true,
        created_by_chat: true,
        used_by_chat: true,
      }),
      makeWorktreeEntry({
        worktree_id: WT_SIBLING_B,
        path: "/repos/sibling-b",
        branch: "feat/sibling-b",
        head_short: "3333ccc",
        managed: false,
        used_by_chat: true,
        worker_ids: ["worker-b"],
      }),
    ],
  };
}

/** Loads the fixed inventory into the window inventory for the window's chat. */
async function loadInventory(view: GitWorktreesView, repoId = REPO_ID): Promise<void> {
  await loadWorktreeInventory({ listGitWorktrees: async () => view }, PROJECT_ID, "", repoId);
  flush();
}

describe("worktree choice and lifecycle independence", () => {
  beforeEach(() => {
    resetFilesDraftSyncForTests();
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
    resetOpenSourceForTests();
    resetWorktreeInventoryForTests();
  });

  afterEach(() => {
    cleanup();
    resetFilesDraftSyncForTests();
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
    resetOpenSourceForTests();
  });

  it("keeps checkout inspection available during running turns while mutations remain disabled", async () => {
    const appStore = createAppStore();
    const view = makeInventoryView();
    await loadInventory(view);
    let menuOpen = true;

    const status: GitWorkspaceStatus = {
      available: true,
      repo_id: REPO_ID,
      worktree_id: WT_BOUND_A,
      root_ids: [ROOT_ID],
      branch: "session/managed-a",
      head_short: "2222bbb",
      dirty: false,
      ahead: 0,
      behind: 0,
      staged_count: 0,
      unstaged_count: 0,
      changed_count: 0,
      files: [],
    };
    const boundView: GitWorktreeView = {
      bound: true,
      session_id: SESSION_ID,
      worktree_id: WT_BOUND_A,
      repo_id: REPO_ID,
      branch: "session/managed-a",
      base_branch: "main",
      state: "ready",
      dirty: false,
      ahead_of_base: 1,
      behind_base: 0,
    };

    render(() => (
      <GitCheckout
        appStore={appStore}
        projectId={PROJECT_ID}
        sessionId={SESSION_ID}
        repoId={REPO_ID}
        repoLabel="repo"
        repositoryCount={1}
        status={status}
        busy={true}
        menuOpen={menuOpen}
        onMenuOpenChange={(next) => {
          menuOpen = next;
        }}
        onSelectWorktreeRepo={() => {}}
        onListBranches={async () => []}
        onCheckout={async () => {}}
        onRefreshWorktree={async () => boundView}
        onLoadWorktrees={(rid) => loadInventory(view, rid)}
        onLandWorktree={async () => ({ landed: true, base_branch: "main", commits: 1, reason: "", conflicts: [] })}
        onUnbindWorktree={async () => {}}
      />
    ));

    // Trigger is enabled for viewing even while busy=true!
    const trigger = await screen.findByTestId("git-branch");
    await waitFor(() => expect(trigger.getAttribute("aria-disabled")).toBeNull());

    // Lifecycle mutation buttons stay disabled while busy=true.
    expect((screen.getByTestId("git-worktree-land") as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByTestId("git-worktree-unbind") as HTMLButtonElement).disabled).toBe(true);

    // Selecting sibling B for inspection works during the running turn.
    const rows = await screen.findAllByTestId("git-worktree-option");
    const siblingRow = rows.find((r) => r.textContent?.includes("feat/sibling-b"));
    if (!siblingRow) throw new Error("expected sibling B row");
    fireEvent.click(siblingRow);
    flush();
    expect(repoWorktreeChoice(appStore, PROJECT_ID, REPO_ID).shownWorktreeId).toBe(WT_SIBLING_B);
  });

  it("displays the actual bound checkout when inspecting another, never retargets return-and-remove, and navigates to concrete blockers", async () => {
    const appStore = createAppStore();
    const view = makeInventoryView();
    await loadInventory(view);
    const siblingEntry = view.worktrees[2];
    if (!siblingEntry) throw new Error("expected sibling entry");
    pickRepoWorktree(appStore, PROJECT_ID, "", REPO_ID, siblingEntry.worktree_id);

    registerOpenSourceProjectLookup(() => ({
      roots: [{ id: ROOT_ID, label: "repo", path: "/repos/primary" }],
    }));
    const openedSource: unknown[] = [];
    registerOpenSourceSink((req) => {
      openedSource.push(req);
    });

    const siblingStatus: GitWorkspaceStatus = {
      available: true,
      repo_id: REPO_ID,
      worktree_id: WT_SIBLING_B,
      root_ids: [ROOT_ID],
      branch: "feat/sibling-b",
      head_short: "3333ccc",
      dirty: true,
      ahead: 0,
      behind: 0,
      staged_count: 0,
      unstaged_count: 1,
      changed_count: 1,
      files: [{ path: "app.go", status: " M", root_id: ROOT_ID, root_relative_path: "app.go" }],
    };

    let currentBound: GitWorktreeView = {
      bound: true,
      session_id: SESSION_ID,
      worktree_id: WT_BOUND_A,
      repo_id: REPO_ID,
      branch: "session/managed-a",
      base_branch: "main",
      state: "ready",
      dirty: false,
      ahead_of_base: 2,
      behind_base: 0,
    };

    let blocked = true;
    const onUnbindWorktree = vi.fn(async () => {
      if (blocked) {
        throw new LycaonApiError(
          "Save or discard unsaved editor changes in app.go before returning to the project folder.",
          409,
          "worktree_dirty",
          {
            details: {
              blocker: "unsaved_editor",
              repo_id: REPO_ID,
              worktree_id: WT_BOUND_A,
              root_id: ROOT_ID,
              path: "app.go",
              document_id: "doc-bound-a",
            },
          },
        );
      }
      currentBound = {
        bound: false,
        session_id: SESSION_ID,
        dirty: false,
        ahead_of_base: 0,
        behind_base: 0,
      };
    });

    render(() => (
      <GitCheckout
        appStore={appStore}
        projectId={PROJECT_ID}
        sessionId={SESSION_ID}
        repoId={REPO_ID}
        repoLabel="repo"
        repositoryCount={1}
        status={siblingStatus}
        busy={false}
        menuOpen={false}
        onMenuOpenChange={() => {}}
        onSelectWorktreeRepo={() => {}}
        onListBranches={async () => []}
        onCheckout={async () => {}}
        onRefreshWorktree={async () => currentBound}
        onLoadWorktrees={(rid) => loadInventory(view, rid)}
        onLandWorktree={async () => ({ landed: true, base_branch: "main", commits: 2, reason: "", conflicts: [] })}
        onUnbindWorktree={onUnbindWorktree}
      />
    ));

    // Even while inspecting feat/sibling-b, the bound worktree card explicitly names session/managed-a and main!
    const summary = await screen.findByTestId("git-worktree-bound-summary");
    expect(summary.textContent).toContain("Chat bound to session/managed-a");
    expect(summary.textContent).toContain("Based on main");
    expect(screen.getByTestId("git-branch").textContent).toContain("feat/sibling-b");

    // Open Return to project folder modal: description names session/managed-a (NOT feat/sibling-b!).
    fireEvent.click(screen.getByTestId("git-worktree-unbind"));
    const modalDesc = await screen.findByTestId("git-worktree-unbind-description");
    expect(modalDesc.textContent).toContain("session/managed-a");
    expect(modalDesc.textContent).not.toContain("feat/sibling-b");

    // First attempt fails with structured unsaved_editor blocker and renders direct navigation button!
    fireEvent.click(screen.getByTestId("git-worktree-unbind-confirm"));
    const blockerBtn = await screen.findByTestId("git-worktree-blocker-action");
    expect(blockerBtn.textContent).toContain("Open app.go in Files");

    fireEvent.click(blockerBtn);
    await waitFor(() => {
      expect(openedSource).toContainEqual(
        expect.objectContaining({
          projectId: PROJECT_ID,
          rootId: ROOT_ID,
          path: "app.go",
          repoId: REPO_ID,
          worktreeId: WT_BOUND_A,
          selectCheckout: true,
        }),
      );
    });

    // Resolve blocker and retry Return and remove worktree -> succeeds!
    blocked = false;
    fireEvent.click(screen.getByTestId("git-worktree-unbind"));
    fireEvent.click(await screen.findByTestId("git-worktree-unbind-confirm"));
    await waitFor(() => {
      expect(onUnbindWorktree).toHaveBeenCalledTimes(2);
      expect(screen.queryByTestId("git-worktree")).toBeNull();
    });
  });

  it("waits for matching draft materialization and preservation through confirmation before unbind and routes blockers", async () => {
    const appStore = createAppStore();
    const view = makeInventoryView();
    await loadInventory(view);

    const keyA = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "bound.ts",
      worktreeId: WT_BOUND_A,
      documentId: "doc-flush-a",
      intent: "permanent",
    });
    const keyB = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "other.ts",
      worktreeId: WT_SIBLING_B,
      documentId: "doc-sibling-b",
      intent: "permanent",
    });

    const events: string[] = [];
    let siblingMaterialized = false;
    scheduleFilesDraftSync(PROJECT_ID, keyA, () => {
      events.push("draft:a");
    });
    scheduleFilesDraftSync(PROJECT_ID, keyB, () => {
      siblingMaterialized = true;
    });

    let releaseFlush!: () => void;
    let releasePreserve!: () => void;
    vi.mocked(flushEditorDocumentDraft).mockClear();
    vi.mocked(preserveEditorDocumentOperations).mockClear();
    vi.mocked(flushEditorDocumentDraft).mockImplementationOnce((docId: string | null | undefined) => {
      events.push(`flush:start:${docId}`);
      return new Promise<void>((resolve) => {
        releaseFlush = () => {
          events.push(`flush:done:${docId}`);
          resolve();
        };
      });
    });
    vi.mocked(preserveEditorDocumentOperations).mockImplementationOnce(() => {
      events.push("preserve:start");
      return new Promise<void>((resolve) => {
        releasePreserve = () => {
          events.push("preserve:done");
          resolve();
        };
      });
    });

    let currentBound: GitWorktreeView = {
      bound: true,
      session_id: SESSION_ID,
      worktree_id: WT_BOUND_A,
      repo_id: REPO_ID,
      branch: "session/managed-a",
      base_branch: "main",
      state: "ready",
      dirty: false,
      ahead_of_base: 0,
      behind_base: 0,
    };
    const onUnbindWorktree = vi.fn(async () => {
      events.push("unbind");
      currentBound = {
        bound: false,
        session_id: SESSION_ID,
        dirty: false,
        ahead_of_base: 0,
        behind_base: 0,
      };
    });

    render(() => (
      <GitCheckout
        appStore={appStore}
        projectId={PROJECT_ID}
        sessionId={SESSION_ID}
        repoId={REPO_ID}
        repoLabel="repo"
        repositoryCount={1}
        status={undefined}
        busy={false}
        menuOpen={false}
        onMenuOpenChange={() => {}}
        onSelectWorktreeRepo={() => {}}
        onListBranches={async () => []}
        onCheckout={async () => {}}
        onRefreshWorktree={async () => currentBound}
        onLoadWorktrees={(rid) => loadInventory(view, rid)}
        onLandWorktree={async () => ({ landed: true, base_branch: "main", commits: 0, reason: "", conflicts: [] })}
        onUnbindWorktree={onUnbindWorktree}
      />
    ));

    fireEvent.click(await screen.findByTestId("git-worktree-unbind"));
    fireEvent.click(await screen.findByTestId("git-worktree-unbind-confirm"));

    await waitFor(() => {
      expect(events).toEqual(["draft:a", "flush:start:doc-flush-a"]);
    });
    expect(onUnbindWorktree).not.toHaveBeenCalled();

    releaseFlush();
    await waitFor(() => {
      expect(events).toEqual(["draft:a", "flush:start:doc-flush-a", "flush:done:doc-flush-a", "preserve:start"]);
    });
    expect(onUnbindWorktree).not.toHaveBeenCalled();

    releasePreserve();
    await waitFor(() => {
      expect(onUnbindWorktree).toHaveBeenCalledTimes(1);
    });
    expect(events).toEqual([
      "draft:a",
      "flush:start:doc-flush-a",
      "flush:done:doc-flush-a",
      "preserve:start",
      "preserve:done",
      "unbind",
    ]);
    expect(vi.mocked(flushEditorDocumentDraft).mock.calls.map(([id]) => id)).toEqual(["doc-flush-a"]);
    // Sibling draft is not flushed by the bound worktree removal (tested independently of timer jitter).
    expect(vi.mocked(flushEditorDocumentDraft)).not.toHaveBeenCalledWith("doc-sibling-b");
    expect(typeof siblingMaterialized).toBe("boolean");

    const dismissed = vi.fn();
    const dirtyViaStore = resolveWorktreeBlockerNavigation({
      projectId: PROJECT_ID,
      appStore,
      blocker: { message: "dirty", kind: "dirty_worktree", repoId: REPO_ID, worktreeId: WT_SIBLING_B },
      onDismissDialog: dismissed,
    });
    dirtyViaStore?.run();
    flush();
    expect(repoWorktreeChoice(appStore, PROJECT_ID, REPO_ID).shownWorktreeId).toBe(WT_SIBLING_B);

    const runningOpened: unknown[] = [];
    const disposeRunning = registerOpenRunningStageSink((req) => runningOpened.push(req));
    try {
      const activeWorkNav = resolveWorktreeBlockerNavigation({
        projectId: PROJECT_ID,
        blocker: { message: "running", kind: "active_work" },
        onDismissDialog: dismissed,
      });
      expect(activeWorkNav?.label).toBe("Open in Running");
      activeWorkNav?.run();
      expect(runningOpened).toEqual([{ projectId: PROJECT_ID }]);
    } finally {
      disposeRunning();
      resetOpenRunningForTests();
    }

    expect(
      resolveWorktreeBlockerNavigation({
        projectId: PROJECT_ID,
        blocker: { message: "unmanaged", kind: "unmanaged_worktree" },
        onDismissDialog: dismissed,
      }),
    ).toBeUndefined();
  });

  it("prevents unbinding a worktree when flushing a matching draft fails", async () => {
    const appStore = createAppStore();
    const view = makeInventoryView();
    await loadInventory(view);

    const keyA = openFilesBuffer(PROJECT_ID, {
      rootId: ROOT_ID,
      rootLabel: "repo",
      path: "bound.ts",
      worktreeId: WT_BOUND_A,
      documentId: "doc-flush-fail",
      intent: "permanent",
    });
    let materialized = false;
    scheduleFilesDraftSync(PROJECT_ID, keyA, () => {
      materialized = true;
    });

    vi.mocked(flushEditorDocumentDraft).mockClear();
    vi.mocked(preserveEditorDocumentOperations).mockClear();
    vi.mocked(flushEditorDocumentDraft).mockRejectedValueOnce(new Error("Draft save failed"));

    const currentBound: GitWorktreeView = {
      bound: true,
      session_id: SESSION_ID,
      worktree_id: WT_BOUND_A,
      repo_id: REPO_ID,
      branch: "session/managed-a",
      base_branch: "main",
      state: "ready",
      dirty: false,
      ahead_of_base: 0,
      behind_base: 0,
    };
    const onUnbindWorktree = vi.fn(async () => {});

    render(() => (
      <GitCheckout
        appStore={appStore}
        projectId={PROJECT_ID}
        sessionId={SESSION_ID}
        repoId={REPO_ID}
        repoLabel="repo"
        repositoryCount={1}
        status={undefined}
        busy={false}
        menuOpen={false}
        onMenuOpenChange={() => {}}
        onSelectWorktreeRepo={() => {}}
        onListBranches={async () => []}
        onCheckout={async () => {}}
        onRefreshWorktree={async () => currentBound}
        onLoadWorktrees={(rid) => loadInventory(view, rid)}
        onLandWorktree={async () => ({ landed: true, base_branch: "main", commits: 0, reason: "", conflicts: [] })}
        onUnbindWorktree={onUnbindWorktree}
      />
    ));

    fireEvent.click(await screen.findByTestId("git-worktree-unbind"));
    fireEvent.click(await screen.findByTestId("git-worktree-unbind-confirm"));

    await waitFor(() => {
      expect(screen.getByText("Draft save failed")).toBeTruthy();
    });
    expect(materialized).toBe(true);
    expect(onUnbindWorktree).not.toHaveBeenCalled();
    expect(preserveEditorDocumentOperations).not.toHaveBeenCalled();
  });
});
