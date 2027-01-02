import { render, screen, waitFor, fireEvent, cleanup } from "@solidjs/testing-library";
import { createSignal, flush, type Setter } from "solid-js";
import { afterEach, expect, it, vi } from "vitest";
import type { SourceComparisonFrame, SourceReaderRow } from "../../../api/types.ts";
import { EditorView } from "@codemirror/view";
import { Chunk } from "@codemirror/merge";
import { SourceReader, type SourceReaderHandle } from "./SourceReader.tsx";
import { sourceReaderAccess, type SourceReaderAccess } from "../../../api/source-reader.ts";
import { sourceReaderFixture } from "../../../test/source-reader-fixture.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { createNoticeStore, registerNoticePublisher } from "../../../notices/notice-store.ts";
import { selectProjectNoticeGroups } from "../../../notices/notice-select.ts";
import { receiveSourceViewEvent } from "../../../ui/paged-view/source-view-session.ts";
import { mockReaderViewport } from "../../../test/reader-viewport-mock.ts";
import { assertNamedControl } from "../../../test/controls.ts";

import {
  closeFind, findMatchCount, findNext, openFind, resetFindControllerForTests,
  setFindCaseSensitive, setFindQuery,
} from "../../../find/find-controller.ts";

afterEach(() => { registerNoticePublisher(null); cleanup(); resetFindControllerForTests(); });

it("reports a failed comparison as a project notice and leaves the reader blank", async () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const value = fixture("a\n", "b\n");
  value.rows.mockRejectedValue(new Error("Rows unavailable"));
  render(() => <SourceReader projectId="project" access={value.access} path="example.ts" />);
  await waitFor(() => {
    const rows = selectProjectNoticeGroups(store.index()).find(group => group.projectId === "project")?.notices ?? [];
    expect(rows).toMatchObject([{ code: "source_comparison_unavailable", message: "Rows unavailable" }]);
  });
  expect(screen.queryByRole("alert")).toBeNull();
});

it("paints completed secret annotations without reopening the diff or losing selection", async () => {
  const value = fixture("token\n", "token\n");
  render(() => <SourceReader access={value.access} path="example.ts" />);
  await waitFor(() => expect(screen.getByText("token")).toBeTruthy());
  const editor = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  editor.dispatch({ selection: { anchor: 1, head: 4 } });
  const created = value.create.mock.calls.length;
  const rows: SourceReaderRow[] = [{ index: 0, end: 1, kind: "equal", text: "token\n", before_line: 1, after_line: 1, changed: [],
    secret_screen: { truncated: false, spans: [{ start: 0, end: 5, state: "detected", rule_id: "fixture", rule_title: "Fixture" }] } }];
  for (const view of value.host.publishRows(value.reference, rows)) {
    receiveSourceViewEvent({ kind: "comparison", view_id: view.id, intent_revision: view.intent_revision,
      projection_revision: view.projection_revision, invalidated: false, terminal: true });
  }
  await waitFor(() => expect(document.querySelector(".cm-den-secret--detected")?.textContent).toBe("token"));
  expect(value.create).toHaveBeenCalledTimes(created);
  expect(editor.state.sliceDoc(editor.state.selection.main.from, editor.state.selection.main.to)).toBe("oke");
  expect(value.rows.mock.calls.every(call => (call[2].limit ?? 200) <= 200)).toBe(true);
});

function fixture(before: string | null, after: string | null) {
  const host = sourceReaderFixture();
  const reference = host.prepare(before, after, "example.ts");
  const rows = vi.fn(host.getSourceViewRows), updates = vi.fn(host.applySourceViewIntent), create = vi.fn(host.createSourceView);
  const client = stubClient({ ...host.methods, getSourceViewRows: rows, applySourceViewIntent: updates, createSourceView: create });
  return { access: sourceReaderAccess(client, "project", reference), rows, updates, create, reference, host, client };
}

it("remounts an inline comparison with its loaded rows while the new presentation waits", async () => {
  const value = fixture("old\n", Array.from({ length: 80 }, (_, i) => `changed ${i}\n`).join(""));
  const mounted = render(() => <SourceReader access={value.access} path="example.ts" scrollPastEnd={false} />);
  await waitFor(() => expect(screen.getByText("changed 0")).toBeTruthy());
  const editor = () => EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  const previous = editor().state.doc.toString();
  mounted.unmount();
  const presentation = value.access.presentation.bind(value.access);
  let resume!: () => void;
  const pending = new Promise<void>(resolve => { resume = resolve; });
  vi.spyOn(value.access, "presentation").mockImplementation(async (...args) => { await pending; return presentation(...args); });
  render(() => <SourceReader access={value.access} path="example.ts" scrollPastEnd={false} />);
  expect(editor().state.doc.toString()).toBe(previous);
  await Promise.resolve();
  expect(editor().state.doc.toString()).toBe(previous);
  resume();
  await waitFor(() => expect(value.rows).toHaveBeenCalledTimes(2));
  expect(editor().state.doc.toString()).toBe(previous);
});

