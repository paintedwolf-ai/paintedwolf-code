import { flush } from "solid-js";
import { expectPaneChrome } from "../../test/files-pane-chrome.ts";
import { ROOTS, loadedBuffer, resetProjectFilesViewTest } from "./project-files-view-test-harness.ts";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { FilesInfoCard } from "./FilesInfoCard.tsx";
import { applyFilesBufferLoadError } from "../documents/project-files-buffer-io.ts";
import { openFilesBuffer } from "../documents/project-files-buffer-lifecycle.ts";
import { createNoticeStore, registerNoticePublisher } from "../../notices/notice-store.ts";
import { selectProjectNoticeGroups } from "../../notices/notice-select.ts";
import { projectFilesState } from "../documents/files-buffer-state.ts";

describe("File info presentation", () => {
  beforeEach(resetProjectFilesViewTest);
  afterEach(() => registerNoticePublisher(null));

  const projectNotices = (store: ReturnType<typeof createNoticeStore>) =>
    selectProjectNoticeGroups(store.index()).find(group => group.projectId === "p1")?.notices ?? [];

  it("keeps binary decoding behind an explicit secondary action", async () => {
    const buffer = loadedBuffer({ kind: "info", path: "database.sqlite3" });
    const reopen = vi.fn();
    render(() => <FilesInfoCard projectId="p1" buffer={buffer} roots={ROOTS} onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} onReopenAsUTF16={reopen} />);
    expectPaneChrome(document.body, "info");
    expect(screen.queryByTestId("files-info-open-utf16le-btn")).toBeNull();
    fireEvent.click(screen.getByTestId("files-info-open-text-btn"));
    fireEvent.click(await screen.findByTestId("files-info-open-utf16le-menu"));
    expect(reopen).toHaveBeenCalledWith("utf-16le");
  });

  it("does not call a restored file binary before its read completes", () => {
    const key = openFilesBuffer("p1", { rootId: "r1", rootLabel: "repo", path: "Cargo.toml", intent: "permanent", kind: "info" });
    const buffer = projectFilesState("p1").byKey[key];
    expect(buffer).toBeDefined();
    if (!buffer) return;
    render(() => <FilesInfoCard projectId="p1" buffer={buffer} roots={ROOTS} onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);
    expect(screen.getByTestId("files-info-loading")).toBeTruthy();
    expect(screen.queryByTestId("files-info-explain")).toBeNull();
    expect(screen.queryByTestId("files-info-size")).toBeNull();
    expect(screen.queryByTestId("files-info-open-utf16le-btn")).toBeNull();
    const store = createNoticeStore();
    registerNoticePublisher(store);
    applyFilesBufferLoadError("p1", key, "Permission denied");
    flush();
    expect(projectNotices(store)).toMatchObject([{ code: "files_document_unavailable", message: "Permission denied" }]);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByTestId("files-info-explain")).toBeNull();
  });

  it("shows a read failure instead of stale file classification", () => {
    const buffer = loadedBuffer({ kind: "info" });
    render(() => <FilesInfoCard projectId="p1" buffer={buffer} roots={ROOTS} onInnerLayerChange={vi.fn()} onRevealSegment={vi.fn()} />);
    expect(screen.getByTestId("files-info-explain").textContent).toContain("binary");
    const store = createNoticeStore();
    registerNoticePublisher(store);
    applyFilesBufferLoadError("p1", buffer.key, "File is unavailable");
    flush();
    expect(projectNotices(store)).toMatchObject([{ code: "files_document_unavailable", message: "File is unavailable" }]);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByTestId("files-info-explain")).toBeNull();
  });

  it("renders the read-only worker document banner for worker info buffers", () => {
    const key = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "archive.bin",
      intent: "permanent",
      kind: "info",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
      workerLabel: "Audit imports",
      jobId: "job-1",
    });
    const buffer = projectFilesState("p1").byKey[key];
    expect(buffer).toBeDefined();
    if (!buffer) return;
    const onOpenProjectFile = vi.fn();
    const onOpenWorker = vi.fn();
    render(() => (
      <FilesInfoCard
        projectId="p1"
        sessionId="chat-1"
        buffer={buffer}
        roots={ROOTS}
        onInnerLayerChange={vi.fn()}
        onRevealSegment={vi.fn()}
        onOpenProjectFile={onOpenProjectFile}
        onOpenWorker={onOpenWorker}
        onReload={vi.fn()}
      />
    ));
    expect(screen.getByTestId("files-editor-worker-banner")).toBeTruthy();
    fireEvent.click(screen.getByTestId("files-editor-worker-open-worker"));
    expect(onOpenWorker).toHaveBeenCalledWith("job-1");
    fireEvent.click(screen.getByTestId("files-editor-worker-open-project"));
    expect(onOpenProjectFile).toHaveBeenCalledOnce();
  });
});
