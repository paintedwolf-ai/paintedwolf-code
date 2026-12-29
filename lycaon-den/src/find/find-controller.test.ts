// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { EditorSelection, EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { search } from "@codemirror/search";
import {
  closeFind,
  editorCommandBarPlacement,
  findController,
  findEverywhereSeed,
  findNext,
  findPrev,
  findSupportsReplacement,
  isChatScopedFindable,
  openFind,
  replaceAllFindMatches,
  replaceCurrentFindMatch,
  selectAllFindMatches,
  setFindReplaceOpen,
  setFindReplacement,
  setFindScopeToSelection,
  toggleFind,
  toggleFindReplace,
  registerFindableView,
  resetFindControllerForTests,
  setFindCaseSensitive,
  setFindQuery,
  setPrimaryFindableView,
  unregisterFindableView,
} from "./find-controller.ts";
import { registerFindRevealHost } from "./find-reveal.ts";
import { FIND_MARK_ATTR } from "./find-match.ts";

afterEach(() => {
  resetFindControllerForTests();
  document.body.replaceChildren();
});

describe("FindController", () => {
  it("registers a view, opens, matches, wraps next/prev, and closes", () => {
    const root = document.createElement("div");
    root.textContent = "alpha beta alpha";
    document.body.appendChild(root);
    const scroll = vi.fn();
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: scroll,
    });
    setPrimaryFindableView("stub");

    openFind();
    expect(findController.isOpen()).toBe(true);
    setFindQuery("alpha");
    expect(findController.matches()).toHaveLength(2);
    expect(findController.activeIndex()).toBe(0);
    expect(root.querySelectorAll(`span[${FIND_MARK_ATTR}="1"]`)).toHaveLength(2);
    expect(scroll).toHaveBeenCalled();

    findNext();
    expect(findController.activeIndex()).toBe(1);
    findNext();
    expect(findController.activeIndex()).toBe(0);
    findPrev();
    expect(findController.activeIndex()).toBe(1);

    closeFind();
    expect(findController.isOpen()).toBe(false);
    expect(root.querySelectorAll(`span[${FIND_MARK_ATTR}="1"]`)).toHaveLength(0);
  });

  it("empty query clears highlights", () => {
    const root = document.createElement("div");
    root.textContent = "needle";
    document.body.appendChild(root);
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    openFind();
    setFindQuery("needle");
    expect(findController.matches()).toHaveLength(1);
    setFindQuery("");
    expect(findController.matches()).toHaveLength(0);
    expect(root.querySelectorAll(`span[${FIND_MARK_ATTR}="1"]`)).toHaveLength(0);
  });

  it("case-sensitive toggle recomputes", () => {
    const root = document.createElement("div");
    root.textContent = "Foo foo";
    document.body.appendChild(root);
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    openFind();
    setFindQuery("foo");
    expect(findController.matches()).toHaveLength(2);
    setFindCaseSensitive(true);
    expect(findController.matches()).toHaveLength(1);
  });

  it("findNext updates active index without clearing the overlay", () => {
    const root = document.createElement("div");
    root.textContent = "alpha beta alpha";
    document.body.appendChild(root);
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    openFind();
    setFindQuery("alpha");
    expect(root.querySelector(`[data-den-find-overlay]`)).toBeTruthy();
    const overlayBefore = root.querySelector(`[data-den-find-overlay]`);
    findNext();
    expect(findController.activeIndex()).toBe(1);
    // Navigation updates the existing overlay.
    expect(root.querySelector(`[data-den-find-overlay]`)).toBe(overlayBefore);
  });

  it("findEverywhereSeed returns trimmed query", () => {
    setFindQuery("  seed  ");
    expect(findEverywhereSeed()).toBe("seed");
  });

  it("openFind is a no-op without a registered findable view", () => {
    openFind();
    expect(findController.isOpen()).toBe(false);
  });

  it("does not choose an arbitrary registered surface without focus or a primary", () => {
    const root = document.createElement("div");
    root.textContent = "needle";
    document.body.appendChild(root);
    registerFindableView({
      id: "background-surface",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });

    openFind();

    expect(findController.isOpen()).toBe(false);
  });

  it("keeps a newer view when a stale registration unregisters the same id", () => {
    const first = document.createElement("div");
    first.textContent = "first";
    const second = document.createElement("div");
    second.textContent = "second needle";
    document.body.append(first, second);
    const releaseFirst = registerFindableView({
      id: "shared",
      rootEl: () => first,
      scrollMatchIntoView: () => {},
    });
    const releaseSecond = registerFindableView({
      id: "shared",
      rootEl: () => second,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("shared");

    releaseFirst();
    openFind();
    setFindQuery("needle");

    expect(findController.matches()).toHaveLength(1);
    releaseSecond();
  });

  it("clears overlays from the departing active root", () => {
    const root = document.createElement("div");
    root.textContent = "needle";
    document.body.appendChild(root);
    registerFindableView({
      id: "departing",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("departing");
    openFind();
    setFindQuery("needle");
    expect(root.querySelector(`[${FIND_MARK_ATTR}]`)).toBeTruthy();

    unregisterFindableView("departing");

    expect(root.querySelector(`[${FIND_MARK_ATTR}]`)).toBeNull();
  });

  it("toggleFind closes when already open", () => {
    const root = document.createElement("div");
    root.textContent = "needle";
    document.body.appendChild(root);
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    toggleFind();
    expect(findController.isOpen()).toBe(true);
    toggleFind();
    expect(findController.isOpen()).toBe(false);
  });

  it("counts collapsed matches, expands on next, restores on close", () => {
    const root = document.createElement("div");
    const details = document.createElement("details");
    details.open = false;
    const body = document.createElement("p");
    body.textContent = "hidden-needle visible";
    details.appendChild(body);
    root.appendChild(details);
    document.body.appendChild(root);

    let collapsed = true;
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    registerFindRevealHost({
      id: "reveal-1",
      hostEl: () => details,
      isCollapsed: () => collapsed,
      revealForFind: () => {
        collapsed = false;
        details.open = true;
        return () => {
          collapsed = true;
          details.open = false;
        };
      },
    });

    openFind();
    setFindQuery("needle");
    expect(findController.matches().length).toBeGreaterThanOrEqual(1);
    expect(findController.collapsedCount()).toBeGreaterThanOrEqual(1);
    expect(details.open).toBe(false);

    findNext();
    expect(details.open).toBe(true);
    expect(findController.collapsedCount()).toBe(0);

    closeFind();
    expect(details.open).toBe(false);
  });

  it("drills nested collapsed hosts outermost-first then restores both", () => {
    const root = document.createElement("div");
    const outer = document.createElement("details");
    outer.open = false;
    const inner = document.createElement("details");
    inner.open = false;
    const body = document.createElement("p");
    body.textContent = "nested-needle";
    inner.appendChild(body);
    outer.appendChild(inner);
    root.appendChild(outer);
    document.body.appendChild(root);

    let outerCollapsed = true;
    let innerCollapsed = true;
    const expandOrder: string[] = [];
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    registerFindRevealHost({
      id: "outer",
      hostEl: () => outer,
      isCollapsed: () => outerCollapsed,
      revealForFind: () => {
        expandOrder.push("outer");
        outerCollapsed = false;
        outer.open = true;
        return () => {
          outerCollapsed = true;
          outer.open = false;
        };
      },
    });
    registerFindRevealHost({
      id: "inner",
      hostEl: () => inner,
      isCollapsed: () => innerCollapsed,
      revealForFind: () => {
        expandOrder.push("inner");
        innerCollapsed = false;
        inner.open = true;
        return () => {
          innerCollapsed = true;
          inner.open = false;
        };
      },
    });

    openFind();
    setFindQuery("nested-needle");
    expect(findController.collapsedCount()).toBeGreaterThanOrEqual(1);
    expect(outer.open).toBe(false);
    expect(inner.open).toBe(false);

    findNext();
    expect(expandOrder).toEqual(["outer", "inner"]);
    expect(outer.open).toBe(true);
    expect(inner.open).toBe(true);
    expect(findController.collapsedCount()).toBe(0);

    closeFind();
    expect(outer.open).toBe(false);
    expect(inner.open).toBe(false);
  });

  it("counts a hit collapsed when only the outer host is collapsed", () => {
    const root = document.createElement("div");
    const outer = document.createElement("details");
    outer.open = false;
    const inner = document.createElement("details");
    inner.open = true;
    const body = document.createElement("p");
    body.textContent = "outer-only-needle";
    inner.appendChild(body);
    outer.appendChild(inner);
    root.appendChild(outer);
    document.body.appendChild(root);

    let outerCollapsed = true;
    registerFindableView({
      id: "stub",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("stub");
    registerFindRevealHost({
      id: "outer",
      hostEl: () => outer,
      isCollapsed: () => outerCollapsed,
      revealForFind: () => {
        outerCollapsed = false;
        outer.open = true;
        return () => {
          outerCollapsed = true;
          outer.open = false;
        };
      },
    });
    registerFindRevealHost({
      id: "inner",
      hostEl: () => inner,
      isCollapsed: () => false,
      revealForFind: () => () => {},
    });

    openFind();
    setFindQuery("outer-only-needle");
    expect(findController.collapsedCount()).toBeGreaterThanOrEqual(1);

    findNext();
    expect(outer.open).toBe(true);
    expect(findController.collapsedCount()).toBe(0);
  });

  it("places the editor command bar with its registered view", () => {
    expect(isChatScopedFindable("session-transcript")).toBe(true);
    expect(isChatScopedFindable("tool-body:tc-1")).toBe(true);
    expect(isChatScopedFindable("worker-transcript")).toBe(false);
    expect(isChatScopedFindable("worklog")).toBe(false);
    expect(editorCommandBarPlacement()).toBe("none");

    const root = document.createElement("div");
    root.textContent = "x";
    document.body.appendChild(root);
    registerFindableView({
      id: "session-transcript",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("session-transcript");
    openFind();
    expect(editorCommandBarPlacement()).toBe("composer");

    closeFind();
    unregisterFindableView("session-transcript");
    registerFindableView({
      id: "worklog",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("worklog");
    openFind();
    expect(editorCommandBarPlacement()).toBe("shell");

    closeFind();
    unregisterFindableView("worklog");
    registerFindableView({
      id: "files-editor",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    setPrimaryFindableView("files-editor");
    openFind();
    expect(editorCommandBarPlacement()).toBe("files-editor");
  });

  it("flushes debounced query before replace, replace-all, and select-all on a writable CodeMirror editor", () => {
    vi.useFakeTimers();
    vi.stubEnv("MODE", "development");
    const mount = (doc: string) => {
      const host = document.createElement("div");
      document.body.appendChild(host);
      const view = new EditorView({
        state: EditorState.create({
          doc,
          extensions: [search(), EditorState.allowMultipleSelections.of(true)],
        }),
        parent: host,
      });
      const unregister = registerFindableView({
        id: "files-editor:debounce",
        rootEl: () => host,
        scrollMatchIntoView: () => {},
        provider: "codemirror",
        getEditorView: () => view,
      });
      setPrimaryFindableView("files-editor:debounce");
      return { view, unregister };
    };
    try {
      // 1. Replace All during 120ms debounce replaces visible "beta", not stale "alpha".
      const all = mount("alpha and beta");
      openFind();
      setFindQuery("alpha");
      vi.advanceTimersByTime(200);
      setFindQuery("beta");
      setFindReplacement("GAMMA");
      expect(replaceAllFindMatches()).toEqual({ replaced: 1, capped: false });
      expect(all.view.state.doc.toString()).toBe("alpha and GAMMA");
      closeFind();
      all.unregister();
      all.view.destroy();

      // 2. Replace Current during 120ms debounce replaces visible "beta", not stale "alpha".
      const one = mount("alpha and beta");
      openFind();
      setFindQuery("alpha");
      vi.advanceTimersByTime(200);
      setFindQuery("beta");
      setFindReplacement("GAMMA");
      expect(replaceCurrentFindMatch()).toBe(true);
      expect(one.view.state.doc.toString()).toBe("alpha and GAMMA");
      closeFind();
      one.unregister();
      one.view.destroy();

      // 3. Select All during 120ms debounce selects visible "beta" (10..14), not stale "alpha".
      const sel = mount("alpha and beta");
      openFind();
      setFindQuery("alpha");
      vi.advanceTimersByTime(200);
      setFindQuery("beta");
      expect(selectAllFindMatches()).toBe(true);
      expect(sel.view.state.selection.ranges.map((r) => [r.from, r.to])).toEqual([[10, 14]]);
      sel.unregister();
      sel.view.destroy();

      // 4. Prior stale selection with no match for current query makes zero edits.
      const miss = mount("alpha and beta");
      openFind();
      setFindQuery("alpha");
      vi.advanceTimersByTime(200);
      findNext();
      setFindQuery("missing");
      setFindReplacement("GAMMA");
      expect(replaceCurrentFindMatch()).toBe(false);
      expect(replaceAllFindMatches()).toEqual({ replaced: 0, capped: false });
      expect(miss.view.state.doc.toString()).toBe("alpha and beta");
      closeFind();
      miss.unregister();
      miss.view.destroy();

      // 5. Literal regex-invalid pattern during debounce matches literally without error or widening.
      const lit = mount("keep [a-z( end");
      openFind();
      setFindQuery("keep");
      vi.advanceTimersByTime(200);
      setFindQuery("[a-z(");
      setFindReplacement("REPL");
      expect(replaceAllFindMatches()).toEqual({ replaced: 1, capped: false });
      expect(lit.view.state.doc.toString()).toBe("keep REPL end");
      closeFind();
      lit.unregister();
      lit.view.destroy();
    } finally {
      vi.useRealTimers();
      vi.unstubAllEnvs();
    }
  });

  it("refuses replacement on read-only and missing CodeMirror views and keeps selected text inside replacement scope after edits", () => {
    // 1. Read-only CodeMirror view in actual controller path.
    const roHost = document.createElement("div");
    document.body.appendChild(roHost);
    const roView = new EditorView({
      state: EditorState.create({
        doc: "alpha\nalpha",
        extensions: [search(), EditorState.readOnly.of(true)],
      }),
      parent: roHost,
    });
    const unregisterRo = registerFindableView({
      id: "files-editor:readonly",
      rootEl: () => roHost,
      scrollMatchIntoView: () => {},
      provider: "codemirror",
      getEditorView: () => roView,
    });
    setPrimaryFindableView("files-editor:readonly");
    openFind();
    setFindQuery("alpha");
    setFindReplacement("BETA");
    expect(findSupportsReplacement()).toBe(false);
    setFindReplaceOpen(true);
    expect(findController.replaceOpen()).toBe(false);
    toggleFindReplace();
    expect(findController.replaceOpen()).toBe(false);
    expect(replaceCurrentFindMatch()).toBe(false);
    expect(replaceAllFindMatches()).toEqual({ replaced: 0, capped: false });
    expect(roView.state.doc.toString()).toBe("alpha\nalpha");
    closeFind();
    unregisterRo();
    roView.destroy();

    // 2. Missing EditorView (getEditorView returns null) in actual controller path.
    const missingHost = document.createElement("div");
    document.body.appendChild(missingHost);
    const unregisterMissing = registerFindableView({
      id: "files-editor:missing",
      rootEl: () => missingHost,
      scrollMatchIntoView: () => {},
      provider: "codemirror",
      getEditorView: () => null,
    });
    setPrimaryFindableView("files-editor:missing");
    openFind();
    setFindQuery("alpha");
    setFindReplacement("BETA");
    expect(findSupportsReplacement()).toBe(false);
    setFindReplaceOpen(true);
    expect(findController.replaceOpen()).toBe(false);
    expect(replaceCurrentFindMatch()).toBe(false);
    expect(replaceAllFindMatches()).toEqual({ replaced: 0, capped: false });
    closeFind();
    unregisterMissing();

    // 3. Writable scoped edits: selected text after replace and select-all matches replacement scope only.
    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({
      state: EditorState.create({
        doc: "aa\naa\naa",
        extensions: [search(), EditorState.allowMultipleSelections.of(true)],
      }),
      parent: host,
    });
    const unregister = registerFindableView({
      id: "files-editor:scoped",
      rootEl: () => host,
      scrollMatchIntoView: () => {},
      provider: "codemirror",
      getEditorView: () => view,
    });
    setPrimaryFindableView("files-editor:scoped");
    view.dispatch({ selection: EditorSelection.range(0, 5) });
    openFind();
    expect(setFindScopeToSelection(true)).toBe(true);
    expect(findSupportsReplacement()).toBe(true);
    setFindQuery("aa");
    setFindReplacement("LONG_BB");
    expect(replaceCurrentFindMatch()).toBe(true);
    const afterFirst = view.state.selection.main;
    expect(view.state.doc.sliceString(afterFirst.from, afterFirst.to)).toBe("aa");
    expect(afterFirst.to).toBeLessThan(view.state.doc.length - 2);
    expect(replaceCurrentFindMatch()).toBe(true);
    expect(view.state.doc.toString()).toBe("LONG_BB\nLONG_BB\naa");

    // Selecting all matches of the replacement token stays strictly inside the mapped scope.
    setFindQuery("LONG_BB");
    expect(selectAllFindMatches()).toBe(true);
    const selectedTexts = view.state.selection.ranges.map((r) =>
      view.state.doc.sliceString(r.from, r.to),
    );
    expect(selectedTexts).toEqual(["LONG_BB", "LONG_BB"]);
    expect(view.state.doc.toString()).toBe("LONG_BB\nLONG_BB\naa");
    unregister();
    view.destroy();
  });

  it("selectAllFindMatches with zero matches returns false, keeps Find open, and preserves selection", () => {
    const host = document.createElement("div");
    document.body.appendChild(host);
    const view = new EditorView({
      state: EditorState.create({
        doc: "alpha beta gamma",
        extensions: [search(), EditorState.allowMultipleSelections.of(true)],
      }),
      parent: host,
    });
    const unregister = registerFindableView({
      id: "files-editor:no-matches",
      rootEl: () => host,
      scrollMatchIntoView: () => {},
      provider: "codemirror",
      getEditorView: () => view,
    });
    setPrimaryFindableView("files-editor:no-matches");
    view.dispatch({ selection: EditorSelection.range(0, 5) });
    openFind();
    setFindQuery("nonexistent-token");
    expect(selectAllFindMatches()).toBe(false);
    expect(findController.isOpen()).toBe(true);
    expect(view.state.selection.ranges).toHaveLength(1);
    expect(view.state.selection.main.from).toBe(0);
    expect(view.state.selection.main.to).toBe(5);
    unregister();
    view.destroy();
  });
});