it("does not reuse an inline window for another comparison or presentation mode", async () => {
  const value = fixture("old\n", "changed\n");
  const mounted = render(() => <SourceReader access={value.access} path="example.ts" scrollPastEnd={false} />);
  await waitFor(() => expect(screen.getByText("changed")).toBeTruthy());
  mounted.unmount();
  const other = fixture("before\n", "other\n");
  other.access.presentation = () => new Promise(() => {});
  const next = render(() => <SourceReader access={other.access} path="example.ts" scrollPastEnd={false} />);
  expect(screen.queryByText("changed")).toBeNull();
  next.unmount();
  value.access.presentation = () => new Promise(() => {});
  render(() => <SourceReader access={value.access} path="example.ts" current scrollPastEnd={false} />);
  expect(screen.queryByText("changed")).toBeNull();
});

it("uses bounded host frames for changes and full-file presentation", async () => {
  const diff = vi.spyOn(Chunk, "build");
  const source = Array.from({ length: 2000 }, (_, i) => `line ${i}\n`).join("");
  const value = fixture(source, source.replace("line 1000\n", "changed\n"));
  render(() => <SourceReader access={value.access} path="example.ts" />);
  await waitFor(() => expect(value.rows).toHaveBeenCalledTimes(1));
  expect(value.rows.mock.calls[0]?.[2]).toMatchObject({ offset: 0, limit: 200 });
  expect(value.rows.mock.calls[0]?.[2]).not.toHaveProperty("layout");
  const view = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  expect(view.state.readOnly).toBe(true);
  expect(view.state.doc.length).toBeLessThan(500);
  expect(diff).not.toHaveBeenCalled(); diff.mockRestore();
  fireEvent.click(screen.getByTestId("full-file"));
  await waitFor(() => expect(value.updates.mock.calls.some(call => call[2].kind === "comparison" && call[2].intent.mode === "full")).toBe(true));
  await waitFor(() => expect(value.rows.mock.calls.some(call => call[2].offset === 200)).toBe(true));
  expect(view.state.doc.length).toBeLessThan(8000);
  expect(value.rows.mock.calls.every(call => (call[2].limit ?? 200) <= 200)).toBe(true);
});

it("ignores a late frame from the previous selected comparison", async () => {
  const first = fixture("old\n", "first\n"), second = fixture("old\n", "selected\n");
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  const original = first.rows.getMockImplementation()!;
  first.rows.mockImplementation(async (...args) => { await held; return original(...args); });
  let select!: Setter<SourceReaderAccess>;
  render(() => { const [access, setAccess] = createSignal(first.access); select = setAccess; return <SourceReader access={access()} path="example.ts" />; });
  await waitFor(() => expect(first.rows).toHaveBeenCalled());
  select(second.access);
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("selected"));
  release();
  await new Promise(resolve => setTimeout(resolve, 0));
  expect(screen.getByTestId("source-reader").textContent).toContain("selected");
  expect(screen.getByTestId("source-reader").textContent).not.toContain("first");
});

it("holds the outgoing comparison until its replacement's first window lands and copies from the painted owner", async () => {
  const first = fixture("old\n", "first\n"), second = fixture("old\n", "selected\n");
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  const original = second.rows.getMockImplementation()!;
  second.rows.mockImplementation(async (...args) => { await held; return original(...args); });
  const firstSelection = vi.spyOn(first.access, "selection");
  const secondSelection = vi.spyOn(second.access, "selection");
  let select!: Setter<SourceReaderAccess>;
  render(() => { const [access, setAccess] = createSignal(first.access); select = setAccess; return <SourceReader access={access()} path="example.ts" />; });
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("first"));

  select(second.access);
  // The outgoing rows stay while the replacement loads.
  await waitFor(() => expect(second.rows).toHaveBeenCalled());
  expect(screen.getByTestId("source-reader").textContent).toContain("first");
  expect(screen.getByTestId("source-reader").textContent).not.toContain("selected");

  // Copying while the outgoing comparison is still painted reads the painted owner, never the unloaded replacement.
  const view = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  view.dispatch({ selection: { anchor: 0, head: 3 } });
  view.contentDOM.dispatchEvent(new Event("copy", { bubbles: true, cancelable: true }));
  await waitFor(() => expect(firstSelection).toHaveBeenCalled());
  expect(secondSelection).not.toHaveBeenCalled();

  release();
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("selected"));
  expect(screen.getByTestId("source-reader").textContent).not.toContain("first");

  // Once the replacement paints, copy ownership transfers to it.
  view.dispatch({ selection: { anchor: 0, head: 3 } });
  view.contentDOM.dispatchEvent(new Event("copy", { bubbles: true, cancelable: true }));
  await waitFor(() => expect(secondSelection).toHaveBeenCalled());
});

