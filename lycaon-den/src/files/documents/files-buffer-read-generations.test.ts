// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { ProjectSourceReadResponse } from "../../api/types.ts";
import { BackendTransportError } from "../../platform/connection/request-connectivity.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { createBufferLoading } from "./files-buffer-loading.ts";
import { createBufferRefresh } from "./files-buffer-refresh.ts";
import {
  clearFilesStoresForTests,
  filesBufferText,
  projectFilesState,
} from "./files-buffer-state.ts";
import { openFilesBuffer } from "./project-files-buffer-lifecycle.ts";
import { applyFilesBufferLoad, markFilesBufferLoading } from "./project-files-buffer-io.ts";
import {
  sharedBufferLoadRequests,
  sharedBufferReadGenerations,
} from "./files-buffer-request-tracking.ts";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function workerSource(content: string, sha256: string): ProjectSourceReadResponse {
  return {
    file_id: "",
    version_id: "",
    workspace_id: "ws-1",
    workspace_kind: "worker",
    root_id: "r1",
    path: "src/config.ts",
    content,
    over_limit: false,
    binary: false,
    size_bytes: content.length,
    encoding: "utf-8",
    sha256,
    writable: false,
  };
}

describe("worker document read generations", () => {
  beforeEach(() => {
    clearFilesStoresForTests();
    sharedBufferLoadRequests.clear();
    sharedBufferReadGenerations.clear();
    vi.clearAllMocks();
  });

  function openWorker(client: ReturnType<typeof stubClient>) {
    const key = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
      workerLabel: "Audit imports",
    });

    let dispose!: () => void;
    const loader = createRoot((d) => {
      dispose = d;
      return createBufferLoading({
        projectId: () => "p1",
        client: () => client,
        sourceSessionId: () => "chat-1",
        live: () => true,
        filesWorkspaceId: () => "proj-ws",
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        refreshProjectWorkspace: vi.fn(() => false),
      });
    });

    return { key, loader, dispose };
  }

  it.each([false, true])("only retries the current byte order after a transport failure (replaced=%s)", async replaced => {
    vi.useFakeTimers();
    const result = deferred<ProjectSourceReadResponse>();
    const getProjectSource = vi.fn()
      .mockRejectedValueOnce(new BackendTransportError(new Error("offline"), "unreachable"))
      .mockReturnValue(result.promise);
    const { key, loader, dispose } = openWorker(stubClient({ getProjectSource }));
    try {
      const buffer = projectFilesState("p1").byKey[key]!;
      loader.reopenBufferAs(buffer, "utf-16le");
      await vi.advanceTimersByTimeAsync(0);
      expect(getProjectSource).toHaveBeenCalledOnce();
      if (replaced) loader.reopenBufferAs(buffer, "utf-16be");
      await vi.runOnlyPendingTimersAsync();
      const expected = replaced ? "utf-16be" : "utf-16le";
      expect(getProjectSource.mock.calls.map(([, , opts]) => opts.decodeAs)).toEqual(["utf-16le", expected]);
      result.resolve({ ...workerSource("chosen", "sha"), encoding: expected });
      await vi.advanceTimersByTimeAsync(0);
      expect(projectFilesState("p1").byKey[key]).toMatchObject({ loading: false, encoding: expected });
    } finally {
      dispose();
      vi.useRealTimers();
    }
  });

  it("drops an older overlapping worker read when a newer reopen resolves first", async () => {
    const first = deferred<ProjectSourceReadResponse>();
    const second = deferred<ProjectSourceReadResponse>();
    const getProjectSource = vi.fn((_projectId: string, _path: string, opts?: { decodeAs?: string }) =>
      opts?.decodeAs === "utf-16le" ? second.promise : first.promise,
    );
    const client = stubClient({ getProjectSource });

    const { key, loader, dispose } = openWorker(client);
    try {
      const initial = projectFilesState("p1").byKey[key];
      expect(initial).toBeDefined();
      if (!initial) return;

      // Issue generation 1 load and wait until its source read is in flight.
      loader.loadBuffer(initial);
      await vi.waitFor(() => {
        expect(getProjectSource).toHaveBeenCalledTimes(1);
      });

      // Issue generation 2 reopen (explicit encoding / reopen) while generation 1 is still in flight.
      loader.reopenBufferAs(initial, "utf-16le");
      await vi.waitFor(() => {
        expect(getProjectSource).toHaveBeenCalledTimes(2);
      });

      // Newer generation 2 resolves first with v2 bytes.
      second.resolve(workerSource("v2-newest\n", "sha-2"));
      await vi.waitFor(() => {
        const current = projectFilesState("p1").byKey[key];
        expect(current ? filesBufferText(current) : "").toBe("v2-newest\n");
      });

      // Older generation 1 resolves late with v1 bytes -> MUST be dropped.
      first.resolve(workerSource("v1-stale\n", "sha-1"));
      await first.promise;
      await Promise.resolve();
      await Promise.resolve();

      const finalBuf = projectFilesState("p1").byKey[key];
      expect(finalBuf).toBeDefined();
      if (!finalBuf) return;
      expect(filesBufferText(finalBuf)).toBe("v2-newest\n");
      expect(finalBuf.baseSha256).toBe("sha-2");
    } finally {
      dispose();
    }
  });

  it("drops a stale event-driven worker refresh when a newer reopen races it", async () => {
    const refreshDeferred = deferred<ProjectSourceReadResponse>();
    const reopenDeferred = deferred<ProjectSourceReadResponse>();
    let call = 0;
    const client = stubClient({
      getProjectSource: vi.fn(() => (++call === 1 ? refreshDeferred.promise : reopenDeferred.promise)),
    });

    const key = openFilesBuffer("p1", {
      rootId: "r1",
      rootLabel: "app",
      path: "src/config.ts",
      intent: "permanent",
      workspaceKey: "ws-1",
      incarnation: "inc-1",
      workerLabel: "Audit imports",
    });
    applyFilesBufferLoad("p1", key, workerSource("v0-initial\n", "sha-0"));

    let dispose!: () => void;
    const { loader, refresh } = createRoot((d) => {
      dispose = d;
      const loader = createBufferLoading({
        projectId: () => "p1",
        client: () => client,
        sourceSessionId: () => "chat-1",
        live: () => true,
        filesWorkspaceId: () => "proj-ws",
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        refreshProjectWorkspace: vi.fn(() => false),
      });
      const refresh = createBufferRefresh({
        projectId: () => "p1",
        client: () => client,
        sourceSessionId: () => "chat-1",
        state: () => projectFilesState("p1"),
        dropFileVersionState: vi.fn(),
        loadVersionHistory: vi.fn(),
        setSaveError: vi.fn(),
        versionForBuffer: () => null,
        reloadFormatSettings: vi.fn(),
        flashUpdatedNote: vi.fn(),
        shouldApply: () => true,
      });
      return { loader, refresh };
    });

    try {
      const settled = projectFilesState("p1").byKey[key];
      expect(settled).toBeDefined();
      if (!settled) return;

      // Start event-driven refresh (generation 1).
      refresh(settled);
      await Promise.resolve();

      // Reopen starts (generation 2) before the refresh resolves.
      markFilesBufferLoading("p1", key);
      const reloading = projectFilesState("p1").byKey[key];
      expect(reloading).toBeDefined();
      if (!reloading) return;
      loader.loadBuffer(reloading);
      await Promise.resolve();

      // Newer reopen resolves first with v2.
      reopenDeferred.resolve(workerSource("v2-reopen\n", "sha-2"));
      await vi.waitFor(() => {
        const current = projectFilesState("p1").byKey[key];
        expect(current ? filesBufferText(current) : "").toBe("v2-reopen\n");
      });

      // Stale event-driven refresh resolves late with v1 -> MUST be dropped.
      refreshDeferred.resolve(workerSource("v1-stale-refresh\n", "sha-1"));
      await refreshDeferred.promise;
      await Promise.resolve();
      await Promise.resolve();

      const finalBuf = projectFilesState("p1").byKey[key];
      expect(finalBuf).toBeDefined();
      if (!finalBuf) return;
      expect(filesBufferText(finalBuf)).toBe("v2-reopen\n");
      expect(finalBuf.baseSha256).toBe("sha-2");
    } finally {
      dispose();
    }
  });
});
