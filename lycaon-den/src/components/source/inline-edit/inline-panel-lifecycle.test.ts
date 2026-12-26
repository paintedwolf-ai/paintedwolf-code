// @vitest-environment jsdom
import { flush } from "solid-js";
import { EditorState } from "@codemirror/state";
import type { EditorView } from "@codemirror/view";
import { afterEach, describe, expect, it, vi } from "vitest";
import { tryConsumeEscapeLadder } from "../../../find/escape-ladder.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { submitInlineEditPanel, type EditorActionContext } from "./run-editor-action.ts";
import { closeInlineEdit, inlineEditOpen, inlineEditRunning, openInlineEdit, resetInlineEditForTests, setInlineEditRunning } from "./inline-edit-controller.ts";

vi.mock("./editor-action-client.ts", () => ({
  editorActionOutput: () => "edits",
  runEditorAction: vi.fn().mockResolvedValue({ actionMessageId: "action", actionOrd: 2 }),
}));

afterEach(resetInlineEditForTests);

describe("inline action completion", () => {
  it.each([false, true])("dismisses the inline panel through Escape with running=%s", (running) => {
    flush(() => {
      openInlineEdit({
        projectId: "project", rootId: "root", path: "a.txt", bufferKey: "a",
        scope: { kind: "selection", startLine: 1, endLine: 1 },
        mode: { kind: "inline" }, anchor: { top: 0, left: 0, width: 300 },
      });
      setInlineEditRunning(running);
    });
    expect(inlineEditOpen()).not.toBeNull();

    expect(flush(() => tryConsumeEscapeLadder())).toBe(true);
    expect(inlineEditOpen()).toBeNull();
    expect(inlineEditRunning()).toBe(false);
  });

  it.each([
    { kind: "inline" as const },
    { kind: "rename" as const, symbolName: "before" },
  ].flatMap((mode) => [true, false].map((changed) => ({ mode, changed }))))("settles $mode.kind with changed=$changed", async ({ mode, changed }) => {
    flush(() => openInlineEdit({
      projectId: "project", rootId: "root", path: "a.txt", bufferKey: "a",
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode, anchor: { top: 0, left: 0, width: 300 },
    }));
    const getProjectSource = vi.fn()
      .mockResolvedValueOnce({ content: "before", sha256: "before-sha", encoding: "utf-8" })
      .mockResolvedValueOnce({ content: changed ? "after" : "before", sha256: changed ? "after-sha" : "before-sha", encoding: "utf-8" });
    const onHunkReview = vi.fn();
    const ctx: EditorActionContext = {
      client: stubClient({ getProjectSource }), projectId: "project", sessionId: "session",
      rootId: "root", path: "a.txt", bufferKey: "a", rootLabel: "root", multiRoot: false,
      view: { state: EditorState.create({ doc: "before" }) } as EditorView, hostEl: null, contentSha256: null, dirty: false,
      ensureCleanDisk: async () => "proceed", onHunkReview, onError: vi.fn(),
    };
    const submitted = submitInlineEditPanel(ctx, "after");
    flush();
    expect(inlineEditRunning()).toBe(true);
    flush(closeInlineEdit);
    expect(inlineEditOpen()?.mode).toEqual(mode);

    await submitted;
    flush();
    if (changed) {
      expect(onHunkReview).toHaveBeenCalledOnce();
      expect(inlineEditOpen()).toBeNull();
    } else {
      expect(onHunkReview).not.toHaveBeenCalled();
      expect(inlineEditOpen()?.mode).toEqual(mode);
    }
    expect(inlineEditRunning()).toBe(false);
  });
});
