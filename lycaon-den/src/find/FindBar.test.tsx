import { assertNamedControl } from "../test/controls.ts";
import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { createEffect, flush, untrack } from "solid-js";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { search } from "@codemirror/search";
import { FindBar } from "./FindBar.tsx";
import { FIND_BAR_ID } from "./command-bar-disclosure.ts";
import {
  closeFind,
  findController,
  findEverywhereSeed,
  openFind,
  registerFindableView,
  resetFindControllerForTests,
  selectAllFindMatches,
  setFindQuery,
  setPrimaryFindableView,
} from "./find-controller.ts";
import { registerFindRevealHost } from "./find-reveal.ts";
import { FIND_MARK_ATTR } from "./find-match.ts";
import {
  attachDispatcher,
  claimShortcutBoundary,
  registerCommandHandler,
  resetDispatcherForTests,
  setDispatcherContextForTests,
  setDispatcherPlatformForTests,
  setShortcutOverrides,
} from "../shortcuts/dispatcher.ts";
import { resetFocusRegionsForTests } from "../shortcuts/focus-region.ts";
import {
  seedStockFrame,
  stockBindingId,
} from "../contributions/stock-frame-test.ts";
import type { TauriPlatform } from "../platform/runtime.ts";

function FindBarStubHost(props: { corpus: string }) {
  let corpusEl: HTMLDivElement | undefined;

  createEffect(() => true, () => untrack(() => {
    const el = corpusEl;
    if (!el) return;
    const unregister = registerFindableView({
      id: "stub-host",
      rootEl: () => el,
      scrollMatchIntoView: (match) => {
        try {
          const node = match.range.startContainer;
          const host =
            node instanceof Element ? node : node.parentElement;
          host?.scrollIntoView({ block: "nearest" });
        } catch {
          /* Scrolling may be unavailable. */
        }
      },
    });
    setPrimaryFindableView("stub-host");
    openFind();
    return () => untrack(unregister, false);
  }, false));

  return (
    <div>
      <FindBar />
      <div
        ref={(el) => {
          corpusEl = el;
        }}
        data-testid="find-stub-corpus"
      >
        {props.corpus}
      </div>
    </div>
  );
}