it("drops the held comparison when its replacement has nothing to show or fails", async () => {
  const first = fixture("old\n", "first\n"), empty = fixture(null, null);
  let select!: Setter<SourceReaderAccess>;
  render(() => { const [access, setAccess] = createSignal(first.access); select = setAccess; return <SourceReader access={access()} path="example.ts" />; });
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("first"));

  select(empty.access);
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).not.toContain("first"));

  // Failed replacement also clears retained rows and suppresses copy against the failed access.
  const third = fixture("old\n", "third\n");
  const thirdSelection = vi.spyOn(third.access, "selection");
  select(third.access);
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("third"));

  // Positive control: establish a real selection and confirm copy works on the painted comparison.
  const view = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  expect(view).toBeTruthy();
  const thirdStart = view.state.doc.toString().indexOf("third");
  expect(thirdStart).toBeGreaterThanOrEqual(0);
  view.dispatch({ selection: { anchor: thirdStart, head: thirdStart + "third".length } });
  expect(view.state.sliceDoc(view.state.selection.main.from, view.state.selection.main.to)).toBe("third");
  const writeText = vi.fn(async (_text: string) => undefined);
  const originalClipboard = navigator.clipboard;
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  try {
    view.contentDOM.dispatchEvent(new Event("copy", { bubbles: true, cancelable: true }));
    await waitFor(() => expect(thirdSelection).toHaveBeenCalledOnce());
    await waitFor(() => expect(writeText).toHaveBeenCalledOnce());
    thirdSelection.mockClear();
    writeText.mockClear();

    const failing = fixture("old\n", "boom\n");
    failing.rows.mockRejectedValue(new Error("replacement failed"));
    const failingSelection = vi.spyOn(failing.access, "selection");
    const failingContent = vi.spyOn(failing.access, "content");
    select(failing.access);
    await waitFor(() => expect(screen.getByTestId("source-reader").textContent).not.toContain("third"));

    const afterView = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
    expect(afterView).toBeTruthy();
    expect(afterView.state.doc.toString()).toBe("");
    afterView.contentDOM.dispatchEvent(new KeyboardEvent("keydown", { key: "a", ctrlKey: true, metaKey: true, bubbles: true, cancelable: true }));
    afterView.contentDOM.dispatchEvent(new Event("copy", { bubbles: true, cancelable: true }));
    await Promise.resolve();
    expect(thirdSelection).not.toHaveBeenCalled();
    expect(failingSelection).not.toHaveBeenCalled();
    expect(failingContent).not.toHaveBeenCalled();
    expect(writeText).not.toHaveBeenCalled();
  } finally {
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: originalClipboard });
  }
});

it("expands only the chosen unchanged range through host intent", async () => {
  const source = Array.from({ length: 1000 }, (_, i) => `line ${i}\n`).join("");
  const value = fixture(source, source.replace("line 500\n", "changed\n"));
  render(() => <SourceReader access={value.access} path="example.ts" />);
  await waitFor(() => expect(screen.getAllByTestId("source-reader-gap")).toHaveLength(2));
  fireEvent.click(assertNamedControl(screen.getAllByTestId("source-reader-gap")[0]!, "button"));
  await waitFor(() => expect(value.updates).toHaveBeenCalledOnce());
  expect(value.updates.mock.calls[0]?.[2]).toMatchObject({ kind: "comparison", intent: { mode: "changes", expanded: [{ start: 0, end: 497 }] } });
  await screen.findByTestId("source-reader");
  const created = value.create.mock.calls.length;
  const editor = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  editor.dispatch({ selection: { anchor: 1, head: 5 } });
  fireEvent.click(screen.getByTestId("full-file"));
  await waitFor(() => expect(value.updates.mock.calls.at(-1)?.[2]).toMatchObject({ intent: { mode: "full", expanded: [{ start: 0, end: 497 }] } }));
  fireEvent.click(screen.getByTestId("changes"));
  await waitFor(() => expect(value.updates.mock.calls.at(-1)?.[2]).toMatchObject({ intent: { mode: "changes", expanded: [{ start: 0, end: 497 }] } }));
  await waitFor(() => expect(editor.state.sliceDoc(editor.state.selection.main.from, editor.state.selection.main.to)).toBe("ine "));
  expect(value.create).toHaveBeenCalledTimes(created);
});

it("searches the source reader's pages and reveals the next match in the editor", async () => {
  const source = "first needle\nsecond needle\n";
  const value = fixture(source, source);
  const page = { kind: "comparison" as const, view_id: value.reference.view.id,
    projection_revision: value.reference.view.projection_revision };
  const search = vi.spyOn(value.access, "search")
    .mockResolvedValueOnce({ ...page, matches: [{ row: 0, from: 6, to: 12 }], next_cursor: "more", complete: false })
    .mockResolvedValueOnce({ ...page, matches: [{ row: 1, from: 7, to: 13 }], next_cursor: "", complete: true });
  render(() => <SourceReader primaryFind access={value.access} path="example.ts" />);
  await screen.findByText("first needle");

  flush(() => {
    openFind();
    setFindCaseSensitive(true);
    setFindQuery("needle");
  });
  expect(screen.getByText("Finding in file…")).toBeTruthy();
  await waitFor(() => expect(findMatchCount().total).toBe(2));
  expect(search.mock.calls.map(([query, cursor, sensitive]) => [query, cursor, sensitive])).toEqual([
    ["needle", undefined, true], ["needle", "more", true],
  ]);
  expect(screen.queryByText("Finding in file…")).toBeNull();

  const editor = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  flush(findNext);
  await waitFor(() => expect(editor.state.selection.main.from).toBe(source.lastIndexOf("needle")));
  expect(editor.state.sliceDoc(editor.state.selection.main.from, editor.state.selection.main.to)).toBe("needle");

  flush(closeFind);
  expect(search.mock.calls[0]?.[3]?.aborted).toBe(true);
  expect(findMatchCount().total).toBe(0);
});

