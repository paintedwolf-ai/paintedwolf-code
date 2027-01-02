import { createRoot, createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "../../api/client.ts";
import type { SourceRevisionComparison } from "../../api/types.ts";
import { LycaonApiError } from "../../api/http.ts";
import { applyFilesBufferLoad } from "../../files/documents/project-files-buffer-io.ts";
import { openFilesBuffer, resetProjectFilesForTests } from "../../files/documents/project-files-buffer-lifecycle.ts";
import { recordOutsideRoot } from "../../files/source/outside-namespace.ts";
import { resetSourceSymbolsCacheForTests } from "../../files/source/source-symbols-cache.ts";
import { resolveRevisionComparisons } from "../../files/review/revision-diffs.ts";
import { createAppStore } from "../../store/app-state.ts";
import { resolveGitWorktreeTarget } from "../../store/git-cache-actions.ts";
import { pickRepoWorktree } from "../git/git-worktree-inspection.ts";
import { createWorktreeChoiceScope, resetWorktreeInventoryForTests } from "../git/worktree-inventory.ts";
import { getLycaonClient } from "../../platform/connection/app-connection.ts";
import { DEFAULT_SEARCH_MATCH_PREFS } from "../../search/search-match-prefs.ts";
import { stubClient } from "../../test/client-fixture.ts";
import { useCrossbarDataSources } from "./useCrossbarDataSources.ts";

vi.mock("../../platform/connection/app-connection.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../platform/connection/app-connection.ts")>();
  return { ...actual, getLycaonClient: vi.fn(() => null) };
});

vi.mock("../../files/review/revision-diffs.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../../files/review/revision-diffs.ts")>();
  return { ...actual, resolveRevisionComparisons: vi.fn(actual.resolveRevisionComparisons) };
});

describe("useCrossbarDataSources outside file symbols", () => {
  afterEach(() => {
    vi.mocked(getLycaonClient).mockReturnValue(null);
    resetWorktreeInventoryForTests();
    resetProjectFilesForTests();
    resetSourceSymbolsCacheForTests();
    vi.useRealTimers();
  });

  it("forwards fileId for an outside buffer and reacts cleanly to late registration", async () => {
    vi.useFakeTimers();
    const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>(async () => ({
      sha256: "sha-crossbar",
      symbols: [{ name: "outsideFn", kind: "function", line: 12 }],
      truncated: false,
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listProjectSourceSymbols: list }));

    const pid = "p-crossbar-outside";
    const key = openFilesBuffer(pid, {
      rootId: "outside-crossbar",
      rootLabel: "Outside project",
      fileId: "file-crossbar-1",
      path: "tmp/example.ts",
      intent: "permanent",
    });
    applyFilesBufferLoad(pid, key, {
      file_id: "file-crossbar-1",
      version_id: "",
      workspace_id: "ws-1",
      workspace_kind: "project",
      path: "tmp/example.ts",
      content: "export function outsideFn() {}\n",
      sha256: "sha-crossbar",
      encoding: "utf-8",
      writable: true,
      over_limit: false,
      binary: false,
      size_bytes: 31,
    });

    const [open] = createSignal(true);
    const [query] = createSignal("@");
    let sources!: ReturnType<typeof useCrossbarDataSources>;
    const dispose = createRoot((stop) => {
      sources = useCrossbarDataSources({
        open,
        originProjectId: () => pid,
        originSessionId: () => "session-1",
        query,
        mode: () => "everything",
        activeMode: () => "everything",
        matchPrefs: () => DEFAULT_SEARCH_MATCH_PREFS,
      });
      return stop;
    });

    try {
      flush();
      await vi.runAllTimersAsync();
      expect(list).toHaveBeenCalledTimes(1);
      expect(list.mock.calls[0]![2]?.fileId).toBeUndefined();

      recordOutsideRoot(pid, "outside-crossbar");
      flush();
      await vi.runAllTimersAsync();
      expect(list).toHaveBeenCalledTimes(2);
      expect(list.mock.calls[1]![2]).toMatchObject({ fileId: "file-crossbar-1", rootId: "outside-crossbar" });
      expect(sources.symbolRows()).toEqual([
        expect.objectContaining({ name: "outsideFn", kind: "function", line: 12, rootId: "outside-crossbar", path: "tmp/example.ts" }),
      ]);
      expect(sources.symbolStatus()).toBe("ready");
    } finally {
      dispose();
    }
  });
});

