// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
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
import { resetFilesStagePaneForTests, setSidebarScope } from "../review/review-pane.ts";
import { resetScopeResolutionForTests, resolveScope } from "../tree/scope-resolution.ts";
import type { FileVersionHistory } from "./file-version.ts";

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

describe("reverting a file", () => {
  beforeEach(resetProjectFilesViewTest);
  afterEach(() => {
    resetScopeResolutionForTests();
    resetFilesStagePaneForTests();
  });

  function commands(projectId: string, client: LycaonClient) {
    const setSaveError = vi.fn();
    return { setSaveError, ...createFileRestoration({
      projectId: () => projectId,
      client: () => client,
      sourceSessionId: () => undefined,
      activeBuffer: () => loadedBuffer(),
      versionHistoryForBuffer: () => readyHistory(null),
      restoringVersion: () => false,
      setRestoringVersion: vi.fn(),
      setSaveError,
      returnToCurrent: vi.fn(),
      reloadBuffer: vi.fn(),
      refreshScopeMarks: vi.fn(async () => undefined),
    }) };
  }

  it("offers the replaced version as undo, and undoes through it", async () => {
    const response = { file_id: "file-main", root_id: "r1", path: "src/main.ts", state: "content", changed: true };
    const restoreProjectSourceVersion = vi.fn()
      .mockResolvedValueOnce({ ...response, version_id: "version-old", previous_version_id: "version-replaced", sha256: "older-sha" })
      .mockResolvedValueOnce({ ...response, version_id: "version-replaced", previous_version_id: "version-old", sha256: "seen-sha" });
    const buffer = { ...loadedBuffer(), fileId: "file-main" };
    const run = commands("project-with-undo", stubClient({ restoreProjectSourceVersion }));
    await run.runDeletedFileRestore({ ...buffer, baseSha256: "seen-sha" }, "version-old");
    const undo = getFileUndoToast("project-with-undo")?.undo;
    if (!undo) throw new Error("the restore offered no undo");
    await run.runFileUndo(undo);
    expect(restoreProjectSourceVersion).toHaveBeenLastCalledWith("project-with-undo", "version-replaced",
      expect.objectContaining({ base: { state: "content", sha256: "older-sha" } }), undefined);
  });

  it("restores the start of the shown comparison over the shown state", async () => {
    const project = "project-with-change";
    setSidebarScope(project, { kind: "commit" });
    await resolveScope(project, stubClient({
      listProjectSourceWalk: async () => ({
        files: [{
          file_id: "file-main", root_id: "r1", path: "src/main.ts", effects: [], head_match: "differs",
          changed_since_presented: false, unpresented_agent_effects: 0,
          tip: { state: "content", sha256: "seen-sha" }, commit: { op: "write", head: "head-1", status: " M", availability: "available", history_truncated: false },
        }],
        baseline: "commit", git_changes: [], commands: [], turns: [], commit_available: true,
      }),
      listProjectSourceSeen: async () => ({ files: [] }),
    }), null);
    const restoreProjectSourceComparison = vi.fn(async () => ({
      previous_version_id: "version-replaced", file_id: "file-main", root_id: "r1", path: "src/main.ts",
      state: "content", sha256: "head-sha", changed: true,
    }));
    const run = commands(project, stubClient({ restoreProjectSourceComparison }));
    await run.runFileRevert("r1", "src/main.ts");
    expect(run.setSaveError).not.toHaveBeenCalled();
    expect(restoreProjectSourceComparison).toHaveBeenCalledWith(project, expect.objectContaining({
      root_id: "r1", path: "src/main.ts",
      comparison: expect.objectContaining({ kind: "commit", root_id: "r1", path: "src/main.ts", expected_head: "head-1" }),
      base: { state: "content", sha256: "seen-sha" },
    }), undefined);
    expect(getFileUndoToast(project)?.undo.versionId).toBe("version-replaced");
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
