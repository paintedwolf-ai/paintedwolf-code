import { afterEach, describe, expect, it, vi } from "vitest";
import { EditorState } from "@codemirror/state";
import type { EditorView } from "@codemirror/view";
import { stubClient } from "../../../test/client-fixture.ts";
import { seedStockFrame } from "../../../contributions/stock-frame-test.ts";
import { resetContributionStoreForTest } from "../../../contributions/contribution-store.ts";
import { selectionVerbById } from "../verbs/selection-verbs.ts";
import { assistantProseAfterOrd } from "./assistant-prose.ts";
import { resolveScopeForView, runSelectionVerbAction, type EditorActionContext } from "./run-editor-action.ts";

describe("assistantProseAfterOrd", () => {
  it("never reuses an assistant response from before the action", () => {
    expect(assistantProseAfterOrd([
      { role: "assistant", content: "stale response", ord: 4 },
      { role: "user", content: "new action", ord: 5 },
    ], 4)).toBeNull();
  });

  it("excludes the response belonging to a later user submission", () => {
    expect(assistantProseAfterOrd([
      { role: "assistant", content: "action response", ord: 6 },
      { role: "user", origin: "host", content: "host wake", ord: 7 },
      { role: "assistant", content: "final action response", ord: 8 },
      { role: "user", origin: "user", content: "another request", ord: 9 },
      { role: "assistant", content: "unrelated response", ord: 10 },
    ], 5)).toBe("final action response");
  });

  it("returns the newest assistant response after the action boundary", () => {
    expect(assistantProseAfterOrd([
      { role: "assistant", content: "stale response", ord: 4 },
      { role: "assistant", content: " first response ", ord: 6 },
      { role: "assistant", content: " final response ", ord: 8 },
    ], 4)).toBe("final response");
  });
});

describe("resolveScopeForView", () => {
  it("pairs selection and document line count from the pre-await snapshot", async () => {
    const initialDoc = Array.from({ length: 10 }, (_, i) => `line ${i + 1}`).join("\n");
    const mutatedDoc = Array.from({ length: 25 }, (_, i) => `line ${i + 1}`).join("\n");
    const initialState = EditorState.create({
      doc: initialDoc,
      selection: { anchor: initialDoc.indexOf("line 6") },
    });
    const fakeView = { state: initialState } as unknown as EditorView;

    let resolveSymbols!: (value: { sha256: string; symbols: Array<{ name: string; kind: string; line: number }> }) => void;
    const pendingSymbols = new Promise<{ sha256: string; symbols: Array<{ name: string; kind: string; line: number }> }>((resolve) => {
      resolveSymbols = resolve;
    });
    const client = stubClient({
      listProjectSourceSymbols: vi.fn(() => pendingSymbols as never),
    });

    const scopePromise = resolveScopeForView({
      client,
      projectId: "proj-snapshot",
      rootId: "root-1",
      path: "src/example.ts",
      contentSha256: "sha-before-edit",
      view: fakeView,
    } as never);

    // Mutate view.state while symbol fetch is awaiting.
    (fakeView as { state: EditorState }).state = EditorState.create({ doc: mutatedDoc });

    resolveSymbols({
      sha256: "sha-before-edit",
      symbols: [{ name: "targetFn", kind: "function", line: 5 }],
    });
    const scope = await scopePromise;

    expect(scope.startLine).toBe(5);
    expect(scope.endLine).toBe(10);
  });
});

describe("runSelectionVerbAction revision refusal", () => {
  afterEach(() => {
    resetContributionStoreForTest();
  });

  it("surfaces host refusal and opens no hunk review when a document revision is absent", async () => {
    seedStockFrame();
    const state = EditorState.create({ doc: "const value = 1;\n", selection: { anchor: 0, head: 16 } });
    const fakeView = { state, dispatch: vi.fn() } as unknown as EditorView;
    const onHunkReview = vi.fn();
    const onError = vi.fn();
    const invokeSessionCommand = vi.fn(async (_sessionId: string, _commandId: string, body: { context?: { document_revision?: number } }) => {
      if (body.context?.document_revision === undefined) {
        return { status: "failed" as const, error: { message: "Document revision is required to edit this file." } };
      }
      return { status: "succeeded" as const, message_id: "msg-1" };
    });
    const client = stubClient({
      listProjectSourceSymbols: vi.fn(async () => ({ sha256: "sha-1", symbols: [] })),
      listSessionMessages: vi.fn(async () => ({ messages: [], has_more: false })),
      getProjectSource: vi.fn(async () => ({
        file_id: "file-1",
        version_id: "v-1",
        workspace_id: "ws-1",
        workspace_kind: "project",
        path: "src/example.ts",
        content: "const value = 1;\n",
        sha256: "sha-1",
        encoding: "utf-8",
        writable: true,
        over_limit: false,
        binary: false,
        size_bytes: 17,
      })),
      invokeSessionCommand: invokeSessionCommand as never,
    });

    const ctx: EditorActionContext = {
      client,
      projectId: "proj-no-rev",
      sessionId: "sess-1",
      rootId: "root-1",
      checkoutTarget: "project",
      path: "src/example.ts",
      bufferKey: "root-1:src/example.ts",
      documentId: null,
      rootLabel: "repo",
      multiRoot: false,
      view: fakeView,
      hostEl: null,
      contentSha256: "sha-1",
      dirty: false,
      ensureCleanDisk: async () => "proceed",
      onHunkReview,
      onError,
    };

    await runSelectionVerbAction(ctx, { verb: selectionVerbById("document") });

    expect(invokeSessionCommand).toHaveBeenCalledTimes(1);
    expect(invokeSessionCommand.mock.calls[0]?.[2]?.context?.document_revision).toBeUndefined();
    expect(onHunkReview).not.toHaveBeenCalled();
    expect(onError).toHaveBeenCalledWith("Document revision is required to edit this file.");
  });
});
