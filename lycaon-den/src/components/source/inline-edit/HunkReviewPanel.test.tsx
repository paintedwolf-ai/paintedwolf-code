// @vitest-environment jsdom
import { undo } from "@codemirror/commands";
import { Text } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { completeFilesEditorAttach, mountedFilesEditorView, notifyFilesEditorViewChanged, resetFilesEditorHostForTests,
  setFilesEditorPresented } from "../../../files/editor/files-editor-host.ts";
import { createSourceEditorState } from "../editor/codemirror-theme.ts";
import { HunkReviewPanel } from "./HunkReviewPanel.tsx";

const KEY = "root:src/file.ts";

afterEach(() => {
  cleanup();
  resetFilesEditorHostForTests();
  document.body.replaceChildren();
});

function open(before: string, after: string, editable = true) {
  const host = document.body.appendChild(document.createElement("div"));
  const handlers = { onCursorChange: notifyFilesEditorViewChanged };
  const view = new EditorView({ state: createSourceEditorState({ surface: "files", doc: after, editable, handlers }), parent: host });
  completeFilesEditorAttach({ projectId: "project", key: KEY, path: "src/file.ts", view, handlers, host });
  const onClose = vi.fn();
  render(() => (
    <HunkReviewPanel original={Text.of(before.split("\n"))} view={mountedFilesEditorView("project", KEY)} onClose={onClose} />
  ));
  const press = (name: "accept" | "restore", row = 0) =>
    flush(() => fireEvent.click(screen.getAllByTestId(`hunk-review-${name}`)[row]!));
  const type = (from: number, insert: string) => {
    view.dispatch({ changes: { from, insert }, userEvent: "input.type" });
    flush();
  };
  return { view, onClose, press, type, text: () => view.state.doc.toString() };
}

describe("HunkReviewPanel", () => {
  it("accepts single changes, leaves the document alone and closes after the last decision", () => {
    const { onClose, press, text } = open("one\ntwo\nthree", "ONE\ntwo\nTHREE\nfour");
    expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(2);
    press("accept");
    expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(1);
    expect(screen.getByTestId("hunk-review-row").textContent).toContain("+ THREE");
    press("accept");
    expect(onClose).toHaveBeenCalledOnce();
    expect(text()).toBe("ONE\ntwo\nTHREE\nfour");
  });

  it("restores a change in the open document and keeps what was typed there since", () => {
    const { press, type, text } = open("one\ntwo\nthree\nfour\nfive", "ONE\ntwo\nthree\nfour\nFIVE");
    type(0, "typed above\ntwo\n");
    type(text().indexOf("four"), "typed below\n");
    const last = screen.getAllByTestId("hunk-review-row").length - 1;
    expect(screen.getAllByTestId("hunk-review-row")[last]!.textContent).toContain("+ FIVE");
    press("restore", last);
    expect(text()).toBe("typed above\ntwo\nONE\ntwo\nthree\ntyped below\nfour\nfive");
  });

  it("returns to the editor, and Undo brings the change back into the review", () => {
    const { view, press, text } = open("one\ntwo\nthree\nfour", "ONE\ntwo\nthree\nFOUR");
    press("restore");
    expect(text()).toBe("one\ntwo\nthree\nFOUR");
    expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(1);
    expect(document.activeElement).toBe(view.contentDOM);
    undo(view);
    flush();
    expect(text()).toBe("ONE\ntwo\nthree\nFOUR");
    expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(2);
  });

  it("waits while another file is shown and keeps its decisions", () => {
    const { press } = open("one\ntwo\nthree", "ONE\ntwo\nTHREE");
    press("accept");
    flush(() => setFilesEditorPresented("project", KEY, false));
    expect(screen.queryByTestId("hunk-review-panel")).toBeNull();
    flush(() => setFilesEditorPresented("project", KEY, true));
    expect(screen.getAllByTestId("hunk-review-row")).toHaveLength(1);
  });

  it("offers no restore in a document that cannot be edited", () => {
    open("one", "ONE", false);
    expect(screen.queryByTestId("hunk-review-restore")).toBeNull();
    expect(screen.getByTestId("hunk-review-accept")).toBeTruthy();
  });
});
