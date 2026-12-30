// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render } from "@solidjs/testing-library";
import type { SourceComparison, SourceWorkspace } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createAppStore } from "../../store/app-state.ts";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { invokeCommand, resetDispatcherForTests } from "../../shortcuts/dispatcher.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { resolveScope, resetScopeResolutionForTests } from "../tree/scope-resolution.ts";
import { setSidebarScope, resetReviewPaneForTests } from "../review/review-pane.ts";
import { createFileRestoration } from "./file-restoration-commands.ts";
import { getFileUndoToast, dismissFileUndoToast } from "./file-undo-toast.ts";
import { createFileContextActions } from "../commands/file-context-actions.ts";
import { bindFilesCommands } from "../commands/files-command-bindings.ts";

const PROJECT_ID = "proj-revert-checkout";
const ROOT_ID = "root-main";
const SHARED_PATH = "src/shared.ts";
const PRIMARY_WT = "wt-primary-folder";
const LINKED_WT = "wt-linked-branch";
const PRIMARY_BRANCH = "";
const LINKED_BRANCH = `worktree:${LINKED_WT}`;

type FileEntry = { content: string; sha256: string };

function makeWorkspace(worktreeId: string, branchId: string, path: string, workspaceId: string): SourceWorkspace {
  return {
    workspace_id: workspaceId,
    session_scoped: branchId !== "",
    roots: [
      {
        id: ROOT_ID,
        path,
        branch_id: branchId,
        repo_id: "repo-1",
        worktree_id: worktreeId,
        watch: { state: "live", recursive: true, unwatched_directories: 0 },
      },
    ],
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
  };
}

