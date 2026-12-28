import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import { LycaonApiError } from "../../api/http.ts";
import { API_ERROR_CODE, SOURCE_CHANGE_OP } from "../../api/vocab.generated.ts";
import {
  getLiveFileBriefing,
  markFileBriefingSourceChanged,
  receiveFileBriefingSnapshot,
  resetFileBriefingLiveForTest,
} from "../components/file-briefing-live.ts";
import { retargetOpenFilesUnderPath } from "../commands/project-files-retarget.ts";
import { createFileDocumentCommands } from "./file-document-commands.ts";
import {
  configureEditorDocuments,
  observeEditorDocument,
  resetEditorDocumentsForTests,
} from "./editor-document.ts";
import {
  filesBufferText,
  projectFilesState,
} from "./files-buffer-state.ts";
import {
  applyFilesBufferLoad,
  setFilesBufferContent,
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

describe("checkout and buffer ownership guards", () => {
  beforeEach(() => {
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
    resetFileBriefingLiveForTest();
  });

  afterEach(() => {
    resetProjectFilesForTests();
    resetEditorDocumentsForTests();
    resetFileBriefingLiveForTest();
  });

  it("aborts create and replace when project switches during lookup, with no wrong-project dispatch or stale UI error", async () => {
    let activeProject = "proj-a";
    let saveError: string | null = null;
    const lookup = deferred<never>();
    const createProjectSourceEntry = vi.fn(async () => ({ root_id: "r1", path: "src/a.ts", kind: "file" as const }));
    const replaceProjectSource = vi.fn(async () => ({ path: "src/a.ts", size_bytes: 5, sha256: "s2" }));
    const client = {
      getProjectSource: vi.fn(() => lookup.promise),
      createProjectSourceEntry,
      replaceProjectSource,
    } as unknown as LycaonClient;

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-old",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, {
      path: "src/a.ts",
      content: "draft-v1",
      sha256: "s1",
      size_bytes: 8,
      encoding: "utf-8",
      writable: true,
    });
    setFilesBufferContent("proj-a", key, "draft-v1");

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
    const client = {
      getProjectSource: vi.fn(async () => ({ sha256: "s1", encoding: "utf-8" })),
      createProjectSourceEntry: vi.fn(),
      replaceProjectSource: vi.fn(() => write.promise),
    } as unknown as LycaonClient;

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-old",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, {
      path: "src/a.ts",
      content: "base",
      sha256: "s1",
      size_bytes: 4,
      encoding: "utf-8",
      writable: true,
    });
    setFilesBufferContent("proj-a", key, "draft-v1");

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
    // User types a newer edit while replaceProjectSource is in flight.
    setFilesBufferContent("proj-a", key, "draft-v2-newer");
    write.resolve({ path: "src/a.ts", size_bytes: 8, sha256: "s2" });

    const nextKey = await pending;
    expect(nextKey).toBeTruthy();
    // Source buffer with newer edit must remain open and intact!
    const remaining = projectFilesState("proj-a").byKey[key];
    expect(remaining).toBeDefined();
    expect(filesBufferText(remaining!)).toBe("draft-v2-newer");
  });

  it("does not discard a reopened same-key buffer or same-destination buffer after write completes", async () => {
    const write = deferred<{ path: string; size_bytes: number; sha256: string }>();
    const client = {
      getProjectSource: vi.fn(async () => ({ sha256: "s1", encoding: "utf-8" })),
      createProjectSourceEntry: vi.fn(),
      replaceProjectSource: vi.fn(() => write.promise),
    } as unknown as LycaonClient;

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/same.ts",
      worktreeId: "wt-same",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, {
      path: "src/same.ts",
      content: "orig",
      sha256: "s1",
      size_bytes: 4,
      encoding: "utf-8",
      writable: true,
    });
    setFilesBufferContent("proj-a", key, "saved-body");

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
    const client = {
      getProjectSource: vi.fn(async () => ({ sha256: "s1", encoding: "utf-8" })),
      createProjectSourceEntry: vi.fn(),
      replaceProjectSource: vi.fn(() => write.promise),
    } as unknown as LycaonClient;

    const key = openFilesBuffer("proj-a", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/a.ts",
      worktreeId: "wt-old",
      intent: "permanent",
    });
    applyFilesBufferLoad("proj-a", key, {
      path: "src/a.ts",
      content: "base",
      sha256: "s1",
      size_bytes: 4,
      encoding: "utf-8",
      writable: true,
    });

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

  it("scopes retargetOpenFilesUnderPath to the renamed checkout when two checkouts hold the same path", () => {
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/app.ts",
      worktreeId: "wt-a",
      branchId: "br-a",
      intent: "permanent",
    });
    openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "repo",
      path: "src/app.ts",
      worktreeId: "wt-b",
      branchId: "br-b",
      intent: "permanent",
    });

    retargetOpenFilesUnderPath("p1", "r1", "src/app.ts", "src/renamed.ts", "r1", "wt-a");

    const paths = Object.values(projectFilesState("p1").byKey)
      .map((b) => `${b.worktreeId}:${b.path}`)
      .sort();
    expect(paths).toEqual(["wt-a:src/renamed.ts", "wt-b:src/app.ts"]);
  });

  it("scopes markFileBriefingSourceChanged to the matching checkout while preserving sibling checkout freshness", () => {
    const base = {
      attempt_id: "a1",
      root_id: "r1",
      path: "src/app.ts",
      presentation: "current" as const,
      source_sha256: "sha-old",
      status: "complete" as const,
      preview: { language: "ts", line_count: 10 },
      locations: [],
      sections: [],
      fallback_text: "",
      truncated: false,
      updated_at: "2026-01-01T00:00:00Z",
    };
    receiveFileBriefingSnapshot("p1", { ...base, target_key: "wt-a:src/app.ts" }, "req-a", "wt-a");
    receiveFileBriefingSnapshot("p1", { ...base, target_key: "wt-b:src/app.ts" }, "req-b", "wt-b");

    markFileBriefingSourceChanged(
      "p1",
      {
        root_id: "r1",
        path: "src/app.ts",
        op: SOURCE_CHANGE_OP.MODIFY,
        origin: "user",
        is_dir: false,
        after_sha256: "sha-new",
        changed_at: "2026-01-01T00:01:00Z",
      },
      "wt-a",
    );

    expect(getLiveFileBriefing("p1", "req-a")?.stale).toBe(true);
    expect(getLiveFileBriefing("p1", "req-b")?.stale).toBe(false);
  });

  it("drops late observeEditorDocument result when same key was closed and reopened", async () => {
    const cleanup = configureEditorDocuments(
      "p1",
      () =>
        ({
          observeEditorDocument: vi.fn(async () => undefined),
        }) as unknown as LycaonClient,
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
      const firstOpening = { ...projectFilesState("p1").byKey[key]! };
      void closeFilesBuffer("p1", key);
      openFilesBuffer("p1", {
        rootId: "r1",
        rootLabel: "repo",
        path: "src/app.ts",
        documentId: "doc-2",
        intent: "permanent",
      });
      expect(await observeEditorDocument("p1", firstOpening)).toBeNull();
    } finally {
      cleanup();
    }
  });
});
