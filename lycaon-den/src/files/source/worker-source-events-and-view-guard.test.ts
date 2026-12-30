import { describe, expect, it, vi, beforeEach } from "vitest";
import { applySourceChangesEvent } from "./source-events.ts";
import {
  clearWorkerWorkspacesForTests,
  onWorkerSourceChanges,
  recordWorkerWorkspaces,
} from "./worker-workspaces.ts";
import { filesViewFacet } from "../components/files-view-facet.ts";
import { fileBufferKey } from "../components/project-files-model.ts";
import {
  clearFilesStoresForTests,
  projectFilesState,
} from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { applyBufferSourceResync, setBufferLiveHandlers } from "../documents/buffer-live.ts";

describe("source-events.ts worker routing", () => {
  beforeEach(() => {
    clearFilesStoresForTests();
    clearWorkerWorkspacesForTests();
  });

  it("routes worker-kind events to worker tree listeners and open worker buffers without touching project buffers", () => {
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "Audit imports",
        worker_name: "Audit imports",
        state: "ready",
        incarnation: "inc-1",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);

    const projectKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
    });
    const workerKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
      jobId: "job-1",
      incarnation: "inc-1",
      workerLabel: "Audit imports",
    });

    // Distinct buffer keys for project vs worker at the same (rootId, path).
    expect(workerKey).not.toBe(projectKey);
    expect(workerKey).toBe(fileBufferKey("r1", "src/config.ts", undefined, undefined, undefined, "ws-1"));

    applyFilesBufferLoad("p1", projectKey, {
      file_id: "f-proj",
      version_id: "",
      workspace_id: "w-proj",
      workspace_kind: "project",
      root_id: "r1",
      path: "src/config.ts",
      content: "project\n",
      over_limit: false,
      binary: false,
      size_bytes: 8,
      encoding: "utf-8",
      sha256: "p1",
      writable: true,
    });
    applyFilesBufferLoad("p1", workerKey, {
      file_id: "",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "worker",
      root_id: "r1",
      path: "src/config.ts",
      content: "worker\n",
      over_limit: false,
      binary: false,
      size_bytes: 7,
      encoding: "utf-8",
      sha256: "w1",
      writable: false,
    });

    const onCleanDiskChange = vi.fn();
    const disposeHandlers = setBufferLiveHandlers("p1", {
      onCleanDiskChange,
      onDirtyDiskChange: vi.fn(),
      onForeignDeleteDirty: vi.fn(),
    });
    const treeListener = vi.fn();
    const unsubTree = onWorkerSourceChanges("p1", treeListener);

    try {
      applySourceChangesEvent({
        project_id: "p1",
        workspace_id: "ws-1",
        workspace_kind: "worker",
        resync: false,
        changes: [
          {
            op: "write",
            root_id: "r1",
            path: "src/config.ts",
            worker_id: "job-1",
            origin: "agent",
            changed_at: "2026-01-01T00:00:00Z",
          },
        ],
      });

      expect(treeListener).toHaveBeenCalledOnce();
      expect(onCleanDiskChange).toHaveBeenCalledTimes(1);
      expect(onCleanDiskChange.mock.calls[0]?.[0]?.workspaceKey).toBe("ws-1");

      // Worker event with different workspace_id still matches via descriptor binding_job_id.
      onCleanDiskChange.mockClear();
      applySourceChangesEvent({
        project_id: "p1",
        workspace_id: "other-ws",
        workspace_kind: "worker",
        resync: false,
        changes: [
          {
            op: "write",
            root_id: "r1",
            path: "src/config.ts",
            worker_id: "job-1",
            origin: "agent",
            changed_at: "2026-01-01T00:00:00Z",
          },
        ],
      });
      expect(onCleanDiskChange).toHaveBeenCalledTimes(1);
      expect(onCleanDiskChange.mock.calls[0]?.[0]?.workspaceKey).toBe("ws-1");

      // Unmatched worker_id + workspace_id does not touch worker buffer.
      onCleanDiskChange.mockClear();
      applySourceChangesEvent({
        project_id: "p1",
        workspace_id: "other-ws",
        workspace_kind: "worker",
        resync: false,
        changes: [
          {
            op: "write",
            root_id: "r1",
            path: "src/config.ts",
            worker_id: "job-other",
            origin: "agent",
            changed_at: "2026-01-01T00:00:00Z",
          },
        ],
      });
      expect(onCleanDiskChange).not.toHaveBeenCalled();

      recordWorkerWorkspaces("p1", [
        { workspace_key: "ws-1", preparation: 2, label: "Audit", roots: [], state: "ready", incarnation: "inc-2" },
        { workspace_key: "ws-2", preparation: 1, label: "Parser", roots: [], state: "ready", incarnation: "inc-3" },
        { workspace_key: "ws-3", preparation: 1, binding_job_id: "job-3", label: "Docs", roots: [], state: "ready" },
      ]);
      const change = {
        op: "write", root_id: "r1", path: "src/config.ts",
        origin: "agent", changed_at: "2026-01-01T00:00:00Z",
      } as const;
      const event = { project_id: "p1", workspace_kind: "worker", resync: false } as const;
      applySourceChangesEvent({ ...event, workspace_id: "ws-2", changes: [change] });
      applySourceChangesEvent({ ...event, workspace_id: "other", changes: [{ ...change, worker_id: "job-1" }] });
      expect(onCleanDiskChange).not.toHaveBeenCalled();
      applySourceChangesEvent({ ...event, workspace_id: "ws-1", changes: [change] });
      expect(onCleanDiskChange).toHaveBeenCalledOnce();
      expect(onCleanDiskChange.mock.calls[0]?.[0]?.workspaceKey).toBe("ws-1");

      // Project resync touches only the project buffer, never the worker buffer.
      onCleanDiskChange.mockClear();
      applyBufferSourceResync("p1");
      expect(onCleanDiskChange).toHaveBeenCalledTimes(1);
      expect(onCleanDiskChange.mock.calls[0]?.[0]?.workspaceKey).toBeUndefined();
    } finally {
      unsubTree();
      disposeHandlers.dispose();
    }
  });
});

