import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  clearFileTabDropTarget,
  supportsNativeFileTabTransfer,
  updateFileTabDropTarget,
} from "./item-windows.ts";

const tauriMocks = vi.hoisted(() => ({
  invoke: vi.fn(),
  isTauri: true,
}));

vi.mock("@tauri-apps/api/core", () => ({
  invoke: tauriMocks.invoke,
}));

vi.mock("../runtime.ts", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../runtime.ts")>();
  return {
    ...actual,
    isTauriRuntime: () => tauriMocks.isTauri,
  };
});

describe("supportsNativeFileTabTransfer", () => {
  afterEach(() => {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
  });

  it("enables native tab transfer only on Linux", () => {
    expect(supportsNativeFileTabTransfer("linux")).toBe(true);
    expect(supportsNativeFileTabTransfer("macos")).toBe(false);
    expect(supportsNativeFileTabTransfer("windows")).toBe(false);
    expect(supportsNativeFileTabTransfer(null)).toBe(false);
  });

  it("reads the running platform from tauriPlatform when no platform is passed", () => {
    vi.stubEnv("TAURI_ENV_PLATFORM", "linux");
    expect(supportsNativeFileTabTransfer()).toBe(true);

    vi.stubEnv("TAURI_ENV_PLATFORM", "macos");
    expect(supportsNativeFileTabTransfer()).toBe(false);

    vi.stubEnv("TAURI_ENV_PLATFORM", "windows");
    expect(supportsNativeFileTabTransfer()).toBe(false);

    vi.unstubAllEnvs();
    expect(supportsNativeFileTabTransfer()).toBe(false);
  });
});

