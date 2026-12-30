import { createEffect, createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createWorktreeChoiceScope, resetWorktreeInventoryForTests } from "../../components/git/worktree-inventory.ts";
import { createAppStore } from "../../store/app-state.ts";
import { catalogSession } from "../../test/worktree-catalog.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { writeFileContent } from "../commands/file-mutations.ts";
import { renameSourcePath } from "../commands/project-files-lifecycle.ts";
import { applyProjectSourceHistory } from "../history/project-files-history.ts";
import { createFileDocumentCommands } from "../documents/file-document-commands.ts";
import { adoptFilesWorkspaceRoots } from "./adopt-files-workspace-roots.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../documents/project-files-buffer-lifecycle.ts";
import {
  activeProjectWorktreeIds,
  checkoutWriteTargetFor,
  UNKNOWN_CHECKOUT_WRITE_ERROR,
} from "./files-checkout-scope.ts";

describe("picked worktree ids for requests", () => {
  afterEach(() => resetWorktreeInventoryForTests());

  it("publishes each project's picks for the window's chat and notifies only that project's observers", () => {
    const appStore = createAppStore();
    const scope = createWorktreeChoiceScope({ appStore, client: () => null, activeProjectId: () => null, loadRepos: async () => [] });
    const observed: Record<string, Array<readonly string[] | undefined>> = { "proj-a": [], "proj-b": [] };
    const dispose = createRoot((d) => {
      for (const pid of Object.keys(observed)) {
        createEffect(() => activeProjectWorktreeIds(pid), (ids) => { observed[pid]?.push(ids); });
      }
      return d;
    });
    try {
      appStore.actions.setCurrentSession(catalogSession("chat-a", "proj-a"));
      appStore.actions.setGitWorktreeTarget("proj-a", "chat-a", "repo-1", "wt-a1");
      appStore.actions.setGitWorktreeTarget("proj-a", "chat-b", "repo-1", "wt-other-chat");
      appStore.actions.setGitWorktreeTarget("proj-b", "", "repo-2", "wt-b1");
      flush();
      expect(activeProjectWorktreeIds("proj-a")).toEqual(["wt-a1"]);
      // The window's chat belongs to another project, so proj-b reads its picks without a chat.
      expect(activeProjectWorktreeIds("proj-b")).toEqual(["wt-b1"]);
      const bEmissions = observed["proj-b"]?.length;

      appStore.actions.setGitWorktreeTarget("proj-a", "chat-a", "repo-1", null);
      flush();
      expect(observed["proj-a"]?.at(-1)).toBeUndefined();
      expect(observed["proj-b"]?.length).toBe(bEmissions);

      appStore.actions.setCurrentSession(catalogSession("chat-b", "proj-a"));
      flush();
      expect(observed["proj-a"]?.at(-1)).toEqual(["wt-other-chat"]);
    } finally {
      dispose();
      scope.dispose();
    }
  });

  it("refuses writes without sending a request when a folder's checkout is unknown", async () => {
    resetProjectFilesForTests();
    expect(checkoutWriteTargetFor("proj-unknown", "root-unknown")).toBeNull();

    const replaceSpy = vi.fn();
    const renameSpy = vi.fn();
    const undoSpy = vi.fn();
    const client = stubClient({
      replaceProjectSource: replaceSpy,
      renameProjectSource: renameSpy,
      undoProjectSourceHistory: undoSpy,
    });

    const putRes = await writeFileContent(client, "proj-unknown", {
      rootId: "root-unknown",
      path: "a.ts",
      content: "next",
      encoding: "utf-8",
      baseSha256: "a".repeat(64),
    });
    expect(putRes).toEqual({ ok: false, conflict: false, error: UNKNOWN_CHECKOUT_WRITE_ERROR });
    expect(replaceSpy).not.toHaveBeenCalled();

    await expect(renameSourcePath(
      client,
      "proj-unknown",
      { rootId: "root-unknown", from: "a.ts", to: "b.ts", isDir: false },
      { guardDirtyUnderPath: async () => "proceed", confirmChange: vi.fn(), rootLabelFor: () => "repo" },
    )).rejects.toThrow(UNKNOWN_CHECKOUT_WRITE_ERROR);
    expect(renameSpy).not.toHaveBeenCalled();

    await expect(applyProjectSourceHistory(
      client,
      "proj-unknown",
      "undo",
      { id: "h1", root_id: "root-unknown", path: "a.ts", op: "rename", is_dir: false, removes_path: false } as never,
      { guardDirtyUnderPath: async () => "proceed", confirmChange: vi.fn() },
    )).rejects.toThrow(UNKNOWN_CHECKOUT_WRITE_ERROR);
    expect(undoSpy).not.toHaveBeenCalled();
  });

  it("openCurrentProjectFile keeps the live root checkout when known and never fabricates main checkout when unknown", () => {
    resetProjectFilesForTests();
    const commands = createFileDocumentCommands({
      projectId: () => "proj-open",
      client: () => null,
      sourceSessionId: () => undefined,
      state: () => projectFilesState("proj-open"),
      versionForBuffer: () => null,
      refreshScopeMarks: async () => undefined,
      setSaveError: vi.fn(),
    });
    const previewBuf = {
      key: "preview:r1:a.ts",
      rootId: "r1",
      rootLabel: "repo",
      path: "a.ts",
      name: "a.ts",
      source: "git_preview",
    } as never;

    // Unknown rootMeta: must not fabricate branchId: "".
    commands.openCurrentProjectFile(previewBuf);
    const unknownOpened = Object.values(projectFilesState("proj-open").byKey)[0];
    expect(unknownOpened?.branchId).toBeUndefined();

    // Known linked checkout rootMeta: opens in that chosen checkout.
    resetProjectFilesForTests();
    adoptFilesWorkspaceRoots("proj-open", {
      workspace_id: "ws-wt",
      session_scoped: false,
      outside_root_id: "outside",
      inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
      roots: [{
        id: "r1", path: "/wt", branch_id: "worktree:wt-7", worktree_id: "wt-7",
        watch: { state: "live", recursive: true, unwatched_directories: 0 },
      }],
    });
    commands.openCurrentProjectFile(previewBuf);
    const knownOpened = Object.values(projectFilesState("proj-open").byKey)[0];
    expect(knownOpened?.branchId).toBe("worktree:wt-7");
    expect(knownOpened?.worktreeId).toBe("wt-7");
  });

  it("openSymbolJumpBuffer preserves linked checkout and worker workspace identity", async () => {
    resetProjectFilesForTests();
    const { openSymbolJumpBuffer } = await import("../components/FilesPaneDeck.tsx");
    const wtKey = openFilesBuffer("proj-sym", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      branchId: "worktree:wt-9",
      worktreeId: "wt-9",
      intent: "permanent",
    });
    const jumpedKey = openSymbolJumpBuffer("proj-sym", wtKey, projectFilesState("proj-sym").byKey[wtKey]!, 42);
    expect(jumpedKey).toBe(wtKey);
    expect(projectFilesState("proj-sym").byKey[jumpedKey]?.branchId).toBe("worktree:wt-9");
    expect(projectFilesState("proj-sym").byKey[jumpedKey]?.worktreeId).toBe("wt-9");
    expect(projectFilesState("proj-sym").byKey[jumpedKey]?.revealLine).toBe(42);
  });
});
