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
        binding_job_id: "job-1",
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
    }
  });

  it("resolves preview incarnation from the workspace descriptor when the worker buffer omits it", () => {
    const bufferKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
    });
    const buf = projectFilesState("p1").byKey[bufferKey];
    const facet = filesViewFacet(buf, false, null, {
      previewIncarnation: "inc-from-descriptor",
      selection: { start_line: 2, end_line: 3, cursor: false },
    });
    expect(facet.preview).toEqual({
      workspace_key: "ws-1",
      incarnation: "inc-from-descriptor",
      root_id: "r1",
      path: "src/config.ts",
      selection: { start_line: 2, end_line: 3, cursor: false },
    });
  });
});
