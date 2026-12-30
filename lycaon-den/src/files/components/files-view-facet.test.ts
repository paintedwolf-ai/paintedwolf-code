// @vitest-environment jsdom
import { EditorView } from "@codemirror/view";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createRoot, createSignal } from "solid-js";
import type { ReplaceProjectViewRequest } from "../../api/types.ts";
import { createSourceEditorState } from "../../components/source/editor/codemirror-theme.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { setStageShown, startViewReporter } from "../../shell/view-report.ts";
import {
  clearFilesStoresForTests,
  projectFilesState,
  type FileBuffer,
} from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import {
  completeFilesEditorAttach,
  notifyFilesEditorViewChanged,
  resetFilesEditorHostForTests,
} from "../editor/files-editor-host.ts";
import {
  clearWorkerWorkspacesForTests,
  recordWorkerWorkspaces,
} from "../source/worker-workspaces.ts";
import { filesViewFacet, offerFilesViewFacet } from "./files-view-facet.ts";

describe("offerFilesViewFacet", () => {
  afterEach(() => {
    setStageShown(false);
    resetFilesEditorHostForTests();
    clearFilesStoresForTests();
    clearWorkerWorkspacesForTests();
    vi.useRealTimers();
  });

  it("reports live worker preview selection and worker folder incarnation from stores", async () => {
    vi.useFakeTimers();
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "worker-a",
        worker_name: "worker-a",
        state: "ready",
        incarnation: "inc-1",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);

    const workerKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
      workerLabel: "worker-a",
    });
    const workerBuf = projectFilesState("p1").byKey[workerKey]!;

    const host = document.createElement("div");
    const handlers = { onCursorChange: notifyFilesEditorViewChanged };
    const view = new EditorView({
      state: createSourceEditorState({ surface: "files", doc: "line1\nline2\nline3\n", handlers }),
      parent: host,
    });
    view.dispatch({ selection: { anchor: 0, head: 10 } });
    completeFilesEditorAttach({
      projectId: "p1",
      key: workerKey,
      path: "src/config.ts",
      view,
      handlers,
      host,
    });

    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    const client = stubClient({
      replaceProjectView: vi.fn(async (projectId: string, req: ReplaceProjectViewRequest) => {
        calls.push([projectId, req]);
      }),
    });

    setStageShown(true);
    const stop = startViewReporter(() => client);
    const [displayedBuffer, setDisplayedBuffer] = createSignal<FileBuffer | null>(workerBuf);
    const [treeShown, setTreeShown] = createSignal(true);
    const [selectedEntry, setSelectedEntry] = createSignal<{
      rootId: string;
      path: string;
      kind: string;
      workspaceKey?: string;
    } | null>({ rootId: "r1", path: "src", kind: "folder", workspaceKey: "ws-1" });

    const dispose = createRoot((disposeRoot) => {
      offerFilesViewFacet({
        projectId: () => "p1",
        displayedBuffer,
        treeShown,
        selectedEntry,
      });
      return disposeRoot;
    });

    try {
      await vi.advanceTimersByTimeAsync(200);
      const report = calls.at(-1)?.[1];
      expect(report?.preview).toEqual({
        workspace_key: "ws-1",
        incarnation: "inc-1",
        root_id: "r1",
        path: "src/config.ts",
        selection: { start_line: 1, end_line: 2, cursor: false },
      });
      expect(report?.folder).toEqual({
        root_id: "r1",
        path: "src",
        workspace_key: "ws-1",
        incarnation: "inc-1",
      });

      setDisplayedBuffer(null);
      setTreeShown(false);
      setSelectedEntry(null);
      await vi.advanceTimersByTimeAsync(200);
      const withdrawn = calls.at(-1)?.[1];
      expect(withdrawn?.preview).toBeNull();
      expect(withdrawn?.folder).toBeNull();
    } finally {
      dispose();
      stop();
      vi.useRealTimers();
    }
  });

  it("omits preview when a worker buffer has no incarnation and uses the read response incarnation once loaded", () => {
    clearWorkerWorkspacesForTests();
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "worker-a",
        state: "ready",
        incarnation: "inc-2",
        worker_name: "worker-a",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);
    const bufferKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
    });
    const unloaded = projectFilesState("p1").byKey[bufferKey];
    expect(filesViewFacet(unloaded, false, null, { selection: { start_line: 2, end_line: 3, cursor: false } }).preview).toBeUndefined();

    // Load at incarnation 1 while the workspace is later replaced by incarnation 2.
    applyFilesBufferLoad("p1", bufferKey, {
      file_id: "",
      version_id: "",
      workspace_id: "ws_00000000000000000000000000000001",
      workspace_kind: "worker",
      workspace_key: "ws-1",
      incarnation: "inc-1",
      root_id: "r1",
      path: "src/config.ts",
      content: "export const a = 1;\n",
      over_limit: false,
      binary: false,
      size_bytes: 20,
      encoding: "utf-8",
      sha256: "abc",
      writable: false,
    });
    const loaded = projectFilesState("p1").byKey[bufferKey]!;
    expect(loaded.incarnation).toBe("inc-1");
    // While current, preview reports the buffer's loaded incarnation.
    expect(filesViewFacet(loaded, false, null, { selection: { start_line: 2, end_line: 3, cursor: false } }).preview).toEqual({
      workspace_key: "ws-1",
      incarnation: "inc-1",
      root_id: "r1",
      path: "src/config.ts",
      selection: { start_line: 2, end_line: 3, cursor: false },
    });
    // After replacement (stale incarnation), no preview is reported.
    expect(filesViewFacet(loaded, false, null, { previewStale: true, selection: { start_line: 2, end_line: 3, cursor: false } }).preview).toBeUndefined();
  });

  it("drops preview in offerFilesViewFacet after the workspace is replaced to a newer incarnation", async () => {
    vi.useFakeTimers();
    clearWorkerWorkspacesForTests();
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        preparation: 1,
        binding_job_id: "job-1",
        label: "worker-a",
        state: "ready",
        incarnation: "inc-1",
        worker_name: "worker-a",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);
    const calls: Array<[string, ReplaceProjectViewRequest]> = [];
    const client = stubClient({
      replaceProjectView: vi.fn(async (projectId: string, body: ReplaceProjectViewRequest) => {
        calls.push([projectId, body]);
        return { ok: true };
      }),
    });
    setStageShown(true);
    const stop = startViewReporter(() => client);
    const bufferKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
    });
    applyFilesBufferLoad("p1", bufferKey, {
      file_id: "",
      version_id: "",
      workspace_id: "ws_00000000000000000000000000000001",
      workspace_kind: "worker",
      workspace_key: "ws-1",
      incarnation: "inc-1",
      root_id: "r1",
      path: "src/config.ts",
      content: "export const a = 1;\n",
      over_limit: false,
      binary: false,
      size_bytes: 20,
      encoding: "utf-8",
      sha256: "abc",
      writable: false,
    });
    const [displayedBuffer] = createSignal<FileBuffer | null>(projectFilesState("p1").byKey[bufferKey] ?? null);
    const dispose = createRoot((disposeRoot) => {
      offerFilesViewFacet({
        projectId: () => "p1",
        displayedBuffer,
        treeShown: () => false,
        selectedEntry: () => null,
      });
      return disposeRoot;
    });
    try {
      await vi.advanceTimersByTimeAsync(200);
      expect(calls.at(-1)?.[1].preview?.incarnation).toBe("inc-1");

      // Workspace is replaced by incarnation 2 while the open document still holds incarnation 1 bytes.
      recordWorkerWorkspaces("p1", [
        {
          workspace_key: "ws-1",
          preparation: 1,
          binding_job_id: "job-1",
          label: "worker-a",
          state: "ready",
          incarnation: "inc-2",
          worker_name: "worker-a",
          roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
        },
      ]);
      await vi.advanceTimersByTimeAsync(200);
      expect(calls.at(-1)?.[1].preview).toBeNull();
    } finally {
      dispose();
      stop();
      vi.useRealTimers();
    }
  });
});