function createTwoCheckoutHarness(initialDisplayed: typeof PRIMARY_WT | typeof LINKED_WT) {
  let displayed: string = initialDisplayed;
  let seq = 0;
  const nextSha = (wt: string, tag: string) => `sha-${wt}-${tag}-${++seq}`;

  const files: Record<string, Map<string, FileEntry>> = {
    [PRIMARY_WT]: new Map(),
    [LINKED_WT]: new Map(),
  };
  const baselines: Record<string, Map<string, FileEntry | null>> = {
    [PRIMARY_WT]: new Map(),
    [LINKED_WT]: new Map(),
  };

  const resolveCheckout = (wt?: string | readonly string[]) => {
    if (Array.isArray(wt)) return wt[0] ?? displayed;
    return wt || displayed;
  };

  const setDisplayed = (wt: typeof PRIMARY_WT | typeof LINKED_WT) => {
    displayed = wt;
    adoptFilesWorkspaceRoots(
      PROJECT_ID,
      wt === PRIMARY_WT
        ? makeWorkspace(PRIMARY_WT, PRIMARY_BRANCH, "/repos/project", "ws-primary")
        : makeWorkspace(LINKED_WT, LINKED_BRANCH, "/repos/wt-linked", "ws-linked"),
    );
  };

  setDisplayed(initialDisplayed);

  const comparisonCalls: Array<{ target: unknown; opts: unknown }> = [];

  const client = stubClient({
    listProjectSourceWalk: vi.fn(async () => ({
      baseline: "commit",
      commit_available: true,
      files: [
        {
          file_id: `file-${displayed}`,
          root_id: ROOT_ID,
          path: SHARED_PATH,
          tip: files[displayed]!.has(SHARED_PATH)
            ? { state: "content" as const, sha256: files[displayed]!.get(SHARED_PATH)!.sha256 }
            : { state: "absent" as const },
          commit: { head: `head-${displayed}`, op: "write" as const },
          effects: [],
        },
      ],
    })),
    getProjectSourceComparison: vi.fn(async (_pid, target, opts?: { sessionId?: string; worktreeId?: string }): Promise<SourceComparison> => {
      comparisonCalls.push({ target, opts });
      const wt = resolveCheckout(opts?.worktreeId);
      const before = baselines[wt]!.get(SHARED_PATH) ?? null;
      const after = files[wt]!.get(SHARED_PATH) ?? null;
      return {
        in_range: true,
        location_changed: false,
        truncated: false,
        before: before
          ? { state: "content", availability: "available", content: before.content, sha256: before.sha256, size_bytes: before.content.length }
          : { state: "absent", availability: "available", size_bytes: 0 },
        after: after
          ? { state: "content", availability: "available", content: after.content, sha256: after.sha256, size_bytes: after.content.length }
          : { state: "absent", availability: "available", size_bytes: 0 },
      };
    }),
    getProjectSource: vi.fn(async (_pid, path, opts?: { worktreeId?: string | readonly string[] }) => {
      const wt = resolveCheckout(opts?.worktreeId);
      const entry = files[wt]!.get(path);
      if (!entry) throw new LycaonApiError("Not found", 404, "source_not_found");
      return {
        workspace_id: wt === PRIMARY_WT ? "ws-primary" : "ws-linked",
        workspace_kind: "project" as const,
        path,
        content: entry.content,
        sha256: entry.sha256,
        encoding: "utf-8" as const,
        size_bytes: entry.content.length,
        binary: false,
        over_limit: false,
        writable: true,
      };
    }),
    createProjectSourceEntry: vi.fn(async (_pid, req, _sessionId, worktreeId?: string | readonly string[]) => {
      const wt = resolveCheckout(worktreeId);
      if (files[wt]!.has(req.path)) {
        throw new LycaonApiError("Already exists", 409, "source_already_exists");
      }
      const sha256 = nextSha(wt, "created");
      const content = req.content ?? "";
      files[wt]!.set(req.path, { content, sha256 });
      return { root_id: ROOT_ID, path: req.path, kind: "file" as const, sha256, size_bytes: content.length };
    }),
    deleteProjectSource: vi.fn(async (_pid, path, opts?: { baseSha256?: string; worktreeId?: string | readonly string[] }) => {
      const wt = resolveCheckout(opts?.worktreeId);
      const entry = files[wt]!.get(path);
      if (!entry || (opts?.baseSha256 && entry.sha256 !== opts.baseSha256)) {
        throw new LycaonApiError("Conflict", 409, "source_write_conflict");
      }
      files[wt]!.delete(path);
    }),
    replaceProjectSource: vi.fn(async (_pid, req, _sessionId, worktreeId?: string | readonly string[]) => {
      const wt = resolveCheckout(worktreeId);
      const entry = files[wt]!.get(req.path);
      if (!entry || entry.sha256 !== req.base_sha256) {
        throw new LycaonApiError("Conflict", 409, "source_write_conflict");
      }
      const sha256 = nextSha(wt, "put");
      files[wt]!.set(req.path, { content: req.content, sha256 });
      return { path: req.path, sha256, size_bytes: req.content.length };
    }),
  });

  const seedScenario = (
    scenario: "create" | "delete" | "change",
    targetWt: string,
    otherWt: string,
  ) => {
    files[PRIMARY_WT]!.clear();
    files[LINKED_WT]!.clear();
    baselines[PRIMARY_WT]!.clear();
    baselines[LINKED_WT]!.clear();

    // Put a distinct, valid file in the OTHER checkout so any misdirected write/delete/create is caught immediately.
    const otherBaseline = `// ${otherWt} baseline\n`;
    const otherCurrent = `// ${otherWt} current\n`;
    baselines[otherWt]!.set(SHARED_PATH, { content: otherBaseline, sha256: nextSha(otherWt, "base") });
    files[otherWt]!.set(SHARED_PATH, { content: otherCurrent, sha256: nextSha(otherWt, "cur") });

    if (scenario === "create") {
      // File existed at baseline and was deleted in targetWt; revert must CREATE it back.
      baselines[targetWt]!.set(SHARED_PATH, { content: `// ${targetWt} restored\n`, sha256: nextSha(targetWt, "base") });
    } else if (scenario === "delete") {
      // File was absent at baseline and added in targetWt; revert must DELETE it.
      baselines[targetWt]!.set(SHARED_PATH, null);
      files[targetWt]!.set(SHARED_PATH, { content: `// ${targetWt} added\n`, sha256: nextSha(targetWt, "added") });
    } else {
      // File was modified in targetWt; revert must PUT baseline content.
      baselines[targetWt]!.set(SHARED_PATH, { content: `// ${targetWt} before\n`, sha256: nextSha(targetWt, "base") });
      files[targetWt]!.set(SHARED_PATH, { content: `// ${targetWt} after\n`, sha256: nextSha(targetWt, "after") });
    }
    return { otherCurrent };
  };

  return { client, files, baselines, comparisonCalls, setDisplayed, seedScenario };
}