function revisionComparison(rootId: string, afterCommit: string): SourceRevisionComparison {
  return {
    root_id: rootId,
    spec: "main",
    kind: "branch",
    label: `${rootId}:main...HEAD`,
    before_commit: "a".repeat(40),
    after_commit: afterCommit.padEnd(40, "0"),
  };
}

function seedProjectFile(pid: string, path: string, sha256: string) {
  const key = openFilesBuffer(pid, {
    rootId: "root-1",
    rootLabel: "Repo",
    path,
    intent: "permanent",
  });
  applyFilesBufferLoad(pid, key, {
    file_id: `file-${pid}`,
    version_id: "",
    workspace_id: "ws-1",
    workspace_kind: "project",
    path,
    content: "export function alpha() {}\n",
    sha256,
    encoding: "utf-8",
    writable: true,
    over_limit: false,
    binary: false,
    size_bytes: 27,
  });
  return key;
}

describe("useCrossbarDataSources revision scope ownership", () => {
  afterEach(() => {
    vi.mocked(getLycaonClient).mockReturnValue(null);
    vi.mocked(resolveRevisionComparisons).mockReset();
    resetProjectFilesForTests();
    resetSourceSymbolsCacheForTests();
    vi.useRealTimers();
  });

  it("clears revision results on close, project switch, home switch, session switch, and resetSearchState", async () => {
    vi.useFakeTimers();
    const compA = revisionComparison("root-a", "bbb1111");
    const compB = revisionComparison("root-b", "ccc2222");
    let resolveB!: (rows: SourceRevisionComparison[]) => void;

    vi.mocked(getLycaonClient).mockReturnValue(stubClient());
    vi.mocked(resolveRevisionComparisons).mockImplementation((_client, pid) => {
      if (pid === "proj-a") return Promise.resolve([compA]);
      return new Promise<SourceRevisionComparison[]>((resolve) => { resolveB = resolve; });
    });

    const [open, setOpen] = createSignal(true);
    const [originProjectId, setOriginProjectId] = createSignal<string | null>("proj-a");
    const [originSessionId, setOriginSessionId] = createSignal<string | null>("sess-1");
    const [query] = createSignal("main");
    let sources!: ReturnType<typeof useCrossbarDataSources>;

    const dispose = createRoot((stop) => {
      sources = useCrossbarDataSources({
        open,
        originProjectId,
        originSessionId,
        query,
        mode: () => "everything",
        activeMode: () => "everything",
        matchPrefs: () => DEFAULT_SEARCH_MATCH_PREFS,
      });
      return stop;
    });

    try {
      flush();
      await vi.advanceTimersByTimeAsync(350);
      expect(sources.revisions()).toEqual({
        projectId: "proj-a",
        sessionId: "sess-1",
        query: "main",
        comparisons: [compA],
      });

      // Switch to proj-b while B is pending: proj-a comparisons clear immediately.
      setOriginProjectId("proj-b");
      flush();
      expect(sources.revisions()).toEqual({
        projectId: "",
        sessionId: undefined,
        query: "",
        comparisons: [],
      });

      await vi.advanceTimersByTimeAsync(350);
      resolveB([compB]);
      await Promise.resolve();
      await Promise.resolve();
      expect(sources.revisions()).toEqual({
        projectId: "proj-b",
        sessionId: "sess-1",
        query: "main",
        comparisons: [compB],
      });

      // Switch session: stale session comparisons clear immediately.
      setOriginSessionId("sess-2");
      flush();
      expect(sources.revisions().comparisons).toEqual([]);

      // Switch to Home (null project): revisions clear and stay empty.
      setOriginProjectId(null);
      flush();
      await vi.advanceTimersByTimeAsync(350);
      expect(sources.revisions()).toEqual({
        projectId: "",
        sessionId: undefined,
        query: "",
        comparisons: [],
      });

      // Re-resolve proj-a then verify resetSearchState and close both clear revisions.
      setOriginProjectId("proj-a");
      flush();
      await vi.advanceTimersByTimeAsync(350);
      expect(sources.revisions().comparisons).toEqual([compA]);

      sources.resetSearchState();
      flush();
      expect(sources.revisions().comparisons).toEqual([]);

      setOpen(false);
      flush();
      expect(sources.revisions().comparisons).toEqual([]);
    } finally {
      dispose();
    }
  });

  it("aborts and ignores late revision completions and rejections after scope switch", async () => {
    vi.useFakeTimers();
    const compA = revisionComparison("root-a", "ddd3333");
    let resolveA!: (rows: SourceRevisionComparison[]) => void;
    let rejectB!: (err: Error) => void;
    let signalA: AbortSignal | undefined;
    let signalB: AbortSignal | undefined;

    vi.mocked(getLycaonClient).mockReturnValue(stubClient());
    vi.mocked(resolveRevisionComparisons).mockImplementation((_client, pid, _q, opts) => {
      if (pid === "proj-a") {
        signalA = opts?.signal;
        return new Promise<SourceRevisionComparison[]>((resolve) => { resolveA = resolve; });
      }
      signalB = opts?.signal;
      return new Promise<SourceRevisionComparison[]>((_resolve, reject) => { rejectB = reject; });
    });

    const [open, setOpen] = createSignal(true);
    const [originProjectId, setOriginProjectId] = createSignal<string | null>("proj-a");
    let sources!: ReturnType<typeof useCrossbarDataSources>;

    const dispose = createRoot((stop) => {
      sources = useCrossbarDataSources({
        open,
        originProjectId,
        originSessionId: () => "sess-1",
        query: () => "main",
        mode: () => "everything",
        activeMode: () => "everything",
        matchPrefs: () => DEFAULT_SEARCH_MATCH_PREFS,
      });
      return stop;
    });

    try {
      flush();
      await vi.advanceTimersByTimeAsync(350);
      expect(signalA?.aborted).toBe(false);

      // Switch to proj-b while proj-a request is in flight.
      setOriginProjectId("proj-b");
      flush();
      expect(signalA?.aborted).toBe(true);

      // Late completion from proj-a must be ignored.
      resolveA([compA]);
      await Promise.resolve();
      await Promise.resolve();
      expect(sources.revisions().comparisons).toEqual([]);

      // Start proj-b request, then close before it rejects.
      await vi.advanceTimersByTimeAsync(350);
      expect(signalB?.aborted).toBe(false);
      setOpen(false);
      flush();
      expect(signalB?.aborted).toBe(true);

      rejectB(new Error("late revision failure"));
      await Promise.resolve();
      await Promise.resolve();
      expect(sources.revisions()).toEqual({
        projectId: "",
        sessionId: undefined,
        query: "",
        comparisons: [],
      });
    } finally {
      dispose();
    }
  });
});

