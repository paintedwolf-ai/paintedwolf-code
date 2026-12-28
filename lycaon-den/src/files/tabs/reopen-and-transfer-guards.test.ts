import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  closedEntryFromBuffer,
  parseClosedBufferRing,
  popClosedBuffer,
  pushClosedBuffer,
  resetClosedBufferRingForTests,
  toClosedBufferRingStore,
} from "./closed-buffer-ring.ts";
import { createFilesTabTransfers } from "./files-tab-transfer.ts";
import { createFilesTabCommands } from "./files-tab-commands.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";
import {
  openFilesBuffer,
  resetProjectFilesForTests,
} from "../documents/project-files-buffer-lifecycle.ts";

vi.mock("../../platform/windows/item-windows.ts", async () => {
  const actual = await vi.importActual<typeof import("../../platform/windows/item-windows.ts")>(
    "../../platform/windows/item-windows.ts",
  );
  return {
    ...actual,
    readyFileTabTransfer: vi.fn(async () => undefined),
    abandonFileTabTransfer: vi.fn(async () => undefined),
    listenFileTabTransfer: vi.fn(async () => () => undefined),
  };
});

import {
  abandonFileTabTransfer,
  readyFileTabTransfer,
} from "../../platform/windows/item-windows.ts";

describe("reopen checkout scope and tab transfer ownership guards", () => {
  beforeEach(() => {
    resetClosedBufferRingForTests();
    resetProjectFilesForTests();
    vi.clearAllMocks();
  });

  afterEach(() => {
    resetClosedBufferRingForTests();
    resetProjectFilesForTests();
  });

  it("explicitly declines linked-worktree and worker buffers from persisted closed-buffer reopen while preserving same-path primary-checkout files", () => {
    const wtEntry = closedEntryFromBuffer({
      key: "k-wt",
      rootId: "r1",
      path: "src/feature.ts",
      rootLabel: "repo",
      worktreeId: "wt-feature",
      branchId: "br-feature",
      pinned: true,
    });
    expect(wtEntry).toBeNull();

    const workerEntry = closedEntryFromBuffer({
      key: "k-worker",
      rootId: "r1",
      path: "src/feature.ts",
      rootLabel: "repo",
      jobId: "job-1",
    });
    expect(workerEntry).toBeNull();

    const primaryEntry = closedEntryFromBuffer({
      key: "k-primary",
      rootId: "r1",
      path: "src/feature.ts",
      rootLabel: "repo",
      pinned: true,
    });
    expect(primaryEntry).not.toBeNull();
    pushClosedBuffer("p1", primaryEntry!);
    const wire = toClosedBufferRingStore();
    const parsed = parseClosedBufferRing(wire);
    expect(parsed?.byProject.p1?.[0]?.path).toBe("src/feature.ts");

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

    commands.reopenClosedTab();
    const reopened = Object.values(projectFilesState("p1").byKey);
    expect(reopened).toHaveLength(1);
    expect(reopened[0]?.worktreeId).toBeUndefined();
    expect(reopened[0]?.path).toBe("src/feature.ts");
  });

  it("preserves worktreeId and branchId on in-memory jump history restoration", () => {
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

    commands.restoreJumpEntry({
      bufferKey: "k-wt",
      rootId: "r1",
      path: "src/feature.ts",
      worktreeId: "wt-feature",
      branchId: "br-feature",
      line: 12,
    });
    const reopened = Object.values(projectFilesState("p1").byKey);
    expect(reopened).toHaveLength(1);
    expect(reopened[0]?.worktreeId).toBe("wt-feature");
    expect(reopened[0]?.branchId).toBe("br-feature");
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
});
