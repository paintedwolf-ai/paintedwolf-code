// @vitest-environment jsdom
import { Compartment, EditorSelection, EditorState, Text } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { history, undo } from "@codemirror/commands";
import { indentUnit } from "@codemirror/language";
import { afterEach, describe, expect, it, vi } from "vitest";
import { joinLines, toLowerCase, toUpperCase } from "./editor-commands.ts";
import { convertIndentationCommand } from "./indent-convert.ts";
import { tabSizeForIndent } from "./indent-detect.ts";
import { saveHygieneChanges } from "./save-hygiene.ts";
import { indentGuides } from "./indent-guides.ts";
import { languageLabelForDetectedLanguage, languageLabelForPath } from "./codemirror-lang.ts";
import { keepPositionInView, preserveScrollAnchor, restoreScrollAnchor } from "./editor-settled-scroll.ts";
import { effectiveIndent } from "../../../files/editor/files-editor-display.ts";
import { loadFormatSettingsForBuffer, refreshOpenFormatSettings } from "./format-settings-load.ts";
import { resetFormatConfigNamesForTests } from "./format-settings.ts";
import { applyFilesBufferLoad } from "../../../files/documents/project-files-buffer-io.ts";
import { closeFilesBuffer, openFilesBuffer, resetProjectFilesForTests } from "../../../files/documents/project-files-buffer-lifecycle.ts";
import { projectFilesState } from "../../../files/documents/files-buffer-state.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import type { FormatSettings, SourceFormatSettings } from "../../../api/types.ts";

function runCmd(
  state: EditorState,
  cmd: (target: { state: EditorState; dispatch: (tr: ReturnType<EditorState["update"]>) => void }) => boolean,
): { applied: boolean; state: EditorState } {
  let next = state;
  const applied = cmd({
    state,
    dispatch: (tr) => {
      next = tr.state;
    },
  });
  return { applied, state: next };
}