describe("useCrossbarDataSources file symbol status and error lifecycle", () => {
  afterEach(() => {
    vi.mocked(getLycaonClient).mockReturnValue(null);
    resetWorktreeInventoryForTests();
    resetProjectFilesForTests();
    resetSourceSymbolsCacheForTests();
    vi.useRealTimers();
  });

  it("distinguishes failed symbol fetch (unavailable) from genuine empty file (ready) with zero unhandled rejections", async () => {
    vi.useFakeTimers();
    const unhandled: unknown[] = [];
    const onUnhandled = (reason: unknown) => unhandled.push(reason);
    process.on("unhandledRejection", onUnhandled);

    const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>()
      .mockRejectedValueOnce(new Error("raw backend 500 secret detail"))
      .mockResolvedValueOnce({ sha256: "sha-empty", symbols: [], truncated: false });
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ listProjectSourceSymbols: list }));

    seedProjectFile("proj-fail", "src/fail.ts", "sha-fail");
    seedProjectFile("proj-empty", "src/empty.ts", "sha-empty");

    const [originProjectId, setOriginProjectId] = createSignal<string | null>("proj-fail");
    let sources!: ReturnType<typeof useCrossbarDataSources>;
    const dispose = createRoot((stop) => {
      sources = useCrossbarDataSources({
        open: () => true,
        originProjectId,
        originSessionId: () => "sess-1",
        query: () => "@",
        mode: () => "everything",
        activeMode: () => "everything",
        matchPrefs: () => DEFAULT_SEARCH_MATCH_PREFS,
      });
      return stop;
    });

    try {
      flush();
      expect(sources.symbolStatus()).toBe("loading");
      await vi.runAllTimersAsync();
      expect(sources.symbolStatus()).toBe("unavailable");
      expect(sources.symbolRows()).toEqual([]);
      expect(unhandled).toEqual([]);

      // Genuine empty file reports ready with empty rows.
      setOriginProjectId("proj-empty");
      flush();
      expect(sources.symbolStatus()).toBe("loading");
      await vi.runAllTimersAsync();
      expect(sources.symbolStatus()).toBe("ready");
      expect(sources.symbolRows()).toEqual([]);
      expect(unhandled).toEqual([]);
    } finally {
      process.off("unhandledRejection", onUnhandled);
      dispose();
    }
  });

  it("forwards AbortSignal, guards late symbol rejections after close, and preserves worktree pick retry", async () => {
    vi.useFakeTimers();
    const unhandled: unknown[] = [];
    const onUnhandled = (reason: unknown) => unhandled.push(reason);
    process.on("unhandledRejection", onUnhandled);

    let capturedSignal: AbortSignal | undefined;
    let rejectInFlight!: (err: Error) => void;
    const list = vi.fn<LycaonClient["listProjectSourceSymbols"]>()
      .mockImplementationOnce((_pid, _path, opts) => {
        capturedSignal = opts?.signal;
        return new Promise((_res, rej) => { rejectInFlight = rej; });
      })
      .mockRejectedValueOnce(new LycaonApiError("worktree unavailable", 409, "worktree_unavailable"))
      .mockResolvedValueOnce({
        sha256: "sha-retry",
        symbols: [{ name: "recoveredFn", kind: "function", line: 7 }],
        truncated: false,
      });
    const listGitWorktrees = vi.fn<LycaonClient["listGitWorktrees"]>(async () => ({
      repo_id: "repo-1",
      worktrees: [],
    }));
    const client = stubClient({ listProjectSourceSymbols: list, listGitWorktrees });
    vi.mocked(getLycaonClient).mockReturnValue(client);
    const appStore = createAppStore();
    pickRepoWorktree(appStore, "proj-retry", "", "repo-1", "stale-wt");
    flush();

    seedProjectFile("proj-abort", "src/abort.ts", "sha-abort");
    seedProjectFile("proj-retry", "src/retry.ts", "sha-retry");

    const [open, setOpen] = createSignal(true);
    const [originProjectId, setOriginProjectId] = createSignal<string | null>("proj-abort");
    let sources!: ReturnType<typeof useCrossbarDataSources>;
    const dispose = createRoot((stop) => {
      createWorktreeChoiceScope({
        appStore,
        client: () => client,
        activeProjectId: originProjectId,
        loadRepos: async () => [],
      });
      sources = useCrossbarDataSources({
        open,
        originProjectId,
        originSessionId: () => "sess-1",
        query: () => "@",
        mode: () => "everything",
        activeMode: () => "everything",
        matchPrefs: () => DEFAULT_SEARCH_MATCH_PREFS,
      });
      return stop;
    });

    try {
      flush();
      await vi.advanceTimersByTimeAsync(350);
      expect(capturedSignal).toBeDefined();
      expect(capturedSignal?.aborted).toBe(false);

      // Closing aborts the symbol request (flight aborts on next microtask) and ignores its late rejection.
      setOpen(false);
      flush();
      await Promise.resolve();
      expect(capturedSignal?.aborted).toBe(true);
      expect(sources.symbolStatus()).toBe("idle");

      rejectInFlight(new Error("late symbol rejection"));
      await Promise.resolve();
      await Promise.resolve();
      expect(sources.symbolStatus()).toBe("idle");
      expect(sources.symbolRows()).toEqual([]);
      expect(unhandled).toEqual([]);

      // Reopen on retry project: real worktree pick refusal drops stale-wt and retries without it.
      setOriginProjectId("proj-retry");
      setOpen(true);
      flush();
      await vi.runAllTimersAsync();
      await Promise.resolve();
      await vi.runAllTimersAsync();
      expect(list).toHaveBeenCalledTimes(3);
      expect(list.mock.calls[1]![2]?.worktreeId).toEqual(["stale-wt"]);
      expect(list.mock.calls[2]![2]?.worktreeId).toBeUndefined();
      expect(resolveGitWorktreeTarget(appStore.state, "proj-retry", "repo-1", "")).toBeUndefined();
      expect(sources.symbolStatus()).toBe("ready");
      expect(sources.symbolRows()).toEqual([
        expect.objectContaining({ name: "recoveredFn", line: 7 }),
      ]);
      expect(unhandled).toEqual([]);
    } finally {
      process.off("unhandledRejection", onUnhandled);
      dispose();
    }
  });
});