describe("file tab drop-target cache", () => {
  const rectA = { x: 10, y: 20, width: 300, height: 40 };
  const rectB = { x: 50, y: 60, width: 400, height: 44 };

  beforeEach(async () => {
    tauriMocks.isTauri = true;
    tauriMocks.invoke.mockReset();
    tauriMocks.invoke.mockResolvedValue(undefined);
    await clearFileTabDropTarget();
    tauriMocks.invoke.mockReset();
  });

  afterEach(async () => {
    tauriMocks.isTauri = true;
    tauriMocks.invoke.mockReset();
    tauriMocks.invoke.mockResolvedValue(undefined);
    await clearFileTabDropTarget();
  });

  it("retries same geometry after rejection and deduplicates once confirmed", async () => {
    tauriMocks.invoke
      .mockRejectedValueOnce(new Error("transient ipc failure"))
      .mockResolvedValueOnce(undefined);

    await expect(updateFileTabDropTarget("p1", rectA)).rejects.toThrow("transient ipc failure");
    await updateFileTabDropTarget("p1", rectA);
    // Subsequent identical call after confirmed success is deduplicated.
    await updateFileTabDropTarget("p1", rectA);

    expect(tauriMocks.invoke).toHaveBeenCalledTimes(2);
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(1, "update_file_tab_drop_target", {
      projectId: "p1",
      ...rectA,
    });
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(2, "update_file_tab_drop_target", {
      projectId: "p1",
      ...rectA,
    });

    // Changing one field at a time (width, then projectId) publishes each distinct drop target.
    const widerRect = { ...rectA, width: rectA.width + 40 };
    await updateFileTabDropTarget("p1", widerRect);
    await updateFileTabDropTarget("p2", widerRect);
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(4);
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(3, "update_file_tab_drop_target", {
      projectId: "p1",
      ...widerRect,
    });
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(4, "update_file_tab_drop_target", {
      projectId: "p2",
      ...widerRect,
    });
  });

  it("retries same clear after rejection and deduplicates once confirmed", async () => {
    tauriMocks.invoke
      .mockResolvedValueOnce(undefined)
      .mockRejectedValueOnce(new Error("clear failed"))
      .mockResolvedValueOnce(undefined);

    await updateFileTabDropTarget("p1", rectA);
    await expect(clearFileTabDropTarget()).rejects.toThrow("clear failed");
    await clearFileTabDropTarget();
    // Subsequent clear after confirmed clear is deduplicated.
    await clearFileTabDropTarget();

    expect(tauriMocks.invoke).toHaveBeenCalledTimes(3);
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(2, "clear_file_tab_drop_target");
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(3, "clear_file_tab_drop_target");
  });

  it("dispatches overlapping changed geometry and ignores stale out-of-order settlement", async () => {
    let resolveA!: () => void;
    let resolveB!: () => void;
    tauriMocks.invoke
      .mockImplementationOnce(
        () =>
          new Promise<void>((resolve) => {
            resolveA = resolve;
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise<void>((resolve) => {
            resolveB = resolve;
          }),
      )
      .mockResolvedValue(undefined);

    const callA = updateFileTabDropTarget("p1", rectA);
    // Overlapping changed geometry B must dispatch immediately.
    const callB = updateFileTabDropTarget("p1", rectB);
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(2);

    // Out-of-order: newer B settles first, then older A settles.
    resolveB();
    await callB;
    resolveA();
    await callA;

    // Cache remains at newer confirmed B (so B deduplicates, while A re-dispatches).
    await updateFileTabDropTarget("p1", rectB);
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(2);

    await updateFileTabDropTarget("p1", rectA);
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(3);
  });

  it("allows clear while an update is still in flight and preserves newer confirmed state if older update rejects", async () => {
    let rejectA!: (err: Error) => void;
    let resolveClear!: () => void;
    tauriMocks.invoke
      .mockImplementationOnce(
        () =>
          new Promise<void>((_resolve, reject) => {
            rejectA = reject;
          }),
      )
      .mockImplementationOnce(
        () =>
          new Promise<void>((resolve) => {
            resolveClear = resolve;
          }),
      );

    const callA = updateFileTabDropTarget("p1", rectA);
    const callClear = clearFileTabDropTarget();
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(2);
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(2, "clear_file_tab_drop_target");

    resolveClear();
    await callClear;
    rejectA(new Error("late failure"));
    await expect(callA).rejects.toThrow("late failure");

    // Confirmed state is still null, so another clear deduplicates.
    await clearFileTabDropTarget();
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(2);
  });

  it("retries rejected clear while an older update is still pending in both settlement orders", async () => {
    // Order 1: A pending -> clear rejects -> retry clear succeeds -> A settles later.
    let resolveA1!: () => void;
    tauriMocks.invoke
      .mockImplementationOnce(
        () =>
          new Promise<void>((resolve) => {
            resolveA1 = resolve;
          }),
      )
      .mockRejectedValueOnce(new Error("clear rejected"))
      .mockResolvedValueOnce(undefined);

    const pendingA1 = updateFileTabDropTarget("p1", rectA);
    await expect(clearFileTabDropTarget()).rejects.toThrow("clear rejected");
    // Retry clear BEFORE A1 settles must NOT be suppressed against confirmed=null.
    await clearFileTabDropTarget();
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(3);
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(3, "clear_file_tab_drop_target");

    resolveA1();
    await pendingA1;
    // Newer clear (seq 3) remains confirmed, so another clear deduplicates.
    await clearFileTabDropTarget();
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(3);

    // Order 2: A pending -> clear rejects -> A settles -> retry clear succeeds.
    tauriMocks.invoke.mockReset();
    let resolveA2!: () => void;
    tauriMocks.invoke
      .mockImplementationOnce(
        () =>
          new Promise<void>((resolve) => {
            resolveA2 = resolve;
          }),
      )
      .mockRejectedValueOnce(new Error("clear rejected 2"))
      .mockResolvedValueOnce(undefined);

    const pendingA2 = updateFileTabDropTarget("p1", rectA);
    await expect(clearFileTabDropTarget()).rejects.toThrow("clear rejected 2");
    resolveA2();
    await pendingA2;
    await clearFileTabDropTarget();
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(3);
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(3, "clear_file_tab_drop_target");
  });

  it("retries rejected A when confirmed is A and an overlapping B is still pending", async () => {
    let resolveB!: () => void;
    tauriMocks.invoke
      .mockResolvedValueOnce(undefined) // initial A confirms
      .mockImplementationOnce(
        () =>
          new Promise<void>((resolve) => {
            resolveB = resolve;
          }),
      ) // B pending
      .mockRejectedValueOnce(new Error("A rejected")) // overlapping A rejects
      .mockResolvedValueOnce(undefined); // retry A succeeds

    await updateFileTabDropTarget("p1", rectA);
    const pendingB = updateFileTabDropTarget("p1", rectB);
    await expect(updateFileTabDropTarget("p1", rectA)).rejects.toThrow("A rejected");
    // Retry A while B is still pending must NOT be suppressed against confirmed=A.
    await updateFileTabDropTarget("p1", rectA);
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(4);
    expect(tauriMocks.invoke).toHaveBeenNthCalledWith(4, "update_file_tab_drop_target", {
      projectId: "p1",
      ...rectA,
    });

    resolveB();
    await pendingB;
    // Retry A (seq 4) remains confirmed over older B (seq 2).
    await updateFileTabDropTarget("p1", rectA);
    expect(tauriMocks.invoke).toHaveBeenCalledTimes(4);
  });
});
