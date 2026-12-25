// @vitest-environment jsdom
import { EditorSelection } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { setLineGutterAttribution } from "../../components/source/annotations/line-gutter.ts";
import { restoreLines } from "../../components/source/diff/restore-lines.ts";
import { applyEditorScopeDiff, setScopeDeletedLines } from "../../components/source/diff/scope-diff.ts";
import { createSourceEditorState } from "../../components/source/editor/codemirror-theme.ts";
import type { FilesEditorScope } from "../components/files-scope.ts";
import { createEditorLineFacts } from "./editor-line-facts.ts";

let view: EditorView | undefined;
let dispose: (() => void) | undefined;

afterEach(() => {
  dispose?.();
  dispose = undefined;
  view?.destroy();
  view = undefined;
  document.body.replaceChildren();
});

describe("editor line facts controller", () => {
  it("toggles on handle click, enters on keyboard activation, and dismisses on editor Escape without collapsing selection", () => {
    const parent = document.body.appendChild(document.createElement("div"));
    view = new EditorView({
      parent,
      state: createSourceEditorState({ surface: "files", doc: "alpha\nbeta\ngamma\n" }),
    });
    setLineGutterAttribution(view, [{
      startLine: 2,
      endLine: 2,
      contributors: [{ sessionId: "s1", turn: 3, ts: "2026-11-11T00:00:00Z", toolCallId: "tc1", effectId: "eff-1" }],
    }]);

    const buffer = { key: "root:main.go", rootId: "root", path: "main.go", dirty: false } as ReturnType<FilesEditorScope["buffer"]>;
    const facts = createRoot(fn => {
      dispose = fn;
      return createEditorLineFacts({
        projectId: () => "proj-1",
        buffer: () => buffer,
        client: () => null,
        currentView: () => view,
        editorView: () => view,
        cursorLine: () => 1,
        findingsScanId: () => "",
        revealInTranscript: () => undefined,
        restoreLines: () => undefined,
      });
    });
    facts.installGutterInteractions(view);

    expect(facts.hideLineFacts()).toBe(false);
    const handle = view.dom.querySelector<HTMLButtonElement>('.files-line-gutter__facts[data-line="2"]')!;
    const cell = handle.closest<HTMLElement>(".cm-gutterElement")!;

    handle.click();
    flush();
    expect(facts.lineFactsCard()).toMatchObject({ line: 2, path: "main.go", enter: false, projectId: "proj-1" });
    expect(handle.getAttribute("aria-expanded")).toBe("true");
    expect(cell.classList.contains("is-open")).toBe(true);

    // Clicking the open handle closes the card.
    handle.click();
    flush();
    expect(facts.lineFactsCard()).toBeNull();
    expect(handle.getAttribute("aria-expanded")).toBe("false");
    expect(cell.classList.contains("is-open")).toBe(false);

    handle.focus();
    handle.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    flush();
    expect(facts.lineFactsCard()).toMatchObject({ line: 2, enter: true });
    facts.returnLineFactsFocus();
    flush();
    expect(facts.lineFactsCard()).toBeNull();
    expect(document.activeElement).toBe(handle);

    view.dispatch({ selection: EditorSelection.range(0, 4) });
    view.contentDOM.focus();
    handle.click();
    flush();
    expect(facts.lineFactsCard()).not.toBeNull();

    view.contentDOM.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
    flush();
    expect(facts.lineFactsCard()).toBeNull();
    expect(view.state.selection.main.from).toBe(0);
    expect(view.state.selection.main.to).toBe(4);
  });

  it("restores the removed lines its card shows, and closes the card when the document moves on", async () => {
    const parent = document.body.appendChild(document.createElement("div"));
    view = new EditorView({
      parent,
      state: createSourceEditorState({ surface: "files", doc: "first\nthird\nFOURTH\n" }),
    });
    applyEditorScopeDiff(view, { original: "first\nsecond\nthird\nfourth\n" });
    setScopeDeletedLines(view, "folded");
    const shown = view;
    const buffer = { key: "root:main.go", rootId: "root", path: "main.go", dirty: false } as ReturnType<FilesEditorScope["buffer"]>;
    const facts = createRoot(fn => {
      dispose = fn;
      return createEditorLineFacts({
        projectId: () => "proj-1", buffer: () => buffer, client: () => null, currentView: () => shown, editorView: () => shown,
        cursorLine: () => 1, findingsScanId: () => "", revealInTranscript: () => undefined,
        restoreLines: () => (lines) => restoreLines(shown, lines),
      });
    });
    facts.installGutterInteractions(shown);
    const openCard = () => {
      shown.dom.querySelector<HTMLElement>(".files-line-gutter__cut")!.dispatchEvent(new FocusEvent("focusin", { bubbles: true }));
      flush();
      expect(facts.removedPreview()?.preview.fromLine).toBe(2);
    };

    openCard();
    shown.dispatch({ changes: { from: 0, insert: "agent\n" } });
    await Promise.resolve();
    flush();
    expect(facts.removedPreview()).toBeNull();
    facts.restoreRemoved();
    expect(shown.state.doc.toString()).toBe("agent\nfirst\nthird\nFOURTH\n");

    openCard();
    facts.restoreRemoved();
    expect(shown.state.doc.toString()).toBe("agent\nfirst\nsecond\nthird\nFOURTH\n");
    expect(document.activeElement).toBe(shown.contentDOM);
  });
});
