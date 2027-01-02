import { flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import "../../test/document-outbox-fixture.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { DocumentFixture } from "../../test/document-fixture.ts";
import { LycaonApiError } from "../../api/http.ts";
import type { EditorDocument } from "../../api/types.ts";
import { API_ERROR_CODE } from "../../api/vocab.generated.ts";
import { createFileMutationCommands } from "../commands/file-mutation-commands.ts";
import { renameSourcePath } from "../commands/project-files-lifecycle.ts";
import { retargetOpenFilesUnderPath } from "../commands/project-files-retarget.ts";
import { createFileDocumentCommands } from "./file-document-commands.ts";
import {
  configureEditorDocuments,
  editorReplica,
  observeEditorDocument,
  resetEditorDocumentsForTests,
  resolveEditorDocument,
  retainEditorDocument,
} from "./editor-document.ts";
import {
  filesBufferText,
  projectFilesState,
  setFilesStore,
} from "./files-buffer-state.ts";
import {
  applyFilesBufferDraft,
  applyFilesBufferLoad,
} from "./project-files-buffer-io.ts";
import {
  closeFilesBuffer,
  openFilesBuffer,
  resetProjectFilesForTests,
} from "./project-files-buffer-lifecycle.ts";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function loadedSource(path: string, content: string, sha256 = "s1") {
  return {
    workspace_id: "ws-old",
    workspace_kind: "project" as const,
    over_limit: false,
    binary: false,
    path,
    content,
    sha256,
    size_bytes: content.length,
    encoding: "utf-8" as const,
    writable: true,
  };
}

describe("checkout scope and stale completion guards", () => {
  beforeEach(() => {
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
  });

  afterEach(() => {
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
  });

  it("aborts create and replace when project switches during lookup, with no wrong-project dispatch or stale UI error", async () => {
    let activeProject = "proj-a";
    let saveError: string | null = null;
    const lookup = deferred<never>();
    const createProjectSourceEntry = vi.fn(async () => ({ root_id: "r1", path: "src/a.ts", kind: "file" as const }));
    const replaceProjectSource = vi.fn(async () => ({ path: "src/a.ts", size_bytes: 5, sha256: "s2" }));
    const client = stubClient({
      getProjectSource: vi.fn(() => lookup.promise),
      createProjectSourceEntry,
      replaceProjectSource,
    });

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-old",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, loadedSource("src/a.ts", "draft-v1"));
    applyFilesBufferDraft("proj-a", key, "draft-v1");

    const commands = createFileDocumentCommands({
      projectId: () => activeProject,
      client: () => client,
      sourceSessionId: () => "sess-a",
      state: () => projectFilesState(activeProject),
      versionForBuffer: () => null,
      refreshScopeMarks: async () => undefined,
      setSaveError: (msg) => {
        saveError = msg;
      },
    });

    const pending = commands.saveToActiveCheckout(key, { worktreeId: "wt-live" });
    activeProject = "proj-b";
    lookup.reject(new LycaonApiError("not found", 404, API_ERROR_CODE.SOURCE_NOT_FOUND));

    expect(await pending).toBeNull();
    expect(createProjectSourceEntry).not.toHaveBeenCalled();
    expect(replaceProjectSource).not.toHaveBeenCalled();
    expect(saveError).toBeNull();
    expect(projectFilesState("proj-b").order).toEqual([]);
  });

  it("preserves later edits made while replaceProjectSource is in flight instead of discarding the source draft", async () => {
    const write = deferred<{ path: string; size_bytes: number; sha256: string }>();
    const client = stubClient({
      getProjectSource: vi.fn(async () => ({ sha256: "s1", encoding: "utf-8" })),
      createProjectSourceEntry: vi.fn(),
      replaceProjectSource: vi.fn(() => write.promise),
    });

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-old",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, loadedSource("src/a.ts", "base"));
    applyFilesBufferDraft("proj-a", key, "draft-v1");

    const commands = createFileDocumentCommands({
      projectId: () => "proj-a",
      client: () => client,
      sourceSessionId: () => "sess-a",
      state: () => projectFilesState("proj-a"),
      versionForBuffer: () => null,
      refreshScopeMarks: async () => undefined,
      setSaveError: () => undefined,
    });

    const pending = commands.saveToActiveCheckout(key, { worktreeId: "wt-live" });
    await vi.waitFor(() => expect(client.replaceProjectSource).toHaveBeenCalledTimes(1));
    applyFilesBufferDraft("proj-a", key, "draft-v2-newer");
    write.resolve({ path: "src/a.ts", size_bytes: 8, sha256: "s2" });

    const nextKey = await pending;
    expect(nextKey).toBeTruthy();
    const remaining = projectFilesState("proj-a").byKey[key];
    expect(remaining).toBeDefined();
    expect(filesBufferText(remaining!)).toBe("draft-v2-newer");
  });

  it("does not discard a reopened same-key buffer or same-destination buffer after write completes", async () => {
    const write = deferred<{ path: string; size_bytes: number; sha256: string }>();
    const client = stubClient({
      getProjectSource: vi.fn(async () => ({ sha256: "s1", encoding: "utf-8" })),
      createProjectSourceEntry: vi.fn(),
      replaceProjectSource: vi.fn(() => write.promise),
    });

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/same.ts",
      worktreeId: "wt-same",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, loadedSource("src/same.ts", "orig"));
    applyFilesBufferDraft("proj-a", key, "saved-body");

    const commands = createFileDocumentCommands({
      projectId: () => "proj-a",
      client: () => client,
      sourceSessionId: () => "sess-a",
      state: () => projectFilesState("proj-a"),
      versionForBuffer: () => null,
      refreshScopeMarks: async () => undefined,
      setSaveError: () => undefined,
    });

    const pending = commands.saveToActiveCheckout(key, { worktreeId: "wt-same" });
    await vi.waitFor(() => expect(client.replaceProjectSource).toHaveBeenCalledTimes(1));
    write.resolve({ path: "src/same.ts", size_bytes: 10, sha256: "s2" });

    const nextKey = await pending;
    expect(nextKey).toBe(key);
    expect(projectFilesState("proj-a").byKey[key]).toBeDefined();
  });

  it("preserves committed write when project switches during replaceProjectSource without mutating new project", async () => {
    let activeProject = "proj-a";
    const write = deferred<{ path: string; size_bytes: number; sha256: string }>();
    const refreshScopeMarks = vi.fn(async () => undefined);
    const client = stubClient({
      getProjectSource: vi.fn(async () => ({ sha256: "s1", encoding: "utf-8" })),
      createProjectSourceEntry: vi.fn(),
      replaceProjectSource: vi.fn(() => write.promise),
    });

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-old",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, loadedSource("src/a.ts", "base"));

    const commands = createFileDocumentCommands({
      projectId: () => activeProject,
      client: () => client,
      sourceSessionId: () => "sess-a",
      state: () => projectFilesState(activeProject),
      versionForBuffer: () => null,
      refreshScopeMarks,
      setSaveError: () => undefined,
    });

    const pending = commands.saveToActiveCheckout(key, { worktreeId: "wt-live" });
    await vi.waitFor(() => expect(client.replaceProjectSource).toHaveBeenCalledTimes(1));
    activeProject = "proj-b";
    write.resolve({ path: "src/a.ts", size_bytes: 4, sha256: "s2" });

    expect(await pending).toBeNull();
    expect(refreshScopeMarks).not.toHaveBeenCalled();
    expect(projectFilesState("proj-b").order).toEqual([]);
  });

  it.each(["session", "client", "checkout"] as const)(
    "aborts saveToActiveCheckout when %s switches alone during lookup",
    async (changed) => {
      let activeSession = "sess-a";
      let saveError: string | null = null;
      const lookup = deferred<{ sha256: string; encoding: "utf-8" }>();
      const replaceProjectSource = vi.fn(async () => ({ path: "src/a.ts", size_bytes: 5, sha256: "s2" }));
      let activeClient: ReturnType<typeof stubClient> = stubClient({
        getProjectSource: vi.fn(() => lookup.promise),
        createProjectSourceEntry: vi.fn(),
        replaceProjectSource,
      });

      const key = openFilesBuffer("proj-a", {
        rootId: "r1",
        rootLabel: "repo",
        path: "src/a.ts",
        worktreeId: "wt-old",
        intent: "permanent",
      });
      setFilesStore("proj-a", (state) => {
        state.rootCheckouts.r1 = { path: "/repo-wt-1", worktreeId: "wt-1", branchId: "worktree:wt-1" };
      });
      applyFilesBufferLoad("proj-a", key, loadedSource("src/a.ts", "draft-v1"));
      applyFilesBufferDraft("proj-a", key, "draft-v1");

      const commands = createFileDocumentCommands({
        projectId: () => "proj-a",
        client: () => activeClient,
        sourceSessionId: () => activeSession,
        state: () => projectFilesState("proj-a"),
        versionForBuffer: () => null,
        refreshScopeMarks: async () => undefined,
        setSaveError: (msg) => {
          saveError = msg;
        },
      });

      const pending = commands.saveToActiveCheckout(key);
      if (changed === "session") activeSession = "sess-b";
      if (changed === "client") activeClient = stubClient();
      if (changed === "checkout") {
        setFilesStore("proj-a", (state) => {
          state.rootCheckouts.r1 = { path: "/repo-wt-2", worktreeId: "wt-2", branchId: "worktree:wt-2" };
        });
      }
      lookup.resolve({ sha256: "s1", encoding: "utf-8" });

      expect(await pending).toBeNull();
      expect(replaceProjectSource).not.toHaveBeenCalled();
      expect(saveError).toBeNull();
    },
  );

  it("scopes renameSourcePath retargeting to the root checkout, leaves siblings untouched on primary rename, and never relocates siblings on unknown-checkout retry", async () => {
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/app.ts",
      branchId: "",
      intent: "permanent",
    });
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/app.ts",
      worktreeId: "wt-a",
      branchId: "worktree:wt-a",
      intent: "permanent",
    });
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/app.ts",
      worktreeId: "wt-b",
      branchId: "worktree:wt-b",
      intent: "permanent",
    });

    // Retry with unknown checkout (no rootCheckouts entry and no explicit worktreeId) must not relocate any sibling buffer.
    const retryClient = stubClient({
      retrySourceOperation: vi.fn(async () => ({ root_id: "r1", path: "src/retried.ts" })),
    });
    await renameSourcePath(
      retryClient,
      "p1",
      { rootId: "r1", from: "src/app.ts", to: "src/retried.ts", isDir: false, operationId: "op-1", retry: true },
      { guardDirtyUnderPath: async () => "proceed", confirmChange: vi.fn(), rootLabelFor: () => "repo" },
    );
    const afterRetry = Object.values(projectFilesState("p1").byKey)
      .map((b) => `${b.worktreeId ?? "primary"}:${b.path}`)
      .sort();
    expect(afterRetry).toEqual(["primary:src/app.ts", "wt-a:src/app.ts", "wt-b:src/app.ts"]);

    // Root checkout resolved to wt-a: renameSourcePath retargets only wt-a, leaving primary and wt-b untouched.
    setFilesStore("p1", (state) => {
      state.rootCheckouts.r1 = { path: "/repo-wt-a", worktreeId: "wt-a", branchId: "worktree:wt-a" };
    });
    const renameClient = stubClient({
      renameProjectSource: vi.fn(async () => ({ root_id: "r1", path: "src/renamed-a.ts" })),
    });
    await renameSourcePath(
      renameClient,
      "p1",
      { rootId: "r1", from: "src/app.ts", to: "src/renamed-a.ts", isDir: false },
      { guardDirtyUnderPath: async () => "proceed", confirmChange: vi.fn(), rootLabelFor: () => "repo" },
    );
    const afterWtA = Object.values(projectFilesState("p1").byKey)
      .map((b) => `${b.worktreeId ?? "primary"}:${b.path}`)
      .sort();
    expect(afterWtA).toEqual(["primary:src/app.ts", "wt-a:src/renamed-a.ts", "wt-b:src/app.ts"]);

    // Primary-checkout retarget (worktreeId omitted) retargets only primary, leaving wt-b untouched.
    retargetOpenFilesUnderPath("p1", "r1", "src/app.ts", "src/renamed-primary.ts", "r1");
    const afterPrimary = Object.values(projectFilesState("p1").byKey)
      .map((b) => `${b.worktreeId ?? "primary"}:${b.path}`)
      .sort();
    expect(afterPrimary).toEqual(["primary:src/renamed-primary.ts", "wt-a:src/renamed-a.ts", "wt-b:src/app.ts"]);
  });

  it("preserves linked branch key on retarget without overwriting an existing dirty primary destination", () => {
    const primaryDestKey = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/b.ts",
      branchId: "",
      intent: "permanent",
    });
    applyFilesBufferLoad("p1", primaryDestKey, loadedSource("src/b.ts", "primary-base"));
    applyFilesBufferDraft("p1", primaryDestKey, "dirty-primary-draft");

    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-a",
      branchId: "worktree:wt-a",
      intent: "permanent",
    });

    retargetOpenFilesUnderPath("p1", "r1", "src/a.ts", "src/b.ts", "r1", "wt-a");

    const all = Object.values(projectFilesState("p1").byKey);
    expect(all).toHaveLength(2);
    const primaryBuf = projectFilesState("p1").byKey[primaryDestKey];
    expect(primaryBuf).toBeDefined();
    expect(filesBufferText(primaryBuf!)).toBe("dirty-primary-draft");
    const linkedBuf = all.find((b) => b.worktreeId === "wt-a");
    expect(linkedBuf?.path).toBe("src/b.ts");
    expect(linkedBuf?.key).not.toBe(primaryDestKey);
  });

  it("carries original root checkout across runMoveSource retries after switching checkout", async () => {
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/item.ts",
      worktreeId: "wt-a",
      branchId: "worktree:wt-a",
      intent: "permanent",
    });
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/item.ts",
      worktreeId: "wt-b",
      branchId: "worktree:wt-b",
      intent: "permanent",
    });
    setFilesStore("p1", (state) => {
      state.rootCheckouts.r1 = { path: "/repo-wt-a", worktreeId: "wt-a", branchId: "worktree:wt-a" };
    });

    const moveClient = stubClient({
      renameProjectSource: vi.fn(async () => { throw new Error("transient failure"); }),
      retrySourceOperation: vi.fn(async () => ({ root_id: "r1", path: "dst/item.ts" })),
    });
    const mutations = createFileMutationCommands({
      projectId: () => "p1",
      client: () => moveClient,
      sourceSessionId: () => "sess-1",
      lifecycleHooks: () => ({
        guardDirtyUnderPath: async () => "proceed",
        confirmChange: vi.fn(),
        rootLabelFor: () => "repo",
      }),
      directoryEntries: () => [],
      noteLifecycleChange: vi.fn(),
      reportHistoryFailure: vi.fn(),
    });

    mutations.setMoveSource({ rootId: "r1", path: "src/item.ts", isDir: false });
    flush();
    await mutations.runMoveSource("dst");
    flush();

    // Switch live root checkout to wt-b before retrying operation A.
    setFilesStore("p1", (state) => {
      state.rootCheckouts.r1 = { path: "/repo-wt-b", worktreeId: "wt-b", branchId: "worktree:wt-b" };
    });
    await mutations.runMoveSource("dst");
    flush();

    const paths = Object.values(projectFilesState("p1").byKey)
      .map((b) => `${b.worktreeId}:${b.path}`)
      .sort();
    expect(paths).toEqual(["wt-a:dst/item.ts", "wt-b:src/item.ts"]);
  });

  it("skips stale refresh and buffer open when implicit destination checkout changes during replaceProjectSource", async () => {
    const write = deferred<{ path: string; size_bytes: number; sha256: string }>();
    const refreshScopeMarks = vi.fn(async () => undefined);
    const client = stubClient({
      getProjectSource: vi.fn(async () => ({ sha256: "s1", encoding: "utf-8" })),
      createProjectSourceEntry: vi.fn(),
      replaceProjectSource: vi.fn(() => write.promise),
    });

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-old",
      branchId: "worktree:wt-old",
      intent: "permanent",
    });
    setFilesStore("proj-a", (state) => {
      state.rootCheckouts.r1 = { path: "/repo-wt-1", worktreeId: "wt-1", branchId: "worktree:wt-1" };
    });
    applyFilesBufferLoad("proj-a", key, loadedSource("src/a.ts", "base"));
    applyFilesBufferDraft("proj-a", key, "draft-v1");

    const commands = createFileDocumentCommands({
      projectId: () => "proj-a",
      client: () => client,
      sourceSessionId: () => "sess-a",
      state: () => projectFilesState("proj-a"),
      versionForBuffer: () => null,
      refreshScopeMarks,
      setSaveError: () => undefined,
    });

    const pending = commands.saveToActiveCheckout(key);
    await vi.waitFor(() => expect(client.replaceProjectSource).toHaveBeenCalledTimes(1));

    // Implicit destination switches during replace (after lookup already succeeded).
    setFilesStore("proj-a", (state) => {
      state.rootCheckouts.r1 = { path: "/repo-wt-2", worktreeId: "wt-2", branchId: "worktree:wt-2" };
    });
    write.resolve({ path: "src/a.ts", size_bytes: 8, sha256: "s2" });

    expect(await pending).toBeNull();
    expect(refreshScopeMarks).not.toHaveBeenCalled();
    expect(projectFilesState("proj-a").order).toEqual([key]);
  });

  it("drops late observeEditorDocument result when same key was closed and reopened", async () => {
    const host = new DocumentFixture("base", {
      id: "doc-1", project_id: "p1", workspace_id: "ws-1", root_id: "r1", path: "src/app.ts", file_id: "",
    });
    const observe = deferred<EditorDocument>();
    const observeSpy = vi.fn(() => observe.promise);
    const cleanup = configureEditorDocuments(
      "p1",
      () =>
        stubClient({
          observeEditorDocument: observeSpy,
          createEditorDocumentSnapshot: async () => host.snapshot(),
          syncEditorDocument: host.sync,
          submitEditorDocumentUpdate: host.submit,
          publishEditorDocumentPresence: async () => undefined,
          leaveEditorDocument: async () => undefined,
        }),
      () => undefined,
      {
        get: (k) => projectFilesState("p1").byKey[k],
        all: () => Object.values(projectFilesState("p1").byKey),
      },
      () => "ws-1",
    );
    try {
      const key = openFilesBuffer("p1", {
        rootId: "r1",
        rootLabel: "repo",
        path: "src/app.ts",
        documentId: "doc-1",
        intent: "permanent",
      });
      applyFilesBufferLoad("p1", key, loadedSource("src/app.ts", "base"));
      const firstOpening = { ...projectFilesState("p1").byKey[key]! };
      expect(await resolveEditorDocument("p1", firstOpening)).not.toBeNull();
      const pending = observeEditorDocument("p1", firstOpening);
      expect(observeSpy).toHaveBeenCalledOnce();
      const closing = closeFilesBuffer("p1", key);
      // Another view still holds the first document, so only the reopened tab makes the result stale.
      retainEditorDocument(firstOpening);
      openFilesBuffer("p1", {
        rootId: "r1",
        rootLabel: "repo",
        path: "src/app.ts",
        documentId: "doc-2",
        intent: "permanent",
      });
      expect(await closing).toBe("superseded");
      observe.resolve(host.snapshot());
      expect(await pending).toBeNull();
      expect(editorReplica("doc-1")).toBeDefined();
      expect(projectFilesState("p1").byKey[key]?.documentId).toBe("doc-2");
    } finally {
      cleanup();
    }
  });
});
