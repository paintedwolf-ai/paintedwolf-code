// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { cleanup, fireEvent, render, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import "../../../test/document-outbox-fixture.ts";
import type { LycaonClient } from "../../../api/client.ts";
import { stubClient } from "../../../test/client-fixture.ts";
import { DocumentFixture } from "../../../test/document-fixture.ts";
import {
  resetContributionStoreForTest,
  seedContributionFrameForTest,
} from "../../../contributions/contribution-store.ts";
import { STOCK_FRAME } from "../../../contributions/stock-frame.generated.ts";
import { tryConsumeEscapeLadder } from "../../../find/escape-ladder.ts";
import {
  configureEditorDocuments,
  editorDocumentRevisionFor,
  receiveOpenedEditorDocument,
  resetEditorDocumentsForTests,
} from "../../../files/documents/editor-document.ts";
import {
  completeFilesEditorAttach,
  resetFilesEditorHostForTests,
} from "../../../files/editor/files-editor-host.ts";
import { createFilesEditorActions } from "../../../files/editor/files-editor-actions.ts";
import { FilesStageDialogs } from "../../../files/components/FilesStageDialogs.tsx";
import type { FileBuffer } from "../../../files/documents/files-buffer-state.ts";
import { fileBufferKey } from "../../../files/components/project-files-model.ts";
import {
  beginInlineEditPanel,
  beginRenameCard,
  submitInlineEditPanel,
  type EditorActionContext,
} from "./run-editor-action.ts";
import {
  inlineEditDispatched,
  inlineEditError,
  inlineEditOpen,
  inlineEditOpenId,
  inlineEditRenameCountPending,
  inlineEditRenameProjectCount,
  inlineEditRunning,
  openInlineEdit,
  resetInlineEditForTests,
  setInlineEditDispatched,
  setInlineEditError,
  setInlineEditRunning,
} from "./inline-edit-controller.ts";
import { InlineEditPanel } from "./InlineEditPanel.tsx";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeBuffer(rootId: string, path: string, content: string, docId: string, rev: number): FileBuffer {
  const key = fileBufferKey(rootId, path);
  return {
    key,
    kind: "file",
    branchId: "",
    rootId,
    rootLabel: "root",
    fileId: `file-${path}`,
    path,
    name: path.split("/").pop() ?? path,
    documentId: docId,
    documentRevision: rev,
    loading: false,
    loadError: null,
    dirty: false,
    writable: true,
    binary: false,
    overLimit: false,
    sizeBytes: content.length,
    encoding: "utf-8",
    eol: "lf",
    baseEol: "lf",
    mixedEol: false,
    baseMixedEol: false,
    baseSha256: `sha-${path}`,
    content: { state: "source", text: content, base: content },
  } as unknown as FileBuffer;
}

