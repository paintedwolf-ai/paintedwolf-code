// @vitest-environment jsdom
import { createRoot, createSignal, flush } from "solid-js";
import { EditorState } from "@codemirror/state";
import { EditorView } from "@codemirror/view";
import { cleanup, fireEvent, render, waitFor } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { stubClient } from "../../test/client-fixture.ts";
import {
  resetContributionStoreForTest,
  seedContributionFrameForTest,
} from "../../contributions/contribution-store.ts";
import { STOCK_FRAME } from "../../contributions/stock-frame.generated.ts";
import { tryConsumeEscapeLadder } from "../../find/escape-ladder.ts";
import {
  completeFilesEditorAttach,
  resetFilesEditorHostForTests,
} from "../editor/files-editor-host.ts";
import { createFilesEditorActions } from "../editor/files-editor-actions.ts";
import { FilesStageDialogs } from "./FilesStageDialogs.tsx";
import type { FileBuffer } from "../documents/files-buffer-state.ts";
import { fileBufferKey } from "./project-files-model.ts";
import {
  beginInlineEditPanel,
  submitInlineEditPanel,
} from "../../components/source/inline-edit/run-editor-action.ts";
import {
  inlineEditOpen,
  inlineEditRunning,
  resetInlineEditForTests,
} from "../../components/source/inline-edit/inline-edit-controller.ts";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeBuffer(rootId: string, path: string, content: string): FileBuffer {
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
    documentId: null,
    documentRevision: null,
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

function mountHarness(client: ReturnType<typeof stubClient>) {
  const bufA = makeBuffer("root-1", "src/alpha.ts", "const alpha = 1;\n");
  const paneHost = document.createElement("div");
  document.body.appendChild(paneHost);
  const viewA = new EditorView({
    state: EditorState.create({ doc: "const alpha = 1;\n" }),
  });
  completeFilesEditorAttach({
    projectId: "proj-1",
    key: bufA.key,
    path: bufA.path,
    view: viewA,
    handlers: {},
    host: paneHost,
  });

  const [currentSessionId, setCurrentSessionId] = createSignal("session-A");
  const setSaveError = vi.fn();
  const { editorActions, dispose: disposeEditorActions } = createRoot((dispose) => ({
    editorActions: createFilesEditorActions({
      projectId: () => "proj-1",
      client: () => client,
      sessionId: currentSessionId,
      activeBuffer: () => bufA,
      state: () => ({ byKey: { [bufA.key]: bufA }, activeKey: bufA.key } as never),
      filesRoots: () =>
        [{ id: "root-1", label: "root", path: "/repo", primary: true } as never],
      versionForBuffer: () => null,
      editorPaneEl: () => paneHost,
      ensureCleanDiskForEditorAction: async () => "proceed",
      setSaveError,
      copyAbsolutePathRef: vi.fn(),
      copyRelativePathRef: vi.fn(),
      runGoToDefinition: vi.fn(),
    }),
    dispose,
  }));

  const appStore = {
    get state() {
      return { currentSession: { id: currentSessionId() } };
    },
  };

  const rendered = render(() => (
    <FilesStageDialogs
      projectId="proj-1"
      appStore={appStore as never}
      client={client}
      roots={[{ id: "root-1", label: "root", path: "/repo", primary: true } as never]}
      browse={vi.fn() as never}
      editorPane={paneHost}
      activeBuffer={bufA}
      saving={false}
      setSaveError={setSaveError}
      menu={null}
      onCloseMenu={vi.fn()}
      confirmations={
        {
          confirm: () => null,
          confirmBufferSaveable: () => true,
          confirmBufferHeldAgentEdit: () => false,
          onConfirmCancel: vi.fn(),
          onConfirmDiscard: vi.fn(),
          onConfirmSave: vi.fn(),
        } as never
      }
      mutations={
        {
          trashConfirm: () => null,
          trashBusy: () => false,
          setTrashConfirm: vi.fn(),
          runTrashDelete: vi.fn(),
          moveSource: () => null,
          moveBusy: () => false,
          moveError: () => null,
          setMoveSource: vi.fn(),
          runMoveSource: vi.fn(),
        } as never
      }
      editorActions={editorActions}
    />
  ));

  return {
    paneHost,
    viewA,
    setSaveError,
    editorActions,
    setCurrentSessionId,
    teardown: () => {
      disposeEditorActions();
      rendered.unmount();
      paneHost.remove();
      viewA.destroy();
    },
  };
}

describe("FilesStageDialogs owned inline cancellation", () => {
  beforeEach(() => {
    seedContributionFrameForTest(STOCK_FRAME);
    resetInlineEditForTests();
    resetFilesEditorHostForTests();
  });

  afterEach(() => {
    cleanup();
    resetInlineEditForTests();
    resetFilesEditorHostForTests();
    resetContributionStoreForTest();
  });

  it("cancels pre-dispatch inline edit via button without aborting switched session or dispatching", async () => {
    const beforeRead = deferred<{ content: string; sha256: string; encoding: string }>();
    const abortSession = vi.fn(async () => undefined);
    const invokeSessionCommand = vi.fn(async () => ({
      status: "completed" as const,
      frame_revision: "1",
      message_id: "msg-a-1",
    }));
    const client = stubClient({
      getProjectSource: vi.fn(() => beforeRead.promise),
      invokeSessionCommand,
      abortSession,
    });
    const h = mountHarness(client);

    await beginInlineEditPanel(h.editorActions.buildEditorActionContext()!, { kind: "inline" });
    flush();

    const input = h.paneHost.querySelector('[data-testid="inline-edit-input"]') as HTMLInputElement;
    input.value = "synthetic pre-dispatch edit";
    fireEvent.input(input);
    flush();
    fireEvent.keyDown(input, { key: "Enter", code: "Enter" });
    await waitFor(() => expect(inlineEditRunning()).toBe(true));

    const cancelBtn = h.paneHost.querySelector('[data-testid="inline-edit-cancel"]') as HTMLButtonElement;
    expect(cancelBtn.getAttribute("data-dispatched")).toBe("false");
    expect(h.paneHost.querySelector('[data-testid="inline-edit-dispatched-note"]')).toBeNull();

    // Switch active session to unrelated session-B before clicking Cancel.
    flush(() => h.setCurrentSessionId("session-B"));
    h.setSaveError.mockClear();

    fireEvent.click(cancelBtn);
    flush();

    expect(abortSession).not.toHaveBeenCalled();
    expect(inlineEditOpen()).toBeNull();
    expect(inlineEditRunning()).toBe(false);
    expect(h.setSaveError).not.toHaveBeenCalled();

    beforeRead.resolve({ content: "const alpha = 1;\n", sha256: "sha-a", encoding: "utf-8" });
    await Promise.resolve();
    await Promise.resolve();
    expect(invokeSessionCommand).not.toHaveBeenCalled();
    h.teardown();
  });

  it("stops waiting post-dispatch via button without aborting switched session and surfaces post-dispatch notice", async () => {
    const waitPoll = deferred<{ id: string; status: "running" }>();
    const abortSession = vi.fn(async () => undefined);
    const invokeSessionCommand = vi.fn(async () => ({
      status: "completed" as const,
      frame_revision: "1",
      message_id: "msg-a-2",
    }));
    const client = stubClient({
      getProjectSource: vi.fn(async () => ({
        content: "const alpha = 1;\n",
        sha256: "sha-a",
        encoding: "utf-8",
      })),
      listSessionMessages: vi.fn(async () => ({
        messages: [{ id: "msg-a-2", ord: 2 }],
      })),
      invokeSessionCommand,
      getSession: vi.fn(() => waitPoll.promise as never),
      abortSession,
    });
    const h = mountHarness(client);

    await beginInlineEditPanel(h.editorActions.buildEditorActionContext()!, { kind: "inline" });
    flush();

    const input = h.paneHost.querySelector('[data-testid="inline-edit-input"]') as HTMLInputElement;
    input.value = "synthetic dispatched edit";
    fireEvent.input(input);
    flush();
    fireEvent.keyDown(input, { key: "Enter", code: "Enter" });
    await waitFor(() => expect(invokeSessionCommand).toHaveBeenCalledTimes(1));
    flush();

    const cancelBtn = h.paneHost.querySelector('[data-testid="inline-edit-cancel"]') as HTMLButtonElement;
    expect(cancelBtn.getAttribute("data-dispatched")).toBe("true");
    expect(h.paneHost.querySelector('[data-testid="inline-edit-dispatched-note"]')).not.toBeNull();

    // Switch active chat to session-B while session-A is polling.
    flush(() => h.setCurrentSessionId("session-B"));
    h.setSaveError.mockClear();

    fireEvent.click(cancelBtn);
    flush();

    expect(abortSession).not.toHaveBeenCalled();
    expect(inlineEditOpen()).toBeNull();
    expect(inlineEditRunning()).toBe(false);
    expect(h.setSaveError).toHaveBeenCalledTimes(1);
    expect(typeof h.setSaveError.mock.calls[0]?.[0]).toBe("string");
    expect((h.setSaveError.mock.calls[0]?.[0] as string).length).toBeGreaterThan(0);

    waitPoll.resolve({ id: "session-A", status: "running" });
    await Promise.resolve();
    expect(h.editorActions.hunkReview()).toBeNull();
    h.teardown();
  });

  it("stops waiting on same session via Escape without aborting a newer turn on that session", async () => {
    const afterRead = deferred<{ content: string; sha256: string; encoding: string }>();
    let sourceReads = 0;
    const abortSession = vi.fn(async () => undefined);
    const invokeSessionCommand = vi.fn(async () => ({
      status: "completed" as const,
      frame_revision: "1",
      message_id: "msg-inline-1",
    }));
    let listCalls = 0;
    const client = stubClient({
      getProjectSource: vi.fn(() => {
        sourceReads += 1;
        if (sourceReads === 1) {
          return Promise.resolve({
            content: "const alpha = 1;\n",
            sha256: "sha-before",
            encoding: "utf-8",
          });
        }
        return afterRead.promise;
      }),
      listSessionMessages: vi.fn(async () => {
        listCalls += 1;
        if (listCalls === 1) {
          return { messages: [{ id: "msg-prev", ord: 1 }] };
        }
        return {
          messages: [
            { id: "msg-inline-1", ord: 2 },
            { id: "msg-unrelated-newer-turn", ord: 3 },
          ],
        };
      }),
      invokeSessionCommand,
      getSession: vi.fn(async () => ({ id: "session-A", status: "idle" as const })),
      abortSession,
    });
    const h = mountHarness(client);

    await beginInlineEditPanel(h.editorActions.buildEditorActionContext()!, { kind: "inline" });
    flush();

    const input = h.paneHost.querySelector('[data-testid="inline-edit-input"]') as HTMLInputElement;
    input.value = "synthetic edit on session A";
    fireEvent.input(input);
    flush();
    fireEvent.keyDown(input, { key: "Enter", code: "Enter" });

    await waitFor(() => expect(sourceReads).toBe(2));
    expect(inlineEditRunning()).toBe(true);
    h.setSaveError.mockClear();

    // Dismiss via Escape while still on session-A with a newer unrelated turn active.
    expect(tryConsumeEscapeLadder()).toBe(true);
    flush();

    expect(abortSession).not.toHaveBeenCalled();
    expect(inlineEditOpen()).toBeNull();
    expect(inlineEditRunning()).toBe(false);
    expect(h.setSaveError).toHaveBeenCalledTimes(1);
    expect(typeof h.setSaveError.mock.calls[0]?.[0]).toBe("string");

    afterRead.resolve({ content: "const alpha = 2;\n", sha256: "sha-after", encoding: "utf-8" });
    await Promise.resolve();
    await Promise.resolve();
    expect(h.editorActions.hunkReview()).toBeNull();
    h.teardown();
  });

  it("aborts only this inline request without aborting a newer editor action or discarding pending changes", async () => {
    const beforeRead = deferred<{ content: string; sha256: string; encoding: string }>();
    const abortSession = vi.fn(async () => undefined);
    const client = stubClient({
      getProjectSource: vi.fn(() => beforeRead.promise),
      abortSession,
    });
    const h = mountHarness(client);

    // Seed an existing pending hunk review and local buffer edit to verify neither is discarded.
    h.editorActions.setHunkReview({
      projectId: "proj-1",
      sessionId: "session-A",
      rootId: "root-1",
      checkout: { checkoutTarget: "project" },
      path: "src/alpha.ts",
      before: "const alpha = 1;\n",
      after: "const alpha = 9;\n",
      headSha256: "sha-existing",
      encoding: "utf-8",
    });

    const openCtx = h.editorActions.buildEditorActionContext()!;
    await beginInlineEditPanel(openCtx, { kind: "inline" });
    flush();

    // Start the inline edit with its own independent outer signal, then create a newer editor action context.
    const independentOuter = new AbortController();
    const runPromise = submitInlineEditPanel(
      { ...openCtx, abortSignal: independentOuter.signal },
      "synthetic isolated edit",
    );
    await waitFor(() => expect(inlineEditRunning()).toBe(true));

    const newerActionCtx = h.editorActions.buildEditorActionContext()!;
    expect(newerActionCtx.abortSignal?.aborted).toBe(false);

    // Cancelling the running inline edit must NOT abort the newer editor action's AbortController.
    const cancelBtn = h.paneHost.querySelector('[data-testid="inline-edit-cancel"]') as HTMLButtonElement;
    fireEvent.click(cancelBtn);
    flush();

    beforeRead.resolve({ content: "const alpha = 1;\n", sha256: "sha-a", encoding: "utf-8" });
    await runPromise;
    flush();

    expect(newerActionCtx.abortSignal?.aborted).toBe(false);
    expect(abortSession).not.toHaveBeenCalled();
    expect(h.editorActions.hunkReview()?.headSha256).toBe("sha-existing");
    expect(h.viewA.state.doc.toString()).toBe("const alpha = 1;\n");
    h.teardown();
  });
});
