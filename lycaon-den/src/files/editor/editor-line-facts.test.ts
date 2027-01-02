// @vitest-environment jsdom
import { EditorSelection } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { createRoot, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { SecurityFinding } from "../../api/types.ts";
import { setLineGutterAttribution, setLineGutterFindings } from "../../components/source/annotations/line-gutter.ts";
import { createSourceEditorState } from "../../components/source/editor/codemirror-theme.ts";
import { openFinding } from "../../platform/navigation/open-finding.ts";
import type { FilesEditorScope } from "../components/files-scope.ts";
import { createEditorLineFacts } from "./editor-line-facts.ts";

vi.mock("../../platform/navigation/open-finding.ts", () => ({
  openFinding: vi.fn(),
}));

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
        rejectHunk: () => undefined,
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

  it.each([
    ["most severe last", ["low", "critical"] as const],
    ["most severe first", ["critical", "low"] as const],
    ["most severe middle", ["low", "critical", "medium"] as const],
  ])("opens the worst-severity finding on a line when clicking the finding gutter mark (%s)", (_label, order) => {
    vi.mocked(openFinding).mockClear();
    const parent = document.body.appendChild(document.createElement("div"));
    view = new EditorView({
      parent,
      state: createSourceEditorState({ surface: "files", doc: "alpha\nbeta\ngamma\n" }),
    });
    const byLevel: Record<"low" | "medium" | "critical", SecurityFinding> = {
      low: {
        fingerprints: { primary: "fp-low" },
        level: "low",
        message: "Low issue",
        rule_id: "r-low",
        tool: { name: "scanner" },
        locations: [],
      } as unknown as SecurityFinding,
      medium: {
        fingerprints: { primary: "fp-medium" },
        level: "medium",
        message: "Medium issue",
        rule_id: "r-med",
        tool: { name: "scanner" },
        locations: [],
      } as unknown as SecurityFinding,
      critical: {
        fingerprints: { primary: "fp-critical" },
        level: "critical",
        message: "Critical issue",
        rule_id: "r-crit",
        tool: { name: "scanner" },
        locations: [],
      } as unknown as SecurityFinding,
    };
    setLineGutterFindings(view, [{ line: 2, level: "critical", findings: order.map(level => byLevel[level]) }]);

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
        findingsScanId: () => "scan-1",
        revealInTranscript: () => undefined,
        rejectHunk: () => undefined,
      });
    });
    facts.installGutterInteractions(view);

    const markBtn = view.dom.querySelector<HTMLButtonElement>(".files-line-gutter__finding")!;
    markBtn.click();
    expect(openFinding).toHaveBeenCalledTimes(1);
    expect(openFinding).toHaveBeenCalledWith(expect.objectContaining({
      projectId: "proj-1",
      rootId: "root",
      fingerprint: "fp-critical",
      scanId: "scan-1",
    }));
  });
});
