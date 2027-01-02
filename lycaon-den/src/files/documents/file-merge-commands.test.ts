import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createRoot } from "solid-js";
import type { ProjectSourceReadResponse } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { required } from "../../test/at.ts";
import { projectFilesState, type FileBuffer, type ProjectFilesState } from "./files-buffer-state.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "./project-files-buffer-lifecycle.ts";
import { createFileMergeCommands } from "./file-merge-commands.ts";
import { WORKER_WORKSPACE_UNAVAILABLE } from "../source/worker-workspace-unavailable.ts";

const resolveEditorConflictMock = vi.fn();
const editorReplicaMock = vi.fn();

vi.mock("./editor-document.ts", () => ({
  resolveEditorConflict: (...args: unknown[]) => resolveEditorConflictMock(...args),
  editorReplica: (...args: unknown[]) => editorReplicaMock(...args),
  discardEditorDocument: vi.fn(),
  evictEditorDocument: vi.fn(),
  scheduleEditorDocumentDraft: vi.fn(),
  flushEditorDocumentDraft: vi.fn(async () => undefined),
  forgetEditorDocument: vi.fn(),
  retainEditorDocument: vi.fn(),
}));

vi.mock("./files-draft-sync.ts", () => ({
  flushFilesDraftSyncFor: vi.fn(),
  cancelFilesDraftSyncFor: vi.fn(),
  resetFilesDraftSyncForTests: vi.fn(),
}));

const PROJECT_ID = "p1";
const SESSION_ID = "s1";

function fakeReplica(revision = 1, text = "mine") {
  return {
    flush: vi.fn(async () => undefined),
    synchronize: vi.fn(async () => undefined),
    accepted: { revision },
    acceptedText: text,
    text: { toString: () => text },
  };
}

function sourceResponse(content = "theirs"): ProjectSourceReadResponse {
  return {
    file_id: "",
    version_id: "",
    workspace_id: "ws-1",
    workspace_kind: "worker",
    root_id: "r1",
    path: "a.txt",
    content,
    sha256: "disk-sha",
    encoding: "utf-8",
    writable: false,
    over_limit: false,
    binary: false,
    size_bytes: content.length,
  };
}

function makeHarness(bufferOverrides: { jobId?: string; workspaceKey?: string; incarnation?: string } = {}) {
  resetProjectFilesForTests();
  const key = openFilesBuffer(PROJECT_ID, {
    rootId: "r1",
    rootLabel: "repo",
    path: "a.txt",
    intent: "permanent",
    documentId: "doc-1",
    jobId: bufferOverrides.jobId,
    workspaceKey: bufferOverrides.workspaceKey,
    incarnation: bufferOverrides.incarnation,
  });
  const baseState = projectFilesState(PROJECT_ID);
  const baseBuf = required(baseState.byKey[key]);
  const buf: FileBuffer = {
    ...baseBuf,
    encoding: "utf-8",
    documentId: "doc-1",
    documentRevision: 1,
  };
  const state: ProjectFilesState = {
    ...baseState,
    byKey: { ...baseState.byKey, [key]: buf },
  };
  const getProjectSource = vi.fn(async () => sourceResponse());
  const client = stubClient({ getProjectSource });
  const setSaveError = vi.fn();
  const refreshScopeMarks = vi.fn(async () => undefined);
  let dispose = () => {};
  const cmds = createRoot((d) => {
    dispose = d;
    return createFileMergeCommands({
      projectId: () => PROJECT_ID,
      client: () => client,
      sourceSessionId: () => SESSION_ID,
      state: () => state,
      refreshScopeMarks,
      setSaveError,
    });
  });
  return { key, cmds, getProjectSource, setSaveError, dispose };
}

beforeEach(() => {
  resetProjectFilesForTests();
  resolveEditorConflictMock.mockReset();
  editorReplicaMock.mockReset();
  editorReplicaMock.mockReturnValue(fakeReplica());
});

afterEach(() => {
  resetProjectFilesForTests();
});

