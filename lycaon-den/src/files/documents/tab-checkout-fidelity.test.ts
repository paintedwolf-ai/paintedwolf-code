// @vitest-environment jsdom
import "../../test/document-outbox-fixture.ts";
import { createRoot } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { SourceWorkspace } from "../../api/types.ts";
import { filesControllerFixture, controllerSource } from "../../test/files-controller-fixture.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { createBufferLoading } from "./files-buffer-loading.ts";
import { filesBufferText, projectFilesState, type FileBuffer } from "./files-buffer-state.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "./project-files-buffer-lifecycle.ts";
import { resetClosedBufferRingForTests } from "../tabs/closed-buffer-ring.ts";
import { createFilesTabCommands } from "../tabs/files-tab-commands.ts";
import { openFileBufferSource } from "../source/files-source-read.ts";

vi.mock("../source/files-source-read.ts", async (original) => ({
  ...(await original<typeof import("../source/files-source-read.ts")>()),
  openFileBufferSource: vi.fn(),
}));

const PROJECT_ID = "proj-checkout-fidelity";
const ROOT_ID = "root-main";
const SHARED_PATH = "src/shared.ts";
const PRIMARY_WT = "wt-primary-folder";
const LINKED_WT = "wt-linked-branch";
const PRIMARY_BRANCH = "";
const LINKED_BRANCH = `worktree:${LINKED_WT}`;
const PRIMARY_WS = "ws-primary";
const LINKED_WS = "ws-linked";
const PRIMARY_CONTENT = 'export const checkout = "project-folder";\n';
const LINKED_CONTENT = 'export const checkout = "linked-worktree";\n';

function makeWorkspace(args: {
  workspaceId: string;
  path: string;
  worktreeId: string;
  branchId: string;
}): SourceWorkspace {
  return {
    workspace_id: args.workspaceId,
    session_scoped: args.branchId !== "",
    roots: [
      {
        id: ROOT_ID,
        path: args.path,
        branch_id: args.branchId,
        repo_id: "repo-1",
        worktree_id: args.worktreeId,
        watch: { state: "live", recursive: true, unwatched_directories: 0 },
      },
    ],
    outside_root_id: "outside",
    inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
  };
}

function adoptProjectFolderRoot() {
  adoptFilesWorkspaceRoots(
    PROJECT_ID,
    makeWorkspace({
      workspaceId: PRIMARY_WS,
      path: "/repos/project",
      worktreeId: PRIMARY_WT,
      branchId: PRIMARY_BRANCH,
    }),
  );
}

function adoptLinkedWorktreeRoot() {
  adoptFilesWorkspaceRoots(
    PROJECT_ID,
    makeWorkspace({
      workspaceId: LINKED_WS,
      path: "/repos/wt-linked",
      worktreeId: LINKED_WT,
      branchId: LINKED_BRANCH,
    }),
  );
}

function mockCheckoutSourceReads() {
  vi.mocked(openFileBufferSource).mockImplementation(async (_client, _projectId, buffer) => {
    const isLinked = buffer.branchId === LINKED_BRANCH || buffer.worktreeId === LINKED_WT;
    return {
      source: {
        ...controllerSource(isLinked ? LINKED_CONTENT : PRIMARY_CONTENT),
        workspace_id: isLinked ? LINKED_WS : PRIMARY_WS,
        path: buffer.path,
        sha256: isLinked ? "sha-linked" : "sha-primary",
      },
      offline: false,
    };
  });
}

