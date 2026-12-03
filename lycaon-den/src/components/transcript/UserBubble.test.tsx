import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import type { MessageContentPart, ViewContext } from "../../api/types.ts";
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

function show(props: { viewContext?: ViewContext; contentParts?: MessageContentPart[] }) {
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
});

describe("opening a place from a user message", () => {
  it("opens a viewed outside file by its identity, at the selected lines", async () => {
    const publish = show({ viewContext: outsideView });
    fireEvent.click(screen.getByTestId("message-view"));
    expect(openSourceLocation).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "project-1", rootId: "outside", fileId: "file-1", entryKind: "file", line: 4, endLine: 9,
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
      rootId: "a", path: "src/main.go", entryKind: "file", line: 2, endLine: 5,
    }));
  });
});
