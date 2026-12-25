// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { applyEditorScopeDiff, scopeDiffExtension } from "../../components/source/diff/scope-diff.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { memoryDocumentOutbox } from "../../test/memory-document-outbox.ts";
import { DocumentReplica } from "../documents/document-replica.ts";
import { beginFilesEditorAttach, completeFilesEditorAttach, resetFilesEditorHostForTests } from "../editor/files-editor-host.ts";
import { restorableAtCaret } from "../../components/source/annotations/line-gutter.ts";
import { shortcutPlatform } from "../../shortcuts/platform.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { loadedBuffer, resetProjectFilesViewTest } from "../components/project-files-view-test-harness.ts";
import { createFileRestoration } from "./file-restoration-commands.ts";
import { getFileUndoToast } from "./file-undo-toast.ts";
import { restoreRetainedVersion } from "./file-version-restore.ts";
import type { FileVersionHistory, FileVersionView } from "./file-version.ts";

vi.mock("./file-version-restore.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./file-version-restore.ts")>();
  return {
    ...actual,
    restoreRetainedVersion: vi.fn(actual.restoreRetainedVersion),
  };
});

function versionFixture(): FileVersionView {
  return {
    versionId: "version-old",
    fileId: "file-main",
    rootId: "r1",
    path: "src/main.ts",
    op: "write",
    ts: "2026-08-23T10:00:00Z",
    beforeAvailability: "available",
    sha256: "older-sha",
    sizeBytes: 6,
    availability: "available",
    source: { kind: "text", before: "oldest\n", after: "older\n" },
  };
}

function readyHistory(sha256: string | null): FileVersionHistory {
  return {
    status: "ready",
    gitStatus: "ready",
    current: { state: "content", sha256: sha256 ?? undefined },
    versions: [],
    commits: [],
    arrivals: [],
    gitHistoryState: "available",
    trackedSince: null,
    nextVersionsCursor: null,
    nextGitCursor: null,
    loadingMore: false,
  };
}

describe("createFileRestoration undo toast handling", () => {
  beforeEach(resetProjectFilesViewTest);

  it("shows an undo toast when version restore returns undo and skips it when undo is omitted", async () => {
    const bufferWithEncoding = { ...loadedBuffer(), fileId: "file-main", encoding: "utf-8" as const };
    const restoreWithVersion = vi.fn().mockResolvedValue({
      version_id: "version-old",
      previous_version_id: "version-prev",
      file_id: bufferWithEncoding.fileId,
      root_id: bufferWithEncoding.rootId,
      path: bufferWithEncoding.path,
      state: "content",
      sha256: "older-sha",
      changed: true,
    });
    const setRestoringVersion = vi.fn();
    const setSaveError = vi.fn();
    const returnToCurrent = vi.fn();
    const reloadBuffer = vi.fn();
    const refreshScopeMarks = vi.fn(async () => undefined);

    const commandsWithUndo = createFileRestoration({
      projectId: () => "project-with-undo",
      client: () => stubClient({ restoreProjectSourceVersion: restoreWithVersion }),
      sourceSessionId: () => undefined,
      activeBuffer: () => bufferWithEncoding,
      versionHistoryForBuffer: () => readyHistory(bufferWithEncoding.baseSha256),
      restoringVersion: () => false,
      setRestoringVersion,
      setSaveError,
      returnToCurrent,
      reloadBuffer,
      refreshScopeMarks,
    });
    await commandsWithUndo.runSelectedVersionRestore(bufferWithEncoding, versionFixture());
    expect(getFileUndoToast("project-with-undo")?.undo).toHaveLength(1);

    vi.mocked(restoreRetainedVersion).mockResolvedValueOnce({
      ok: true,
      label: "Restored main.ts from version history",
    });
    const commandsWithoutUndo = createFileRestoration({
      projectId: () => "project-no-undo",
      client: () => stubClient(),
      sourceSessionId: () => undefined,
      activeBuffer: () => bufferWithEncoding,
      versionHistoryForBuffer: () => readyHistory(bufferWithEncoding.baseSha256),
      restoringVersion: () => false,
      setRestoringVersion,
      setSaveError,
      returnToCurrent,
      reloadBuffer,
      refreshScopeMarks,
    });
    await commandsWithoutUndo.runSelectedVersionRestore(bufferWithEncoding, versionFixture());
    expect(getFileUndoToast("project-no-undo")).toBeNull();
    expect(setSaveError).toHaveBeenCalledWith(null);
    expect(setSaveError).not.toHaveBeenCalledWith(expect.any(String));
    expect(returnToCurrent).toHaveBeenCalledWith(bufferWithEncoding.key);
    expect(reloadBuffer).toHaveBeenCalledWith(bufferWithEncoding.key);
  });
});