it("reports a source Find cursor that stalls without publishing partial results", async () => {
  const notices = createNoticeStore();
  registerNoticePublisher(notices);
  const value = fixture("needle\n", "needle\n");
  const search = vi.spyOn(value.access, "search").mockResolvedValue({
    kind: "comparison", view_id: value.reference.view.id, projection_revision: value.reference.view.projection_revision,
    matches: [{ row: 0, from: 0, to: 6 }], next_cursor: "stalled", complete: false,
  });
  render(() => <SourceReader primaryFind projectId="project" access={value.access} path="example.ts" />);
  await screen.findByText("needle");

  flush(() => {
    openFind();
    setFindQuery("needle");
  });
  await waitFor(() => {
    const messages = selectProjectNoticeGroups(notices.index()).find(group => group.projectId === "project")?.notices;
    expect(messages).toMatchObject([{ code: "source_search_unavailable", message: expect.stringContaining("The search range did not advance.") }]);
  });
  expect(search.mock.calls.map(([, cursor]) => cursor)).toEqual([undefined, "stalled"]);
  expect(findMatchCount().total).toBe(0);
  expect(screen.queryByText("Finding in file…")).toBeNull();
});

it("find loads and selects a match across source fragments", async () => {
  const value = fixture("abcdef\n", "abcdef\n");
  const fragments: SourceReaderRow[] = ["ab", "cd", "ef\n"].map((text, index) => ({ index, end: index + 1,
    kind: "equal", text, before_line: 1, after_line: 1, column: index * 2, changed: [] }));
  value.host.setRows(value.reference, fragments);
  value.rows.mockImplementationOnce(async (...args) => {
    const frame = await value.host.getSourceViewRows(...args) as SourceComparisonFrame;
    return { ...frame, rows: fragments.slice(0, 1), span: { start: 0, end: 1 } };
  });
  let handle: SourceReaderHandle | undefined;
  render(() => <SourceReader path="example.ts" access={value.access} onHandle={value => { handle = value; }} />);
  await waitFor(() => expect(value.rows).toHaveBeenCalled());
  await handle?.revealRow(0, { row: 0, from: 1, to: 5 });
  const view = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  expect(view.state.doc.toString()).toBe("abcdef\n");
  expect(view.state.sliceDoc(view.state.selection.main.from, view.state.selection.main.to)).toBe("bcde");
});

it("keeps change shading continuous through host syntax tokens", async () => {
  const value = fixture("old\n", "const café = value;\n");
  const text = "const café = value;\n";
  const row: SourceReaderRow = { index: 0, end: 1, kind: "insert", text, before_line: 0, after_line: 1,
    changed: [{ from: 0, to: 10 }], syntax: [{ from: 0, to: 5, kind: "keyword" }, { from: 6, to: 10, kind: "variable" }] };
  value.host.setRows(value.reference, [row]);
  render(() => <SourceReader access={value.access} path="example.ts" />);
  await waitFor(() => expect(document.querySelector(".cm-changedText")?.textContent).toBe("const café"));
  expect(document.querySelectorAll(".cm-changedText")).toHaveLength(1);
  expect(document.querySelector(".cm-changedText")?.children.length).toBeGreaterThan(0);
});

it("reads an added file as the file itself, with nothing to fold or split", async () => {
  const value = fixture(null, "one\ntwo\n");
  render(() => <SourceReader access={value.access} path="example.ts" split />);
  await waitFor(() => expect(document.querySelectorAll(".cm-den-reader [data-source-row]")).toHaveLength(2));
  expect(document.querySelector(".cm-den-reader-add, .cm-den-reader-delete")).toBeNull();
  expect(document.querySelectorAll(".cm-editor")).toHaveLength(1);
  expect(screen.queryByTestId("full-file")).toBeNull();
  expect(value.create.mock.calls.every(call => call[1].intent && !("mode" in call[1].intent && call[1].intent.mode === "split"))).toBe(true);
});

it("keeps a deleted file's last contents marked as removed and numbered by them", async () => {
  const value = fixture("one\ntwo\nthree\n", null);
  let handle: SourceReaderHandle | undefined;
  render(() => <SourceReader access={value.access} path="example.ts" split onHandle={next => { handle = next; }} />);
  await waitFor(() => expect(document.querySelectorAll(".cm-den-reader-delete")).toHaveLength(3));
  expect(document.querySelectorAll(".cm-editor")).toHaveLength(1);
  expect(screen.queryByTestId("full-file")).toBeNull();
  expect(await handle!.content()).toBe("one\ntwo\nthree\n");
});

it("says so when neither side of the comparison has a file", async () => {
  const value = fixture(null, null);
  render(() => <SourceReader access={value.access} path="example.ts" />);
  await waitFor(() => expect(screen.getByTestId("source-reader-absent")).toBeTruthy());
  expect(screen.getByTestId("source-reader-editors").hidden).toBe(true);
  expect(value.rows).not.toHaveBeenCalled();
});

it("places a changed file's sides together when split is requested", async () => {
  const value = fixture("one\n", "two\n");
  render(() => <SourceReader access={value.access} path="example.ts" split />);
  await waitFor(() => expect(value.rows).toHaveBeenCalled());
  expect(value.create.mock.calls.at(-1)?.[1]).toMatchObject({ intent: { mode: "split" } });
  expect(document.querySelectorAll(".cm-editor")).toHaveLength(2);
});

