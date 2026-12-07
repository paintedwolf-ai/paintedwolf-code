import { describe, expect, it, vi, beforeEach } from "vitest";
import { render, fireEvent, screen, waitFor } from "@solidjs/testing-library";
import { LycaonApiError } from "../../api/http.ts";
import type { LycaonClient } from "../../api/client.ts";
import type { ProjectRoot, RestoreWorkerWorkspaceResponse } from "../../api/types.ts";
import { WorkerDocumentBanner } from "./WorkerDocumentBanner.tsx";
import {
  clearFilesStoresForTests,
  projectFilesState,
  type FileBuffer,
} from "../documents/files-buffer-state.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { applyFilesBufferLoad } from "../documents/project-files-buffer-io.ts";
import { applyProjectSourceLoadFailure } from "../components/project-files-load-error.ts";
import { fileOpenTarget } from "../source/file-open-target.ts";
import { filesContextMenuItems, type FilesContextMenuActions } from "../commands/project-files-context-menu.ts";
import {
  clearWorkerWorkspacesForTests,
  recordWorkerWorkspaces,
} from "../source/worker-workspaces.ts";

const copyTextToClipboard = vi.hoisted(() => vi.fn(async () => undefined));
vi.mock("../../utils/clipboard.ts", () => ({ copyTextToClipboard }));

const addToChat = vi.hoisted(() => vi.fn(async () => undefined));
vi.mock("../../chat/composer/add-to-chat.ts", () => ({ addToChat }));

const ROOTS: ProjectRoot[] = [
  { id: "r1", label: "app", path: "/repo/app", is_primary: true, kind: "attached", added_at: "2026-01-01T00:00:00Z" },
];

function openWorkerBuffer(overrides: Partial<Parameters<typeof openFilesBuffer>[1]> = {}): FileBuffer {
  const key = openFilesBuffer("p1", {
    rootId: "r1",
    rootLabel: "app",
    path: "src/config.ts",
    intent: "permanent",
    workspaceKey: "ws-1",
    incarnation: "inc-1",
    workerLabel: "Audit imports",
    workerDisplayPrefix: "",
    jobId: "job-1",
    ...overrides,
  });
  return projectFilesState("p1").byKey[key]!;
}