describe("tab checkout fidelity across loading and closed-buffer reopen", () => {
  beforeEach(() => {
    resetProjectFilesForTests();
    resetClosedBufferRingForTests();
    vi.clearAllMocks();
  });

  afterEach(() => {
    resetProjectFilesForTests();
    resetClosedBufferRingForTests();
  });

  it("loads a tab from the non-displayed checkout in both directions and still refuses an outdated workspace for the displayed checkout", async () => {
    const f = filesControllerFixture(PROJECT_ID);
    let displayedWorkspace = LINKED_WS;
    const refreshProjectWorkspace = vi.fn(() => false);

    let dispose!: () => void;
    const loader = createRoot((end) => {
      dispose = end;
      return createBufferLoading({
        ...f.scope,
        live: () => true,
        filesWorkspaceId: () => displayedWorkspace,
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        refreshProjectWorkspace,
      });
    });

    try {
      mockCheckoutSourceReads();

      // Direction 1: linked worktree on display, restored/opened project-folder tab loads project-folder text.
      adoptLinkedWorktreeRoot();
      displayedWorkspace = LINKED_WS;
      const projectKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        branchId: PRIMARY_BRANCH,
        worktreeId: PRIMARY_WT,
        intent: "permanent",
      });
      loader.loadBuffer(projectFilesState(PROJECT_ID).byKey[projectKey]!);
      await vi.waitFor(() => expect(projectFilesState(PROJECT_ID).byKey[projectKey]?.loading).toBe(false));
      expect(filesBufferText(projectFilesState(PROJECT_ID).byKey[projectKey]!)).toBe(PRIMARY_CONTENT);
      expect(projectFilesState(PROJECT_ID).byKey[projectKey]?.workspaceId).toBe(PRIMARY_WS);
      expect(refreshProjectWorkspace).not.toHaveBeenCalled();

      // Direction 2: project folder on display, linked-worktree tab loads linked-worktree text.
      adoptProjectFolderRoot();
      displayedWorkspace = PRIMARY_WS;
      const linkedKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        branchId: LINKED_BRANCH,
        worktreeId: LINKED_WT,
        intent: "permanent",
      });
      loader.loadBuffer(projectFilesState(PROJECT_ID).byKey[linkedKey]!);
      await vi.waitFor(() => expect(projectFilesState(PROJECT_ID).byKey[linkedKey]?.loading).toBe(false));
      expect(filesBufferText(projectFilesState(PROJECT_ID).byKey[linkedKey]!)).toBe(LINKED_CONTENT);
      expect(projectFilesState(PROJECT_ID).byKey[linkedKey]?.workspaceId).toBe(LINKED_WS);
      expect(refreshProjectWorkspace).not.toHaveBeenCalled();

      // Control 1: outdated/wrong workspace for displayed project folder -> refused and refreshed.
      resetProjectFilesForTests();
      adoptProjectFolderRoot();
      displayedWorkspace = PRIMARY_WS;
      vi.mocked(openFileBufferSource).mockResolvedValueOnce({
        source: {
          ...controllerSource("stale"),
          workspace_id: "ws-wrong-primary",
          path: SHARED_PATH,
          sha256: "sha-stale",
        },
        offline: false,
      });
      const controlPrimaryKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        intent: "permanent",
      });
      loader.loadBuffer(projectFilesState(PROJECT_ID).byKey[controlPrimaryKey]!);
      await vi.waitFor(() => expect(refreshProjectWorkspace).toHaveBeenCalledWith("ws-wrong-primary"));
      expect(projectFilesState(PROJECT_ID).byKey[controlPrimaryKey]?.loading).toBe(true);

      // Control 2: outdated/wrong workspace for displayed linked worktree -> refused and refreshed.
      refreshProjectWorkspace.mockClear();
      resetProjectFilesForTests();
      adoptLinkedWorktreeRoot();
      displayedWorkspace = LINKED_WS;
      vi.mocked(openFileBufferSource).mockResolvedValueOnce({
        source: {
          ...controllerSource("stale"),
          workspace_id: "ws-wrong-linked",
          path: SHARED_PATH,
          sha256: "sha-stale",
        },
        offline: false,
      });
      const controlLinkedKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        intent: "permanent",
      });
      loader.loadBuffer(projectFilesState(PROJECT_ID).byKey[controlLinkedKey]!);
      await vi.waitFor(() => expect(refreshProjectWorkspace).toHaveBeenCalledWith("ws-wrong-linked"));
      expect(projectFilesState(PROJECT_ID).byKey[controlLinkedKey]?.loading).toBe(true);
    } finally {
      dispose();
    }
  });

  it("reopens a closed tab in its original checkout with its own text in both directions", async () => {
    const f = filesControllerFixture(PROJECT_ID);
    let displayedWorkspace = PRIMARY_WS;
    const refreshProjectWorkspace = vi.fn(() => false);
    let dispose!: () => void;
    const loader = createRoot((end) => {
      dispose = end;
      return createBufferLoading({
        ...f.scope,
        live: () => true,
        filesWorkspaceId: () => displayedWorkspace,
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        refreshProjectWorkspace,
      });
    });

    const commands = createFilesTabCommands({
      projectId: () => PROJECT_ID,
      state: () => projectFilesState(PROJECT_ID),
      filesRoots: () => [{ id: ROOT_ID, label: "repo", path: "/repos/project", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
      rootLabelFor: () => "repo",
      aimedKey: () => null,
      stripOrder: () => projectFilesState(PROJECT_ID).order,
      tabsElement: () => undefined,
      setSaveError: () => undefined,
      dropFileVersionState: () => undefined,
      loadBuffer: (buf: FileBuffer) => loader.loadBuffer(buf),
      setBulkClose: () => undefined,
      setConfirm: () => undefined,
    });

    try {
      mockCheckoutSourceReads();

      // Direction 1: close project-folder tab, switch display to linked worktree, reopen -> loads project-folder text.
      adoptProjectFolderRoot();
      displayedWorkspace = PRIMARY_WS;
      const projectKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        intent: "permanent",
      });
      await commands.closeBuffer(projectKey);

      adoptLinkedWorktreeRoot();
      displayedWorkspace = LINKED_WS;
      commands.reopenClosedTab();

      const reopenedProject = Object.values(projectFilesState(PROJECT_ID).byKey);
      expect(reopenedProject).toHaveLength(1);
      expect(reopenedProject[0]?.branchId).toBe(PRIMARY_BRANCH);
      expect(reopenedProject[0]?.worktreeId).toBe(PRIMARY_WT);
      loader.loadBuffer(reopenedProject[0]!);
      await vi.waitFor(() => expect(projectFilesState(PROJECT_ID).byKey[reopenedProject[0]!.key]?.loading).toBe(false));
      expect(filesBufferText(projectFilesState(PROJECT_ID).byKey[reopenedProject[0]!.key]!)).toBe(PRIMARY_CONTENT);
      expect(refreshProjectWorkspace).not.toHaveBeenCalled();

      // Direction 2: close linked-worktree tab, switch display to project folder, reopen -> loads linked-worktree text.
      resetProjectFilesForTests();
      resetClosedBufferRingForTests();
      adoptLinkedWorktreeRoot();
      displayedWorkspace = LINKED_WS;
      const linkedKey = openFilesBuffer(PROJECT_ID, {
        rootId: ROOT_ID,
        rootLabel: "repo",
        path: SHARED_PATH,
        intent: "permanent",
      });
      await commands.closeBuffer(linkedKey);

      adoptProjectFolderRoot();
      displayedWorkspace = PRIMARY_WS;
      commands.reopenClosedTab();

      const reopenedLinked = Object.values(projectFilesState(PROJECT_ID).byKey);
      expect(reopenedLinked).toHaveLength(1);
      expect(reopenedLinked[0]?.branchId).toBe(LINKED_BRANCH);
      expect(reopenedLinked[0]?.worktreeId).toBe(LINKED_WT);
      loader.loadBuffer(reopenedLinked[0]!);
      await vi.waitFor(() => expect(projectFilesState(PROJECT_ID).byKey[reopenedLinked[0]!.key]?.loading).toBe(false));
      expect(filesBufferText(projectFilesState(PROJECT_ID).byKey[reopenedLinked[0]!.key]!)).toBe(LINKED_CONTENT);
      expect(refreshProjectWorkspace).not.toHaveBeenCalled();
    } finally {
      dispose();
    }
  });
});