describe("CodeMirror editing, indentation, and save hygiene", () => {
  it("joins trailing empty lines without invalid selection and preserves interior whitespace", () => {
    const trailingEmpty = EditorState.create({
      doc: "one\n",
      selection: EditorSelection.cursor(0),
      extensions: [history()],
    });
    const res = runCmd(trailingEmpty, joinLines);
    expect(res.applied).toBe(true);
    expect(res.state.doc.toString()).toBe("one");
    expect(res.state.selection.main.head).toBe(3);

    const undone = runCmd(res.state, undo);
    expect(undone.state.doc.toString()).toBe("one\n");

    const interior = EditorState.create({
      doc: "  const s = \"a   b\";  \n    next();\n",
      selection: EditorSelection.cursor(2),
    });
    const joined = runCmd(interior, joinLines);
    expect(joined.state.doc.toString()).toBe("  const s = \"a   b\"; next();\n");
    expect(joined.state.selection.main.head).toBe(21);
  });

  it("joins overlapping line selections as a full union, handles same-line whitespace shrink, and undoes cleanly", () => {
    // Disjoint character ranges on lines 1->2 and 2->3 share line 2: full union 1..3 must join.
    const overlapping = EditorState.create({
      doc: "alpha\nbeta gamma\ndelta",
      selection: EditorSelection.create(
        [
          EditorSelection.range(0, 10), // line 1 -> line 2 ("alpha\nbeta")
          EditorSelection.range(11, 22), // line 2 -> line 3 ("gamma\ndelta")
        ],
        1,
      ),
      extensions: [EditorState.allowMultipleSelections.of(true), history()],
    });
    const merged = runCmd(overlapping, joinLines);
    expect(merged.applied).toBe(true);
    expect(merged.state.doc.toString()).toBe("alpha beta gamma delta");
    expect(merged.state.selection.mainIndex).toBe(0);
    expect(merged.state.selection.main.head).toBe(6);
    expect(runCmd(merged.state, undo).state.doc.toString()).toBe("alpha\nbeta gamma\ndelta");

    // Two cursors on the same line with trailing whitespace shrink + a final-line cursor
    const sameLineShrink = EditorState.create({
      doc: "foo    \n   bar\nend",
      selection: EditorSelection.create(
        [
          EditorSelection.cursor(1),
          EditorSelection.cursor(6), // inside trailing whitespace that shrinks
          EditorSelection.cursor(17), // on final line (cannot join, must map cleanly)
        ],
        2,
      ),
      extensions: [EditorState.allowMultipleSelections.of(true), history()],
    });
    const shrunk = runCmd(sameLineShrink, joinLines);
    expect(shrunk.applied).toBe(true);
    expect(shrunk.state.doc.toString()).toBe("foo bar\nend");
    expect(shrunk.state.selection.ranges).toHaveLength(2);
    expect(shrunk.state.selection.mainIndex).toBe(1);
    expect(shrunk.state.selection.ranges[0]!.head).toBe(4);
    expect(shrunk.state.selection.ranges[1]!.head).toBe(10);
    expect(runCmd(shrunk.state, undo).state.doc.toString()).toBe("foo    \n   bar\nend");
  });

  it("shifts untouched cursors and preserves direction and primary index across Unicode case expansion", () => {
    const state = EditorState.create({
      doc: "ß   abc",
      selection: EditorSelection.create(
        [
          EditorSelection.range(1, 0), // backward selection on ß
          EditorSelection.cursor(2), // untouched cursor immediately after space
          EditorSelection.cursor(3), // untouched cursor further right
        ],
        0,
      ),
      extensions: [EditorState.allowMultipleSelections.of(true), history()],
    });

    const upper = runCmd(state, toUpperCase);
    expect(upper.applied).toBe(true);
    expect(upper.state.doc.toString()).toBe("SS   abc");
    expect(upper.state.selection.mainIndex).toBe(0);
    expect(upper.state.selection.ranges).toHaveLength(3);
    // Direction preserved (backward: anchor=2, head=0)
    expect(upper.state.selection.ranges[0]).toMatchObject({ anchor: 2, head: 0 });
    // Both untouched cursors shifted by +1 without collapsing
    expect(upper.state.selection.ranges[1]).toMatchObject({ anchor: 3, head: 3 });
    expect(upper.state.selection.ranges[2]).toMatchObject({ anchor: 4, head: 4 });

    // Mixed case lowercase preserves untouched cursor shift and undo restores original
    const undone = runCmd(upper.state, undo);
    expect(undone.state.doc.toString()).toBe("ß   abc");

    const lowerState = EditorState.create({
      doc: "İ   x",
      selection: EditorSelection.create(
        [EditorSelection.range(0, 1), EditorSelection.cursor(3)],
        1,
      ),
      extensions: [EditorState.allowMultipleSelections.of(true)],
    });
    const lower = runCmd(lowerState, toLowerCase);
    expect(lower.state.selection.mainIndex).toBe(1);
    const delta = "İ".toLowerCase().length - 1;
    expect(lower.state.selection.ranges[1]!.head).toBe(3 + delta);
  });

  it("maps shortening selections, preserves direction/primary/multi-range same line, and respects tab stops vs indent unit", () => {
    // Reversed selection on shortening indent conversion + undo
    const reversed = EditorState.create({
      doc: "    x",
      selection: EditorSelection.range(5, 0),
      extensions: [history()],
    });
    const toTabs = runCmd(reversed, convertIndentationCommand({ style: "tabs", width: 4 }, 4));
    expect(toTabs.applied).toBe(true);
    expect(toTabs.state.doc.toString()).toBe("\tx");
    expect(toTabs.state.selection.main).toMatchObject({ anchor: 2, head: 0 });
    expect(runCmd(toTabs.state, undo).state.doc.toString()).toBe("    x");

    // Multi-range on the same line does not produce overlapping changes and preserves primary
    const multiSameLine = EditorState.create({
      doc: "    alpha beta",
      selection: EditorSelection.create(
        [EditorSelection.range(4, 9), EditorSelection.range(14, 10)],
        1,
      ),
      extensions: [EditorState.allowMultipleSelections.of(true)],
    });
    const multiRes = runCmd(multiSameLine, convertIndentationCommand({ style: "tabs", width: 4 }, 4));
    expect(multiRes.state.doc.toString()).toBe("\talpha beta");
    expect(multiRes.state.selection.mainIndex).toBe(1);
    expect(multiRes.state.selection.ranges[0]).toMatchObject({ anchor: 1, head: 6 });
    expect(multiRes.state.selection.ranges[1]).toMatchObject({ anchor: 11, head: 7 });

    // Mixed prefix: tab stops (tabWidth=8) vs indent unit (indentSize=4)
    const buf = {
      editorConfig: { indentStyle: "tabs" as const, indentSize: 4, tabWidth: 8 },
    } as Parameters<typeof effectiveIndent>[0];
    const indent = effectiveIndent(buf);
    const tabWidth = tabSizeForIndent(indent);
    expect(indent).toEqual({ style: "tabs", width: 4, tabWidth: 8 });
    expect(tabWidth).toBe(8);

    const mixedState = EditorState.create({ doc: "  \tx" });
    const mixedToSpaces = runCmd(mixedState, convertIndentationCommand({ style: "spaces", width: 4 }, tabWidth));
    expect(mixedToSpaces.state.doc.toString()).toBe("        x");
    const mixedToTabs = runCmd(mixedState, convertIndentationCommand({ style: "tabs", width: 4 }, tabWidth));
    expect(mixedToTabs.state.doc.toString()).toBe("\t\tx");
  });

  it("applies save hygiene idempotently across whitespace-only files, trailing blank runs, newline modes, and EOLs", () => {
    const applyHygiene = (doc: Text, eol: "lf" | "crlf", props: Parameters<typeof saveHygieneChanges>[2]) => {
      const first = saveHygieneChanges(doc, eol, props);
      const after1 = EditorState.create({ doc }).update({ changes: first.changes }).state.doc;
      const second = saveHygieneChanges(after1, first.eol, props);
      const after2 = EditorState.create({ doc: after1 }).update({ changes: second.changes }).state.doc;
      return { after1: after1.toString(), after2: after2.toString(), secondChanges: second.changes, eol: first.eol };
    };

    // Trailing whitespace-only lines + insertFinalNewline=false
    const r1 = applyHygiene(Text.of(["x  ", "  ", "   "]), "crlf", {
      trimTrailingWhitespace: true,
      insertFinalNewline: false,
    });
    expect(r1.after1).toBe("x");
    expect(r1.after2).toBe("x");
    expect(r1.secondChanges).toEqual([]);
    expect(r1.eol).toBe("crlf");

    // Whitespace-only file + insertFinalNewline=false
    const r2 = applyHygiene(Text.of(["   ", "  "]), "lf", {
      trimTrailingWhitespace: true,
      insertFinalNewline: false,
    });
    expect(r2.after1).toBe("");
    expect(r2.after2).toBe("");
    expect(r2.secondChanges).toEqual([]);

    // insertFinalNewline=true preserves single trailing newline idempotently
    const r3 = applyHygiene(Text.of(["x  ", "  "]), "lf", {
      trimTrailingWhitespace: true,
      insertFinalNewline: true,
      endOfLine: "crlf",
    });
    expect(r3.after1).toBe("x\n");
    expect(r3.after2).toBe("x\n");
    expect(r3.secondChanges).toEqual([]);
    expect(r3.eol).toBe("crlf");

    // insertFinalNewline unset trims only without changing trailing newlines
    const r4 = applyHygiene(Text.of(["x  ", "  "]), "lf", {
      trimTrailingWhitespace: true,
    });
    expect(r4.after1).toBe("x\n");
    expect(r4.after2).toBe("x\n");
    expect(r4.secondChanges).toEqual([]);
  });
});