function FindBarCollapsedHost() {
  let rootEl: HTMLDivElement | undefined;
  let detailsEl: HTMLDetailsElement | undefined;
  let collapsed = true;

  createEffect(() => true, () => untrack(() => {
    const root = rootEl;
    const details = detailsEl;
    if (!root || !details) return;
    const unregisterView = registerFindableView({
      id: "stub-collapsed",
      rootEl: () => root,
      scrollMatchIntoView: () => {},
    });
    const unregisterReveal = registerFindRevealHost({
      id: "reveal-collapsed",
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
    setPrimaryFindableView("stub-collapsed");
    openFind();
    return () => untrack(() => {
      unregisterView();
      unregisterReveal();
    }, false);
  }, false));

  return (
    <div>
      <FindBar />
      <div
        ref={(el) => {
          rootEl = el;
        }}
        data-testid="find-stub-corpus"
      >
        <details
          ref={(el) => {
            detailsEl = el;
          }}
        >
          <p>collapsed-needle here</p>
        </details>
      </div>
    </div>
  );
}

function FindBarEditorHost(props: { doc: string; onView?: (view: EditorView) => void }) {
  let view: EditorView | undefined;

  createEffect(() => true, () => untrack(() => {
    const parent = document.createElement("div");
    document.body.appendChild(parent);
    view = new EditorView({
      state: EditorState.create({
        doc: props.doc,
        extensions: [search(), EditorState.allowMultipleSelections.of(true)],
      }),
      parent,
    });
    props.onView?.(view);
    const unregister = registerFindableView({
      id: "files-editor",
      provider: "codemirror",
      rootEl: () => parent,
      scrollMatchIntoView: () => {},
      getEditorView: () => view ?? null,
    });
    setPrimaryFindableView("files-editor");
    openFind();
    return () => untrack(() => {
      unregister();
      view?.destroy();
      parent.remove();
    }, false);
  }, false));

  return <FindBar />;
}

afterEach(() => {
  resetFindControllerForTests();
  resetDispatcherForTests();
  resetFocusRegionsForTests();
  document.body.replaceChildren();
});

describe("FindBar", () => {
  it.each([false, true])("keeps find option names and behavior when compact=%s", async (compact) => {
    render(() => <FindBarEditorHost doc="alpha Alpha" />);
    const bar = await screen.findByTestId("find-bar");
    // Compact labels preserve the full accessible names.
    if (compact) {
      for (const label of bar.querySelectorAll<HTMLElement>(".den-find-bar__full-label")) {
        label.style.display = "none";
      }
    }
    const matchCase = assertNamedControl(screen.getByTestId("find-bar-case"), "checkbox") as HTMLInputElement;
    const scope = assertNamedControl(screen.getByTestId("find-bar-scope"), "checkbox") as HTMLInputElement;
    expect(scope.disabled).toBe(true);
    fireEvent.input(screen.getByTestId("find-bar-input"), { target: { value: "alpha" } });
    flush();
    expect(screen.getByTestId("find-bar-count").textContent).toMatch(/of 2/);
    fireEvent.click(matchCase);
    flush();
    expect(matchCase.checked).toBe(true);
    expect(screen.getByTestId("find-bar-count").textContent).toMatch(/of 1/);
  });

  it("renders with accessible name and updates match count", async () => {
    render(() => <FindBarStubHost corpus="alpha beta alpha" />);
    const bar = await screen.findByTestId("find-bar");
    expect(bar.getAttribute("role")).toBe("search");
    expect(bar.id).toBe(FIND_BAR_ID);
    expect(bar.classList.contains("den-editor-command-bar")).toBe(true);

    const input = screen.getByTestId("find-bar-input");
    fireEvent.input(input, { target: { value: "alpha" } });
    flush();
    expect(screen.getByTestId("find-bar-count").textContent).toMatch(/1 of 2/);
    expect(
      screen.getByTestId("find-stub-corpus").querySelectorAll(`span[${FIND_MARK_ATTR}="1"]`),
    ).toHaveLength(2);

    fireEvent.click(screen.getByTestId("find-bar-next"));
    flush();
    expect(screen.getByTestId("find-bar-count").textContent).toMatch(/2 of 2/);

    fireEvent.click(screen.getByTestId("find-bar-close"));
    flush();
    expect(screen.queryByTestId("find-bar")).toBeNull();
  });

  it("navigates query history with ArrowUp and ArrowDown and restores the draft", async () => {
    render(() => <FindBarStubHost corpus="first second draft edited" />);
    await screen.findByTestId("find-bar");

    fireEvent.input(screen.getByTestId("find-bar-input"), { target: { value: "first" } });
    flush();
    closeFind();
    flush();

    openFind();
    flush();
    fireEvent.input(screen.getByTestId("find-bar-input"), { target: { value: "second" } });
    flush();
    closeFind();
    flush();

    openFind();
    flush();
    const input = screen.getByTestId("find-bar-input") as HTMLInputElement;
    fireEvent.input(input, { target: { value: "draft" } });
    flush();
    expect(input.value).toBe("draft");

    fireEvent.keyDown(input, { key: "ArrowUp" });
    flush();
    expect(input.value).toBe("second");
    expect(findController.query()).toBe("second");

    fireEvent.keyDown(input, { key: "ArrowUp" });
    flush();
    expect(input.value).toBe("first");
    expect(findController.query()).toBe("first");

    fireEvent.keyDown(input, { key: "ArrowDown" });
    flush();
    expect(input.value).toBe("second");
    expect(findController.query()).toBe("second");

    fireEvent.keyDown(input, { key: "ArrowDown" });
    flush();
    expect(input.value).toBe("draft");
    expect(findController.query()).toBe("draft");

    // Ordinary input resets history navigation so ArrowUp starts at the latest entry.
    fireEvent.keyDown(input, { key: "ArrowUp" });
    flush();
    expect(input.value).toBe("second");
    fireEvent.input(input, { target: { value: "edited" } });
    flush();
    fireEvent.keyDown(input, { key: "ArrowUp" });
    flush();
    expect(input.value).toBe("second");
    fireEvent.keyDown(input, { key: "ArrowDown" });
    flush();
    expect(input.value).toBe("edited");
  });

  it("shows N in collapsed while hosts stay closed", async () => {
    render(() => <FindBarCollapsedHost />);
    await screen.findByTestId("find-bar");
    setFindQuery("needle");
    flush();
    expect(findController.collapsedCount()).toBeGreaterThanOrEqual(1);
    expect(screen.getByTestId("find-bar-count").textContent).toMatch(
      /in collapsed/,
    );
  });

  it("Find everywhere carries only the query", async () => {
    const dispatched: Array<{
      seed: string;
      findOpenAtDispatch: boolean;
      caseSensitiveAtDispatch: boolean;
    }> = [];
    const unregister = registerCommandHandler("find.everywhere", () => {
      dispatched.push({
        seed: findEverywhereSeed(),
        findOpenAtDispatch: findController.isOpen(),
        caseSensitiveAtDispatch: findController.caseSensitive(),
      });
    });
    try {
      render(() => <FindBarStubHost corpus="needle" />);
      await screen.findByTestId("find-bar");
      setFindQuery("  needle  ");
      fireEvent.click(screen.getByTestId("find-bar-case"));
      flush();

      const button = screen.getByTestId("find-bar-everywhere");
      expect(button.getAttribute("data-tip")).not.toContain("Match case");

      fireEvent.click(button);
      flush();

      expect(dispatched).toEqual([
        {
          seed: "needle",
          findOpenAtDispatch: false,
          caseSensitiveAtDispatch: true,
        },
      ]);
      expect(screen.queryByTestId("find-bar")).toBeNull();
    } finally {
      unregister();
    }
  });

  it("offers no replace disclosure where the view cannot be written", async () => {
    render(() => <FindBarStubHost corpus="alpha" />);
    await screen.findByTestId("find-bar");
    expect(screen.queryByTestId("find-bar-replace-toggle")).toBeNull();
    expect(screen.queryByTestId("find-bar-replacement")).toBeNull();
  });

  it("keeps replace behind a disclosure on a writable buffer", async () => {
    render(() => <FindBarEditorHost doc="alpha beta alpha" />);
    await screen.findByTestId("find-bar");

    const toggle = screen.getByTestId("find-bar-replace-toggle");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByTestId("find-bar-replacement")).toBeNull();

    fireEvent.click(toggle);
    flush();
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByTestId("find-bar-replacement")).toBeTruthy();
    expect(screen.getByTestId("find-bar-replace-all")).toBeTruthy();

    fireEvent.click(toggle);
    flush();
    expect(screen.queryByTestId("find-bar-replacement")).toBeNull();
  });

  it("replaces the current match from the replace field", async () => {
    render(() => <FindBarEditorHost doc="alpha beta alpha" />);
    await screen.findByTestId("find-bar");
    fireEvent.click(screen.getByTestId("find-bar-replace-toggle"));
    flush();
    fireEvent.input(screen.getByTestId("find-bar-input"), {
      target: { value: "alpha" },
    });
    flush();
    const replacement = screen.getByTestId("find-bar-replacement");
    fireEvent.input(replacement, { target: { value: "omega" } });
    flush();
    fireEvent.keyDown(replacement, { key: "Enter" });

    expect(document.querySelector(".cm-content")?.textContent).toContain(
      "omega",
    );
  });
});