describe("WorkerDocumentBanner & read-only worker chrome (D12, D15, D21, D22)", () => {
  beforeEach(() => {
    clearFilesStoresForTests();
    clearWorkerWorkspacesForTests();
    copyTextToClipboard.mockClear();
    addToChat.mockClear();
  });

  it("renders '<label> · read-only', change statuses, and D15 Copy path format", () => {
    const buf = openWorkerBuffer({
      workerLabel: "Audit imports",
      workerDisplayPrefix: "@R2/",
      workerChange: "renamed",
      workerRenamedFrom: "src/legacy.ts",
    });
    const onOpenProjectFile = vi.fn();
    const onOpenWorker = vi.fn();

    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={buf}
        roots={ROOTS}
        onOpenProjectFile={onOpenProjectFile}
        onOpenWorker={onOpenWorker}
      />
    ));

    expect(screen.getByTestId("files-editor-worker-label").textContent).toBe("Audit imports · read-only");
    expect(screen.getByTestId("files-editor-worker-change-status").textContent).toBe("Renamed from src/legacy.ts");

    fireEvent.click(screen.getByTestId("files-editor-worker-copy-path"));
    expect(copyTextToClipboard).toHaveBeenCalledWith("Audit imports: @R2/src/config.ts");

    fireEvent.click(screen.getByTestId("files-editor-worker-open-worker"));
    expect(onOpenWorker).toHaveBeenCalledWith("job-1");

    fireEvent.click(screen.getByTestId("files-editor-worker-open-project"));
    expect(onOpenProjectFile).toHaveBeenCalledOnce();

    fireEvent.click(screen.getByTestId("files-editor-worker-add-project"));
    expect(addToChat).toHaveBeenCalledWith(
      expect.objectContaining({
        kind: "path-file",
        projectId: "p1",
        rootId: "r1",
        path: "src/config.ts",
      }),
    );
  });

  it("preserves last bytes on 409 replaced and 410 cleared, and restores cleanly to new incarnation", async () => {
    const buf = openWorkerBuffer();
    applyFilesBufferLoad("p1", buf.key, {
      file_id: "",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "worker",
      root_id: "r1",
      path: "src/config.ts",
      content: "export const v = 1;\n",
      over_limit: false,
      binary: false,
      size_bytes: 20,
      encoding: "utf-8",
      sha256: "abc",
      writable: false,
    });

    // 409 worker_workspace_replaced keeps last bytes and marks fault = "replaced".
    applyProjectSourceLoadFailure(
      "p1",
      buf.key,
      new LycaonApiError("incarnation changed", 409, "worker_workspace_replaced"),
    );
    const stale = projectFilesState("p1").byKey[buf.key]!;
    expect(stale.workerFault).toBe("replaced");
    expect(stale.loadError).toBeNull();
    expect(stale.content).toEqual({ state: "source", text: "export const v = 1;\n", base: "export const v = 1;\n" });
    expect(stale.writable).toBe(false);

    // 410 worker_workspace_cleared marks fault = "cleared" and shows Restore.
    applyProjectSourceLoadFailure(
      "p1",
      buf.key,
      new LycaonApiError("cleared", 410, "worker_workspace_cleared", { details: { restorable: true } }),
    );
    expect(projectFilesState("p1").byKey[buf.key]!.workerFault).toBe("cleared");

    const restoreWorkerWorkspace = vi.fn(async (): Promise<RestoreWorkerWorkspaceResponse> => ({
      descriptor: {
        workspace_key: "ws-1",
        binding_job_id: "job-1",
        worker_name: "Audit imports",
        state: "ready",
        incarnation: "inc-2",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
      restored: true,
      incarnation: "inc-2",
      unavailable_files: [],
      substituted_files: [],
    }));
    const onReload = vi.fn();

    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        client={{ restoreWorkerWorkspace } as unknown as LycaonClient}
        buffer={projectFilesState("p1").byKey[buf.key]!}
        roots={ROOTS}
        onReload={onReload}
      />
    ));

    expect(screen.getByTestId("files-editor-worker-cleared").textContent).toContain("Cleared to save space");
    fireEvent.click(screen.getByTestId("files-editor-worker-restore"));
    await waitFor(() => expect(restoreWorkerWorkspace).toHaveBeenCalledWith("chat-1", "ws-1"));
    await waitFor(() => expect(projectFilesState("p1").byKey[buf.key]!.incarnation).toBe("inc-2"));
    expect(projectFilesState("p1").byKey[buf.key]!.workerFault).toBeNull();
    expect(onReload).toHaveBeenCalledOnce();
  });

  it("handles 410 worker_workspace_gone without falling back to project", () => {
    const buf = openWorkerBuffer();
    applyProjectSourceLoadFailure(
      "p1",
      buf.key,
      new LycaonApiError("gone", 410, "worker_workspace_gone"),
    );
    const gone = projectFilesState("p1").byKey[buf.key]!;
    expect(gone.workerFault).toBe("gone");

    render(() => (
      <WorkerDocumentBanner
        projectId="p1"
        sessionId="chat-1"
        buffer={gone}
        roots={ROOTS}
        onOpenProjectFile={vi.fn()}
      />
    ));
    expect(screen.getByTestId("files-editor-worker-gone").textContent).toContain("No longer available");
  });

  it("enforces D15 action boundaries: no external openIn and no mutation menu items on worker targets", () => {
    recordWorkerWorkspaces("p1", [
      {
        workspace_key: "ws-1",
        binding_job_id: "job-1",
        worker_name: "Audit imports",
        state: "ready",
        incarnation: "inc-1",
        roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
      },
    ]);
    const buf = openWorkerBuffer();
    expect(fileOpenTarget(buf, ROOTS)).toBeNull();

    const actions = {
      newFile: vi.fn(),
      newFolder: vi.fn(),
      rename: vi.fn(),
      moveTo: vi.fn(),
      duplicate: vi.fn(),
      moveToTrash: vi.fn(),
      copyPath: vi.fn(),
      copyRelativePath: vi.fn(),
      copyWorkerPath: vi.fn(),
      hasProjectRoot: (rootId: string) => rootId === "r1",
      isWorkerTab: () => true,
      addToChat: vi.fn(),
      openFile: vi.fn(),
      collapseAllFolders: vi.fn(),
      expandAllFolders: vi.fn(),
      closeTab: vi.fn(),
      closeOtherTabs: vi.fn(),
      closeToTheRight: vi.fn(),
      closeSavedTabs: vi.fn(),
      closeAllTabs: vi.fn(),
      keepOpenTab: vi.fn(),
      tabIsPreview: () => false,
      togglePinTab: vi.fn(),
      tabIsPinned: () => false,
      openFilesList: vi.fn(),
      renameTab: vi.fn(),
      trashTab: vi.fn(),
      copyTabPath: vi.fn(),
      copyTabRelativePath: vi.fn(),
      addTabToChat: vi.fn(),
      copyPathLine: vi.fn(),
      copyRelativePathLine: vi.fn(),
      addPathLineToChat: vi.fn(),
      revealInTree: vi.fn(),
      tabRevealInTree: () => ({ onSelect: vi.fn() }),
      editorSymbol: { target: { kind: "missing", reason: "whitespace" }, rename: vi.fn(), goToDefinition: vi.fn() },
    } as unknown as FilesContextMenuActions;

    const treeItems = filesContextMenuItems(
      { surface: "tree-row", rootId: "r1", path: "src/config.ts", name: "config.ts", isDir: false, isRoot: false, workspaceKey: "ws-1" },
      actions,
    )!;
    expect(treeItems.map((item) => item.testId)).toEqual([
      "files-ctx-worker-copy-path",
      "files-ctx-worker-open-project",
      "files-ctx-worker-add-project",
    ]);

    const tabItems = filesContextMenuItems(
      { surface: "tab", bufferKey: buf.key, rootId: "r1", path: "src/config.ts", name: "config.ts" },
      actions,
    )!;
    const tabTestIds = tabItems.map((item) => item.testId);
    expect(tabTestIds).not.toContain("files-ctx-tab-rename");
    expect(tabTestIds).not.toContain("files-ctx-tab-trash");
    expect(tabTestIds).not.toContain("files-ctx-tab-show-changes");
    expect(tabTestIds).toContain("files-ctx-tab-open-project");
    expect(tabTestIds).toContain("files-ctx-tab-add-project-to-chat");
  });
});