describe("restoring lines in an open document", () => {
  const project = "project-1";
  const saved = "first\nsecond\nthird\n";
  const comparisons: [string, string, string][] = [
    ["a changed line", "first\nSECOND\nthird\n", "first\nsecond\nthird\n"],
    ["a removed line", "first\nthird\n", "first\nsecond\nthird\n"],
    ["an added line", "first\nsecond\nadded\nthird\n", "first\nsecond\nthird\n"],
  ];
  const cleanups: (() => Promise<void>)[] = [];
  beforeEach(resetProjectFilesViewTest);
  afterEach(async () => {
    for (const clean of cleanups.splice(0)) await clean();
    resetFilesEditorHostForTests();
  });

  async function open(content: string, readOnly = false, original = saved) {
    const fixture = new DocumentFixture(content, { eol: "crlf", base_eol: "crlf" });
    const client = () => stubClient({ syncEditorDocument: fixture.sync, submitEditorDocumentUpdate: fixture.submit });
    const replica = new DocumentReplica(fixture.snapshot(), client, () => undefined, memoryDocumentOutbox());
    await replica.initialize();
    const buffer = { ...loadedBuffer({ content }), encoding: "utf-8" as const };
    const host = document.createElement("div");
    document.body.append(host);
    const view = new EditorView({ parent: host, state: EditorState.create({ doc: replica.text.toString(),
      extensions: [scopeDiffExtension, replica.extension, EditorState.readOnly.of(readOnly)] }) });
    const place = { projectId: project, key: buffer.key, path: buffer.path, host };
    const { handlers } = beginFilesEditorAttach({ ...place, draft: content });
    completeFilesEditorAttach({ ...place, view, handlers });
    cleanups.push(async () => { view.destroy(); host.remove(); await replica.close(); });
    applyEditorScopeDiff(view, { original });
    const write = vi.fn(async () => ({ sha256: "written", size_bytes: 1 }));
    const { runRestoreLines } = createFileRestoration({
      projectId: () => project, client: () => stubClient({ replaceProjectSource: write }), sourceSessionId: () => undefined,
      activeBuffer: () => buffer, versionHistoryForBuffer: () => readyHistory(buffer.baseSha256), restoringVersion: () => false,
      setRestoringVersion: vi.fn(), setSaveError: vi.fn(), returnToCurrent: vi.fn(), reloadBuffer: vi.fn(),
      refreshScopeMarks: async () => undefined,
    });
    // The change at a line, or the first one.
    const changeAt = (line?: string) => {
      const doc = view.state.doc;
      for (let n = 1; n <= doc.lines; n++) {
        if (line !== undefined && doc.line(n).text !== line) continue;
        view.dispatch({ selection: { anchor: doc.line(n).from } });
        const lines = restorableAtCaret(view);
        if (lines) return lines;
      }
      return undefined;
    };
    const restore = (line?: string) => runRestoreLines(changeAt(line));
    return { fixture, replica, client, view, write, restore, changeAt, runRestoreLines };
  }

  it.each(comparisons)("puts %s back, keeps the rest of the draft and leaves the file alone", async (_name, content, restored) => {
    const { fixture, replica, view, write, restore } = await open(content);
    const typed = "third\nfourth\nfifth\ntyped, not saved\n";
    const from = content.indexOf("third\n");
    view.dispatch({ changes: { from, to: content.length, insert: typed }, userEvent: "input.type" });
    restore();
    const want = restored.replace("third\n", typed);
    expect(view.state.doc.toString()).toBe(want);
    await replica.flush();
    expect(fixture.text.toString()).toBe(want);
    expect(fixture.wire).toMatchObject({ dirty: true, eol: "crlf", base_eol: "crlf", base_content: content });
    expect(write).not.toHaveBeenCalled();
    replica.stepHistory("undo");
    expect(view.state.doc.toString()).toBe(content.slice(0, from) + typed);
  });

  it("restores the last line of a file without a final line end", async () => {
    const { view, write, restore } = await open("typed\nfirst\nLAST", false, "first\nlast");
    restore("LAST");
    expect(view.state.doc.toString()).toBe("typed\nfirst\nlast");
    expect(write).not.toHaveBeenCalled();
  });

  it("reaches another view of the document and keeps what was typed there", async () => {
    const { fixture, replica, client, restore } = await open("first\nSECOND\nthird\n");
    const other = new DocumentReplica(fixture.snapshot(), client, () => undefined, memoryDocumentOutbox());
    cleanups.push(() => other.close());
    await other.initialize();
    other.replaceLocal("first\nSECOND\nthird\ntyped elsewhere\n");
    restore();
    await replica.flush();
    await other.flush();
    other.receive(fixture.snapshot());
    replica.receive(fixture.snapshot());
    const want = "first\nsecond\nthird\ntyped elsewhere\n";
    expect(other.text.toString()).toBe(want);
    expect(replica.text.toString()).toBe(want);
  });

  it("returns to the editor, where the undo key takes the restored lines back", async () => {
    const { view, replica, restore } = await open("first\nSECOND\nthird\n");
    const button = document.body.appendChild(document.createElement("button"));
    button.focus();
    restore();
    button.remove();
    expect(document.activeElement).toBe(view.contentDOM);
    const mac = shortcutPlatform() === "macos";
    document.activeElement!.dispatchEvent(new KeyboardEvent("keydown", {
      key: "z", code: "KeyZ", metaKey: mac, ctrlKey: !mac, bubbles: true, cancelable: true,
    }));
    expect(view.state.doc.toString()).toBe("first\nSECOND\nthird\n");
    expect(replica.text.toString()).toBe("first\nSECOND\nthird\n");
  });

  it.each([
    ["lines arrive above it", (view: EditorView) => view.dispatch({ changes: { from: 0, insert: "agent one\nagent two\n" } })],
    ["the comparison is replaced", (view: EditorView) => applyEditorScopeDiff(view, { original: "third\n" })],
  ])("restores nothing for a change named before %s", async (_name, change) => {
    const { view, write, changeAt, runRestoreLines } = await open("first\nSECOND\nthird\nlast\n");
    const named = changeAt("SECOND");
    expect(named).toBeDefined();
    change(view);
    const left = view.state.doc.toString();
    runRestoreLines(named);
    expect(view.state.doc.toString()).toBe(left);
    expect(write).not.toHaveBeenCalled();
  });

  it("changes nothing in a document that cannot be edited", async () => {
    const { view, write, restore } = await open("first\nSECOND\nthird\n", true);
    restore();
    expect(view.state.doc.toString()).toBe("first\nSECOND\nthird\n");
    expect(write).not.toHaveBeenCalled();
  });
});