describe("createFileMergeCommands worker workspace resolution", () => {
  it("refuses openMergeForBuffer for a worker buffer with jobId alone", async () => {
    const h = makeHarness({ jobId: "job-1" });
    try {
      await h.cmds.openMergeForBuffer(h.key);
      expect(h.getProjectSource).not.toHaveBeenCalled();
      expect(h.setSaveError).toHaveBeenCalledWith("Could not load the on-disk version for merge.");
    } finally {
      h.dispose();
    }
  });

  it("passes workspaceKey and expectedIncarnation in openMergeForBuffer", async () => {
    const withInc = makeHarness({ jobId: "job-1", workspaceKey: "ws-key-1", incarnation: "inc-1" });
    try {
      await withInc.cmds.openMergeForBuffer(withInc.key);
      expect(withInc.getProjectSource).toHaveBeenCalledWith(PROJECT_ID, "a.txt", {
        workspaceKey: "ws-key-1",
        expectedIncarnation: "inc-1",
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
      expect(withInc.cmds.mergeModel()?.theirs).toBe("theirs");
    } finally {
      withInc.dispose();
    }

    const withoutInc = makeHarness({ workspaceKey: "ws-key-2" });
    try {
      await withoutInc.cmds.openMergeForBuffer(withoutInc.key);
      expect(withoutInc.getProjectSource).toHaveBeenCalledWith(PROJECT_ID, "a.txt", {
        workspaceKey: "ws-key-2",
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
    } finally {
      withoutInc.dispose();
    }

    const projectBuf = makeHarness();
    try {
      await projectBuf.cmds.openMergeForBuffer(projectBuf.key);
      expect(projectBuf.getProjectSource).toHaveBeenCalledWith(PROJECT_ID, "a.txt", {
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
    } finally {
      projectBuf.dispose();
    }
  });

  it("refuses applyMerge conflict reload for a worker buffer with jobId alone", async () => {
    resolveEditorConflictMock.mockRejectedValueOnce(new LycaonApiError("Conflict", 409, "source_write_conflict"));
    const h = makeHarness({ jobId: "job-1" });
    try {
      await h.cmds.applyMerge({ bufferKey: h.key, content: "merged", baseSha256: "base-sha", documentRevision: 1 });
      expect(h.getProjectSource).not.toHaveBeenCalled();
      expect(h.cmds.mergeNote()).toBe(WORKER_WORKSPACE_UNAVAILABLE);
      expect(h.setSaveError).toHaveBeenCalledWith(WORKER_WORKSPACE_UNAVAILABLE);
    } finally {
      h.dispose();
    }
  });

  it("passes workspaceKey and expectedIncarnation on applyMerge conflict reload", async () => {
    const withInc = makeHarness({ jobId: "job-1", workspaceKey: "ws-key-1", incarnation: "inc-1" });
    resolveEditorConflictMock.mockRejectedValueOnce(new LycaonApiError("Conflict", 409, "source_write_conflict"));
    try {
      await withInc.cmds.applyMerge({ bufferKey: withInc.key, content: "merged", baseSha256: "base-sha", documentRevision: 1 });
      expect(withInc.getProjectSource).toHaveBeenCalledWith(PROJECT_ID, "a.txt", {
        workspaceKey: "ws-key-1",
        expectedIncarnation: "inc-1",
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
      expect(withInc.cmds.mergeModel()?.theirs).toBe("theirs");
    } finally {
      withInc.dispose();
    }

    const withoutInc = makeHarness({ workspaceKey: "ws-key-2" });
    resolveEditorConflictMock.mockRejectedValueOnce(new LycaonApiError("Conflict", 409, "source_write_conflict"));
    try {
      await withoutInc.cmds.applyMerge({ bufferKey: withoutInc.key, content: "merged", baseSha256: "base-sha", documentRevision: 1 });
      expect(withoutInc.getProjectSource).toHaveBeenCalledWith(PROJECT_ID, "a.txt", {
        workspaceKey: "ws-key-2",
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
    } finally {
      withoutInc.dispose();
    }

    const projectBuf = makeHarness();
    resolveEditorConflictMock.mockRejectedValueOnce(new LycaonApiError("Conflict", 409, "source_write_conflict"));
    try {
      await projectBuf.cmds.applyMerge({ bufferKey: projectBuf.key, content: "merged", baseSha256: "base-sha", documentRevision: 1 });
      expect(projectBuf.getProjectSource).toHaveBeenCalledWith(PROJECT_ID, "a.txt", {
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
    } finally {
      projectBuf.dispose();
    }
  });
});

describe("createFileMergeCommands multi-checkout scope", () => {
  const PRIMARY_WT = "11111111-1111-4111-8111-111111111111";
  const SIBLING_WT = "22222222-2222-4222-8222-222222222222";

  it.each([
    { label: "equal bytes", primaryBody: "shared disk bytes", siblingBody: "shared disk bytes" },
    { label: "different bytes", primaryBody: "primary disk bytes", siblingBody: "sibling disk bytes" },
  ])("loads the buffer's own checkout in openMergeForBuffer and applyMerge conflict reload ($label)", async ({ primaryBody, siblingBody }) => {
    resetProjectFilesForTests();
    const primaryKey = openFilesBuffer(PROJECT_ID, {
      rootId: "r1",
      rootLabel: "repo",
      path: "a.txt",
      intent: "permanent",
      documentId: "doc-primary",
      worktreeId: PRIMARY_WT,
      branchId: "",
    });
    const siblingKey = openFilesBuffer(PROJECT_ID, {
      rootId: "r1",
      rootLabel: "repo",
      path: "a.txt",
      intent: "permanent",
      documentId: "doc-sibling",
      worktreeId: SIBLING_WT,
      branchId: `worktree:${SIBLING_WT}`,
    });

    const baseState = projectFilesState(PROJECT_ID);
    const primaryBuf: FileBuffer = {
      ...required(baseState.byKey[primaryKey]),
      encoding: "utf-8",
      documentId: "doc-primary",
      documentRevision: 1,
    };
    const siblingBuf: FileBuffer = {
      ...required(baseState.byKey[siblingKey]),
      encoding: "utf-8",
      documentId: "doc-sibling",
      documentRevision: 1,
    };
    const state: ProjectFilesState = {
      ...baseState,
      byKey: {
        ...baseState.byKey,
        [primaryKey]: primaryBuf,
        [siblingKey]: siblingBuf,
      },
    };

    const getProjectSource = vi.fn(async (_pid: string, _path: string, opts?: { worktreeId?: string | readonly string[] }) => {
      const wt = Array.isArray(opts?.worktreeId) ? opts?.worktreeId[0] : opts?.worktreeId;
      if (wt === SIBLING_WT) return { ...sourceResponse(siblingBody), workspace_kind: "project" as const, sha256: "sha-sibling" };
      return { ...sourceResponse(primaryBody), workspace_kind: "project" as const, sha256: "sha-primary" };
    });
    const client = stubClient({ getProjectSource });
    let dispose = () => {};
    const cmds = createRoot((d) => {
      dispose = d;
      return createFileMergeCommands({
        projectId: () => PROJECT_ID,
        client: () => client,
        sourceSessionId: () => SESSION_ID,
        state: () => state,
        refreshScopeMarks: vi.fn(async () => undefined),
        setSaveError: vi.fn(),
      });
    });

    try {
      await cmds.openMergeForBuffer(siblingKey);
      expect(getProjectSource).toHaveBeenLastCalledWith(PROJECT_ID, "a.txt", {
        worktreeId: SIBLING_WT,
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
      expect(cmds.mergeModel()?.theirs).toBe(siblingBody);
      expect(cmds.mergeModel()?.theirsSha256).toBe("sha-sibling");

      await cmds.openMergeForBuffer(primaryKey);
      expect(getProjectSource).toHaveBeenLastCalledWith(PROJECT_ID, "a.txt", {
        worktreeId: PRIMARY_WT,
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
      expect(cmds.mergeModel()?.theirs).toBe(primaryBody);
      expect(cmds.mergeModel()?.theirsSha256).toBe("sha-primary");

      resolveEditorConflictMock.mockRejectedValueOnce(new LycaonApiError("Conflict", 409, "source_write_conflict"));
      await cmds.applyMerge({ bufferKey: siblingKey, content: "merged", baseSha256: "base-sha", documentRevision: 1 });
      expect(getProjectSource).toHaveBeenLastCalledWith(PROJECT_ID, "a.txt", {
        worktreeId: SIBLING_WT,
        rootId: "r1",
        fileId: undefined,
        sessionId: SESSION_ID,
      });
      expect(cmds.mergeModel()?.theirs).toBe(siblingBody);
      expect(cmds.mergeModel()?.theirsSha256).toBe("sha-sibling");
    } finally {
      dispose();
    }
  });
});
