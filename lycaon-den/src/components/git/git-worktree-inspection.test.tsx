// @vitest-environment jsdom
import "../../test/document-outbox-fixture.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { createSignal, flush, onCleanup } from "solid-js";
import axe from "axe-core";
import type {
  GitBranchEntry,
  GitRepoEntry,
  GitWorktreeEntry,
  GitWorktreesView,
  GitWorktreeView,
  SourceWorkspace,
  SubmitEditorDocumentUpdateRequest,
  SyncEditorDocumentRequest,
} from "../../api/types.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { AppStore } from "../../store/app-state-model.ts";
import type { GitWorkspaceStatus } from "../../chat/actions/git-workspace-status.ts";
import { createAppStore } from "../../store/app-state.ts";
import { loaded } from "../../store/load-state.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { GitStrip } from "../GitStrip.tsx";
import type { GitScope } from "../git-repo-scope.ts";
import { WORKTREE_KIND_LABELS, groupWorktreeEntries } from "./git-worktree-inspection.ts";
import { GitWorktreeSelector } from "./GitWorktreeSelector.tsx";
import { WORKTREE_INVENTORY_SHAPES, catalogDefault } from "../../test/worktree-catalog.ts";
import { createWorktreeChoiceScope, loadWorktreeInventory, resetWorktreeInventoryForTests } from "./worktree-inventory.ts";
import { loadProjectRepos } from "../../chat/actions/git-status-reads.ts";
import { activeProjectWorktreeIds } from "../../files/source/files-checkout-scope.ts";
import { adoptFilesWorkspaceRoots } from "../../files/source/adopt-files-workspace-roots.ts";
import { rootWorktreeMenuItems } from "../../files/commands/root-worktree-menu.ts";
import { FilesRootWorktreeTag } from "../../files/tree/FilesRootWorktreeTag.tsx";
import type { ContextMenuItem } from "../ContextMenu.tsx";
import { openFileBufferSource } from "../../files/source/files-source-read.ts";
import {
  configureEditorDocuments,
  editorReplica,
  presentOpenedDocument,
  receiveOpenedEditorDocument,
  resetEditorDocumentsForTests,
} from "../../files/documents/editor-document.ts";
import {
  openFilesBuffer,
  resetProjectFilesForTests,
} from "../../files/documents/project-files-buffer-lifecycle.ts";
import {
  applyFilesBufferEditorDocument,
  applyFilesBufferLoad,
} from "../../files/documents/project-files-buffer-io.ts";
import {
  filesBufferText,
  projectFilesState,
} from "../../files/documents/files-buffer-state.ts";

const projectId = "11111111-1111-4111-8111-111111111111";
const sessionId = "22222222-2222-4222-8222-222222222222";
const repoAlphaId = "repo-alpha";
const wtPrimary = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
const wtWorkerA = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
const wtWorkerB = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
const wtDetached = "dddddddd-dddd-4ddd-8ddd-dddddddddddd";

const axeRunOnly = {
  type: "tag" as const,
  values: ["wcag2a", "wcag2aa"],
};

async function assertNoAxeViolations(root: HTMLElement): Promise<void> {
  const results = await axe.run(root, { runOnly: axeRunOnly });
  const summary = results.violations
    .map(
      (v) =>
        `${v.id} (${v.impact ?? "n/a"}): ${v.help} — ${v.nodes
          .map((n) => n.target.join(" "))
          .join("; ")}`,
    )
    .join("\n");
  expect(results.violations, summary || "axe violations").toEqual([]);
}

function makeWorkspace(worktreeId: string, branchId: string, rootPath: string, workspaceId: string): SourceWorkspace {
  return {
    workspace_id: workspaceId,
    session_scoped: branchId !== "",
    outside_root_id: "root-outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
    roots: [{
      id: "root-1",
      path: rootPath,
      branch_id: branchId,
      repo_id: repoAlphaId,
      worktree_id: worktreeId,
      watch: { state: "live", recursive: true, unwatched_directories: 0 },
    }],
  };
}

