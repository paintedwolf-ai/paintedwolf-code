import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { MessageContentPart, ViewContext } from "../../api/types.ts";
import { clearWorkerWorkspacesForTests, recordWorkerWorkspaces } from "../../files/source/worker-workspaces.ts";
import { resetSharedResizeObserverForTests } from "../../layout/shared-resize-observer.ts";
import { NoticeReporterProvider } from "../../notices/notice-reporter.tsx";

const openSourceLocation = vi.hoisted(() => vi.fn());
vi.mock("../../platform/navigation/open-source.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/navigation/open-source.ts")>()),
  openSourceLocation,
}));

import { UserBubble } from "./UserBubble.tsx";

const outsideView: ViewContext = {
  editors: [{
    root_id: "outside", path: "notes/plan.md", display_path: "/srv/notes/plan.md", file_id: "file-1",
    unsaved: false, selection: { start_line: 4, end_line: 9, cursor: false },
  }],
  diffs: [],
  findings: [],
};

const workerView: ViewContext = {
  editors: [],
  diffs: [],
  findings: [],
  worker_files: [{
    workspace_key: "ws-1", worker_name: "worker-a", root_id: "r1", path: "src/config.ts",
    display_path: "src/config.ts", selection: { start_line: 4, end_line: 9, cursor: false },
  }],
};

function recordWorker(state: "ready" | "cleared") {
  recordWorkerWorkspaces("project-1", [{
    workspace_key: "ws-1", binding_job_id: "job-1", label: "worker-a", worker_name: "worker-a", state, incarnation: "inc-1",
    roots: [{ captured_root_id: "r1", label: "app", is_primary: true, display_prefix: "" }],
  }]);
}

function show(props: { viewContext?: ViewContext; contentParts?: MessageContentPart[]; attribution?: "Coordinator" }) {
  const publish = vi.fn();
  render(() => (
    <NoticeReporterProvider reporter={{ reportError: vi.fn(), publish }}>
      <UserBubble
        content="Look at this"
        projectId="project-1"
        recovery={{ held: () => false, onEdit: () => {}, onRewind: () => {}, onCopy: () => {} }}
        {...props}
      />
    </NoticeReporterProvider>
  ));
  return publish;
}

beforeEach(() => openSourceLocation.mockResolvedValue({ status: "opened-in-app" }));
afterEach(() => {
  cleanup();
  resetSharedResizeObserverForTests();
  openSourceLocation.mockReset();
  clearWorkerWorkspacesForTests();
});

describe("opening a place from a user message", () => {
  it("opens a viewed outside file by its identity, at the selected lines", async () => {
    const publish = show({ viewContext: outsideView });
    fireEvent.click(screen.getByTestId("message-view"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "project-1",
      address: expect.objectContaining({ kind: "exact", rootId: "outside" }),
      fileId: "file-1", entryKind: "file", line: 4, endLine: 9,
    }));
    await openSourceLocation.mock.results[0]!.value;
    expect(publish).not.toHaveBeenCalled();
  });

  it("warns when the viewed place can no longer be resolved", async () => {
    openSourceLocation.mockResolvedValue({ status: "noop", reason: "resolve_failed" });
    const publish = show({ viewContext: outsideView });
    fireEvent.click(screen.getByTestId("message-view"));
    await waitFor(() => expect(publish).toHaveBeenCalledWith(expect.objectContaining({ severity: "warning" })));
  });

  it("opens an attached file at its attached lines", () => {
    show({
      contentParts: [{
        content: "", origin: "retrieval", authority: "none", trust_tier: "untrusted",
        source: "src/main.go", path: "src/main.go", root_id: "a", media_type: "text/plain",
        reference_kind: "path_file", start_line: 2, end_line: 5,
      }],
    });
    fireEvent.click(screen.getByTestId("transcript-attachment-chip"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      address: { kind: "exact", rootId: "a", path: "src/main.go" },
      entryKind: "file", line: 2, endLine: 5,
    }));
  });
});

describe("opening a worker's file from a user message", () => {
  it("opens the worker copy in its current incarnation", () => {
    recordWorker("ready");
    show({ viewContext: workerView });
    fireEvent.click(screen.getByTestId("message-view"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "project-1",
      address: { kind: "exact", rootId: "r1", path: "src/config.ts" },
      workspaceKey: "ws-1", workerLabel: "worker-a", expectedIncarnation: "inc-1",
    }));
  });

  it("warns instead of opening when the worker workspace is no longer ready", () => {
    recordWorker("cleared");
    const publish = show({ viewContext: workerView });
    fireEvent.click(screen.getByTestId("message-view"));
    expect(openSourceLocation).not.toHaveBeenCalled();
    expect(publish).toHaveBeenCalledWith(expect.objectContaining({
      severity: "warning", title: "worker-a workspace unavailable", message: "Cleared to save space",
    }));
  });
});

describe("who wrote a user message", () => {
  it("names the coordinator when it wrote the message", () => {
    show({ attribution: "Coordinator" });
    expect(screen.getByTestId("transcript-user-attribution").textContent).toBe("Coordinator");
    expect(screen.getByTestId("transcript-article-user").getAttribute("aria-label")).toBe("Coordinator");
  });

  it("speaks for the reader when no one else wrote it", () => {
    show({});
    expect(screen.queryByTestId("transcript-user-attribution")).toBeNull();
    expect(screen.getByTestId("transcript-article-user").getAttribute("aria-label")).toBe("You");
  });
});
