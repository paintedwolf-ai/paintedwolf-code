import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EMPTY_APP_STATE_V1 } from "../../shared/app-state-types.ts";
import {
  getAppStateSnapshot,
  getPersistedAppStateSnapshot,
  flushAppState,
  loadSharedAppState,
  persistAppState,
  resetAppStateSnapshotForTests,
  setAppStateSnapshot,
} from "./app-state-snapshot.ts";
import { persistAppStateInBackground } from "./app-state-background-write.ts";

const loadAppState = vi.fn();
const patchAppState = vi.fn();

vi.mock("../platform/persistence/app-state.ts", () => ({
  loadAppState: (...args: unknown[]) => loadAppState(...args),
  patchAppState: (...args: unknown[]) => patchAppState(...args),
}));

describe("app-state-snapshot", () => {
  beforeEach(() => {
    loadAppState.mockReset();
    patchAppState.mockReset();
    patchAppState.mockImplementation(async (_patch, state) => state);
    resetAppStateSnapshotForTests();
  });

  it("discards stale disk load when snapshot was persisted during load", async () => {
    let resolveLoad!: (value: typeof EMPTY_APP_STATE_V1) => void;
    loadAppState.mockReturnValue(
      new Promise((resolve) => {
        resolveLoad = resolve;
      }),
    );

    setAppStateSnapshot({
      ...EMPTY_APP_STATE_V1,
      display: { diffCollapsed: true },
    });

    const loadPromise = loadSharedAppState();
    await persistAppState({
      display: { diffCollapsed: false },
    });
    resolveLoad({
      ...EMPTY_APP_STATE_V1,
      display: { diffCollapsed: true },
    });

    await loadPromise;

    expect(getAppStateSnapshot().display?.diffCollapsed).toBe(false);
  });

  it("keeps pending layout preferences when Settings opens before the write starts", async () => {
    loadAppState.mockResolvedValue(EMPTY_APP_STATE_V1);
    const pending = persistAppState({ layout: { workspaceOrientation: "mirrored" } });

    const loaded = await loadSharedAppState();
    expect(loaded.layout?.workspaceOrientation).toBe("mirrored");
    expect(loadAppState).not.toHaveBeenCalled();
    await flushAppState();
    await pending;
    expect(getAppStateSnapshot().layout?.workspaceOrientation).toBe("mirrored");
  });

  it("keeps pending preferences while the disk write is in flight", async () => {
    let finishWrite!: (value: typeof EMPTY_APP_STATE_V1) => void;
    patchAppState.mockImplementationOnce(() => new Promise((resolve) => { finishWrite = resolve; }));
    loadAppState.mockResolvedValue(EMPTY_APP_STATE_V1);
    const pending = persistAppState({ layout: { workspaceOrientation: "mirrored" } });
    const flushing = flushAppState();
    await Promise.resolve();

    const loaded = await loadSharedAppState();
    expect(loaded.layout?.workspaceOrientation).toBe("mirrored");
    expect(loadAppState).not.toHaveBeenCalled();
    finishWrite(loaded);
    await Promise.all([pending, flushing]);
  });

  it("builds a patch from only the caller's keys", async () => {
    await persistAppState({ display: { diffWordWrap: true } });
    expect(patchAppState).toHaveBeenCalledTimes(1);
    const [patch] = patchAppState.mock.calls[0]!;
    expect(Object.keys(patch)).toEqual(["display"]);
    expect(patch.display).toEqual({ diffWordWrap: true });
  });

  it("a slice never named in this module still persists", async () => {
    await persistAppState({
      someFutureSlice: { x: 1 },
    } as Partial<typeof EMPTY_APP_STATE_V1>);
    const [patch] = patchAppState.mock.calls[0]!;
    expect(patch).toEqual({ someFutureSlice: { x: 1 } });
  });

  it("explicit undefined becomes a null delete", async () => {
    resetAppStateSnapshotForTests({
      ...EMPTY_APP_STATE_V1,
      contextNav: { visible: ["files"] },
    });
    await persistAppState({ contextNav: undefined });
    const [patch] = patchAppState.mock.calls[0]!;
    expect(patch).toEqual({ contextNav: null });
    expect(getAppStateSnapshot().contextNav).toBeUndefined();
  });

  it("version is never patched", async () => {
    await persistAppState({ version: 99 } as unknown as Partial<typeof EMPTY_APP_STATE_V1>);
    expect(patchAppState).toHaveBeenCalledTimes(1);
    const [patch] = patchAppState.mock.calls[0]!;
    expect(patch).toEqual({});
    expect("version" in patch).toBe(false);
  });

  it("a stale revision does not overwrite a newer snapshot", async () => {
    let resolveSlow!: (value: typeof EMPTY_APP_STATE_V1) => void;
    patchAppState.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveSlow = resolve;
        }),
    );

    const first = persistAppState({ display: { diffCollapsed: true } });
    const flushing = flushAppState();
    await Promise.resolve();
    const second = persistAppState({ display: { diffWordWrap: true } });
    expect(getAppStateSnapshot().display?.diffWordWrap).toBe(true);

    resolveSlow({
      ...EMPTY_APP_STATE_V1,
      display: { diffCollapsed: true },
    });
    await Promise.all([first, second, flushing]);

    expect(getAppStateSnapshot().display?.diffWordWrap).toBe(true);
  });

  it("merges same-turn patches into one write", async () => {
    const first = persistAppState({ display: { diffCollapsed: true } });
    const second = persistAppState({ contextNav: { visible: ["files"] } });
    const third = persistAppState({ display: { diffWordWrap: true } });
    expect(patchAppState).toHaveBeenCalledTimes(0);
    const flushing = flushAppState();
    await Promise.all([first, second, third, flushing]);
    expect(patchAppState).toHaveBeenCalledTimes(1);
    const [patch] = patchAppState.mock.calls[0]!;
    expect(Object.keys(patch).sort()).toEqual(["contextNav", "display"]);
    expect(patch.display).toEqual({ diffCollapsed: true, diffWordWrap: true });
  });

  it("merges patches issued while a write is in flight", async () => {
    let resolveSlow!: (value: typeof EMPTY_APP_STATE_V1) => void;
    patchAppState.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveSlow = resolve;
        }),
    );

    const first = persistAppState({ display: { diffCollapsed: true } });
    const flushing = flushAppState();
    await Promise.resolve();
    expect(patchAppState).toHaveBeenCalledTimes(1);

    const second = persistAppState({ contextNav: { visible: ["files"] } });
    const third = persistAppState({ display: { diffWordWrap: true } });
    expect(patchAppState).toHaveBeenCalledTimes(1);

    resolveSlow({ ...EMPTY_APP_STATE_V1 });
    await Promise.all([first, second, third, flushing]);

    expect(patchAppState).toHaveBeenCalledTimes(2);
    const [mergedPatch] = patchAppState.mock.calls[1]!;
    expect(Object.keys(mergedPatch).sort()).toEqual(["contextNav", "display"]);
    expect(mergedPatch.display).toEqual({ diffWordWrap: true });
  });

  it("resolves each caller after its patch reaches disk", async () => {
    let resolveFirst!: (value: typeof EMPTY_APP_STATE_V1) => void;
    let resolveSecond!: (value: typeof EMPTY_APP_STATE_V1) => void;
    patchAppState
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveFirst = resolve;
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveSecond = resolve;
          }),
      );

    const first = persistAppState({ display: { diffCollapsed: true } });
    const flushing = flushAppState();
    await Promise.resolve();
    const second = persistAppState({ contextNav: { visible: ["files"] } });
    let secondSettled = false;
    void second.then(() => {
      secondSettled = true;
    });

    resolveFirst({ ...EMPTY_APP_STATE_V1 });
    await first;
    expect(secondSettled).toBe(false);
    expect(patchAppState).toHaveBeenCalledTimes(2);

    resolveSecond({ ...EMPTY_APP_STATE_V1 });
    await Promise.all([second, flushing]);
  });

  it("optimistic apply is visible before the write settles", async () => {
    let resolveWrite!: (value: typeof EMPTY_APP_STATE_V1) => void;
    patchAppState.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveWrite = resolve;
        }),
    );

    const pending = persistAppState({ display: { diffCollapsed: true } });
    expect(getAppStateSnapshot().display?.diffCollapsed).toBe(true);
    const flushing = flushAppState();
    await Promise.resolve();

    resolveWrite({
      ...EMPTY_APP_STATE_V1,
      display: { diffCollapsed: true },
    });
    await Promise.all([pending, flushing]);
  });

  it("merges a sustained burst into one forced durability write", async () => {
    const pending = Array.from({ length: 50 }, (_, index) =>
      persistAppState({ display: { editorZoom: index } } as Partial<typeof EMPTY_APP_STATE_V1>),
    );

    await Promise.all([...pending, flushAppState()]);

    expect(patchAppState).toHaveBeenCalledTimes(1);
    expect(patchAppState.mock.calls[0]?.[0]).toEqual({
      display: { editorZoom: 49 },
    });
  });

  it("retains a failed patch for the next durability attempt", async () => {
    patchAppState.mockRejectedValueOnce(new Error("disk busy"));
    const first = persistAppState({ display: { diffCollapsed: true } });
    await expect(Promise.all([first, flushAppState()])).rejects.toThrow("disk busy");

    const second = persistAppState({ contextNav: { visible: ["files"] } });
    await Promise.all([second, flushAppState()]);

    expect(patchAppState).toHaveBeenCalledTimes(2);
    expect(patchAppState.mock.calls[1]?.[0]).toEqual({
      display: { diffCollapsed: true },
      contextNav: { visible: ["files"] },
    });
  });

  it("a background write resolves on failure and its patch rides the next write", async () => {
    patchAppState.mockRejectedValueOnce(new Error("disk busy"));
    const first = persistAppStateInBackground({ display: { diffCollapsed: true } });
    await Promise.all([first, flushAppState().catch(() => undefined)]);
    await expect(first).resolves.toBeUndefined();

    const second = persistAppStateInBackground({ contextNav: { visible: ["files"] } });
    await Promise.all([second, flushAppState()]);

    expect(patchAppState).toHaveBeenCalledTimes(2);
    expect(patchAppState.mock.calls[1]?.[0]).toEqual({
      display: { diffCollapsed: true },
      contextNav: { visible: ["files"] },
    });
  });

  it("retries a change queued while an earlier flush is failing and stops on persistent failure", async () => {
    vi.useFakeTimers();
    let rejectFirst!: (error: Error) => void;
    patchAppState
      .mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            rejectFirst = reject;
          }),
      )
      .mockResolvedValueOnce({
        ...EMPTY_APP_STATE_V1,
        display: { diffCollapsed: true, diffWordWrap: true },
      });

    const first = persistAppState({ display: { diffCollapsed: true } });
    const firstFlush = flushAppState();
    await Promise.resolve();

    // Queue a second distinct display field while the first save is in flight.
    const second = persistAppState({ display: { diffWordWrap: true } });
    let secondSettled = false;
    void second.then(() => {
      secondSettled = true;
    });

    rejectFirst(new Error("transient io error"));
    await expect(Promise.all([first, firstFlush])).rejects.toThrow("transient io error");
    expect(secondSettled).toBe(false);
    expect(patchAppState).toHaveBeenCalledTimes(1);

    // Delayed retry runs after debounce and persists both merged fields.
    await vi.advanceTimersByTimeAsync(250);
    await expect(second).resolves.toBeUndefined();
    expect(patchAppState).toHaveBeenCalledTimes(2);
    expect(patchAppState.mock.calls[1]?.[0]).toEqual({
      display: { diffCollapsed: true, diffWordWrap: true },
    });
  });

  it("does not loop without delay when saves keep failing", async () => {
    vi.useFakeTimers();
    let rejectFirst!: (error: Error) => void;
    patchAppState
      .mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            rejectFirst = reject;
          }),
      )
      .mockRejectedValue(new Error("persistent disk failure"));

    const first = persistAppState({ display: { diffCollapsed: true } });
    const firstFlush = flushAppState();
    await Promise.resolve();

    const second = persistAppState({ display: { diffWordWrap: true } });
    const secondOutcome = second.then(
      () => "resolved",
      (err: unknown) => (err instanceof Error ? err.message : String(err)),
    );

    rejectFirst(new Error("first failure"));
    await expect(Promise.all([first, firstFlush])).rejects.toThrow("first failure");

    // Advance past the single delayed retry; it fails and blocks further automatic retries.
    await vi.advanceTimersByTimeAsync(250);
    expect(await secondOutcome).toBe("persistent disk failure");
    expect(patchAppState).toHaveBeenCalledTimes(2);

    // Advancing far into the future must not trigger an unbounded retry loop.
    await vi.advanceTimersByTimeAsync(10_000);
    expect(patchAppState).toHaveBeenCalledTimes(2);
  });

  it("merges peer display broadcasts without overwriting locally unwritten display fields", async () => {
    const { mergePeerDisplayPatch } = await import("./app-state-snapshot.ts");
    const pending = persistAppState({ display: { diffWordWrap: true } });

    const merged = mergePeerDisplayPatch(getAppStateSnapshot().display, {
      diffWordWrap: false,
      diffCollapsed: false,
    });
    expect(merged).toEqual({
      diffWordWrap: true,
      diffCollapsed: false,
    });

    await Promise.all([pending, flushAppState()]);
  });

  it("clears a prior retry block on explicit flush so an edit queued during a failing retry still schedules", async () => {
    vi.useFakeTimers();
    let rejectRetry!: (error: Error) => void;
    patchAppState
      .mockRejectedValueOnce(new Error("first failure"))
      .mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            rejectRetry = reject;
          }),
      )
      .mockResolvedValueOnce({
        ...EMPTY_APP_STATE_V1,
        display: { diffCollapsed: true, diffWordWrap: true },
      });

    // First flush fails with nothing queued during flush, setting retryBlocked.
    const first = persistAppState({ display: { diffCollapsed: true } });
    await expect(Promise.all([first, flushAppState()])).rejects.toThrow("first failure");

    // Explicit retry starts; a new edit arrives while it is in flight, then the retry fails.
    const retryFlush = flushAppState();
    await Promise.resolve();
    const second = persistAppState({ display: { diffWordWrap: true } });
    rejectRetry(new Error("retry failure"));
    await expect(retryFlush).rejects.toThrow("retry failure");

    // The newly queued edit must schedule and succeed after debounce rather than waiting forever.
    await vi.advanceTimersByTimeAsync(250);
    await expect(second).resolves.toBeUndefined();
    expect(patchAppState).toHaveBeenCalledTimes(3);
    expect(patchAppState.mock.calls[2]?.[0]).toEqual({
      display: { diffCollapsed: true, diffWordWrap: true },
    });
  });

  it("merges peer unfinishedRewinds broadcasts while preserving locally unwritten per-chat edits", async () => {
    const { mergePeerUnfinishedRewindsPatch, patchUnfinishedRewinds } = await import(
      "./app-state-snapshot.ts"
    );
    const localEntry = {
      projectId: "proj-1",
      sessionId: "sess-local",
      action: "rewind" as const,
      messageId: "m-local",
      operationId: "op-local",
      planDigest: "dg-local",
      savedAt: 1_800_000_000_000,
    };
    const peerEntry = {
      projectId: "proj-1",
      sessionId: "sess-peer",
      action: "rewind" as const,
      messageId: "m-peer",
      operationId: "op-peer",
      planDigest: "dg-peer",
      savedAt: 1_800_000_001_000,
    };

    const pending = patchUnfinishedRewinds({ "sess-local": localEntry });
    const merged = mergePeerUnfinishedRewindsPatch({ "sess-peer": peerEntry });
    expect(merged).toEqual({
      "sess-peer": peerEntry,
      "sess-local": localEntry,
    });

    await Promise.all([pending, flushAppState()]);
  });

  it("keeps persisted snapshot unchanged until patchAppState succeeds", async () => {
    patchAppState.mockRejectedValueOnce(new Error("disk full"));
    const write = persistAppState({
      onboarding: { completedSetupRevision: 2 },
    });
    const flush = flushAppState();
    await expect(write).rejects.toThrow("disk full");
    await expect(flush).rejects.toThrow("disk full");
    expect(getAppStateSnapshot().onboarding?.completedSetupRevision).toBe(2);
    expect(getPersistedAppStateSnapshot().onboarding?.completedSetupRevision).toBeUndefined();

    patchAppState.mockResolvedValueOnce({
      version: 1,
      recents: [],
      onboarding: { completedSetupRevision: 2 },
    });
    await flushAppState();
    expect(getPersistedAppStateSnapshot().onboarding?.completedSetupRevision).toBe(2);
  });
});

afterEach(() => {
  vi.useRealTimers();
});