function makeEntry(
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

function makeStatus(overrides: Partial<GitWorkspaceStatus> = {}): GitWorkspaceStatus {
  return {
    available: true,
    repo_id: repoAlphaId,
    worktree_id: wtPrimary,
    root_ids: ["root-1"],
    branch: "main",
    head_short: "1111aaa",
    ahead: 0,
    behind: 0,
    dirty: true,
    staged_count: 0,
    unstaged_count: 1,
    changed_count: 1,
    upstream: "origin/main",
    files: [
      {
        path: "src/index.ts",
        status: " M",
        root_id: "root-1",
        root_relative_path: "src/index.ts",
      },
    ],
    ...overrides,
  };
}

const unboundSessionWorktree: GitWorktreeView = {
  bound: false,
  session_id: sessionId,
  dirty: false,
  ahead_of_base: 0,
  behind_base: 0,
};

function baseStripProps() {
  return {
    projectId,
    sessionId,
    onInit: vi.fn(),
    onCommit: vi.fn(async () => true),
    onStash: vi.fn(),
    onDraftMessage: vi.fn(async () => ""),
    onListBranches: vi.fn(async (): Promise<GitBranchEntry[]> => [{ name: "main", current: true }]),
    onCheckout: vi.fn(async () => {}),
    onDiscard: vi.fn(),
    onPush: vi.fn(),
    onPull: vi.fn(),
    onGroupCommit: vi.fn(),
    onScopePin: vi.fn((_pin: GitScope | null) => {}),
    onSelectRepo: vi.fn(),
    onRefreshWorktree: vi.fn(async () => unboundSessionWorktree),
    onBindWorktree: vi.fn(async () => unboundSessionWorktree),
    onLandWorktree: vi.fn(async () => ({
      landed: true,
      base_branch: "main",
      commits: 1,
      reason: "",
      conflicts: [],
    })),
    onUnbindWorktree: vi.fn(async () => {}),
  };
}

/** Loads a fixed worktree list into the window inventory for the window's chat. */
function loadsView(view: GitWorktreesView) {
  return async (repoId: string) => {
    await loadWorktreeInventory({ listGitWorktrees: async () => view }, projectId, "", repoId);
  };
}

function repoEntry(overrides: Partial<GitRepoEntry> = {}): GitRepoEntry {
  return {
    repo_id: repoAlphaId,
    label: "app",
    available: true,
    root_ids: ["root-1"],
    branch: "main",
    ahead: 0,
    behind: 0,
    dirty: false,
    staged_count: 0,
    unstaged_count: 0,
    changed_count: 0,
    ...overrides,
  };
}

/** The window scope, loading the project's inventories as the app does. */
function mountWindowScope(appStore: AppStore, client: LycaonClient) {
  const scope = createWorktreeChoiceScope({
    appStore,
    client: () => client,
    activeProjectId: () => projectId,
    loadRepos: (c, pid, chatId) => loadProjectRepos(appStore, c, pid, chatId),
  });
  onCleanup(scope.dispose);
}

/** The root menu's worktree choices for the window's chat. */
function rootWorktreeOptions(): readonly ContextMenuItem[] {
  return rootWorktreeMenuItems(projectId, "root-1").find((item) => item.submenu)?.submenu ?? [];
}

function chooseRootWorktree(label: string): void {
  const option = rootWorktreeOptions().find((item) => item.label === label);
  if (!option?.onSelect) throw new Error(`expected an enabled ${label} option`);
  option.onSelect();
  flush();
}

describe("worktree panel across Git and Files", () => {
  let cleanupDocs: (() => void) | undefined;

  beforeEach(() => {
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
    resetWorktreeInventoryForTests();
  });

  afterEach(() => {
    cleanup();
    cleanupDocs?.();
    cleanupDocs = undefined;
    resetEditorDocumentsForTests();
    resetProjectFilesForTests();
    resetWorktreeInventoryForTests();
  });

  it("groups the project folder, this chat's worktrees and others once each, marks only the bound worktree, and expands duplicate basenames with zero axe violations", async () => {
    const entries: GitWorktreeEntry[] = [
      makeEntry({
        worktree_id: wtPrimary,
        kind: "primary",
        path: "/repos/wt-main/app",
        branch: "main",
        head_short: "1111aaa",
        is_project_checkout: true,
        used_by_chat: true,
        status_cached: true,
        dirty: false,
      }),
      makeEntry({
        worktree_id: wtWorkerA,
        path: "/repos/wt-a/app",
        branch: "feat/worker-a",
        head_short: "2222bbb",
        bound_to_session: true,
        used_by_chat: true,
        status_cached: true,
        dirty: true,
        changed_count: 3,
      }),
      makeEntry({
        worktree_id: wtWorkerB,
        path: "/repos/wt-b/app",
        branch: "feat/worker-b",
        head_short: "3333ccc",
        created_by_chat: true,
        used_by_chat: true,
        status_cached: false,
      }),
      makeEntry({
        worktree_id: wtDetached,
        path: "/repos/external/spike",
        detached: true,
        head_short: "9abc123",
      }),
    ];

    const grouped = groupWorktreeEntries(entries, wtWorkerA);
    expect(grouped.project.map((r) => r.entry.worktree_id)).toEqual([wtPrimary]);
    expect(grouped.chat.map((r) => r.entry.worktree_id)).toEqual([wtWorkerA, wtWorkerB]);
    expect(grouped.other.map((r) => r.entry.worktree_id)).toEqual([wtDetached]);
    expect(grouped.chat.map((r) => r.chatWorktree)).toEqual([true, false]);
    expect(grouped.chat.map((r) => r.shown)).toEqual([true, false]);
    expect(grouped.chat[0]?.changeSummary).toBe("3 changed");
    expect(grouped.chat[1]?.changeSummary).toBeUndefined();
    expect(grouped.other[0]?.branchLabel).toBe("Detached HEAD (9abc123)");

    const appStore = createAppStore();
    const view: GitWorktreesView = {
      repo_id: repoAlphaId,
      project_checkout_id: wtPrimary,
      bound_worktree_id: wtWorkerA,
      worktrees: entries,
    };

    const props = baseStripProps();
    const rendered = render(() => (
      <GitStrip
        {...props}
        appStore={appStore}
        status={loaded(makeStatus({ worktree_id: wtWorkerA, branch: "feat/worker-a" }))}
        onLoadWorktrees={loadsView(view)}
      />
    ));

    await waitFor(() =>
      expect(screen.getByTestId("git-checkout-directory").textContent).toBe("wt-a/app"),
    );

    fireEvent.click(screen.getByTestId("git-branch"));
    await waitFor(() => screen.getByTestId("git-worktree-selector"));
    await assertNoAxeViolations(rendered.container);

    expect(screen.getByTestId("git-worktrees-group-project")).toBeTruthy();
    expect(screen.getByTestId("git-worktrees-group-chat")).toBeTruthy();
    expect(screen.getByTestId("git-worktrees-group-other")).toBeTruthy();
    expect(screen.getAllByTestId("git-worktree-badge-chat")).toHaveLength(1);
    expect(screen.queryByTestId("git-worktree-show-default")).toBeNull();

    const expandButtons = screen.getAllByTestId("git-worktree-expand-path");
    expect(expandButtons).toHaveLength(3);
    const firstExpand = expandButtons[0];
    if (!firstExpand) throw new Error("expected expand button");
    fireEvent.click(firstExpand);
    await waitFor(() => expect(screen.getByTestId("git-worktrees-group-project").textContent).toContain(
      "/repos/wt-main/app",
    ));

    const detachedBtn = screen
      .getAllByTestId("git-worktree-option")
      .find((el) => el.getAttribute("data-worktree-id") === wtDetached);
    if (!detachedBtn) throw new Error("expected detached option");
    fireEvent.click(detachedBtn);
    await waitFor(() =>
      expect(screen.getByTestId("git-branch").textContent).toContain("Detached HEAD (9abc123)"),
    );
    expect(screen.getByTestId("git-checkout-mode-linked")).toBeTruthy();
    expect(screen.getByTestId("git-worktree-show-default")).toBeTruthy();
    expect(props.onBindWorktree).not.toHaveBeenCalled();
    expect(props.onCheckout).not.toHaveBeenCalled();

    fireEvent.click(screen.getByTestId("git-worktree-show-default"));
    await waitFor(() => expect(screen.getByTestId("git-checkout-directory").textContent).toBe("wt-a/app"));
    expect(screen.queryByTestId("git-worktree-show-default")).toBeNull();
  });

  it("shares one pick between Git and Files, opens Files on request, and preserves open tabs, cursors, and unsaved drafts", async () => {
    const appStore = createAppStore();
    const trunkDoc = new DocumentFixture("saved line\n", {
      id: "doc-trunk",
      project_id: projectId,
      workspace_id: "ws-primary",
      root_id: "root-1",
      path: "src/notes.md",
      file_id: "file-notes",
      branch_id: "",
    });

    const view: GitWorktreesView = {
      repo_id: repoAlphaId,
      project_checkout_id: wtPrimary,
      worktrees: [
        makeEntry({
          worktree_id: wtPrimary,
          kind: "primary",
          path: "/repos/wt-main/app",
          branch: "main",
          head_short: "1111aaa",
          is_project_checkout: true,
        }),
        makeEntry({
          worktree_id: wtWorkerB,
          path: "/repos/wt-b/app",
          branch: "feat/worker-b",
          head_short: "3333ccc",
          used_by_chat: true,
        }),
      ],
    };

    const client = stubClient({
      openEditorDocument: async () => trunkDoc.snapshot(),
      syncEditorDocument: async (pid: string, docId: string, req: SyncEditorDocumentRequest) =>
        trunkDoc.sync(pid, docId, req),
      submitEditorDocumentUpdate: async (pid: string, docId: string, req: SubmitEditorDocumentUpdateRequest) =>
        trunkDoc.submit(pid, docId, req),
      publishEditorDocumentPresence: vi.fn(async () => undefined),
      listGitRepos: async () => ({ repos: [repoEntry()] }),
      listGitWorktrees: async () => view,
    });

    cleanupDocs = configureEditorDocuments(
      projectId,
      () => client,
      () => undefined,
      {
        get: (k) => projectFilesState(projectId).byKey[k],
        all: () => Object.values(projectFilesState(projectId).byKey),
      },
      () => "ws-primary",
    );

    adoptFilesWorkspaceRoots(projectId, makeWorkspace(wtPrimary, "", "/repos/wt-main/app", "ws-primary"));
    let trunkKey = openFilesBuffer(projectId, {
      rootId: "root-1",
      rootLabel: "app",
      path: "src/notes.md",
      revealLine: 4,
      revealColumn: 7,
      intent: "permanent",
    });
    const trunkBuf = projectFilesState(projectId).byKey[trunkKey];
    if (!trunkBuf) throw new Error("expected trunk buffer");
    const openedTrunk = await openFileBufferSource(client, projectId, trunkBuf);
    const presentedTrunk = presentOpenedDocument(openedTrunk.document, openedTrunk.retained);
    if (!openedTrunk.document) throw new Error("expected trunk document");
    const adoptedTrunk = await receiveOpenedEditorDocument(
      projectId,
      client,
      openedTrunk.document,
      presentedTrunk?.confirmed,
      openedTrunk.reservation,
    );
    if (!adoptedTrunk) throw new Error("expected adopted trunk document");
    trunkKey = applyFilesBufferLoad(projectId, trunkKey, openedTrunk.source, presentedTrunk?.loaded);
    applyFilesBufferEditorDocument(projectId, trunkKey, adoptedTrunk);
    openedTrunk.reservation?.release();

    const replica = editorReplica(trunkDoc.wire.id);
    if (!replica) throw new Error("expected trunk replica");
    replica.replaceLocal("unsaved draft in trunk\n");
    await replica.flush();

    const onOpenInFiles = vi.fn();
    const props = baseStripProps();
    const [status, setStatus] = createSignal(loaded(makeStatus()));

    const rendered = render(() => {
      mountWindowScope(appStore, client);
      return (
        <div>
          <GitStrip
            {...props}
            appStore={appStore}
            status={status()}
            onLoadWorktrees={loadsView(view)}
            onOpenInFiles={onOpenInFiles}
          />
          <FilesRootWorktreeTag projectId={projectId} rootId="root-1" />
        </div>
      );
    });

    await waitFor(() => expect(rootWorktreeOptions()).toHaveLength(2));
    await assertNoAxeViolations(rendered.container);

    // A pick in Git reaches Files and every request that carries picks.
    fireEvent.click(screen.getByTestId("git-branch"));
    await waitFor(() => screen.getByTestId("git-worktree-selector"));
    const optionB = screen
      .getAllByTestId("git-worktree-option")
      .find((el) => el.getAttribute("data-worktree-id") === wtWorkerB);
    if (!optionB) throw new Error("expected worker B option");
    fireEvent.click(optionB);

    await waitFor(() => expect(activeProjectWorktreeIds(projectId)).toEqual([wtWorkerB]));
    expect(rootWorktreeOptions().filter((item) => item.checked).map((item) => item.label)).toEqual(["feat/worker-b"]);
    expect(screen.queryByTestId("files-root-worktree-tag")).toBeNull();
    adoptFilesWorkspaceRoots(projectId, makeWorkspace(wtWorkerB, `worktree:${wtWorkerB}`, "/repos/wt-b/app", "ws-worker-b"));
    await waitFor(() => expect(screen.getByTestId("files-root-worktree-tag").textContent).toBe("feat/worker-b"));
    expect(screen.getByTestId("files-root-worktree-tag").dataset.picked).toBe("true");

    expect(screen.getByTestId("git-commit-target").textContent).toContain("feat/worker-b");
    // Discard stays disabled until workspace status settles on the picked worktree.
    expect((screen.getByTestId("git-discard") as HTMLButtonElement).disabled).toBe(true);
    setStatus(loaded(makeStatus({ worktree_id: wtWorkerB, branch: "feat/worker-b", head_short: "3333ccc" })));
    flush();
    await waitFor(() => expect((screen.getByTestId("git-discard") as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByTestId("git-discard"));
    await waitFor(() => screen.getByTestId("git-discard-modal"));
    expect(screen.getByTestId("git-discard-target").textContent).toContain("feat/worker-b");
    fireEvent.click(screen.getByTestId("git-discard-cancel"));

    fireEvent.click(screen.getByTestId("git-open-in-files"));
    expect(onOpenInFiles).toHaveBeenCalledOnce();

    // Choosing the default in Files removes the pick for Git too.
    chooseRootWorktree(WORKTREE_KIND_LABELS.projectFolder);
    expect(activeProjectWorktreeIds(projectId)).toBeUndefined();
    expect(rootWorktreeMenuItems(projectId, "root-1").some((item) => item.testId === "files-ctx-show-default-worktree")).toBe(false);
    await waitFor(() => expect(screen.getByTestId("git-branch").textContent).toContain("main"));

    const preserved = projectFilesState(projectId).byKey[trunkKey];
    if (!preserved) throw new Error("expected preserved buffer");
    expect(projectFilesState(projectId).order).toContain(trunkKey);
    expect(filesBufferText(preserved)).toBe("unsaved draft in trunk\n");
    expect(editorReplica(trunkDoc.wire.id)?.dirty).toBe(true);
    expect(preserved.revealLine).toBe(4);
    expect(preserved.revealColumn).toBe(7);
  });

  it("lists many sibling worktrees without issuing per-sibling status queries", async () => {
    const appStore = createAppStore();
    const siblings: GitWorktreeEntry[] = [
      makeEntry({
        worktree_id: wtPrimary,
        kind: "primary",
        path: "/repos/main",
        branch: "main",
        is_project_checkout: true,
      }),
      ...Array.from({ length: 12 }, (_, idx) =>
        makeEntry({
          worktree_id: `00000000-0000-4000-8000-${String(idx + 1).padStart(12, "0")}`,
          path: `/repos/sibling-${idx + 1}`,
          branch: `feat/sibling-${idx + 1}`,
        }),
      ),
    ];

    const getGitStatus = vi.fn();
    const client = stubClient({
      listGitRepos: async () => ({ repos: [repoEntry({ label: "main" })] }),
      listGitWorktrees: vi.fn(async (): Promise<GitWorktreesView> => ({
        repo_id: repoAlphaId,
        project_checkout_id: wtPrimary,
        worktrees: siblings,
      })),
      getGitStatus,
    });

    adoptFilesWorkspaceRoots(projectId, makeWorkspace(wtPrimary, "", "/repos/main", "ws-primary"));
    render(() => {
      mountWindowScope(appStore, client);
      return <FilesRootWorktreeTag projectId={projectId} rootId="root-1" />;
    });

    await waitFor(() => expect(rootWorktreeOptions()).toHaveLength(13));
    expect(getGitStatus).not.toHaveBeenCalled();
  });

  it("keeps each worktree row's element while its inventory republishes and the shown worktree changes", () => {
    for (const shape of WORKTREE_INVENTORY_SHAPES) {
      const v = shape.repos[0]?.views["chat-a"];
      if (!v) continue;
      const [worktrees, setWorktrees] = createSignal<readonly GitWorktreeEntry[]>(v.worktrees);
      const [shown, setShown] = createSignal<string | undefined>(catalogDefault(v));
      const view = render(() => (
        <GitWorktreeSelector worktrees={worktrees()} shownWorktreeId={shown()} picked={false} showDefaultLabel="default"
          onSelectWorktree={() => {}} onShowDefault={() => {}} />
      ));
      const rows = () => new Map(within(view.container).getAllByTestId("git-worktree-option")
        .map((el) => [el.getAttribute("data-worktree-id"), el]));
      const first = rows();
      for (const [index, entry] of v.worktrees.entries()) {
        setWorktrees(v.worktrees.map((e) => ({ ...e, status_cached: true, dirty: true, changed_count: index + 1 })));
        setShown(entry.worktree_id);
        flush();
        const next = rows();
        expect([...next.keys()], shape.name).toEqual([...first.keys()]);
        for (const [id, el] of first) expect(next.get(id), `${shape.name} ${id}`).toBe(el);
      }
      view.unmount();
    }
  });
});