describe("inline edit and rename ownership and cancellation", () => {
  beforeEach(() => {
    seedContributionFrameForTest(STOCK_FRAME);
    resetInlineEditForTests();
    resetEditorDocumentsForTests();
    resetFilesEditorHostForTests();
  });

  afterEach(() => {
    cleanup();
    resetInlineEditForTests();
    resetEditorDocumentsForTests();
    resetFilesEditorHostForTests();
    resetContributionStoreForTest();
  });

  it("dispatches live tracked and untracked disk actions while blocking pre-dispatch cancellations", async () => {
    // 1. Live tracked positive control
    const hostA = new DocumentFixture("const alpha = 1;\n", {
      id: "doc-a",
      project_id: "proj-1",
      root_id: "root-1",
      path: "src/alpha.ts",
      revision: 3,
      published_revision: 3,
    });
    const invokeTracked = vi.fn<LycaonClient["invokeSessionCommand"]>(async () => ({
      status: "completed",
      frame_revision: "1",
      message_id: "msg-tracked",
    }));
    const clientTracked = stubClient({
      invokeSessionCommand: invokeTracked,
      listSessionMessages: vi.fn()
        .mockResolvedValueOnce({ messages: [{ id: "m0", ord: 1, role: "user", parts: [] }] })
        .mockResolvedValueOnce({ messages: [{ id: "msg-tracked", ord: 2, role: "user", parts: [] }] }),
      getSession: vi.fn(async () => ({ id: "sess-1", status: "idle" })),
      getProjectSource: vi.fn()
        .mockResolvedValueOnce({ content: "const alpha = 1;\n", sha256: "sha-1", encoding: "utf-8" })
        .mockResolvedValueOnce({ content: "const alpha = 2;\n", sha256: "sha-2", encoding: "utf-8" }),
      openEditorDocument: async () => hostA.snapshot(),
      observeEditorDocument: async () => hostA.snapshot(),
      syncEditorDocument: hostA.sync,
      submitEditorDocumentUpdate: hostA.submit,
      createEditorDocumentSnapshot: async () => hostA.snapshot(),
      leaveEditorDocument: async () => undefined,
      replaceEditorDocumentRetention: async () => undefined,
      publishEditorDocumentPresence: async () => undefined,
    });
    configureEditorDocuments("proj-1", () => clientTracked, () => "sess-1", { all: () => [] } as never);
    await receiveOpenedEditorDocument("proj-1", clientTracked, hostA.snapshot());

    const view = new EditorView({ state: EditorState.create({ doc: "const alpha = 1;\n" }) });
    const onHunkReview = vi.fn();
    const ctxTracked: EditorActionContext = {
      client: clientTracked,
      projectId: "proj-1",
      sessionId: "sess-1",
      checkoutTarget: "project",
      rootId: "root-1",
      path: "src/alpha.ts",
      bufferKey: fileBufferKey("root-1", "src/alpha.ts"),
      rootLabel: "root",
      multiRoot: false,
      view,
      hostEl: null,
      contentSha256: "sha-1",
      dirty: false,
      ensureCleanDisk: async () => "proceed",
      abortSignal: new AbortController().signal,
      onHunkReview,
      onError: vi.fn(),
    };
    await beginInlineEditPanel(ctxTracked, { kind: "inline" });
    await submitInlineEditPanel(ctxTracked, "tracked edit");
    expect(invokeTracked).toHaveBeenCalledOnce();
    expect(invokeTracked.mock.calls[0]?.[2]?.context).toMatchObject({
      path: "src/alpha.ts",
      document_revision: 3,
    });
    expect(onHunkReview).toHaveBeenCalledOnce();

    // 2. Untracked / disk-backed flow (no collaborative document revision) remains supported
    const invokeUntracked = vi.fn<LycaonClient["invokeSessionCommand"]>(async () => ({
      status: "completed",
      frame_revision: "1",
      message_id: "msg-disk",
    }));
    const clientUntracked = stubClient({
      invokeSessionCommand: invokeUntracked,
      listSessionMessages: vi.fn()
        .mockResolvedValueOnce({ messages: [{ id: "m0", ord: 1, role: "user", parts: [] }] })
        .mockResolvedValueOnce({ messages: [{ id: "msg-disk", ord: 2, role: "user", parts: [] }] }),
      getSession: vi.fn(async () => ({ id: "sess-1", status: "idle" })),
      getProjectSource: vi.fn()
        .mockResolvedValueOnce({ content: "disk v1\n", sha256: "d1", encoding: "utf-8" })
        .mockResolvedValueOnce({ content: "disk v2\n", sha256: "d2", encoding: "utf-8" }),
    });
    const onHunkDisk = vi.fn();
    const ctxDisk: EditorActionContext = {
      ...ctxTracked,
      client: clientUntracked,
      path: "src/untracked.ts",
      bufferKey: fileBufferKey("root-1", "src/untracked.ts"),
      abortSignal: new AbortController().signal,
      onHunkReview: onHunkDisk,
    };
    await beginInlineEditPanel(ctxDisk, { kind: "inline" });
    await submitInlineEditPanel(ctxDisk, "untracked edit");
    expect(invokeUntracked).toHaveBeenCalledOnce();
    expect(invokeUntracked.mock.calls[0]?.[2]?.context).toMatchObject({
      path: "src/untracked.ts",
    });
    expect(invokeUntracked.mock.calls[0]?.[2]?.context).not.toHaveProperty("document_revision");
    expect(onHunkDisk).toHaveBeenCalledOnce();

    // 3. Cancellation during getProjectSource (beforeRead) never reaches host dispatch
    const beforeDeferred = deferred<{ content: string; sha256: string; encoding: string }>();
    const invokeCancelledBefore = vi.fn(async () => ({ status: "ok", message_id: "never-1" }));
    const ac1 = new AbortController();
    flush(() => openInlineEdit({
      projectId: "proj-1",
      rootId: "root-1",
      path: "src/alpha.ts",
      bufferKey: fileBufferKey("root-1", "src/alpha.ts"),
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode: { kind: "inline" },
      anchor: { top: 0, left: 0, width: 300 },
    }));
    const run1 = submitInlineEditPanel({
      ...ctxTracked,
      client: stubClient({
        getProjectSource: vi.fn(() => beforeDeferred.promise),
        listSessionMessages: vi.fn(async () => ({ messages: [] })),
        invokeSessionCommand: invokeCancelledBefore,
      }),
      abortSignal: ac1.signal,
    }, "cancel during beforeRead");
    ac1.abort();
    beforeDeferred.resolve({ content: "const alpha = 1;\n", sha256: "sha-1", encoding: "utf-8" });
    await run1;
    expect(invokeCancelledBefore).not.toHaveBeenCalled();

    // 4. Cancellation during listSessionMessages (immediately before dispatch) never reaches host dispatch
    const transcriptDeferred = deferred<{ messages: Array<{ id: string; ord: number; role: string; parts: unknown[] }> }>();
    const invokeCancelledTranscript = vi.fn(async () => ({ status: "ok", message_id: "never-2" }));
    const listTranscript = vi.fn(() => transcriptDeferred.promise);
    const ac2 = new AbortController();
    flush(() => openInlineEdit({
      projectId: "proj-1",
      rootId: "root-1",
      path: "src/alpha.ts",
      bufferKey: fileBufferKey("root-1", "src/alpha.ts"),
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode: { kind: "inline" },
      anchor: { top: 0, left: 0, width: 300 },
    }));
    const run2 = submitInlineEditPanel({
      ...ctxTracked,
      client: stubClient({
        getProjectSource: vi.fn(async () => ({ content: "const alpha = 1;\n", sha256: "sha-1", encoding: "utf-8" })),
        listSessionMessages: listTranscript,
        invokeSessionCommand: invokeCancelledTranscript,
      }),
      abortSignal: ac2.signal,
    }, "cancel during transcript read");
    await waitFor(() => expect(listTranscript).toHaveBeenCalledOnce());
    ac2.abort();
    transcriptDeferred.resolve({ messages: [{ id: "m0", ord: 1, role: "user", parts: [] }] });
    await run2;
    expect(invokeCancelledTranscript).not.toHaveBeenCalled();

    view.destroy();
  });

  it("does not abort on rename rendering and blocks submits after tab switch or revision change", async () => {
    const hostA = new DocumentFixture("const alpha = 1;\n", {
      id: "doc-a",
      file_id: "file-src/alpha.ts",
      project_id: "proj-1",
      root_id: "root-1",
      path: "src/alpha.ts",
      revision: 3,
      published_revision: 3,
    });
    const hostB = new DocumentFixture("const beta = 2;\n", {
      id: "doc-b",
      file_id: "file-src/beta.ts",
      project_id: "proj-1",
      root_id: "root-1",
      path: "src/beta.ts",
      revision: 7,
      published_revision: 7,
    });

    const invokeSessionCommand = vi.fn(async () => ({ status: "ok", message_id: "msg-1" }));
    const client = stubClient({
      invokeSessionCommand,
      getProjectSource: vi.fn(async () => ({ content: "const alpha = 1;\n", sha256: "sha-a", encoding: "utf-8" })),
      listSessionMessages: vi.fn(async () => ({ messages: [{ id: "m0", ord: 1, role: "user", parts: [] }] })),
      getSession: vi.fn(async () => ({ id: "sess-1", status: "idle" })),
      previewSearchReplacement: vi.fn(async () => ({ files: [], truncated: false })),
      openEditorDocument: async (_pid: string, req: { document_id?: string; path?: string }) => (req.document_id === "doc-a" || req.path === "src/alpha.ts" ? hostA.snapshot() : hostB.snapshot()),
      observeEditorDocument: async (_pid: string, docId: string) => (docId === "doc-a" ? hostA.snapshot() : hostB.snapshot()),
      syncEditorDocument: async (pid: string, docId: string, req: Parameters<DocumentFixture["sync"]>[2]) => (docId === "doc-a" ? hostA.sync(pid, docId, req) : hostB.sync(pid, docId, req)),
      submitEditorDocumentUpdate: async (pid: string, docId: string, req: Parameters<DocumentFixture["submit"]>[2]) => (docId === "doc-a" ? hostA.submit(pid, docId, req) : hostB.submit(pid, docId, req)),
      createEditorDocumentSnapshot: async (_pid: string, docId: string) => (docId === "doc-a" ? hostA.snapshot() : hostB.snapshot()),
      leaveEditorDocument: async () => undefined,
      replaceEditorDocumentRetention: async () => undefined,
      publishEditorDocumentPresence: async () => undefined,
    });
    const bufA = makeBuffer("root-1", "src/alpha.ts", "const alpha = 1;\n", "doc-a", 3);
    const bufB = makeBuffer("root-1", "src/beta.ts", "const beta = 2;\n", "doc-b", 7);

    configureEditorDocuments("proj-1", () => client, () => "sess-1", { all: () => [bufA, bufB] } as never);
    await receiveOpenedEditorDocument("proj-1", client, hostA.snapshot());
    await receiveOpenedEditorDocument("proj-1", client, hostB.snapshot());
    expect(editorDocumentRevisionFor("proj-1", "root-1", "src/alpha.ts")).toBe(3);
    expect(editorDocumentRevisionFor("proj-1", "root-1", "src/beta.ts")).toBe(7);

    const paneHost = document.createElement("div");
    document.body.appendChild(paneHost);

    const viewA = new EditorView({ state: EditorState.create({ doc: "const alpha = 1;\n" }) });
    const viewB = new EditorView({ state: EditorState.create({ doc: "const beta = 2;\n" }) });
    completeFilesEditorAttach({ projectId: "proj-1", key: bufA.key, path: bufA.path, view: viewA, handlers: {}, host: paneHost });
    completeFilesEditorAttach({ projectId: "proj-1", key: bufB.key, path: bufB.path, view: viewB, handlers: {}, host: paneHost });

    const [activeBuf, setActiveBuf] = createSignal<FileBuffer | null>(bufA);
    const { editorActions, dispose: disposeEditorActions } = createRoot((dispose) => ({
      editorActions: createFilesEditorActions({
        projectId: () => "proj-1",
        client: () => client,
        sessionId: () => "sess-1",
        activeBuffer: activeBuf,
        state: () => ({ byKey: { [bufA.key]: bufA, [bufB.key]: bufB }, activeKey: activeBuf()?.key ?? null } as never),
        filesRoots: () => [{ id: "root-1", label: "root", path: "/repo", primary: true } as never],
        versionForBuffer: () => null,
        editorPaneEl: () => paneHost,
        ensureCleanDiskForEditorAction: async () => "proceed",
        setSaveError: vi.fn(),
        copyAbsolutePathRef: vi.fn(),
        copyRelativePathRef: vi.fn(),
        runGoToDefinition: vi.fn(),
      }),
      dispose,
    }));

    const rendered = render(() => (
      <FilesStageDialogs
        projectId="proj-1"
        appStore={{ state: { currentSession: { id: "sess-1" } } } as never}
        client={client}
        roots={[{ id: "root-1", label: "root", path: "/repo", primary: true } as never]}
        browse={vi.fn() as never}
        editorPane={paneHost}
        activeBuffer={activeBuf()}
        saving={false}
        setSaveError={vi.fn()}
        menu={null}
        onCloseMenu={vi.fn()}
        confirmations={{ confirm: () => null, confirmBufferSaveable: () => true, confirmBufferHeldAgentEdit: () => false, onConfirmCancel: vi.fn(), onConfirmDiscard: vi.fn(), onConfirmSave: vi.fn() } as never}
        mutations={{ trashConfirm: () => null, trashBusy: () => false, setTrashConfirm: vi.fn(), runTrashDelete: vi.fn(), moveSource: () => null, moveBusy: () => false, moveError: () => null, setMoveSource: vi.fn(), runMoveSource: vi.fn() } as never}
        editorActions={editorActions}
      />
    ));

    // Rendering and typing in rename must NOT abort the active AbortSignal
    const ctxRename = editorActions.buildEditorActionContext()!;
    const liveSignal = ctxRename.abortSignal!;
    await beginRenameCard(ctxRename, { symbol: "alpha", position: 6 });
    flush();
    expect(liveSignal.aborted).toBe(false);

    const renameInput = paneHost.querySelector('[data-testid="inline-edit-input"]') as HTMLInputElement;
    renameInput.value = "alphaNext";
    fireEvent.input(renameInput);
    flush();
    expect(liveSignal.aborted).toBe(false);

    // Tab switch to Buffer B: submitting from Buffer A's panel must NEVER dispatch against Buffer B
    flush(resetInlineEditForTests);
    const ctxA = editorActions.buildEditorActionContext()!;
    await beginInlineEditPanel(ctxA, { kind: "inline" });
    flush();
    flush(() => setActiveBuf(bufB));

    const input = paneHost.querySelector('[data-testid="inline-edit-input"]') as HTMLInputElement;
    input.value = "edit intended for alpha";
    fireEvent.input(input);
    flush();
    fireEvent.keyDown(input, { key: "Enter", code: "Enter" });
    await Promise.resolve();
    await Promise.resolve();
    expect(invokeSessionCommand).not.toHaveBeenCalled();

    // Changed revision on Buffer A: panel opened at rev 3 must not submit after doc advances to rev 4
    flush(() => setActiveBuf(bufA));
    flush(resetInlineEditForTests);
    resetEditorDocumentsForTests();
    configureEditorDocuments("proj-1", () => client, () => "sess-1", { all: () => [bufA, bufB] } as never);
    await receiveOpenedEditorDocument("proj-1", client, hostA.snapshot());
    const ctxA2 = editorActions.buildEditorActionContext()!;
    expect(ctxA2.path).toBe("src/alpha.ts");
    expect(editorDocumentRevisionFor(ctxA2.projectId, ctxA2.rootId, ctxA2.path)).toBe(3);
    await beginInlineEditPanel(ctxA2, { kind: "inline" });
    flush();
    expect(inlineEditOpen()?.documentRevision).toBe(3);

    hostA.wire.revision = 4;
    hostA.wire.published_revision = 4;
    resetEditorDocumentsForTests();
    configureEditorDocuments("proj-1", () => client, () => "sess-1", { all: () => [] } as never);
    await receiveOpenedEditorDocument("proj-1", client, hostA.snapshot());
    expect(editorDocumentRevisionFor("proj-1", "root-1", "src/alpha.ts")).toBe(4);

    await submitInlineEditPanel(editorActions.buildEditorActionContext()!, "edit against stale rev");
    expect(invokeSessionCommand).not.toHaveBeenCalled();

    disposeEditorActions();
    rendered.unmount();
    paneHost.remove();
    viewA.destroy();
    viewB.destroy();
  });

  it("ignores stale rename preview success/failure and stale submit completions on replacement panels", async () => {
    const previewA = deferred<{ files: Array<{ hunks: unknown[] }>; truncated: boolean }>();
    const previewB = deferred<{ files: Array<{ hunks: unknown[] }>; truncated: boolean }>();
    const client = stubClient({
      previewSearchReplacement: vi.fn()
        .mockReturnValueOnce(previewA.promise)
        .mockReturnValueOnce(previewB.promise),
    });

    const viewA = new EditorView({ state: EditorState.create({ doc: "const target = 1;\n" }) });
    const viewB = new EditorView({ state: EditorState.create({ doc: "const target = 2;\n" }) });
    const makeCtx = (path: string, view: EditorView): EditorActionContext => ({
      client,
      projectId: "proj-1",
      sessionId: "sess-1",
      checkoutTarget: "project",
      rootId: "root-1",
      path,
      bufferKey: fileBufferKey("root-1", path),
      rootLabel: "root",
      multiRoot: false,
      view,
      hostEl: null,
      contentSha256: `sha-${path}`,
      dirty: false,
      ensureCleanDisk: async () => "proceed",
      onHunkReview: vi.fn(),
      onError: vi.fn(),
    });

    // 1. Late rename preview SUCCESS from File A cannot overwrite File B's pending rename card
    await beginRenameCard(makeCtx("src/alpha.ts", viewA), { symbol: "target" });
    await beginRenameCard(makeCtx("src/beta.ts", viewB), { symbol: "target" });
    flush();
    expect(inlineEditOpen()?.path).toBe("src/beta.ts");
    expect(inlineEditRenameCountPending()).toBe(true);

    previewA.resolve({ files: [{ hunks: [{}, {}, {}] }], truncated: false });
    await Promise.resolve();
    await Promise.resolve();
    flush();
    expect(inlineEditRenameProjectCount()).toBeNull();
    expect(inlineEditRenameCountPending()).toBe(true);

    // 2. Late rename preview FAILURE (.catch) cannot wipe replacement rename card's counts
    flush(resetInlineEditForTests);
    const previewErr = deferred<{ files: Array<{ hunks: unknown[] }>; truncated: boolean }>();
    const previewOk = deferred<{ files: Array<{ hunks: unknown[] }>; truncated: boolean }>();
    const client2 = stubClient({
      previewSearchReplacement: vi.fn()
        .mockReturnValueOnce(previewErr.promise)
        .mockReturnValueOnce(previewOk.promise),
    });
    await beginRenameCard({ ...makeCtx("src/alpha.ts", viewA), client: client2 }, { symbol: "oldSym" });
    await beginRenameCard({ ...makeCtx("src/beta.ts", viewB), client: client2 }, { symbol: "newSym" });
    previewOk.resolve({ files: [{ hunks: [{}] }], truncated: false });
    await Promise.resolve();
    await Promise.resolve();
    flush();
    expect(inlineEditRenameProjectCount()).toEqual({ matches: 1, files: 1, truncated: false });

    previewErr.reject(new Error("stale preview failure"));
    await Promise.resolve();
    await Promise.resolve();
    flush();
    expect(inlineEditRenameProjectCount()).toEqual({ matches: 1, files: 1, truncated: false });
    expect(inlineEditRenameCountPending()).toBe(false);

    // 3. Stale submit error and stale submit success cannot hide or overwrite a replacement panel
    flush(resetInlineEditForTests);
    const beforeErrDeferred = deferred<{ content: string; sha256: string; encoding: string }>();
    flush(() => openInlineEdit({
      projectId: "proj-1",
      rootId: "root-1",
      path: "src/alpha.ts",
      bufferKey: fileBufferKey("root-1", "src/alpha.ts"),
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode: { kind: "inline" },
      anchor: { top: 0, left: 0, width: 300 },
    }));
    const staleErrRun = submitInlineEditPanel({
      ...makeCtx("src/alpha.ts", viewA),
      client: stubClient({ getProjectSource: vi.fn(() => beforeErrDeferred.promise) }),
    }, "edit A");
    flush();
    expect(inlineEditRunning()).toBe(true);
    expect(flush(() => tryConsumeEscapeLadder())).toBe(true);

    // Open replacement panel B
    flush(() => openInlineEdit({
      projectId: "proj-1",
      rootId: "root-1",
      path: "src/beta.ts",
      bufferKey: fileBufferKey("root-1", "src/beta.ts"),
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode: { kind: "inline" },
      anchor: { top: 0, left: 0, width: 300 },
    }));
    beforeErrDeferred.reject(new Error("stale alpha failure"));
    await staleErrRun;
    flush();
    expect(inlineEditOpen()?.path).toBe("src/beta.ts");
    expect(inlineEditError()).toBeNull();

    // Stale success also cannot close a replacement panel
    const afterOkDeferred = deferred<{ content: string; sha256: string; encoding: string }>();
    const readBeta = vi.fn()
      .mockResolvedValueOnce({ content: "before\n", sha256: "b1", encoding: "utf-8" })
      .mockReturnValueOnce(afterOkDeferred.promise);
    const reviewBeta = vi.fn();
    const staleOkRun = submitInlineEditPanel({
      ...makeCtx("src/beta.ts", viewB),
      onHunkReview: reviewBeta,
      client: stubClient({
        getProjectSource: readBeta,
        listSessionMessages: vi.fn()
          .mockResolvedValueOnce({ messages: [{ id: "m0", ord: 1, role: "user", parts: [] }] })
          .mockResolvedValueOnce({ messages: [{ id: "m1", ord: 2, role: "user", parts: [] }] }),
        invokeSessionCommand: vi.fn(async () => ({ status: "ok", message_id: "m1" })),
        getSession: vi.fn(async () => ({ id: "sess-1", status: "idle" })),
      }),
    }, "edit B");
    // The action has ended and only its result is still being read.
    await waitFor(() => expect(readBeta).toHaveBeenCalledTimes(2));
    expect(inlineEditRunning()).toBe(true);
    expect(flush(() => tryConsumeEscapeLadder())).toBe(true);

    // Open replacement panel C
    flush(() => openInlineEdit({
      projectId: "proj-1",
      rootId: "root-1",
      path: "src/gamma.ts",
      bufferKey: fileBufferKey("root-1", "src/gamma.ts"),
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode: { kind: "inline" },
      anchor: { top: 0, left: 0, width: 300 },
    }));
    afterOkDeferred.resolve({ content: "after\n", sha256: "b2", encoding: "utf-8" });
    await staleOkRun;
    flush();
    expect(reviewBeta).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ before: "before\n", after: "after\n" }));
    // Replacement panel C remains open!
    expect(inlineEditOpen()?.path).toBe("src/gamma.ts");

    viewA.destroy();
    viewB.destroy();
  });

  it("wires Escape dismissal to onCancelRunning only while running and retires stale handlers on unmount", () => {
    const paneHost = document.createElement("div");
    document.body.appendChild(paneHost);
    const onCancelRunning = vi.fn();

    const rendered = render(() => (
      <InlineEditPanel
        mountEl={paneHost}
        onSubmit={vi.fn()}
        onCancelRunning={onCancelRunning}
      />
    ));

    // Idle contrast: Escape closes without invoking onCancelRunning.
    flush(() => openInlineEdit({
      projectId: "proj-1",
      rootId: "root-1",
      path: "src/idle.ts",
      bufferKey: fileBufferKey("root-1", "src/idle.ts"),
      scope: { kind: "selection", startLine: 1, endLine: 1 },
      mode: { kind: "inline" },
      anchor: { top: 0, left: 0, width: 300 },
    }));
    expect(flush(() => tryConsumeEscapeLadder())).toBe(true);
    expect(onCancelRunning).not.toHaveBeenCalled();
    expect(inlineEditOpen()).toBeNull();

    // Running cancel: Escape invokes onCancelRunning and closes the panel.
    flush(() => {
      openInlineEdit({
        projectId: "proj-1",
        rootId: "root-1",
        path: "src/running.ts",
        bufferKey: fileBufferKey("root-1", "src/running.ts"),
        scope: { kind: "selection", startLine: 1, endLine: 1 },
        mode: { kind: "inline" },
        anchor: { top: 0, left: 0, width: 300 },
      });
      setInlineEditRunning(true);
    });
    expect(flush(() => tryConsumeEscapeLadder())).toBe(true);
    expect(onCancelRunning).toHaveBeenCalledOnce();
    expect(inlineEditOpen()).toBeNull();

    // Stale cleanup: after unmount, a later Escape while running does not call the retired handler.
    rendered.unmount();
    onCancelRunning.mockClear();
    flush(() => {
      openInlineEdit({
        projectId: "proj-1",
        rootId: "root-1",
        path: "src/after-unmount.ts",
        bufferKey: fileBufferKey("root-1", "src/after-unmount.ts"),
        scope: { kind: "selection", startLine: 1, endLine: 1 },
        mode: { kind: "inline" },
        anchor: { top: 0, left: 0, width: 300 },
      });
      setInlineEditRunning(true);
    });
    expect(flush(() => tryConsumeEscapeLadder())).toBe(true);
    expect(onCancelRunning).not.toHaveBeenCalled();
    expect(inlineEditOpen()).toBeNull();

    paneHost.remove();
  });

  it("does not pair a pre-wait selection with a post-wait document revision", async () => {
    const symbolsDeferred = deferred<{ symbols: Array<{ name: string; line: number; kind: string }> }>();
    const hostA = new DocumentFixture("const a = 1;\nconst b = 2;\n", {
      id: "doc-a",
      file_id: "file-src/alpha.ts",
      project_id: "proj-1",
      root_id: "root-1",
      path: "src/alpha.ts",
      revision: 3,
      published_revision: 3,
    });
    const client = stubClient({
      listProjectSourceSymbols: vi.fn().mockReturnValue(symbolsDeferred.promise),
      syncEditorDocument: async (pid: string, docId: string, req: Parameters<DocumentFixture["sync"]>[2]) => hostA.sync(pid, docId, req),
      leaveEditorDocument: async () => undefined,
      replaceEditorDocumentRetention: async () => undefined,
      publishEditorDocumentPresence: async () => undefined,
    });
    const bufA = makeBuffer("root-1", "src/alpha.ts", "const a = 1;\nconst b = 2;\n", "doc-a", 3);
    configureEditorDocuments("proj-1", () => client, () => "sess-1", { all: () => [bufA] } as never);
    await receiveOpenedEditorDocument("proj-1", client, hostA.snapshot());

    const view = new EditorView({
      state: EditorState.create({
        doc: "const a = 1;\nconst b = 2;\n",
        selection: { anchor: 0, head: 12 },
      }),
    });
    const ctx: EditorActionContext = {
      client,
      projectId: "proj-1",
      sessionId: "sess-1",
      checkoutTarget: "project",
      rootId: "root-1",
      path: "src/alpha.ts",
      bufferKey: bufA.key,
      rootLabel: "root",
      multiRoot: false,
      view,
      hostEl: null,
      contentSha256: "sha-1",
      dirty: false,
      ensureCleanDisk: async () => "proceed",
      onHunkReview: vi.fn(),
      onError: vi.fn(),
    };

    const opening = beginInlineEditPanel(ctx, { kind: "inline" });
    await Promise.resolve();

    // Document advances from revision 3 to revision 4 while waiting for symbols.
    hostA.wire.revision = 4;
    hostA.wire.published_revision = 4;
    resetEditorDocumentsForTests();
    configureEditorDocuments("proj-1", () => client, () => "sess-1", { all: () => [bufA] } as never);
    await receiveOpenedEditorDocument("proj-1", client, hostA.snapshot());

    symbolsDeferred.resolve({ symbols: [] });
    await opening;

    // Must not stamp the stale pre-wait selection with the post-wait revision 4.
    const opened = inlineEditOpen();
    expect(opened === null || opened.documentRevision === 3).toBe(true);
    view.destroy();
  });

  it.each([
    { checkout: "linked", revision: 9, worktreeId: "wt-linked" },
    { checkout: "main", revision: 2, worktreeId: undefined },
  ])("resolves document revision by document identity when two checkouts share a path ($checkout selected)", async ({ checkout, revision, worktreeId }) => {
    const projectId = "proj-1";
    const rootId = "root-1";
    const path = "src/shared.ts";
    function checkoutDocument(name: string, branchId: string, rev: number) {
      const content = name + "\n";
      const fileId = "file-" + name;
      const host = new DocumentFixture(content, {
        id: "doc-" + name, file_id: fileId, workspace_id: "ws-" + name, branch_id: branchId,
        project_id: projectId, root_id: rootId, path, revision: rev, published_revision: rev,
      });
      const buffer: FileBuffer = {
        ...makeBuffer(rootId, path, content, host.wire.id, rev),
        key: fileBufferKey(rootId, path, undefined, fileId, branchId),
        fileId, branchId, workspaceId: host.wire.workspace_id,
      };
      return { host, buffer, content };
    }

    // Register main first so a path-only lookup returns the wrong revision for the linked tab.
    const main = checkoutDocument("main", "", 2);
    const linked = checkoutDocument("linked", "worktree:wt-linked", 9);
    const selected = checkout === "linked" ? linked : main;
    const { buffer, content } = selected;
    const invoke = vi.fn<LycaonClient["invokeSessionCommand"]>(async () => ({
      status: "completed", frame_revision: "1", message_id: "msg-edit",
    }));
    const read = vi.fn()
      .mockResolvedValueOnce({ content, sha256: "before", encoding: "utf-8" })
      .mockResolvedValueOnce({ content: "edited\n", sha256: "after", encoding: "utf-8" });
    const client = stubClient({
      invokeSessionCommand: invoke,
      listSessionMessages: vi.fn()
        .mockResolvedValueOnce({ messages: [] })
        .mockResolvedValueOnce({ messages: [{ id: "msg-edit", ord: 1, role: "user", parts: [] }] }),
      getSession: vi.fn(async () => ({ id: "sess-1", status: "idle" })),
      listProjectSourceSymbols: vi.fn().mockResolvedValue({ symbols: [] }),
      getProjectSource: read,
      syncEditorDocument: async (pid: string, docId: string, req: Parameters<DocumentFixture["sync"]>[2]) =>
        (docId === main.host.wire.id ? main : linked).host.sync(pid, docId, req),
      leaveEditorDocument: async () => undefined,
      replaceEditorDocumentRetention: async () => undefined,
      publishEditorDocumentPresence: async () => undefined,
    });
    const buffers = [main.buffer, linked.buffer];
    configureEditorDocuments(projectId, () => client, () => "sess-1", { all: () => buffers } as never);
    await receiveOpenedEditorDocument(projectId, client, main.host.snapshot());
    await receiveOpenedEditorDocument(projectId, client, linked.host.snapshot());

    const pane = document.createElement("div");
    const view = new EditorView({ state: EditorState.create({ doc: content }) });
    completeFilesEditorAttach({ projectId, key: buffer.key, path, view, handlers: {}, host: pane });
    const { actions, dispose } = createRoot((dispose) => ({
      actions: createFilesEditorActions({
        projectId: () => projectId, client: () => client, sessionId: () => "sess-1",
        activeBuffer: () => buffer,
        state: () => ({ byKey: Object.fromEntries(buffers.map((b) => [b.key, b])), activeKey: buffer.key } as never),
        filesRoots: () => [{ id: rootId, label: "root", path: "/repo", primary: true } as never],
        versionForBuffer: () => null, editorPaneEl: () => pane,
        ensureCleanDiskForEditorAction: async () => "proceed",
        setSaveError: vi.fn(), copyAbsolutePathRef: vi.fn(), copyRelativePathRef: vi.fn(), runGoToDefinition: vi.fn(),
      }),
      dispose,
    }));
    try {
      await beginInlineEditPanel(actions.buildEditorActionContext()!);
      expect(inlineEditOpen()).toMatchObject({ bufferKey: buffer.key, documentRevision: revision });
      await submitInlineEditPanel(actions.buildEditorActionContext()!, "edit the selected file");
      expect(invoke).toHaveBeenCalledOnce();
      expect(invoke.mock.calls[0]?.[2]?.context).toMatchObject({ root_id: rootId, path, document_revision: revision });
      const selectedCheckout = worktreeId ? { worktreeId } : { checkoutTarget: "project" };
      expect(invoke.mock.calls[0]?.slice(3)).toEqual([selectedCheckout]);
      const target = { rootId, sessionId: "sess-1", ...selectedCheckout };
      expect(read).toHaveBeenCalledTimes(2);
      expect(read).toHaveBeenNthCalledWith(1, projectId, path, target);
      expect(read).toHaveBeenNthCalledWith(2, projectId, path, target);
      expect(actions.hunkReview()).toMatchObject({ path, rootId, checkout: selectedCheckout, before: content, after: "edited\n" });
    } finally {
      dispose();
      view.destroy();
    }
  });

  it("resets dispatched state after a failed attempt so retries start unsent", () => {
    flush(() => {
      openInlineEdit({
        projectId: "proj-1",
        rootId: "root-1",
        path: "src/retry.ts",
        bufferKey: fileBufferKey("root-1", "src/retry.ts"),
        scope: { kind: "selection", startLine: 1, endLine: 1 },
        mode: { kind: "inline" },
        anchor: { top: 0, left: 0, width: 300 },
      });
      setInlineEditRunning(true, "Rewriting selection…");
    });
    flush(() => setInlineEditDispatched(inlineEditOpenId()));
    expect(inlineEditDispatched()).toBe(true);

    flush(() => setInlineEditError("No changes were made"));
    expect(inlineEditDispatched()).toBe(false);

    flush(() => setInlineEditRunning(true, "Rewriting selection…"));
    expect(inlineEditDispatched()).toBe(false);
  });

  it("reopens a rename card on the same symbol when the document revision changed", () => {
    const baseState = {
      projectId: "proj-1",
      rootId: "root-1",
      path: "src/rename.ts",
      bufferKey: fileBufferKey("root-1", "src/rename.ts"),
      scope: { kind: "symbol" as const, startLine: 1, endLine: 1, symbolName: "alpha" },
      mode: { kind: "rename" as const, symbolName: "alpha" },
      anchor: { top: 0, left: 0, width: 300 },
    };
    const firstOpened = flush(() => openInlineEdit({ ...baseState, documentRevision: 3 }));
    expect(firstOpened).toBe(true);
    const firstId = inlineEditOpenId();

    // Same revision keeps the live rename card.
    const sameRevOpened = flush(() => openInlineEdit({ ...baseState, documentRevision: 3 }));
    expect(sameRevOpened).toBe(false);
    expect(inlineEditOpenId()).toBe(firstId);

    // Changed revision opens a fresh card stamped with the new revision.
    const nextRevOpened = flush(() => openInlineEdit({ ...baseState, documentRevision: 4 }));
    expect(nextRevOpened).toBe(true);
    expect(inlineEditOpenId()).not.toBe(firstId);
    expect(inlineEditOpen()?.documentRevision).toBe(4);
  });
});