it("keeps a sliding window however large the comparison is", async () => {
  const source = Array.from({ length: 2500 }, (_, i) => `line ${i}\n`).join("");
  const value = fixture(null, source);
  render(() => <SourceReader access={value.access} path="example.ts" />);
  await waitFor(() => expect(value.rows).toHaveBeenCalled());
  expect(value.rows.mock.calls.length).toBeLessThanOrEqual(3);
});

it("reserves an inline reader's own rows, so the reserve shrinks when they do", async () => {
  const restoreViewport = mockReaderViewport();
  let rowsHeight = 500;
  const measured = vi.spyOn(EditorView.prototype, "contentHeight", "get").mockImplementation(() => rowsHeight);
  try {
    const value = fixture("old\n", "new\n");
    render(() => <SourceReader access={value.access} path="example.ts" scrollPastEnd={false} />);
    const editors = () => document.querySelector<HTMLElement>(".den-source-reader__editors")!;
    await waitFor(() => expect(editors().style.minHeight).toBe("500px"));
    expect(screen.getByTestId("source-reader").style.minHeight).toBe("");

    rowsHeight = 200;
    const view = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
    view.dispatch({ changes: { from: 0, insert: " " } });
    await waitFor(() => expect(editors().style.minHeight).toBe("200px"));
  } finally {
    measured.mockRestore();
    restoreViewport();
  }
});

it("keeps loading the viewport after a projection rebase cancels its range read", async () => {
  const restoreViewport = mockReaderViewport();
  try {
    const lines = Array.from({ length: 2000 }, (_, i) => `line ${i}\n`);
    const value = fixture(null, lines.join(""));
    const rows = value.rows.getMockImplementation()!;
    let holdTop = false, heldTop = false;
    value.rows.mockImplementation((...args) => {
      if (!holdTop || args[2].offset !== 0) return rows(...args);
      heldTop = true;
      return new Promise<never>(() => {});
    });
    // The reader opens near the end, so the unloaded top range is requested from the viewport.
    render(() => <SourceReader access={value.access} path="example.ts" restoreViewState={() => ({ viewport: { rank: 1500, fraction: 0 } })} />);
    holdTop = true;
    await waitFor(() => expect(heldTop).toBe(true));
    holdTop = false;
    const screened: SourceReaderRow[] = lines.map((text, index) => ({ index, end: index + 1, kind: "insert", text, before_line: 0, after_line: index + 1, changed: [] }));
    for (const view of value.host.publishRows(value.reference, screened)) {
      receiveSourceViewEvent({ kind: "comparison", view_id: view.id, intent_revision: view.intent_revision,
        projection_revision: view.projection_revision, invalidated: false, terminal: true });
    }
    await waitFor(() => expect(document.querySelector('[data-source-row="0"]')?.textContent).toBe("line 0"));
  } finally { restoreViewport(); }
});

it("loads the first window again when reopening its view cancels a read in the outgoing coordinates", async () => {
  const lines = Array.from({ length: 2000 }, (_, i) => `line ${i}\n`);
  const value = fixture(null, lines.join(""));
  const rows = value.rows.getMockImplementation()!;
  let arrived!: () => void;
  const secondPage = new Promise<void>(resolve => { arrived = resolve; });
  let expired = true, held = true;
  value.rows.mockImplementation(async (...args) => {
    if (held && args[2].offset === 200) { held = false; arrived(); return new Promise<never>(() => {}); }
    if (expired && args[2].offset === 0) {
      // The host dropped the view while both first pages were in flight.
      await secondPage; expired = false;
      throw Object.assign(new Error("Expired"), { code: "source_view_not_found" });
    }
    return rows(...args);
  });
  render(() => <SourceReader access={value.access} path="example.ts" />);
  await waitFor(() => expect(screen.getByText("line 0")).toBeTruthy());
  expect(value.rows.mock.calls.filter(call => call[2].offset === 200).length).toBeGreaterThan(1);
});

it("does not read a released view again after its first window is cancelled", async () => {
  const value = fixture(null, Array.from({ length: 2000 }, (_, i) => `line ${i}\n`).join(""));
  // The chat that addressed the view was deleted.
  value.rows.mockRejectedValue(Object.assign(new Error("Chat deleted"), { code: "session_not_found" }));
  const ready = vi.fn();
  render(() => <SourceReader access={value.access} path="example.ts" onReady={ready} />);
  // Reading the released view again would cancel at once and never settle the reader.
  await waitFor(() => expect(ready).toHaveBeenLastCalledWith(true));
  expect(screen.queryByText("line 0")).toBeNull();
});