describe("useCrossbarDataSources coverage note", () => {
  afterEach(() => {
    vi.mocked(getLycaonClient).mockReturnValue(null);
    vi.useRealTimers();
  });

  it("says that symbol search stopped once automatic retries end, until the next search", async () => {
    vi.useFakeTimers();
    const search = vi.fn<LycaonClient["search"]>(async () => ({
      hits: [],
      status: "partial",
      exhaustive: false,
      total_hits: 0,
      count_relation: "lower_bound",
      facets_exhaustive: false,
      issues: [{ executor: "symbol", reason: "symbol_pending" }],
    }));
    vi.mocked(getLycaonClient).mockReturnValue(stubClient({ search }));
    let sources!: ReturnType<typeof useCrossbarDataSources>;
    const dispose = createRoot((stop) => {
      sources = useCrossbarDataSources({
        open: () => true,
        originProjectId: () => "proj-symbols",
        originSessionId: () => "sess-1",
        query: () => "ParseConfig",
        mode: () => "symbols",
        activeMode: () => "symbols",
        matchPrefs: () => DEFAULT_SEARCH_MATCH_PREFS,
      });
      return stop;
    });

    try {
      flush();
      sources.scheduleSearch("ParseConfig");
      await vi.advanceTimersByTimeAsync(350);
      flush();
      expect(sources.coverageNote()).toBe("Results may be incomplete. Still searching symbols…");

      await vi.runAllTimersAsync();
      flush();
      const automatic = search.mock.calls.length;
      expect(automatic).toBeGreaterThan(1);
      expect(sources.coverageNote()).toBe(
        "Results may be incomplete. Symbol search stopped after automatic retries.",
      );

      sources.scheduleSearch("ParseConfig");
      flush();
      expect(sources.coverageNote()).toBe("Results may be incomplete. Still searching symbols…");
      await vi.advanceTimersByTimeAsync(350);
      expect(search).toHaveBeenCalledTimes(automatic + 1);
    } finally {
      dispose();
    }
  });
});
