import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { ViewContext } from "../../api/types.ts";
import { clearWorkerWorkspacesForTests, recordWorkerWorkspaces } from "../../files/source/worker-workspaces.ts";
import { resetSharedResizeObserverForTests } from "../../layout/shared-resize-observer.ts";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";
import {
  registerOpenSourceProjectLookup,
  registerOpenSourceSink,
  resetOpenSourceForTests,
} from "../../platform/navigation/open-source.ts";
import { UserBubble } from "./UserBubble.tsx";

const recovery = {
  held: () => false,
  onEdit: () => {},
  onRewind: () => {},
  onCopy: () => {},
};

beforeEach(() => {
  clearWorkerWorkspacesForTests();
  resetOpenSourceForTests();
});

afterEach(() => {
  cleanup();
  resetSharedResizeObserverForTests();
  clearWorkerWorkspacesForTests();
  resetOpenSourceForTests();
});

describe("UserBubble real source navigation dispatch", () => {
  it("surfaces a warning for a rejected worker folder without falling back to main while keeping worker files and project folders working", async () => {
    const sink = vi.fn();
    registerOpenSourceProjectLookup(() => ({
      roots: [{ id: "r1", path: "/workspace/app", is_primary: true }],
    }));
    registerOpenSourceSink(sink);
    recordWorkerWorkspaces("project-1", [{
      workspace_key: "ws-1",
      preparation: 1,
      binding_job_id: "job-1",
      label: "worker-a",
      worker_name: "worker-a",
      state: "ready",
      incarnation: "inc-1",
      roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
    }]);

    // Ready worker folder: rejected by openSourceLocation, never falls back to main tree, surfaces warning.
    const workerFolderView: ViewContext = {
      editors: [],
      diffs: [],
      findings: [],
      folder: {
        root_id: "r1",
        path: "src",
        display_path: "src",
        workspace_key: "ws-1",
        worker_name: "worker-a",
      },
    };
    const publishFolder = vi.fn();
    const first = render(() => (
      <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: publishFolder }}>
        <UserBubble content="Check worker folder" projectId="project-1" recovery={recovery} viewContext={workerFolderView} />
      </NoticeReporterProvider>
    ));
    fireEvent.click(screen.getByTestId("message-view"));
    await waitFor(() =>
      expect(publishFolder).toHaveBeenCalledWith(
        expect.objectContaining({
          severity: "warning",
          title: "Worker folder cannot be opened in Files",
        }),
      ),
    );
    expect(sink).not.toHaveBeenCalled();
    first.unmount();

    // Ready worker file: still opens via sink with worker workspace key.
    const workerFileView: ViewContext = {
      editors: [],
      diffs: [],
      findings: [],
      worker_files: [{
        workspace_key: "ws-1",
        worker_name: "worker-a",
        root_id: "r1",
        path: "src/config.ts",
        display_path: "src/config.ts",
      }],
    };
    const publishFile = vi.fn();
    const second = render(() => (
      <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: publishFile }}>
        <UserBubble content="Check worker file" projectId="project-1" recovery={recovery} viewContext={workerFileView} />
      </NoticeReporterProvider>
    ));
    fireEvent.click(screen.getByTestId("message-view"));
    await waitFor(() =>
      expect(sink).toHaveBeenCalledWith(
        expect.objectContaining({
          projectId: "project-1",
          rootId: "r1",
          path: "src/config.ts",
          workspaceKey: "ws-1",
          intent: "permanent",
        }),
      ),
    );
    expect(publishFile).not.toHaveBeenCalled();
    second.unmount();

    // Normal project folder: still reveals via sink.
    sink.mockClear();
    const projectFolderView: ViewContext = {
      editors: [],
      diffs: [],
      findings: [],
      folder: {
        root_id: "r1",
        path: "src",
        display_path: "src",
      },
    };
    const publishProjectFolder = vi.fn();
    const third = render(() => (
      <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish: publishProjectFolder }}>
        <UserBubble content="Check project folder" projectId="project-1" recovery={recovery} viewContext={projectFolderView} />
      </NoticeReporterProvider>
    ));
    fireEvent.click(screen.getByTestId("message-view"));
    await waitFor(() =>
      expect(sink).toHaveBeenCalledWith(
        expect.objectContaining({
          action: "reveal",
          projectId: "project-1",
          rootId: "r1",
          path: "src",
          entryKind: "folder",
        }),
      ),
    );
    expect(publishProjectFolder).not.toHaveBeenCalled();
    third.unmount();
  });
});
