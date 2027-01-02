// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { createEditorLineFacts } from "../../../files/editor/editor-line-facts.ts";
import {
  navigateProjectJumpBack,
  pushProjectJump,
  resetProjectJumpHistoryForTests,
} from "../../../files/components/project-files-jump-bridge.ts";
import { fileBufferKey } from "../../../files/components/project-files-model.ts";
import type { FileBuffer } from "../../../files/documents/files-buffer-state.ts";
import {
  openFinding,
  registerOpenFindingSink,
  resetOpenFindingForTests,
} from "../../../platform/navigation/open-finding.ts";

describe("knowing gutter jump history", () => {
  it("pushes the editor location before opening a finding", () => {
    resetProjectJumpHistoryForTests();
    resetOpenFindingForTests();
    vi.useFakeTimers({ toFake: ["Date"], now: 10_000 });
    onTestFinished(() => { vi.useRealTimers(); });
    const sink = vi.fn();
    registerOpenFindingSink(sink);

    pushProjectJump("proj", {
      bufferKey: fileBufferKey("root", "src/other.go"),
      rootId: "root",
      path: "src/other.go",
      line: 1,
    });
    pushProjectJump("proj", {
      bufferKey: fileBufferKey("root", "src/a.go"),
      rootId: "root",
      path: "src/a.go",
      line: 42,
    }, Date.now() + 1000);
    openFinding({ projectId: "proj", fingerprint: "fp1", scanId: "scan1" });

    expect(sink).toHaveBeenCalledWith({
      projectId: "proj",
      fingerprint: "fp1",
      scanId: "scan1",
    });
    const back = navigateProjectJumpBack("proj");
    expect(back).toEqual({
      bufferKey: fileBufferKey("root", "src/other.go"),
      rootId: "root",
      path: "src/other.go",
      line: 1,
    });
  });

  it("records jump history via createEditorLineFacts for attribution jumps and opens findings", () => {
    resetProjectJumpHistoryForTests();
    resetOpenFindingForTests();
    vi.useFakeTimers({ toFake: ["Date"], now: 20_000 });
    onTestFinished(() => { vi.useRealTimers(); });
    const sink = vi.fn();
    registerOpenFindingSink(sink);
    const revealInTranscript = vi.fn();
    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({ state: EditorState.create({ doc: "line 1\nline 2\n" }), parent: host });
    onTestFinished(() => { view.destroy(); host.remove(); });
    const buf = {
      key: fileBufferKey("root", "src/a.go"),
      rootId: "root",
      path: "src/a.go",
    } as unknown as FileBuffer;

    pushProjectJump("proj", {
      bufferKey: fileBufferKey("root", "src/prev.go"),
      rootId: "root",
      path: "src/prev.go",
      line: 5,
    });
    vi.setSystemTime(22_000);

    let facts!: ReturnType<typeof createEditorLineFacts>;
    const dispose = createRoot((d) => {
      facts = createEditorLineFacts({
        projectId: () => "proj",
        buffer: () => buf,
        client: () => null,
        currentView: () => view,
        editorView: () => view,
        cursorLine: () => 2,
        findingsScanId: () => "scan-9",
        revealInTranscript: () => revealInTranscript,
        rejectHunk: () => undefined,
      });
      return d;
    });
    onTestFinished(dispose);

    facts.jumpToAttribution({ sessionId: "sess-1", toolCallId: "tc-1" } as Parameters<typeof facts.jumpToAttribution>[0], 2);
    expect(revealInTranscript).toHaveBeenCalledWith({
      sessionId: "sess-1",
      anchor: { chicklet: "tool", anchorId: "tc-1" },
    });
    expect(navigateProjectJumpBack("proj")).toMatchObject({ path: "src/prev.go", line: 5 });

    vi.setSystemTime(25_000);
    facts.findingDiagnosticHandlers.onOpen!({
      fingerprints: { primary: "fp-high" },
      level: "high",
      message: "high severity",
      rule_id: "rule-high",
      tool: { driver_id: "driver-1", name: "scanner" },
      locations: [],
    });
    expect(sink).toHaveBeenCalledWith({
      projectId: "proj",
      rootId: "root",
      fingerprint: "fp-high",
      scanId: "scan-9",
    });
    // Back only has somewhere to go when opening the finding recorded the line it left.
    expect(navigateProjectJumpBack("proj")).toMatchObject({ path: "src/prev.go", line: 5 });
  });
});