it("ignores an older same-projection revealLine that resolves after a newer revealLine", async () => {
  const lines = Array.from({ length: 12 }, (_, i) => `line-${i + 1}\n`).join("");
  const rows: SourceReaderRow[] = [
    ...Array.from({ length: 4 }, (_, index) => ({
      index,
      end: index + 1,
      kind: "equal" as const,
      text: `line-${index + 1}\n`,
      before_line: index + 1,
      after_line: index + 1,
      changed: [],
    })),
    { index: 4, end: 6, kind: "gap" as const, text: "", before_line: 5, after_line: 5, changed: [] },
    ...Array.from({ length: 6 }, (_, i) => {
      const index = i + 6;
      return {
        index,
        end: index + 1,
        kind: "equal" as const,
        text: `line-${index + 1}\n`,
        before_line: index + 1,
        after_line: index + 1,
        changed: [],
      };
    }),
  ];
  const frameObj: SourceComparisonFrame = {
    kind: "comparison",
    view_id: "view-same",
    intent_revision: "1",
    projection_revision: "1",
    anchor: { row: 0 },
    span: { start: 0, end: 12 },
    extent: { rows: 12, complete: true },
    rows,
  };
  let firstLocateEntered!: () => void;
  const firstEntered = new Promise<void>((resolve) => { firstLocateEntered = resolve; });
  let releaseFirst!: (value: { anchor: { row: number } }) => void;
  const firstLocate = new Promise<{ anchor: { row: number } }>((resolve) => {
    releaseFirst = resolve;
  });
  const reveal = vi.fn(async (row: number) => ({ ...frameObj, anchor: { row } }));
  const unfold = vi.fn(async () => undefined);
  const content = vi.fn(async () => lines);
  const access: SourceReaderAccess = {
    summary: vi.fn(async () => ({
      change: "changed" as const,
      rows: 12,
      before: { lines: 12, sha256: "b" },
      after: { lines: 12, sha256: "a" },
    })),
    content,
    selection: vi.fn(async () => lines),
    presentation: vi.fn(async () => ({
      state: () => ({
        id: "view-same",
        state: "ready" as const,
        intent_revision: "1",
        projection_revision: "1",
        extent: { rows: 12, complete: true },
      }),
      subscribe: () => () => {},
      attach: () => () => {},
      ready: async () => undefined,
      isReleased: () => false,
      close: async () => undefined,
      refresh: async () => undefined,
      mode: async () => undefined,
      unfold,
      locate: vi.fn(async ({ line }: { line: number }) => {
        if (line === 2) {
          firstLocateEntered();
          return firstLocate;
        }
        return { anchor: { row: line - 1 } };
      }),
      reveal,
      frame: vi.fn(async () => frameObj),
      frameAt: vi.fn(async () => frameObj),
    })),
  } as unknown as SourceReaderAccess;

  let handle: SourceReaderHandle | undefined;
  render(() => <SourceReader access={access} path="example.ts" onHandle={(h) => { handle = h; }} />);
  await waitFor(() => expect(handle).toBeDefined());
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("line-1"));

  const older = handle!.revealLine(2, 1);
  await firstEntered;
  const newer = handle!.revealLine(8, 1);
  await newer;
  releaseFirst({ anchor: { row: 1 } });
  await older;

  expect(reveal.mock.calls.map((c) => c[0])).toEqual([7]);
  const editor = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  const selectedLine = editor.state.doc.lineAt(editor.state.selection.main.head).text;
  expect(selectedLine).toBe("line-8");
  expect(await handle!.content()).toBe(lines);
  fireEvent.click(screen.getByTestId("source-reader-gap"));
  await waitFor(() => expect(unfold).toHaveBeenCalledWith(4, 6));
});

it("keeps select-all copy and handle.content aligned with the still-painted deletion during a pending changed replacement", async () => {
  const first = fixture("before-only\n", null);
  const firstContent = vi.spyOn(first.access, "content");
  const second = fixture("second-before\n", "second-after\n");
  const secondContent = vi.spyOn(second.access, "content");
  let releaseSecondPresentation!: () => void;
  const secondPresentationGate = new Promise<void>((resolve) => { releaseSecondPresentation = resolve; });
  const originalPresentation = second.access.presentation.bind(second.access);
  vi.spyOn(second.access, "presentation").mockImplementation(async (...args) => {
    await secondPresentationGate;
    return originalPresentation(...args);
  });

  const [currentAccess, setCurrentAccess] = createSignal<SourceReaderAccess>(first.access);
  let handle: SourceReaderHandle | undefined;
  render(() => <SourceReader access={currentAccess()} path="example.ts" onHandle={(h) => { handle = h; }} />);
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("before-only"));

  setCurrentAccess(second.access);
  flush();
  await waitFor(() => expect(second.access.presentation).toHaveBeenCalled());

  expect(await handle!.content()).toBe("before-only\n");
  expect(firstContent).toHaveBeenLastCalledWith("before");
  expect(secondContent).not.toHaveBeenCalled();

  const editor = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  editor.contentDOM.dispatchEvent(new KeyboardEvent("keydown", { key: "a", ctrlKey: true, metaKey: true, bubbles: true, cancelable: true }));
  const writeText = vi.fn(async (_text: string) => undefined);
  const originalClipboard = navigator.clipboard;
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  try {
    const copyEvent = new Event("copy", { bubbles: true, cancelable: true }) as ClipboardEvent;
    editor.contentDOM.dispatchEvent(copyEvent);
    await waitFor(() => expect(firstContent).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(writeText).toHaveBeenCalledExactlyOnceWith("before-only\n"));
  } finally {
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: originalClipboard });
  }
  expect(firstContent).toHaveBeenLastCalledWith("before");
  expect(secondContent).not.toHaveBeenCalled();

  releaseSecondPresentation();
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("second-after"));
  expect(await handle!.content()).toBe("second-after\n");
  expect(secondContent).toHaveBeenLastCalledWith("after");
});

