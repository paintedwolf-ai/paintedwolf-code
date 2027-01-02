// @vitest-environment jsdom
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createMemo, createRoot, flush } from "solid-js";
import { createLycaonClient } from "../../api/client-impl.ts";
import { resetContributionStoreForTest, seedContributionFrameForTest } from "../../contributions/contribution-store.ts";
import { dispatchContributionCommand } from "../../contributions/dispatch.ts";
import { STOCK_FRAME } from "../../contributions/stock-frame.generated.ts";
import { filesCommandContext } from "./files-command-context.ts";
import { beginFilesEditorAttach, completeFilesEditorAttach, mountedFilesEditorView,
  notifyFilesEditorViewChanged, resetFilesEditorHostForTests, setFilesEditorPresented,
  softDetachFilesEditor } from "../editor/files-editor-host.ts";
import { createSourceEditorState } from "../../components/source/editor/codemirror-theme.ts";

const buffer = { key: "file", kind: "text" as const, rootId: "root", path: "orchard.ts", documentRevision: 7, writable: true };
afterEach(() => resetFilesEditorHostForTests());

function attach(doc: string) {
  const host = document.createElement("div");
  const handlers = { onCursorChange: notifyFilesEditorViewChanged };
  const view = new EditorView({ state: createSourceEditorState({ surface: "files", doc, handlers }), parent: host });
  completeFilesEditorAttach({ projectId: "project", key: buffer.key, path: buffer.path, view, handlers, host });
  return { view, host };
}

describe("editor command targets", () => {
  it.each([
    { label: "chat default", branchId: undefined, query: "" },
    { label: "project folder", branchId: "", query: "?checkout_target=project" },
    { label: "linked tab", branchId: "worktree:11111111-1111-4111-8111-111111111111", query: "?worktree_id=11111111-1111-4111-8111-111111111111" },
  ])("keeps the $label selection through command dispatch and an admission retry", async ({ branchId, query }) => {
    const { view } = attach("one\ntwo");
    view.dispatch({ selection: { anchor: 0, head: 4 } });
    const tab = { ...buffer, branchId };
    const captured = filesCommandContext(tab, view).context;
    tab.branchId = "worktree:22222222-2222-4222-8222-222222222222";
    tab.documentRevision++;
    view.dispatch({ selection: { anchor: 5 } });
    const client = createLycaonClient({ baseUrl: "http://127.0.0.1:8787", apiToken: "fixture" });
    const fetchMock = vi.fn<typeof fetch>()
      .mockResolvedValueOnce(new Response(null, { status: 429, headers: { "Retry-After": "0" } }))
      .mockResolvedValueOnce(Response.json({ status: "accepted", message_id: "receipt", frame_revision: STOCK_FRAME.frame_revision }));
    vi.stubGlobal("fetch", fetchMock);
    seedContributionFrameForTest(STOCK_FRAME);
    try {
      const command = "painted-wolf/platform:editor-verb-summarize";
      const result = await dispatchContributionCommand(command, { client, projectId: "project", sessionId: "chat" }, captured);
      expect(result).toMatchObject({ ok: true, messageId: "receipt" });
      expect(fetchMock).toHaveBeenCalledTimes(2);
      const [first, retry] = fetchMock.mock.calls;
      expect(first![0]).toBe(`http://127.0.0.1:8787/v1/sessions/chat/commands/${encodeURIComponent(command)}/invoke${query}`);
      expect(retry![0]).toBe(first![0]);
      expect(retry![1]?.body).toBe(first![1]?.body);
      const sent = JSON.parse(String(first![1]?.body));
      expect(sent.operation_id).toEqual(expect.any(String));
      expect(sent.context).toEqual({
        root_id: buffer.rootId, path: buffer.path, document_revision: 7, start_line: 1, end_line: 1,
      });
    } finally {
      vi.unstubAllGlobals();
      resetContributionStoreForTest();
    }
  });

  it("uses only host grammar metadata for the current path", () => {
    const { view } = attach("orchard");
    const language = { path: buffer.path, name: "typescript" };
    expect(filesCommandContext({ ...buffer, language }, view).facts.language).toBe("typescript");
    expect(filesCommandContext({ ...buffer, path: "orchard.py", language }, view).facts.language).toBeNull();
    expect(filesCommandContext(buffer, view).facts.language).toBeNull();
  });
  it("republishes selection facts when the anchor moves but the caret stays put", () => {
    const { view } = attach("orchard");
    view.dispatch({ selection: { anchor: 7 } });
    const { selected, dispose } = createRoot((dispose) => ({
      dispose,
      selected: createMemo(() => {
        const mounted = mountedFilesEditorView("project", buffer.key);
        return mounted ? filesCommandContext(buffer, mounted).facts.hasSelection : false;
      }),
    }));
    try {
      expect(selected()).toBe(false);
      view.dispatch({ selection: { anchor: 0, head: 7 } });
      flush();
      expect(selected()).toBe(true);
      view.dispatch({ selection: { anchor: 7 } });
      flush();
      expect(selected()).toBe(false);
    } finally {
      dispose();
    }
  });
  it.each([{ anchor: 0, head: 4 }, { anchor: 4, head: 0 }])("keeps exclusive line boundaries for $anchor → $head", (selection) => {
    const { view } = attach("one\ntwo\nthree");
    view.dispatch({ selection });
    const target = filesCommandContext(buffer, view);
    expect(target.facts.hasSelection).toBe(true);
    expect(target.context).toEqual({ root_id: "root", path: "orchard.ts", document_revision: 7, start_line: 1, end_line: 1 });
  });

  it("distinguishes a caret from a selection on the same line and retains symbol coordinates", () => {
    const { view } = attach("orchard");
    view.dispatch({ selection: { anchor: 7 } });
    expect(filesCommandContext(buffer, view).context).not.toHaveProperty("end_line");
    view.dispatch({ selection: { anchor: 0, head: 7 } });
    const target = filesCommandContext(buffer, view);
    expect(target.facts).toMatchObject({ hasSelection: true, symbol: "orchard" });
    expect(target.context).toMatchObject({ symbol: "orchard", start_line: 1, end_line: 1 });
  });

  it("removes unavailable views and restores the same retained selection on reattachment", () => {
    const { view, host } = attach("orchard");
    view.dispatch({ selection: { anchor: 0, head: 7 } });
    expect(mountedFilesEditorView("other-project", buffer.key)).toBeNull();
    setFilesEditorPresented("project", buffer.key, false);
    expect(mountedFilesEditorView("project", buffer.key)).toBeNull();
    setFilesEditorPresented("project", buffer.key, true);
    softDetachFilesEditor("project", buffer.key, host);
    expect(mountedFilesEditorView("project", buffer.key)).toBeNull();
    beginFilesEditorAttach({ projectId: "project", key: buffer.key, path: buffer.path, draft: "orchard", host });
    expect(mountedFilesEditorView("project", buffer.key)).toBe(view);
    expect(filesCommandContext(buffer, view).facts.hasSelection).toBe(true);
  });

  it("does not claim a read-only view can edit", () => {
    const { view } = attach("orchard");
    view.setState(EditorState.create({ doc: "orchard", extensions: EditorState.readOnly.of(true) }));
    expect(filesCommandContext(buffer, view).facts.editable).toBe(false);
  });
});