describe("CodeMirror lifecycle and language lookup", () => {
  const views: EditorView[] = [];
  afterEach(() => {
    // The editor's own listeners predate a test's spies, so it is destroyed without them.
    vi.restoreAllMocks();
    while (views.length) {
      const v = views.pop()!;
      v.destroy();
      v.dom.remove();
    }
    resetProjectFilesForTests();
    resetFormatConfigNamesForTests();
  });

  it("rebuilds indentGuides on stationary indentUnit and tabSize compartment reconfigures", () => {
    const unitComp = new Compartment();
    const tabComp = new Compartment();
    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({
      parent: host,
      state: EditorState.create({
        doc: "        x\n",
        extensions: [unitComp.of(indentUnit.of("    ")), tabComp.of(EditorState.tabSize.of(4)), indentGuides],
      }),
    });
    views.push(view);

    const guideOffsets = () => {
      const plugin = view.plugin(indentGuides);
      const offsets: number[] = [];
      plugin?.decorations.between(0, view.state.doc.length, (from) => { offsets.push(from); });
      return offsets;
    };

    expect(guideOffsets()).toEqual([4]);
    view.dispatch({ effects: unitComp.reconfigure(indentUnit.of("  ")) });
    expect(guideOffsets()).toEqual([2, 4, 6]);
    view.dispatch({ effects: unitComp.reconfigure(indentUnit.of("    ")) });
    expect(guideOffsets()).toEqual([4]);
  });

  it("cleans up scrollDOM listeners on supersede/disposal and clears heldAnchor on explicit navigation", () => {
    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({
      parent: host,
      state: EditorState.create({ doc: "a\nb\nc\nd\n" }),
    });
    views.push(view);

    const captureOf = (options?: boolean | EventListenerOptions): boolean =>
      typeof options === "boolean" ? options : Boolean(options?.capture);
    const active = new Map<string, Set<EventListenerOrEventListenerObject>>();
    const addedBatches: Array<Array<{ key: string; listener: EventListenerOrEventListenerObject }>> = [];
    let currentBatch: Array<{ key: string; listener: EventListenerOrEventListenerObject }> = [];
    const origAdd = view.scrollDOM.addEventListener.bind(view.scrollDOM);
    const origRemove = view.scrollDOM.removeEventListener.bind(view.scrollDOM);
    vi.spyOn(view.scrollDOM, "addEventListener").mockImplementation((type, listener, options) => {
      if (listener) {
        const key = `${type}:${captureOf(options)}`;
        let set = active.get(key);
        if (!set) {
          set = new Set();
          active.set(key, set);
        }
        set.add(listener);
        currentBatch.push({ key, listener });
      }
      return origAdd(type, listener, options);
    });
    vi.spyOn(view.scrollDOM, "removeEventListener").mockImplementation((type, listener, options) => {
      if (listener) {
        const key = `${type}:${captureOf(options)}`;
        const set = active.get(key);
        expect(set?.has(listener), `removing unregistered listener for ${key}`).toBe(true);
        set!.delete(listener);
        if (set!.size === 0) active.delete(key);
      }
      return origRemove(type, listener, options);
    });
    const remainingEntries = () =>
      [...active.entries()]
        .flatMap(([key, listeners]) => [...listeners].map((listener) => ({ key, listener })))
        .sort((a, b) => a.key.localeCompare(b.key));
    const expectedKeys = ["keydown:true", "pointerdown:true", "touchstart:true", "wheel:true"];

    // Superseding restores immediately remove the prior listener identities and retain only the active ones
    currentBatch = [];
    restoreScrollAnchor(view, { pos: 0, offset: 0, left: 0 });
    addedBatches.push(currentBatch);
    expect(remainingEntries().map((e) => e.key)).toEqual(expectedKeys);
    expect(remainingEntries()).toEqual(
      [...addedBatches[0]!].sort((a, b) => a.key.localeCompare(b.key)),
    );

    currentBatch = [];
    restoreScrollAnchor(view, { pos: 2, offset: 0, left: 0 });
    addedBatches.push(currentBatch);
    expect(remainingEntries()).toEqual(
      [...addedBatches[1]!].sort((a, b) => a.key.localeCompare(b.key)),
    );
    expect(addedBatches[1]![0]!.listener).not.toBe(addedBatches[0]![0]!.listener);

    currentBatch = [];
    const releaseLast = restoreScrollAnchor(view, { pos: 4, offset: 0, left: 0 });
    addedBatches.push(currentBatch);
    expect(remainingEntries()).toEqual(
      [...addedBatches[2]!].sort((a, b) => a.key.localeCompare(b.key)),
    );
    expect(addedBatches[2]![0]!.listener).not.toBe(addedBatches[1]![0]!.listener);

    releaseLast();
    expect(remainingEntries()).toEqual([]);

    // Explicit navigation (keepPositionInView) clears prior reflow heldAnchor
    restoreScrollAnchor(view, { pos: 0, offset: 10, left: 0 });
    keepPositionInView(view, () => 6);
    const scrollEffects: unknown[] = [];
    const origDispatch = view.dispatch.bind(view);
    vi.spyOn(view, "dispatch").mockImplementation((spec) => {
      if (spec && typeof spec === "object" && "effects" in spec && spec.effects) {
        scrollEffects.push(spec.effects);
      }
      return origDispatch(spec);
    });
    // Disconnected / zero-height jsdom port returns null from captureScrollAnchor,
    // so if stale heldAnchor(pos 0) was cleared, no stale pos-0 scroll effect is dispatched.
    preserveScrollAnchor(view, () => {});
    expect(scrollEffects).toHaveLength(0);
  });

  it("prevents ABA stale overwrite across A->B->C refreshes and preserves independent buffer loads", async () => {
    const projectId = "proj-format-order";
    const rootId = "root-1";
    const keyA = openFilesBuffer(projectId, { rootId, rootLabel: "repo", path: "src/a.ts", intent: "permanent" });
    const keyB = openFilesBuffer(projectId, { rootId, rootLabel: "repo", path: "src/b.ts", intent: "permanent" });
    for (const [key, path] of [[keyA, "src/a.ts"], [keyB, "src/b.ts"]] as const) {
      applyFilesBufferLoad(projectId, key, {
        file_id: "", version_id: "", workspace_id: "workspace-1", workspace_kind: "project", path,
        content: "const x = 1;\n", sha256: path, encoding: "utf-8", writable: true,
        over_limit: false, binary: false, size_bytes: 13,
      });
    }

    const mkResp = (path: string, indentSize: number): SourceFormatSettings => ({
      path,
      root_id: rootId,
      config_names: [".editorconfig"],
      sources: [{ tool: "editorconfig", configs: [".editorconfig"], settings: { indent_style: "space", indent_size: indentSize } as FormatSettings }],
    });

    const pending: Array<{ path: string; resolve: (v: SourceFormatSettings) => void }> = [];
    const client = stubClient({
      getProjectSourceFormatSettings: vi.fn((_p, path) => new Promise<SourceFormatSettings>((resolve) => {
        pending.push({ path, resolve });
      })),
    });

    const reqA = refreshOpenFormatSettings({ client, projectId, rootId });
    const reqB = refreshOpenFormatSettings({ client, projectId, rootId });
    await vi.waitFor(() => expect(pending.length).toBe(2));

    // Finish B completely (both a.ts and b.ts)
    pending[1]!.resolve(mkResp("src/a.ts", 2));
    await vi.waitFor(() => expect(pending.length).toBe(3));
    pending[2]!.resolve(mkResp("src/b.ts", 2));
    await reqB;
    expect(projectFilesState(projectId).byKey[keyA]?.editorConfig?.indentSize).toBe(2);
    expect(projectFilesState(projectId).byKey[keyB]?.editorConfig?.indentSize).toBe(2);

    // Start C after B settled
    const reqC = refreshOpenFormatSettings({ client, projectId, rootId });
    await vi.waitFor(() => expect(pending.length).toBe(4));

    // Stale A resolves now -> must NOT overwrite B or invalidate C
    pending[0]!.resolve(mkResp("src/a.ts", 8));
    await reqA;
    expect(projectFilesState(projectId).byKey[keyA]?.editorConfig?.indentSize).toBe(2);

    // Fresh C completes -> newest legitimate settings (4) win for both buffers
    pending[3]!.resolve(mkResp("src/a.ts", 4));
    await vi.waitFor(() => expect(pending.length).toBe(5));
    pending[4]!.resolve(mkResp("src/b.ts", 4));
    await reqC;
    expect(projectFilesState(projectId).byKey[keyA]?.editorConfig?.indentSize).toBe(4);
    expect(projectFilesState(projectId).byKey[keyB]?.editorConfig?.indentSize).toBe(4);

    // Independent single-buffer load on keyB does not disturb keyA, and out-of-order single loads respect latest
    const bufB = projectFilesState(projectId).byKey[keyB]!;
    const slowLoad = loadFormatSettingsForBuffer({ client, projectId, key: keyB, buffer: bufB });
    const fastLoad = loadFormatSettingsForBuffer({ client, projectId, key: keyB, buffer: bufB });
    await vi.waitFor(() => expect(pending.length).toBe(7));
    pending[6]!.resolve(mkResp("src/b.ts", 6));
    await fastLoad;
    pending[5]!.resolve(mkResp("src/b.ts", 8));
    await slowLoad;
    expect(projectFilesState(projectId).byKey[keyB]?.editorConfig?.indentSize).toBe(6);
    expect(projectFilesState(projectId).byKey[keyA]?.editorConfig?.indentSize).toBe(4);
  });

  it("prevents a resumed root refresh from clobbering a newer direct load on a later buffer and protects replaced keys", async () => {
    const projectId = "proj-format-ownership";
    const rootId = "root-1";
    const key1 = openFilesBuffer(projectId, { rootId, rootLabel: "repo", path: "src/first.ts", intent: "permanent" });
    const key2 = openFilesBuffer(projectId, { rootId, rootLabel: "repo", path: "src/second.ts", intent: "permanent" });
    for (const [key, path] of [[key1, "src/first.ts"], [key2, "src/second.ts"]] as const) {
      applyFilesBufferLoad(projectId, key, {
        file_id: "", version_id: "", workspace_id: "workspace-1", workspace_kind: "project", path,
        content: "export const v = 1;\n", sha256: path, encoding: "utf-8", writable: true,
        over_limit: false, binary: false, size_bytes: 20,
      });
    }

    const mkResp = (path: string, indentSize: number): SourceFormatSettings => ({
      path,
      root_id: rootId,
      config_names: [".editorconfig"],
      sources: [{ tool: "editorconfig", configs: [".editorconfig"], settings: { indent_style: "space", indent_size: indentSize } as FormatSettings }],
    });

    const pending: Array<{ path: string; resolve: (v: SourceFormatSettings) => void }> = [];
    const client = stubClient({
      getProjectSourceFormatSettings: vi.fn((_p, path) => new Promise<SourceFormatSettings>((resolve) => {
        pending.push({ path, resolve });
      })),
    });

    // Start a root refresh: buffer 1 is delayed in flight.
    const refresh = refreshOpenFormatSettings({ client, projectId, rootId });
    await vi.waitFor(() => expect(pending.length).toBe(1));
    expect(pending[0]!.path).toBe("src/first.ts");

    // While buffer 1 is still awaiting, a newer direct load runs and completes for buffer 2.
    const buf2 = projectFilesState(projectId).byKey[key2]!;
    const direct2 = loadFormatSettingsForBuffer({ client, projectId, key: key2, buffer: buf2 });
    await vi.waitFor(() => expect(pending.length).toBe(2));
    expect(pending[1]!.path).toBe("src/second.ts");
    pending[1]!.resolve(mkResp("src/second.ts", 2));
    await direct2;
    expect(projectFilesState(projectId).byKey[key2]?.editorConfig?.indentSize).toBe(2);

    // Now the old refresh finishes buffer 1 and resumes — it must NOT re-fetch or overwrite buffer 2.
    pending[0]!.resolve(mkResp("src/first.ts", 8));
    await refresh;
    expect(pending.length).toBe(2);
    expect(projectFilesState(projectId).byKey[key1]?.editorConfig?.indentSize).toBe(8);
    expect(projectFilesState(projectId).byKey[key2]?.editorConfig?.indentSize).toBe(2);

    // Replacement at the same key (close + reopen in a new workspace) blocks an in-flight load from writing stale settings.
    const buf1 = projectFilesState(projectId).byKey[key1]!;
    const inFlight = loadFormatSettingsForBuffer({ client, projectId, key: key1, buffer: buf1 });
    await vi.waitFor(() => expect(pending.length).toBe(3));
    await closeFilesBuffer(projectId, key1);
    const reopenedKey = openFilesBuffer(projectId, {
      rootId,
      rootLabel: "repo",
      path: "src/first.ts",
      intent: "permanent",
    });
    expect(reopenedKey).toBe(key1);
    applyFilesBufferLoad(projectId, key1, {
      file_id: "", version_id: "", workspace_id: "workspace-2", workspace_kind: "project", path: "src/first.ts",
      content: "export const v = 2;\n", sha256: "src/first.ts#ws2", encoding: "utf-8", writable: true,
      over_limit: false, binary: false, size_bytes: 20,
    });
    pending[2]!.resolve(mkResp("src/first.ts", 6));
    await inFlight;
    expect(projectFilesState(projectId).byKey[key1]?.editorConfig).toBeUndefined();
  });

  it("guards BASENAMES and DETECTED_LANGUAGE_TO_LABEL against inherited Object.prototype names", () => {
    expect(languageLabelForPath("LICENSE")).toBe("text");
    expect(languageLabelForPath("Dockerfile")).toBe("Dockerfile");
    expect(languageLabelForPath("constructor")).toBe("text");
    expect(languageLabelForPath("toString")).toBe("text");
    expect(languageLabelForDetectedLanguage("constructor", "plain")).toBe("Constructor");
    expect(languageLabelForDetectedLanguage("typescript", "plain")).toBe("TypeScript");
  });
});