it("reports a refused clipboard copy as a notice without poisoning the reader comparison error", async () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const f = fixture("line one\nline two\n", "line one\nline two\n");
  render(() => <SourceReader projectId="project" access={f.access} path="example.ts" />);
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("line one"));

  const editor = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  editor.contentDOM.dispatchEvent(new KeyboardEvent("keydown", { key: "a", ctrlKey: true, metaKey: true, bubbles: true, cancelable: true }));
  const writeText = vi.fn(async () => { throw new Error("clipboard denied"); });
  const originalClipboard = navigator.clipboard;
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  try {
    editor.contentDOM.dispatchEvent(new Event("copy", { bubbles: true, cancelable: true }) as ClipboardEvent);
    await waitFor(() => {
      const notices = [...store.index().values()].flat();
      expect(notices.some((n) => n.code === "clipboard_write_failed")).toBe(true);
    });
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.getByTestId("source-reader").textContent).toContain("line one");
  } finally {
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: originalClipboard });
    registerNoticePublisher(null);
  }
});

it("clears painted source on failed replacement after a real selection and positive copy control", async () => {
  const store = createNoticeStore();
  registerNoticePublisher(store);
  const first = fixture("alpha\nbeta\n", "alpha\nbeta\n");
  const failing = fixture("gamma\n", "delta\n");
  failing.rows.mockRejectedValue(new Error("Replacement unavailable"));
  const failingContent = vi.spyOn(failing.access, "content");

  const [currentAccess, setCurrentAccess] = createSignal<SourceReaderAccess>(first.access);
  let handle: SourceReaderHandle | undefined;
  render(() => <SourceReader projectId="project" access={currentAccess()} path="example.ts" onHandle={(h) => { handle = h; }} />);
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("alpha"));

  const editor = EditorView.findFromDOM(document.querySelector(".cm-editor")!)!;
  editor.dispatch({ selection: { anchor: 0, head: 5 } });
  expect(editor.state.sliceDoc(editor.state.selection.main.from, editor.state.selection.main.to)).toBe("alpha");
  expect(await handle!.content()).toBe("alpha\nbeta\n");

  setCurrentAccess(failing.access);
  flush();
  await waitFor(() => {
    const rows = selectProjectNoticeGroups(store.index()).find((group) => group.projectId === "project")?.notices ?? [];
    expect(rows).toMatchObject([{ code: "source_comparison_unavailable", message: "Replacement unavailable" }]);
  });

  await expect(handle!.content()).rejects.toThrow("No source comparison is currently displayed.");
  expect(failingContent).not.toHaveBeenCalled();
});

it("recovers projection following and range loading when a rejected revealLine supersedes an offscreen revealRow", async () => {
  const totalRows = 600;
  const makeFrame = (start: number, projectionRevision: number, withGap = false): SourceComparisonFrame => {
    const end = Math.min(totalRows, start + 200);
    const rows: SourceReaderRow[] = [];
    for (let index = start; index < end; index++) {
      if (withGap && index === start + 2) {
        rows.push({ index, end: index + 2, kind: "gap", text: "", before_line: index + 1, after_line: index + 1, changed: [] });
        index++;
        continue;
      }
      rows.push({
        index,
        end: index + 1,
        kind: "equal",
        text: `row-${index}\n`,
        before_line: index + 1,
        after_line: index + 1,
        changed: [],
      });
    }
    return {
      kind: "comparison",
      view_id: "view-nav",
      intent_revision: "1",
      projection_revision: String(projectionRevision),
      anchor: { row: start },
      span: { start, end },
      extent: { rows: totalRows, complete: true },
      rows,
    };
  };

  let projectionRevision = 1;
  const listeners = new Set<() => void>();
  let staleRevealEntered!: () => void;
  const staleEntered = new Promise<void>((resolve) => { staleRevealEntered = resolve; });
  let rejectStaleReveal!: (cause: Error) => void;
  const staleRevealPromise = new Promise<SourceComparisonFrame>((_resolve, reject) => { rejectStaleReveal = reject; });
  const frameAt = vi.fn(async () => makeFrame(0, projectionRevision, true));
  const unfold = vi.fn(async () => undefined);

  const access: SourceReaderAccess = {
    summary: vi.fn(async () => ({
      change: "changed" as const,
      rows: totalRows,
      before: { lines: totalRows, sha256: "b1" },
      after: { lines: totalRows, sha256: "a1" },
    })),
    content: vi.fn(async () => "full\n"),
    selection: vi.fn(async () => "full\n"),
    presentation: vi.fn(async () => ({
      state: () => ({
        id: "view-nav",
        state: "ready" as const,
        intent_revision: "1",
        projection_revision: String(projectionRevision),
        extent: { rows: totalRows, complete: true },
      }),
      subscribe: (listener: () => void) => {
        listeners.add(listener);
        return () => listeners.delete(listener);
      },
      attach: () => () => {},
      ready: async () => undefined,
      isReleased: () => false,
      close: async () => undefined,
      refresh: async () => undefined,
      mode: async () => undefined,
      unfold,
      locate: vi.fn(async () => { throw new Error("locate rejected"); }),
      reveal: vi.fn(() => {
        staleRevealEntered();
        return staleRevealPromise;
      }),
      frame: vi.fn(async (offset: number) => makeFrame(offset, projectionRevision, offset === 0)),
      frameAt,
    })),
  } as unknown as SourceReaderAccess;

  let handle: SourceReaderHandle | undefined;
  render(() => <SourceReader access={access} path="example.ts" onHandle={(h) => { handle = h; }} />);
  await waitFor(() => expect(handle).toBeDefined());
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("row-0"));

  const stale = handle!.revealRow(550);
  await staleEntered;
  const current = handle!.revealLine(20, 1);
  await expect(current).rejects.toThrow("locate rejected");

  rejectStaleReveal(new Error("stale offscreen reveal failed"));
  await expect(stale).resolves.toBeUndefined();

  projectionRevision = 2;
  for (const listener of listeners) listener();
  await waitFor(() => expect(frameAt).toHaveBeenCalledTimes(1));

  fireEvent.click(screen.getByTestId("source-reader-gap"));
  await waitFor(() => expect(unfold).toHaveBeenCalledWith(2, 4));
});