describe("FindBar shortcut dispatch", () => {
  const SAMPLE_DOC = "alpha beta alpha gamma alpha";
  const MATCH_RANGES = [
    [0, 5],
    [11, 16],
    [23, 28],
  ];

  async function mountWithDispatcher(opts: {
    platform: TauriPlatform;
    filesStageActive?: boolean;
    overrides?: Record<string, string>;
  }) {
    const filesActive = opts.filesStageActive ?? true;
    setDispatcherPlatformForTests(opts.platform);
    seedStockFrame({ filesStageActive: filesActive });
    setDispatcherContextForTests(() => ({
      filesStageActive: filesActive,
      overlayActive: false,
      composerFocused: false,
    }));
    if (opts.overrides) {
      setShortcutOverrides(opts.overrides);
    }
    const detach = attachDispatcher();
    const unregSelectAll = registerCommandHandler("find.selectAllMatches", () => {
      selectAllFindMatches();
    });
    let editorView: EditorView | undefined;
    render(() => (
      <FindBarEditorHost
        doc={SAMPLE_DOC}
        onView={(v) => {
          editorView = v;
        }}
      />
    ));
    await screen.findByTestId("find-bar");
    fireEvent.click(screen.getByTestId("find-bar-replace-toggle"));
    flush();
    const queryInput = screen.getByTestId("find-bar-input") as HTMLInputElement;
    const replaceInput = screen.getByTestId(
      "find-bar-replacement",
    ) as HTMLInputElement;
    fireEvent.input(queryInput, { target: { value: "alpha" } });
    flush();
    fireEvent.input(replaceInput, { target: { value: "omega" } });
    flush();
    return {
      view: editorView!,
      queryInput,
      replaceInput,
      cleanup: () => {
        unregSelectAll();
        detach();
      },
    };
  }

  function selectedRanges(view: EditorView): Array<[number, number]> {
    return view.state.selection.ranges.map((r) => [r.from, r.to]);
  }

  it.each([
    {
      platform: "macos" as TauriPlatform,
      field: "query" as const,
      chord: { key: "Enter", code: "Enter", metaKey: true, altKey: true },
    },
    {
      platform: "macos" as TauriPlatform,
      field: "replace" as const,
      chord: { key: "Enter", code: "Enter", metaKey: true, altKey: true },
    },
    {
      platform: "linux" as TauriPlatform,
      field: "query" as const,
      chord: { key: "Enter", code: "Enter", ctrlKey: true, shiftKey: true },
    },
    {
      platform: "linux" as TauriPlatform,
      field: "replace" as const,
      chord: { key: "Enter", code: "Enter", ctrlKey: true, shiftKey: true },
    },
    {
      platform: "windows" as TauriPlatform,
      field: "replace" as const,
      chord: { key: "Enter", code: "Enter", ctrlKey: true, shiftKey: true },
    },
  ])(
    "selects all matches without editing on $platform from $field input",
    async ({ platform, field, chord }) => {
      const ctx = await mountWithDispatcher({ platform });
      try {
        const target = field === "query" ? ctx.queryInput : ctx.replaceInput;
        target.focus();
        fireEvent.keyDown(target, chord);
        flush();

        expect(ctx.view.state.doc.toString()).toBe(SAMPLE_DOC);
        expect(selectedRanges(ctx.view)).toEqual(MATCH_RANGES);
        expect(findController.isOpen()).toBe(false);
      } finally {
        ctx.cleanup();
      }
    },
  );

  it("honors a custom remap in both fields while still blocking non-find editor commands", async () => {
    const editorSelectAll = vi.fn();
    const unregEditor = registerCommandHandler("editor.selectAll", editorSelectAll);
    const ctx = await mountWithDispatcher({
      platform: "macos",
      overrides: {
        [stockBindingId("find-select-all-matches")]: "Shift+Enter",
      },
    });
    try {
      ctx.queryInput.focus();
      // Non-find editing command must stay blocked inside FindBar inputs.
      fireEvent.keyDown(ctx.queryInput, {
        key: "a",
        code: "KeyA",
        metaKey: true,
      });
      expect(editorSelectAll).not.toHaveBeenCalled();

      // Remapped Shift+Enter yields to the dispatcher instead of running findPrev.
      fireEvent.keyDown(ctx.queryInput, {
        key: "Enter",
        code: "Enter",
        shiftKey: true,
      });
      flush();

      expect(ctx.view.state.doc.toString()).toBe(SAMPLE_DOC);
      expect(selectedRanges(ctx.view)).toEqual(MATCH_RANGES);
      expect(findController.isOpen()).toBe(false);
    } finally {
      unregEditor();
      ctx.cleanup();
    }
  });

  it("honors a custom remap from the replace input without editing", async () => {
    const ctx = await mountWithDispatcher({
      platform: "macos",
      overrides: {
        [stockBindingId("find-select-all-matches")]: "Mod+Enter",
      },
    });
    try {
      ctx.replaceInput.focus();
      fireEvent.keyDown(ctx.replaceInput, {
        key: "Enter",
        code: "Enter",
        metaKey: true,
      });
      flush();

      expect(ctx.view.state.doc.toString()).toBe(SAMPLE_DOC);
      expect(selectedRanges(ctx.view)).toEqual(MATCH_RANGES);
      expect(findController.isOpen()).toBe(false);
    } finally {
      ctx.cleanup();
    }
  });

  it("does not edit or select all when shortcut is disabled or on wrong platform", async () => {
    const ctx = await mountWithDispatcher({
      platform: "macos",
      filesStageActive: false,
    });
    try {
      ctx.replaceInput.focus();
      // Advertised macOS chord while command is disabled by when-fact.
      fireEvent.keyDown(ctx.replaceInput, {
        key: "Enter",
        code: "Enter",
        metaKey: true,
        altKey: true,
      });
      // Linux chord on macOS and Shift+Enter in replace input.
      fireEvent.keyDown(ctx.replaceInput, {
        key: "Enter",
        code: "Enter",
        ctrlKey: true,
        shiftKey: true,
      });
      fireEvent.keyDown(ctx.replaceInput, {
        key: "Enter",
        code: "Enter",
        shiftKey: true,
      });
      flush();

      expect(ctx.view.state.doc.toString()).toBe(SAMPLE_DOC);
      expect(selectedRanges(ctx.view)).toHaveLength(1);
      expect(findController.isOpen()).toBe(true);
    } finally {
      ctx.cleanup();
    }
  });

  it("does not edit or select all when shortcuts are suspended by a boundary", async () => {
    const activeCtx = await mountWithDispatcher({ platform: "macos" });
    const releaseBoundary = claimShortcutBoundary();
    try {
      activeCtx.replaceInput.focus();
      fireEvent.keyDown(activeCtx.replaceInput, {
        key: "Enter",
        code: "Enter",
        metaKey: true,
        altKey: true,
      });
      flush();

      expect(activeCtx.view.state.doc.toString()).toBe(SAMPLE_DOC);
      expect(selectedRanges(activeCtx.view)).toHaveLength(1);
      expect(findController.isOpen()).toBe(true);
    } finally {
      releaseBoundary();
      activeCtx.cleanup();
    }
  });

  it("ignores IME composition Enter in query and replace inputs", async () => {
    const ctx = await mountWithDispatcher({ platform: "macos" });
    try {
      const beforeRanges = selectedRanges(ctx.view);
      const beforeCount = screen.getByTestId("find-bar-count").textContent;

      ctx.queryInput.focus();
      fireEvent.keyDown(ctx.queryInput, {
        key: "Enter",
        code: "Enter",
        isComposing: true,
      });
      fireEvent.keyDown(ctx.queryInput, {
        key: "Enter",
        code: "Enter",
        keyCode: 229,
      });
      ctx.replaceInput.focus();
      fireEvent.keyDown(ctx.replaceInput, {
        key: "Enter",
        code: "Enter",
        isComposing: true,
      });
      fireEvent.keyDown(ctx.replaceInput, {
        key: "Enter",
        code: "Enter",
        keyCode: 229,
      });
      flush();

      expect(ctx.view.state.doc.toString()).toBe(SAMPLE_DOC);
      expect(selectedRanges(ctx.view)).toEqual(beforeRanges);
      expect(screen.getByTestId("find-bar-count").textContent).toBe(beforeCount);
      expect(findController.isOpen()).toBe(true);
    } finally {
      ctx.cleanup();
    }
  });

  it("navigates on bare/Shift Enter in query and performs exactly one edit on bare Enter in replace", async () => {
    const ctx = await mountWithDispatcher({ platform: "macos" });
    try {
      ctx.queryInput.focus();
      expect(screen.getByTestId("find-bar-count").textContent).toMatch(/1 of 3/);
      fireEvent.keyDown(ctx.queryInput, { key: "Enter", code: "Enter" });
      flush();
      expect(screen.getByTestId("find-bar-count").textContent).toMatch(/2 of 3/);
      expect(ctx.view.state.doc.toString()).toBe(SAMPLE_DOC);

      fireEvent.keyDown(ctx.queryInput, {
        key: "Enter",
        code: "Enter",
        shiftKey: true,
      });
      flush();
      expect(screen.getByTestId("find-bar-count").textContent).toMatch(/1 of 3/);
      expect(ctx.view.state.doc.toString()).toBe(SAMPLE_DOC);

      ctx.replaceInput.focus();
      fireEvent.keyDown(ctx.replaceInput, { key: "Enter", code: "Enter" });
      flush();
      expect(ctx.view.state.doc.toString()).toBe(
        "omega beta alpha gamma alpha",
      );
    } finally {
      ctx.cleanup();
    }
  });
});