describe("filesViewFacet worker workspace facets", () => {
  beforeEach(() => {
    clearFilesStoresForTests();
  });

  it("reports typed preview and folder facets for worker targets with incarnation, and preserves project targets", () => {
    const workerKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
    });
    const workerBuf = projectFilesState("p1").byKey[workerKey]!;
    expect(
      filesViewFacet(
        workerBuf,
        true,
        { rootId: "r1", path: "src", kind: "folder", workspaceKey: "ws-1" },
        {
          selection: { start_line: 4, end_line: 9, cursor: false },
          folderIncarnation: "inc-1",
        },
      ),
    ).toEqual({
      preview: {
        workspace_key: "ws-1",
        incarnation: "inc-1",
        root_id: "r1",
        path: "src/config.ts",
        selection: { start_line: 4, end_line: 9, cursor: false },
      },
      folder: {
        root_id: "r1",
        path: "src",
        workspace_key: "ws-1",
        incarnation: "inc-1",
      },
    });

    // Without incarnation, a worker folder is omitted rather than reported as a project folder.
    expect(
      filesViewFacet(null, true, { rootId: "r1", path: "src", kind: "folder", workspaceKey: "ws-1" }),
    ).toEqual({});

    const projectKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      documentId: "doc-1",
    });
    const projectBuf = projectFilesState("p1").byKey[projectKey]!;
    expect(
      filesViewFacet(projectBuf, true, { rootId: "r1", path: "src", kind: "folder" }),
    ).toEqual({
      editor: { document_id: "doc-1" },
      folder: { root_id: "r1", path: "src" },
    });
  });
});