it("prevents a stale offscreen reveal from resetting navigation state after an access switch", async () => {
  const makeSessionAccess = (viewId: string) => {
    let projectionRevision = 1;
    const listeners = new Set<() => void>();
    let revealEntered!: () => void;
    const entered = new Promise<void>((resolve) => { revealEntered = resolve; });
    let settleReveal!: () => void;
    const revealGate = new Promise<void>((resolve) => { settleReveal = resolve; });
    const makeFrame = (start: number, rev = projectionRevision): SourceComparisonFrame => ({
      kind: "comparison",
      view_id: viewId,
      intent_revision: "1",
      projection_revision: String(rev),
      anchor: { row: start },
      span: { start, end: Math.min(600, start + 200) },
      extent: { rows: 600, complete: true },
      rows: Array.from({ length: Math.min(200, 600 - start) }, (_, i) => ({
        index: start + i,
        end: start + i + 1,
        kind: "equal" as const,
        text: `${viewId}-row-${start + i}\n`,
        before_line: start + i + 1,
        after_line: start + i + 1,
        changed: [],
      })),
    });
    let followed = false;
    const frameAt = vi.fn(async () => {
      followed = true;
      return makeFrame(0, projectionRevision);
    });
    const access: SourceReaderAccess = {
      summary: vi.fn(async () => ({
        change: "changed" as const,
        rows: 600,
        before: { lines: 600, sha256: `${viewId}-b` },
        after: { lines: 600, sha256: `${viewId}-a` },
      })),
      content: vi.fn(async () => `${viewId}\n`),
      selection: vi.fn(async () => `${viewId}\n`),
      presentation: vi.fn(async () => ({
        state: () => ({
          id: viewId,
          state: "ready" as const,
          intent_revision: "1",
          projection_revision: String(projectionRevision),
          extent: { rows: 600, complete: true },
        }),
        subscribe: (listener: () => void) => {
          listeners.add(listener);
          return () => listeners.delete(listener);
        },
        attach: () => () => {},
        ready: async () => undefined,
        isReleased: () => false,
        close: async () => undefined,
        refresh: async () => undefined,
        mode: async () => undefined,
        unfold: async () => undefined,
        locate: vi.fn(async () => ({ anchor: { row: 0 } })),
        reveal: vi.fn(async (row: number) => {
          const revAtStart = projectionRevision;
          revealEntered();
          await revealGate;
          return makeFrame(row, revAtStart);
        }),
        frame: vi.fn(async (offset: number) => makeFrame(offset, followed ? projectionRevision : 1)),
        frameAt,
      })),
    } as unknown as SourceReaderAccess;
    return {
      access,
      entered,
      settleReveal,
      frameAt,
      bumpProjection: () => {
        projectionRevision++;
        for (const listener of listeners) listener();
      },
    };
  };

  const first = makeSessionAccess("view-a");
  const second = makeSessionAccess("view-b");
  const [currentAccess, setCurrentAccess] = createSignal<SourceReaderAccess>(first.access);
  let handle: SourceReaderHandle | undefined;
  render(() => <SourceReader access={currentAccess()} path="example.ts" onHandle={(h) => { handle = h; }} />);
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("view-a-row-0"));

  const navA = handle!.revealRow(550);
  await first.entered;

  setCurrentAccess(second.access);
  flush();
  await waitFor(() => expect(screen.getByTestId("source-reader").textContent).toContain("view-b-row-0"));

  const navB = handle!.revealRow(550);
  await second.entered;

  // Settling the prior access's stale reveal must not clear navigating for the active access.
  first.settleReveal();
  await expect(navA).resolves.toBeUndefined();
  second.bumpProjection();
  await Promise.resolve();
  expect(second.frameAt).not.toHaveBeenCalled();

  // Once the active access's own navigation settles, projection following resumes.
  second.settleReveal();
  await expect(navB).resolves.toBeUndefined();
  await waitFor(() => expect(second.frameAt).toHaveBeenCalledTimes(1));
});
