// @vitest-environment jsdom
import { EditorSelection, EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { history, undo } from "@codemirror/commands";
import { search } from "@codemirror/search";
import { beforeEach, describe, expect, it } from "vitest";
import { createCodeMirrorFindProvider } from "./find-provider-codemirror.ts";
import { FIND_MATCH_COUNT_CAP, FIND_SELECT_ALL_CURSOR_CAP } from "./find-provider.ts";

function mountDoc(doc: string): EditorView {
  const parent = document.createElement("div");
  document.body.appendChild(parent);
  return new EditorView({
    state: EditorState.create({
      doc,
      extensions: [search(), history(), EditorState.allowMultipleSelections.of(true)],
    }),
    parent,
  });
}

describe("find-provider-codemirror", () => {
  beforeEach(() => {
    document.body.replaceChildren();
  });

  it("finds an off-viewport match in a 5000-line fixture", () => {
    const lines = Array.from({ length: 5000 }, (_, i) =>
      i === 4799 ? "unique-needle-here" : `line-${i}`,
    );
    const view = mountDoc(lines.join("\n"));
    view.dispatch({ selection: { anchor: 0, head: 0 } });
    const provider = createCodeMirrorFindProvider({ getView: () => view });
    provider.setQuery("unique-needle-here", { caseSensitive: false });
    const count = provider.count();
    expect(count.total).toBe(1);
    expect(count.activeIndex).toBe(0);
    expect(view.state.selection.main.from).toBeGreaterThan(0);
    const line = view.state.doc.lineAt(view.state.selection.main.from);
    expect(line.number).toBe(4800);
    view.destroy();
  });

  it("reports count fixtures: N of M, No results path, and 999+", () => {
    const view = mountDoc(Array(47).fill("hit").join("\n"));
    const provider = createCodeMirrorFindProvider({ getView: () => view });
    provider.setQuery("hit", { caseSensitive: false });
    expect(provider.count().total).toBe(47);
    provider.next();
    provider.next();
    expect(provider.count().activeIndex).toBe(2);

    provider.setQuery("zzz-missing", { caseSensitive: false });
    expect(provider.count().total).toBe(0);

    const huge = mountDoc(Array(12_000).fill("x").join(" "));
    const hugeProvider = createCodeMirrorFindProvider({ getView: () => huge });
    hugeProvider.setQuery("x", { caseSensitive: false });
    const capped = hugeProvider.count();
    expect(capped.capped).toBe(true);
    expect(capped.total).toBe(FIND_MATCH_COUNT_CAP);
    view.destroy();
    huge.destroy();
  });

  it("freezes find-in-selection scope across replaceAll", () => {
    const doc = [
      "alpha outside",
      "keep",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha in",
      "alpha outside-end",
    ].join("\n");
    const view = mountDoc(doc);
    // Select the 10 "alpha in" lines (lines 3–12).
    const from = view.state.doc.line(3).from;
    const to = view.state.doc.line(12).to;
    view.dispatch({ selection: { anchor: from, head: to } });
    const provider = createCodeMirrorFindProvider({ getView: () => view });
    expect(provider.scopeToSelection(true)).toBe(true);
    provider.setQuery("alpha", { caseSensitive: false });
    expect(provider.count().total).toBe(10);
    provider.replaceAll("beta");
    const text = view.state.doc.toString();
    expect(text.startsWith("alpha outside")).toBe(true);
    expect(text.endsWith("alpha outside-end")).toBe(true);
    expect(text).toContain("beta in");
    expect((text.match(/alpha in/g) ?? []).length).toBe(0);
    // The frozen scope contains ten beta matches.
    provider.setQuery("beta", { caseSensitive: false });
    expect(provider.count().total).toBe(10);
    view.destroy();
  });

  it("offers scope for selected lines, not for the line where the selection ends", () => {
    const view = mountDoc("alpha\nalpha\nalpha");
    const provider = createCodeMirrorFindProvider({ getView: () => view });
    provider.setQuery("alpha", { caseSensitive: false });
    // One whole line with its line break.
    view.dispatch({ selection: { anchor: 0, head: 6 } });
    expect(provider.selectionSpansMultipleLines()).toBe(false);
    expect(provider.scopeToSelection(true)).toBe(false);
    expect(provider.count().total).toBe(3);
    // Two whole lines, selected backwards.
    view.dispatch({ selection: { anchor: 12, head: 0 } });
    expect(provider.selectionSpansMultipleLines()).toBe(true);
    expect(provider.scopeToSelection(true)).toBe(true);
    expect(provider.count().total).toBe(2);
    view.destroy();
  });

  it("advances past replacement text that still matches", () => {
    const view = mountDoc("a a");
    const provider = createCodeMirrorFindProvider({ getView: () => view });
    provider.setQuery("a", { caseSensitive: false });
    provider.replaceCurrent("aa");
    expect(view.state.doc.toString()).toBe("aa a");
    expect(view.state.selection.main.from).toBe(3);
    expect(view.state.selection.main.to).toBe(4);
    view.destroy();
  });

  it("refuses replace-all when matching reaches the shared cap", () => {
    const initial = Array(FIND_MATCH_COUNT_CAP + 1).fill("x").join(" ");
    const view = mountDoc(initial);
    const provider = createCodeMirrorFindProvider({ getView: () => view });
    provider.setQuery("x", { caseSensitive: false });

    expect(provider.replaceAll("y")).toEqual({ replaced: 0, capped: true });
    expect(view.state.doc.toString()).toBe(initial);
    view.destroy();
  });

  it("selectAllMatches caps at 1000 cursors", () => {
    const view = mountDoc(Array(1200).fill("m").join(" "));
    const provider = createCodeMirrorFindProvider({ getView: () => view });
    provider.setQuery("m", { caseSensitive: false });
    const result = provider.selectAllMatches();
    expect(result?.cursors).toBe(FIND_SELECT_ALL_CURSOR_CAP);
    expect(result?.capped).toBe(true);
    expect(view.state.selection.ranges.length).toBe(FIND_SELECT_ALL_CURSOR_CAP);
    view.destroy();
  });

  it("maps multiline scope across shrinking, growing, equal-length, full-selection, and empty-deletion replacements", () => {
    // 1. Shrink: second replaceAll must not reach the outside third alpha.
    const shrinkView = mountDoc("alpha\nalpha\nalpha");
    shrinkView.dispatch({ selection: EditorSelection.range(0, 11) });
    const shrink = createCodeMirrorFindProvider({ getView: () => shrinkView });
    expect(shrink.scopeToSelection(true)).toBe(true);
    shrink.setQuery("alpha", { caseSensitive: false });
    expect(shrink.replaceAll("x")).toEqual({ replaced: 2, capped: false });
    expect(shrinkView.state.doc.toString()).toBe("x\nx\nalpha");
    expect(shrink.replaceAll("x")).toEqual({ replaced: 0, capped: false });
    expect(shrinkView.state.doc.toString()).toBe("x\nx\nalpha");
    shrinkView.destroy();

    // 2. Grow: second replaceCurrent still finds the second match inside the original scope and leaves outside untouched.
    const growView = mountDoc("aa\naa\naa");
    growView.dispatch({ selection: EditorSelection.range(0, 5) });
    const grow = createCodeMirrorFindProvider({ getView: () => growView });
    expect(grow.scopeToSelection(true)).toBe(true);
    grow.setQuery("aa", { caseSensitive: false });
    expect(grow.replaceCurrent("LONG_BB")).toBe(true);
    expect(grow.replaceCurrent("LONG_BB")).toBe(true);
    expect(grow.replaceCurrent("LONG_BB")).toBe(false);
    expect(growView.state.doc.toString()).toBe("LONG_BB\nLONG_BB\naa");
    growView.destroy();

    // 3. Equal-length control.
    const equalView = mountDoc("ab\nab\nab");
    equalView.dispatch({ selection: EditorSelection.range(0, 5) });
    const equal = createCodeMirrorFindProvider({ getView: () => equalView });
    expect(equal.scopeToSelection(true)).toBe(true);
    equal.setQuery("ab", { caseSensitive: false });
    expect(equal.replaceAll("cd")).toEqual({ replaced: 2, capped: false });
    expect(equalView.state.doc.toString()).toBe("cd\ncd\nab");
    equalView.destroy();

    // 4. Entire selection replaced.
    const wholeView = mountDoc("alpha\nalpha\nalpha");
    wholeView.dispatch({ selection: EditorSelection.range(0, 11) });
    const whole = createCodeMirrorFindProvider({ getView: () => wholeView });
    expect(whole.scopeToSelection(true)).toBe(true);
    whole.setQuery("alpha\nalpha", { caseSensitive: false });
    expect(whole.replaceAll("Z")).toEqual({ replaced: 1, capped: false });
    expect(wholeView.state.doc.toString()).toBe("Z\nalpha");
    whole.setQuery("alpha", { caseSensitive: false });
    expect(whole.replaceAll("W")).toEqual({ replaced: 0, capped: false });
    expect(wholeView.state.doc.toString()).toBe("Z\nalpha");
    wholeView.destroy();

    // 5. Empty deletion leaves exterior untouched.
    const delView = mountDoc("alpha\nalpha\nalpha");
    delView.dispatch({ selection: EditorSelection.range(0, 11) });
    const del = createCodeMirrorFindProvider({ getView: () => delView });
    expect(del.scopeToSelection(true)).toBe(true);
    del.setQuery("alpha", { caseSensitive: false });
    expect(del.replaceAll("")).toEqual({ replaced: 2, capped: false });
    expect(delView.state.doc.toString()).toBe("\n\nalpha");
    expect(del.replaceAll("W")).toEqual({ replaced: 0, capped: false });
    expect(delView.state.doc.toString()).toBe("\n\nalpha");
    delView.destroy();
  });

  it("fails closed without widening scope on zero-width insertion, external edits, and undo", () => {
    // 1. Zero-width external insertion at boundary invalidates scope rather than widening.
    const zwView = mountDoc("alpha\nalpha\nalpha");
    zwView.dispatch({ selection: EditorSelection.range(0, 11) });
    const zw = createCodeMirrorFindProvider({ getView: () => zwView });
    expect(zw.scopeToSelection(true)).toBe(true);
    zw.setQuery("alpha", { caseSensitive: false });
    zwView.dispatch({ changes: { from: 0, to: 0, insert: "Z" } });
    expect(zw.count().total).toBe(0);
    expect(zw.replaceAll("X")).toEqual({ replaced: 0, capped: false });
    expect(zwView.state.doc.toString()).toBe("Zalpha\nalpha\nalpha");
    zwView.destroy();

    // 2. External edit invalidates scope fail-closed (never widens to outside third alpha).
    const extView = mountDoc("alpha\nalpha\nalpha");
    extView.dispatch({ selection: EditorSelection.range(0, 11) });
    const ext = createCodeMirrorFindProvider({ getView: () => extView });
    expect(ext.scopeToSelection(true)).toBe(true);
    ext.setQuery("alpha", { caseSensitive: false });
    extView.dispatch({ changes: { from: 0, to: 5, insert: "beta" } });
    expect(ext.count().total).toBe(0);
    expect(ext.replaceCurrent("X")).toBe(false);
    expect(ext.replaceAll("X")).toEqual({ replaced: 0, capped: false });
    expect(extView.state.doc.toString()).toBe("beta\nalpha\nalpha");
    extView.destroy();

    // 3. Undo after scoped replacement invalidates scope fail-closed (never widens).
    const undoView = mountDoc("alpha\nalpha\nalpha");
    undoView.dispatch({ selection: EditorSelection.range(0, 11) });
    const undoProv = createCodeMirrorFindProvider({ getView: () => undoView });
    expect(undoProv.scopeToSelection(true)).toBe(true);
    undoProv.setQuery("alpha", { caseSensitive: false });
    expect(undoProv.replaceAll("x")).toEqual({ replaced: 2, capped: false });
    expect(undoView.state.doc.toString()).toBe("x\nx\nalpha");
    expect(undo(undoView)).toBe(true);
    expect(undoView.state.doc.toString()).toBe("alpha\nalpha\nalpha");
    expect(undoProv.count().total).toBe(0);
    expect(undoProv.replaceAll("y")).toEqual({ replaced: 0, capped: false });
    expect(undoView.state.doc.toString()).toBe("alpha\nalpha\nalpha");
    undoView.destroy();
  });
});
