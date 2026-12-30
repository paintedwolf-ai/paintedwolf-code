import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  closedEntryFromBuffer,
  popClosedBuffer,
  pushClosedBuffer,
  resetClosedBufferRingForTests,
} from "./closed-buffer-ring.ts";
import { createFilesTabTransfers } from "./files-tab-transfer.ts";
import { createFilesTabCommands } from "./files-tab-commands.ts";
import {
  navigateProjectJumpBack,
  pushProjectJump,
  resetProjectJumpHistoryForTests,
} from "../components/project-files-jump-bridge.ts";
import { createFilesTabDrag } from "./files-tab-drag.ts";
import { adoptFilesWorkspaceRoots } from "../source/adopt-files-workspace-roots.ts";
import { applyFilesBufferDraft, applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { scheduleFilesDraftSync } from "../documents/files-draft-sync.ts";
import { filesBufferText, projectFilesState } from "../documents/files-buffer-state.ts";
import {
  closeFilesBuffer,
  openFilesBuffer,
  resetProjectFilesForTests,
} from "../documents/project-files-buffer-lifecycle.ts";

const transferCallbacks = vi.hoisted(() => ({
  settled: null as ((event: { token: string; outcome: "committed" | "returned" | "cancelled" }) => void) | null,
}));

vi.mock("../../platform/windows/item-windows.ts", async () => {
  const actual = await vi.importActual<typeof import("../../platform/windows/item-windows.ts")>(
    "../../platform/windows/item-windows.ts",
  );
  return {
    ...actual,
    readyFileTabTransfer: vi.fn(async () => undefined),
    abandonFileTabTransfer: vi.fn(async () => undefined),
    listenFileTabTransfer: vi.fn(async (cb: (event: { token: string; outcome: "committed" | "returned" | "cancelled" }) => void) => {
      transferCallbacks.settled = cb;
      return () => {
        if (transferCallbacks.settled === cb) transferCallbacks.settled = null;
      };
    }),
  };
});

import {
  abandonFileTabTransfer,
  readyFileTabTransfer,
} from "../../platform/windows/item-windows.ts";

describe("reopen checkout scope and tab transfer guards", () => {
  beforeEach(() => {
    resetClosedBufferRingForTests();
    resetProjectFilesForTests();
    resetProjectJumpHistoryForTests();
    transferCallbacks.settled = null;
    vi.clearAllMocks();
  });

  afterEach(() => {
    resetClosedBufferRingForTests();
    resetProjectFilesForTests();
    resetProjectJumpHistoryForTests();
    transferCallbacks.settled = null;
  });

  it("preserves explicit checkout identity for both linked-worktree and primary buffers through closeBuffer -> rememberClosedBufferForProject -> reopenClosedTab", async () => {
    const commands = createFilesTabCommands({
      projectId: () => "p1",
      state: () => projectFilesState("p1"),
      filesRoots: () => [{ id: "r1", label: "repo", path: "/repo", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
      rootLabelFor: () => "repo",
      aimedKey: () => null,
      stripOrder: () => projectFilesState("p1").order,
      tabsElement: () => undefined,
      setSaveError: () => undefined,
      dropFileVersionState: () => undefined,
      loadBuffer: () => undefined,
      setBulkClose: () => undefined,
      setConfirm: () => undefined,
    });

    const primaryKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/feature.ts",
      branchId: "",
      intent: "permanent",
    });
    const wtKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/feature.ts",
      worktreeId: "wt-feature",
      branchId: "worktree:wt-feature",
      intent: "permanent",
    });
    expect(primaryKey).not.toBe(wtKey);

    await commands.closeBuffer(primaryKey);
    await commands.closeBuffer(wtKey);
    expect(projectFilesState("p1").order).toEqual([]);

    // First reopen restores the linked-worktree tab with its explicit checkout.
    commands.reopenClosedTab();
    expect(projectFilesState("p1").byKey[wtKey]?.worktreeId).toBe("wt-feature");
    expect(projectFilesState("p1").byKey[wtKey]?.branchId).toBe("worktree:wt-feature");

    // Second reopen restores the primary-checkout tab alongside it.
    commands.reopenClosedTab();
    expect(projectFilesState("p1").byKey[primaryKey]?.worktreeId).toBeUndefined();
    expect(projectFilesState("p1").byKey[primaryKey]?.branchId).toBe("");
    expect(Object.values(projectFilesState("p1").byKey)).toHaveLength(2);
  });

  it("enriches real pushProjectJump calls from live buffers and restores linked vs primary same-path jumps", () => {
    const commands = createFilesTabCommands({
      projectId: () => "p1",
      state: () => projectFilesState("p1"),
      filesRoots: () => [{ id: "r1", label: "repo", path: "/repo", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
      rootLabelFor: () => "repo",
      aimedKey: () => null,
      stripOrder: () => projectFilesState("p1").order,
      tabsElement: () => undefined,
      setSaveError: () => undefined,
      dropFileVersionState: () => undefined,
      loadBuffer: () => undefined,
      setBulkClose: () => undefined,
      setConfirm: () => undefined,
    });

    const wtKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/feature.ts",
      worktreeId: "wt-feature",
      branchId: "worktree:wt-feature",
      intent: "permanent",
    });
    const primaryKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/feature.ts",
      branchId: "",
      intent: "permanent",
    });
    expect(primaryKey).not.toBe(wtKey);

    // Real producers push jumps without manually passing worktreeId/branchId, even within the coalesce interval.
    pushProjectJump("p1", { bufferKey: wtKey, rootId: "r1", path: "src/feature.ts", line: 12 }, 1_000);
    pushProjectJump("p1", { bufferKey: primaryKey, rootId: "r1", path: "src/feature.ts", line: 12 }, 1_100);

    void closeFilesBuffer("p1", wtKey);
    const back = navigateProjectJumpBack("p1");
    expect(back?.worktreeId).toBe("wt-feature");
    expect(back?.branchId).toBe("worktree:wt-feature");

    commands.restoreJumpEntry(back!);
    const open = Object.values(projectFilesState("p1").byKey);
    expect(open.some((b) => b.worktreeId === "wt-feature" && b.path === "src/feature.ts")).toBe(true);
  });

  it("does not coalesce or deduplicate distinct checkout scopes sharing a fileId bufferKey within the coalesce interval", () => {
    const sharedFileKey = "file:f-shared";
    pushProjectJump("p1", { bufferKey: sharedFileKey, rootId: "r1", path: "src/feature.ts", worktreeId: "wt-a", branchId: "worktree:wt-a", line: 10 }, 1_000);
    // Same bufferKey, different checkout scope within JUMP_COALESCE_MS (100ms < 500ms) must NOT coalesce or dedupe.
    pushProjectJump("p1", { bufferKey: sharedFileKey, rootId: "r1", path: "src/feature.ts", worktreeId: "wt-b", branchId: "worktree:wt-b", line: 10 }, 1_100);
    // Same bufferKey and same checkout scope within JUMP_COALESCE_MS DOES coalesce at the tip.
    pushProjectJump("p1", { bufferKey: sharedFileKey, rootId: "r1", path: "src/feature.ts", worktreeId: "wt-b", branchId: "worktree:wt-b", line: 25 }, 1_200);

    const back = navigateProjectJumpBack("p1");
    expect(back?.worktreeId).toBe("wt-a");
    expect(back?.line).toBe(10);
  });

  it("preserves ordinary primary-checkout reopen", () => {
    const entry = closedEntryFromBuffer({
      key: "k-primary",
      rootId: "r1",
      path: "src/main.ts",
      rootLabel: "repo",
    });
    expect(entry).not.toBeNull();
    pushClosedBuffer("p1", entry!);
    const popped = popClosedBuffer("p1");
    expect(popped?.path).toBe("src/main.ts");
  });

  it("does not fire onFileTabMovedOut when closeBuffer resolves as superseded or restored, and fires on released", async () => {
    const movedOut = vi.fn();

    const superseded = createFilesTabTransfers({
      projectId: () => "p1",
      closeBuffer: () => Promise.resolve("superseded"),
      onFileTabMovedOut: () => movedOut,
    });
    await superseded.releaseCommittedSource("k1");
    expect(movedOut).not.toHaveBeenCalled();

    const restored = createFilesTabTransfers({
      projectId: () => "p1",
      closeBuffer: () => Promise.resolve("restored"),
      onFileTabMovedOut: () => movedOut,
    });
    await restored.releaseCommittedSource("k1");
    expect(movedOut).not.toHaveBeenCalled();

    const released = createFilesTabTransfers({
      projectId: () => "p1",
      closeBuffer: () => Promise.resolve("released"),
      onFileTabMovedOut: () => movedOut,
    });
    await released.releaseCommittedSource("k1");
    expect(movedOut).toHaveBeenCalledTimes(1);
    expect(movedOut).toHaveBeenCalledWith("k1");
  });

  it("abandons pending transfers on dispose and blocks late handoff after project switch", async () => {
    let activeProject = "p1";
    const movedOut = vi.fn();
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/main.ts",
      intent: "permanent",
    });
    const key = projectFilesState("p1").order[0]!;

    const transfers = createFilesTabTransfers({
      projectId: () => activeProject,
      closeBuffer: () => Promise.resolve("released"),
      onFileTabMovedOut: () => movedOut,
    });

    let resolveToken!: (token: string) => void;
    transfers.start(
      () => new Promise<string>((res) => { resolveToken = res; }),
      key,
    );
    activeProject = "p2";
    resolveToken("tok-late");
    await Promise.resolve();
    await Promise.resolve();

    expect(readyFileTabTransfer).not.toHaveBeenCalled();
    expect(abandonFileTabTransfer).toHaveBeenCalledWith("tok-late");
    expect(movedOut).not.toHaveBeenCalled();

    transfers.dispose();
    await transfers.releaseCommittedSource(key, "p1");
    expect(movedOut).not.toHaveBeenCalled();
  });

  it("does not close or notify moved-out when same key is closed and reopened before native committed callback arrives", async () => {
    const closeSpy = vi.fn(() => Promise.resolve("released" as const));
    const movedOut = vi.fn();
    const key = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/reopened.ts",
      documentId: "doc-1",
      intent: "permanent",
    });

    const transfers = createFilesTabTransfers({
      projectId: () => "p1",
      closeBuffer: closeSpy,
      onFileTabMovedOut: () => movedOut,
    });
    await transfers.observe();
    transfers.start(async () => "tok-reopen", key);
    await vi.waitFor(() => expect(readyFileTabTransfer).toHaveBeenCalledWith("tok-reopen"));

    // Close and reopen the same key with a fresh documentId before native committed callback fires.
    void closeFilesBuffer("p1", key);
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/reopened.ts",
      documentId: "doc-2",
      intent: "permanent",
    });

    transferCallbacks.settled?.({ token: "tok-reopen", outcome: "committed" });
    await Promise.resolve();
    await Promise.resolve();

    expect(closeSpy).not.toHaveBeenCalled();
    expect(movedOut).not.toHaveBeenCalled();
    expect(projectFilesState("p1").byKey[key]?.documentId).toBe("doc-2");
  });

  it("preserves explicit empty branchId on external tab drop even when target window shows a linked worktree", () => {
    adoptFilesWorkspaceRoots("p1", {
      workspace_id: "ws-linked",
      session_scoped: true,
      roots: [{
        id: "r1", path: "/wt", branch_id: "worktree:wt-linked", worktree_id: "wt-linked",
        watch: { state: "live", recursive: true, unwatched_directories: 0 },
      }],
      outside_root_id: "outside",
      inventory: { status: "ready", complete: true, roots_generation: 1, indexed_files: 1 },
    });
    const drag = createFilesTabDrag({
      projectId: () => "p1",
      state: () => projectFilesState("p1"),
      filesRoots: () => [{ id: "r1", label: "repo", path: "/wt", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
      tabsElement: () => undefined,
      scrollerElement: () => undefined,
      fileTabWindowDrag: () => undefined,
      openInNewWindow: () => undefined,
      onFileTabMovedOut: () => undefined,
      closeBuffer: () => null,
    });
    expect(drag.acceptExternalTabDrop({
      phase: "drop",
      dragLabel: "drag-main",
      transfer: true,
      projectId: "p1",
      rootId: "r1",
      path: "src/main.ts",
      branchId: "",
      positionX: 10,
      positionY: 10,
      title: "main.ts",
    }, null)).toBe(true);
    const active = projectFilesState("p1").byKey[projectFilesState("p1").activeKey!];
    expect(active?.branchId).toBe("");
    expect(active?.worktreeId).toBeUndefined();
  });

  it("publishes dirty draft before opening a new window on non-native tab pull-off", async () => {
    const editorDoc = await import("../documents/editor-document.ts");
    const path = "src/dirty.ts";
    const opened = openFilesBuffer("p1", { rootId: "r1", rootLabel: "repo", path, branchId: "", intent: "permanent" });
    const key = applyFilesBufferLoad("p1", opened, {
      root_id: "r1", path, file_id: "file-1", version_id: "v1", workspace_id: "ws", workspace_kind: "project",
      content: "base", sha256: "base-sha", encoding: "utf-8", size_bytes: 4, over_limit: false, writable: true, binary: false,
    });
    expect(projectFilesState("p1").byKey[key]?.dirty).toBe(false);
    scheduleFilesDraftSync("p1", key, () => applyFilesBufferDraft("p1", key, "latest edit"));
    let publish!: (accepted: boolean) => void;
    const publication = new Promise<boolean>(resolve => { publish = resolve; });
    const publishSpy = vi.spyOn(editorDoc, "publishEditorDocumentDraft").mockReturnValue(publication);
    const openSpy = vi.fn(async () => undefined);
    const closeSpy = vi.fn(async () => "released" as const);
    const drag = createFilesTabDrag({
      projectId: () => "p1",
      state: () => projectFilesState("p1"),
      filesRoots: () => [{ id: "r1", label: "repo", path: "/repo", is_primary: true, added_at: "2026-01-01T00:00:00Z", kind: "attached" as const }],
      tabsElement: () => undefined,
      scrollerElement: () => undefined,
      fileTabWindowDrag: () => undefined,
      openInNewWindow: () => openSpy,
      onFileTabMovedOut: () => undefined,
      closeBuffer: closeSpy,
    });
    const position = { x: 20, y: 30 };
    try {
      drag.pullOffWithoutNativeDrag(key, position);
      await vi.waitFor(() => expect(publishSpy).toHaveBeenCalledExactlyOnceWith("p1", expect.objectContaining({ key, dirty: true })));
      expect(filesBufferText(projectFilesState("p1").byKey[key]!)).toBe("latest edit");
      expect(openSpy).not.toHaveBeenCalled();
      expect(closeSpy).not.toHaveBeenCalled();
      publish(true);
      await vi.waitFor(() => expect(closeSpy).toHaveBeenCalledExactlyOnceWith(key));
      expect(openSpy).toHaveBeenCalledExactlyOnceWith(key, position);
      expect(openSpy).toHaveBeenCalledBefore(closeSpy);
    } finally {
      publishSpy.mockRestore();
    }
  });
});
