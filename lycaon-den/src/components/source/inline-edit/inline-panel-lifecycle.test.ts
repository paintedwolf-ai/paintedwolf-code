// @vitest-environment jsdom
import { flush } from "solid-js";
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
      checkoutTarget: "project", rootId: "root", path: "a.txt", bufferKey: "a", rootLabel: "root", multiRoot: false,
      view: {} as EditorView, hostEl: null, contentSha256: null, dirty: false,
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

  it("reads before and after from the active tab checkout when two checkouts hold the same path", async () => {
    flush(() => openInlineEdit({
      projectId: "project", rootId: "root", path: "a.txt", bufferKey: "a-wt2",
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode: { kind: "inline" }, anchor: { top: 0, left: 0, width: 300 },
    }));
    const checkouts: Record<string, { content: string; sha256: string }> = {
      default: { content: "main-bytes", sha256: "main-sha" },
      "wt-2": { content: "wt2-before", sha256: "wt2-before-sha" },
    };
    let wt2Reads = 0;
    const getProjectSource = vi.fn(
      async (
        _projectId: string,
        _path: string,
        opts?: { rootId?: string; sessionId?: string; worktreeId?: string | readonly string[] },
      ) => {
        const key = typeof opts?.worktreeId === "string" ? opts.worktreeId : "default";
        if (key === "wt-2") {
          wt2Reads += 1;
          if (wt2Reads === 2) {
            checkouts["wt-2"] = { content: "wt2-after", sha256: "wt2-after-sha" };
          }
        }
        return { ...checkouts[key]!, encoding: "utf-8" as const };
      },
    );
    const onHunkReview = vi.fn();
    const ctx: EditorActionContext = {
      client: stubClient({ getProjectSource }),
      projectId: "project",
      sessionId: "session",
      rootId: "root",
      worktreeId: "wt-2",
      path: "a.txt",
      bufferKey: "a-wt2",
      rootLabel: "root",
      multiRoot: false,
      view: {} as EditorView,
      hostEl: null,
      contentSha256: null,
      dirty: false,
      ensureCleanDisk: async () => "proceed",
      onHunkReview,
      onError: vi.fn(),
    };

    await submitInlineEditPanel(ctx, "edit");
    flush();

    expect(getProjectSource).toHaveBeenCalledTimes(2);
    expect(getProjectSource).toHaveBeenNthCalledWith(1, "project", "a.txt", {
      rootId: "root",
      sessionId: "session",
      worktreeId: "wt-2",
    });
    expect(getProjectSource).toHaveBeenNthCalledWith(2, "project", "a.txt", {
      rootId: "root",
      sessionId: "session",
      worktreeId: "wt-2",
    });
    expect(onHunkReview).toHaveBeenCalledWith(expect.objectContaining({
      checkout: { worktreeId: "wt-2" },
      before: "wt2-before",
      after: "wt2-after",
      headSha256: "wt2-after-sha",
    }));
  });
});