describe("revert checkout scope across tree, review list, and editor", () => {
  beforeEach(() => {
    resetProjectFilesForTests();
    resetScopeResolutionForTests();
    resetReviewPaneForTests();
    resetDispatcherForTests();
    dismissFileUndoToast(PROJECT_ID);
    setSidebarScope(PROJECT_ID, { kind: "commit" });
  });

  afterEach(() => {
    cleanup();
    resetProjectFilesForTests();
    resetScopeResolutionForTests();
    resetReviewPaneForTests();
    resetDispatcherForTests();
    dismissFileUndoToast(PROJECT_ID);
  });

  it.each(["create", "delete", "change"] as const)(
    "revert started from the file tree (%s + undo) acts on the tree's displayed checkout even when the active editor tab shows the other checkout",
    async (scenario) => {
      const h = createTwoCheckoutHarness(PRIMARY_WT);
      const { otherCurrent } = h.seedScenario(scenario, PRIMARY_WT, LINKED_WT);
      await resolveScope(PROJECT_ID, h.client, null);

      // Active editor tab is on LINKED_WT for the exact same (rootId, path).
      const linkedKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        branchId: LINKED_BRANCH,
        worktreeId: LINKED_WT,
        intent: "permanent",
      });
      const setSaveError = vi.fn();
      const restoration = createFileRestoration({
        projectId: () => PROJECT_ID,
        client: () => h.client,
        sourceSessionId: () => undefined,
        activeBuffer: () => projectFilesState(PROJECT_ID).byKey[linkedKey] ?? null,
        versionHistoryForBuffer: () => ({ status: "idle", gitStatus: "idle", current: null, versions: [], commits: [], arrivals: [], gitHistoryState: "available", trackedSince: null, nextVersionsCursor: null, nextGitCursor: null, loadingMore: false }),
        restoringVersion: () => false,
        setRestoringVersion: vi.fn(),
        setSaveError,
        returnToCurrent: vi.fn(),
        reloadBuffer: vi.fn(),
        refreshScopeMarks: vi.fn(async () => undefined),
      });

      const treeActions = createFileContextActions({
        projectId: () => PROJECT_ID,
        filesRoots: () => [{ id: ROOT_ID, label: "repo", path: "/repos/project", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" }],
        state: () => projectFilesState(PROJECT_ID),
        activeBuffer: () => projectFilesState(PROJECT_ID).byKey[linkedKey] ?? null,
        client: () => h.client,
        sourceSessionId: () => undefined,
        openFile: vi.fn(),
        runFileRevert: restoration.runFileRevert,
        revealInTree: vi.fn(),
        copyAbsolutePathRef: vi.fn(),
        copyRelativePathRef: vi.fn(),
        addPathToChat: vi.fn(),
        openInExternalEditor: vi.fn(),
        revealInFileManager: vi.fn(),
        closeBuffer: vi.fn(),
        requestCloseFamily: vi.fn(),
        togglePinned: vi.fn(),
        beginCreate: vi.fn(),
        beginRename: vi.fn(),
        openMoveDialog: vi.fn(),
        openDeleteDialog: vi.fn(),
        openMarkSecretDialog: vi.fn(),
        setSaveError,
      });

      treeActions.revertChangedFile(ROOT_ID, SHARED_PATH);
      await vi.waitFor(() => expect(getFileUndoToast(PROJECT_ID)).not.toBeNull());
      expect(setSaveError).not.toHaveBeenCalled();

      // Verify target checkout (PRIMARY_WT) was reverted and other checkout (LINKED_WT) was untouched.
      expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(otherCurrent);
      if (scenario === "create") {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} restored\n`);
      } else if (scenario === "delete") {
        expect(h.files[PRIMARY_WT]!.has(SHARED_PATH)).toBe(false);
      } else {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} before\n`);
      }

      // Undo must also act on PRIMARY_WT and leave LINKED_WT untouched.
      const toast = getFileUndoToast(PROJECT_ID)!;
      await restoration.runFileUndo(toast.undo);
      expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(otherCurrent);
      if (scenario === "create") {
        expect(h.files[PRIMARY_WT]!.has(SHARED_PATH)).toBe(false);
      } else if (scenario === "delete") {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} added\n`);
      } else {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} after\n`);
      }
    },
  );

  it.each(["create", "delete", "change"] as const)(
    "revert started from the review list (%s + undo) acts on the review's displayed checkout even when the active editor tab shows the other checkout",
    async (scenario) => {
      const h = createTwoCheckoutHarness(LINKED_WT);
      const { otherCurrent } = h.seedScenario(scenario, LINKED_WT, PRIMARY_WT);
      await resolveScope(PROJECT_ID, h.client, null);

      // Active editor tab is on PRIMARY_WT for the exact same (rootId, path).
      const primaryKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        branchId: PRIMARY_BRANCH,
        worktreeId: PRIMARY_WT,
        intent: "permanent",
      });
      const setSaveError = vi.fn();
      const restoration = createFileRestoration({
        projectId: () => PROJECT_ID,
        client: () => h.client,
        sourceSessionId: () => undefined,
        activeBuffer: () => projectFilesState(PROJECT_ID).byKey[primaryKey] ?? null,
        versionHistoryForBuffer: () => ({ status: "idle", gitStatus: "idle", current: null, versions: [], commits: [], arrivals: [], gitHistoryState: "available", trackedSince: null, nextVersionsCursor: null, nextGitCursor: null, loadingMore: false }),
        restoringVersion: () => false,
        setRestoringVersion: vi.fn(),
        setSaveError,
        returnToCurrent: vi.fn(),
        reloadBuffer: vi.fn(),
        refreshScopeMarks: vi.fn(async () => undefined),
      });

      // Review list invokes runFileRevert for the displayed checkout without reading activeBuffer.
      await restoration.runFileRevert(ROOT_ID, SHARED_PATH);
      expect(setSaveError).not.toHaveBeenCalled();

      // Verify target checkout (LINKED_WT) was reverted and other checkout (PRIMARY_WT) was untouched.
      expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(otherCurrent);
      if (scenario === "create") {
        expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(`// ${LINKED_WT} restored\n`);
      } else if (scenario === "delete") {
        expect(h.files[LINKED_WT]!.has(SHARED_PATH)).toBe(false);
      } else {
        expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(`// ${LINKED_WT} before\n`);
      }

      // Undo must also act on LINKED_WT and leave PRIMARY_WT untouched.
      const toast = getFileUndoToast(PROJECT_ID)!;
      expect(toast).not.toBeNull();
      await restoration.runFileUndo(toast.undo);
      expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(otherCurrent);
      if (scenario === "create") {
        expect(h.files[LINKED_WT]!.has(SHARED_PATH)).toBe(false);
      } else if (scenario === "delete") {
        expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(`// ${LINKED_WT} added\n`);
      } else {
        expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(`// ${LINKED_WT} after\n`);
      }
    },
  );

  it.each(["create", "delete", "change"] as const)(
    "revert started from the editor (%s + undo) loads the comparison and mutates/undoes in the editor tab's checkout even when another checkout is on display",
    async (scenario) => {
      // Tree/review displays LINKED_WT, while editor tab is open on PRIMARY_WT.
      const h = createTwoCheckoutHarness(LINKED_WT);
      const { otherCurrent } = h.seedScenario(scenario, PRIMARY_WT, LINKED_WT);
      await resolveScope(PROJECT_ID, h.client, null);

      const primaryKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        branchId: PRIMARY_BRANCH,
        worktreeId: PRIMARY_WT,
        intent: "permanent",
      });
      const setSaveError = vi.fn();
      const restoration = createFileRestoration({
        projectId: () => PROJECT_ID,
        client: () => h.client,
        sourceSessionId: () => undefined,
        activeBuffer: () => projectFilesState(PROJECT_ID).byKey[primaryKey] ?? null,
        versionHistoryForBuffer: () => ({ status: "idle", gitStatus: "idle", current: null, versions: [], commits: [], arrivals: [], gitHistoryState: "available", trackedSince: null, nextVersionsCursor: null, nextGitCursor: null, loadingMore: false }),
        restoringVersion: () => false,
        setRestoringVersion: vi.fn(),
        setSaveError,
        returnToCurrent: vi.fn(),
        reloadBuffer: vi.fn(),
        refreshScopeMarks: vi.fn(async () => undefined),
      });

      const options = {
        scope: {
          projectId: () => PROJECT_ID,
          client: () => h.client,
          sourceSessionId: () => undefined,
          state: () => projectFilesState(PROJECT_ID),
          activeBuffer: () => projectFilesState(PROJECT_ID).byKey[primaryKey] ?? null,
          aimedKey: () => primaryKey,
          filesRoots: () => [{ id: ROOT_ID, label: "repo", path: "/repos/project", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
          versionForBuffer: () => null,
          setSaveError,
        },
        appStore: createAppStore(),
        tree: () => ({ startCreate: vi.fn(), collapseAll: vi.fn(), expandAll: vi.fn(), confirmChange: vi.fn(), revealPath: vi.fn() }),
        createTargetDir: () => ({ rootId: ROOT_ID, dir: "." }),
        showFilesTree: vi.fn(),
        toggleFilesTree: vi.fn(),
        onCloseTabIdle: vi.fn(),
        treeReveal: { unavailable: () => null },
        revealInTree: vi.fn(),
        editorPaneEl: () => undefined,
        readerHandles: new Map(),
        tabs: { moveTab: vi.fn(), cycleTab: vi.fn(), restoreJumpEntry: vi.fn(), openFilesList: vi.fn(), reopenClosedTab: vi.fn() },
        requestCloseTab: vi.fn(),
        documents: { performSave: vi.fn(), toggleLineEndings: vi.fn() },
        versions: { returnToCurrent: vi.fn(), stepVersion: vi.fn() },
        restoration,
        editorActions: {
          handoffSelectionToChat: vi.fn(),
          secretScreenReport: vi.fn(() => ""),
          openMarkSecretDialog: vi.fn(),
          buildEditorActionContext: () => null,
          abortEditorAction: vi.fn(),
        },
        runSourceHistory: vi.fn().mockResolvedValue(undefined),
        runGoToDefinition: vi.fn().mockResolvedValue(undefined),
      } as unknown as Parameters<typeof bindFilesCommands>[0];

      function Probe() {
        bindFilesCommands(options);
        return null;
      }
      render(() => (
        <ResidentPresenceProvider presence="active">
          <Probe />
        </ResidentPresenceProvider>
      ));

      expect(invokeCommand("files.revertFileChanges")).toBe("ran");
      await vi.waitFor(() => expect(getFileUndoToast(PROJECT_ID)).not.toBeNull());
      expect(setSaveError).not.toHaveBeenCalled();

      // Comparison MUST have been requested for PRIMARY_WT (the tab's checkout), not LINKED_WT!
      expect(h.comparisonCalls[0]?.opts).toEqual(expect.objectContaining({ worktreeId: PRIMARY_WT }));

      // Verify PRIMARY_WT was reverted and LINKED_WT (on display) was untouched.
      expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(otherCurrent);
      if (scenario === "create") {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} restored\n`);
      } else if (scenario === "delete") {
        expect(h.files[PRIMARY_WT]!.has(SHARED_PATH)).toBe(false);
      } else {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} before\n`);
      }

      // Undo must also act on PRIMARY_WT and leave LINKED_WT untouched.
      const toast = getFileUndoToast(PROJECT_ID)!;
      await restoration.runFileUndo(toast.undo);
      expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(otherCurrent);
      if (scenario === "create") {
        expect(h.files[PRIMARY_WT]!.has(SHARED_PATH)).toBe(false);
      } else if (scenario === "delete") {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} added\n`);
      } else {
        expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(`// ${PRIMARY_WT} after\n`);
      }
    },
  );

  it("refuses revert without touching either checkout when the comparison cannot be made for the target checkout", async () => {
    const h = createTwoCheckoutHarness(LINKED_WT);
    h.seedScenario("change", PRIMARY_WT, LINKED_WT);
    const linkedBefore = h.files[LINKED_WT]!.get(SHARED_PATH)?.content;
    const primaryBefore = h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content;

    // Ledger ("new") comparison is scoped to the displayed checkout (LINKED_WT) and cannot compare PRIMARY_WT.
    setSidebarScope(PROJECT_ID, { kind: "new" });
    const ledgerClient = stubClient({
      ...h.client,
      listProjectSourceWalk: vi.fn(async () => ({
        baseline: "presentation",
        commit_available: true,
        files: [
          {
            file_id: "file-linked",
            root_id: ROOT_ID,
            path: SHARED_PATH,
            tip: { state: "content" as const, sha256: h.files[LINKED_WT]!.get(SHARED_PATH)!.sha256 },
            effects: [{ id: "eff-1", ordinal: 1, op: "write" as const, origin: "agent" as const }],
          },
        ],
      })),
      listProjectSourceSeen: vi.fn(async () => ({ files: [] })),
    });
    await resolveScope(PROJECT_ID, ledgerClient, { sessionId: "sess-1", title: "Chat", sessionScoped: true });

    const setSaveError = vi.fn();
    const restoration = createFileRestoration({
      projectId: () => PROJECT_ID,
      client: () => ledgerClient,
      sourceSessionId: () => "sess-1",
      activeBuffer: () => null,
      versionHistoryForBuffer: () => ({ status: "idle", gitStatus: "idle", current: null, versions: [], commits: [], arrivals: [], gitHistoryState: "available", trackedSince: null, nextVersionsCursor: null, nextGitCursor: null, loadingMore: false }),
      restoringVersion: () => false,
      setRestoringVersion: vi.fn(),
      setSaveError,
      returnToCurrent: vi.fn(),
      reloadBuffer: vi.fn(),
      refreshScopeMarks: vi.fn(async () => undefined),
    });

    await (restoration.runFileRevert as (r: string, p: string, wt?: string | readonly string[]) => Promise<void>)(
      ROOT_ID,
      SHARED_PATH,
      PRIMARY_WT,
    );

    expect(setSaveError).toHaveBeenCalledTimes(1);
    expect(h.client.getProjectSourceComparison).not.toHaveBeenCalled();
    expect(h.client.replaceProjectSource).not.toHaveBeenCalled();
    expect(h.client.createProjectSourceEntry).not.toHaveBeenCalled();
    expect(h.client.deleteProjectSource).not.toHaveBeenCalled();
    expect(h.files[LINKED_WT]!.get(SHARED_PATH)?.content).toBe(linkedBefore);
    expect(h.files[PRIMARY_WT]!.get(SHARED_PATH)?.content).toBe(primaryBefore);
  });
});
