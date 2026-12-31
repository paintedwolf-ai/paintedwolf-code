import { afterEach, describe, expect, it, vi } from "vitest";

const isTauriRuntime = vi.fn(() => false);
const invoke = vi.fn();

vi.mock("../platform/runtime.ts", () => ({
  isTauriRuntime: () => isTauriRuntime(),
}));

vi.mock("@tauri-apps/api/core", () => ({
  invoke: (...args: unknown[]) => invoke(...args),
}));

import {
  SECRET_COPY_LIFETIME_MS,
  clearSecretClipboardText,
  secretClipboardLease,
  writeSecretClipboardText,
} from "./secret-clipboard.ts";

afterEach(() => { vi.clearAllTimers(); vi.useRealTimers(); });

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

function createDummyNativeClipboard(initialReceipt = 0) {
  let nextReceipt = initialReceipt;
  let owner: { receipt: number; value: string } | null = null;
  let externalValue: string | null = null;
  const clearCalls: number[] = [];
  return {
    acquire(value: string, explicitReceipt?: number): number {
      const receipt = explicitReceipt ?? ++nextReceipt;
      owner = { receipt, value };
      externalValue = null;
      return receipt;
    },
    externalOverwrite(value: string): void {
      owner = null;
      externalValue = value;
    },
    clear: vi.fn(async (copy: number) => {
      clearCalls.push(copy);
      if (owner && owner.receipt === copy) {
        owner = null;
      }
    }),
    currentValue: () => externalValue ?? owner?.value ?? null,
    clearCalls,
  };
}

describe("secret clipboard lease", () => {
  it("clears the owned copy only at expiry", async () => {
    vi.useFakeTimers();
    const adapter = { write: vi.fn(async () => 9), clear: vi.fn(async () => {}) };
    const lease = secretClipboardLease(adapter);
    expect(await lease.write("private")).toBe(true);
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 1);
    expect(adapter.clear).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(adapter.clear.mock.calls).toEqual([[9]]);
  });

  it("restarts the deadline for a second copy without clearing the newer copy when the earlier deadline elapses", async () => {
    vi.useFakeTimers();
    const board = createDummyNativeClipboard();
    const adapter = {
      write: vi.fn(async (value: string) => board.acquire(value)),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);
    await lease.write("first");
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS / 2);
    await lease.write("second");
    // At first's deadline, conditional clear(1) cannot clear second's owned content.
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS / 2);
    expect(board.currentValue()).toBe("second");
    // Second stays available until its exact deadline.
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS / 2 - 1);
    expect(board.currentValue()).toBe("second");
    await vi.advanceTimersByTimeAsync(1);
    expect(board.currentValue()).toBeNull();
    expect(board.clearCalls).toEqual([1, 2]);
  });

  it("ignores UI credit for a late earlier copy while preserving the newer copy until its own expiry", async () => {
    vi.useFakeTimers();
    const board = createDummyNativeClipboard();
    const first = deferred<number>();
    const adapter = {
      write: vi.fn().mockReturnValueOnce(first.promise).mockImplementationOnce(async (value: string) => board.acquire(value, 2)),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);
    const old = lease.write("first");
    expect(await lease.write("second")).toBe(true);
    await vi.advanceTimersByTimeAsync(5_000);
    first.resolve(1);
    expect(await old).toBe(false);
    expect(board.currentValue()).toBe("second");
    // At second's exact deadline (55_000ms later), second clears; first's later conditional clear(1) is a no-op.
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 5_001);
    expect(board.currentValue()).toBe("second");
    await vi.advanceTimersByTimeAsync(1);
    expect(board.currentValue()).toBeNull();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(board.clearCalls).toEqual([2, 1]);
  });

  it("keeps the earlier timer when a later write fails", async () => {
    vi.useFakeTimers();
    const adapter = { write: vi.fn().mockResolvedValueOnce(1).mockRejectedValueOnce(new Error("refused")), clear: vi.fn(async () => {}) };
    const lease = secretClipboardLease(adapter);
    await lease.write("first");
    await vi.advanceTimersByTimeAsync(10_000);
    await expect(lease.write("second")).rejects.toThrow("refused");
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 10_001);
    expect(adapter.clear).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(adapter.clear.mock.calls).toEqual([[1]]);
  });

  it("expires a successful copy when a newer overlapping attempt is rejected before the first acknowledges", async () => {
    vi.useFakeTimers();
    const board = createDummyNativeClipboard();
    const first = deferred<number>();
    const second = deferred<number>();
    const adapter = {
      write: vi.fn().mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);

    const firstWrite = lease.write("dummy-a");
    const secondWrite = lease.write("dummy-b");
    second.reject(new Error("refused"));
    await expect(secondWrite).rejects.toThrow("refused");

    const receiptA = board.acquire("dummy-a");
    first.resolve(receiptA);
    expect(await firstWrite).toBe(false);
    expect(board.currentValue()).toBe("dummy-a");

    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 1);
    expect(board.clear).not.toHaveBeenCalled();
    expect(board.currentValue()).toBe("dummy-a");
    await vi.advanceTimersByTimeAsync(1);
    expect(board.clearCalls).toEqual([receiptA]);
    expect(board.currentValue()).toBeNull();
  });

  it("expires an earlier acknowledged copy without deadline extension when a newer overlapping attempt later rejects", async () => {
    vi.useFakeTimers();
    const board = createDummyNativeClipboard();
    const first = deferred<number>();
    const second = deferred<number>();
    const adapter = {
      write: vi.fn().mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);

    const firstWrite = lease.write("dummy-a");
    const secondWrite = lease.write("dummy-b");

    const receiptA = board.acquire("dummy-a");
    first.resolve(receiptA);
    expect(await firstWrite).toBe(false);

    await vi.advanceTimersByTimeAsync(10_000);
    second.reject(new Error("refused"));
    await expect(secondWrite).rejects.toThrow("refused");

    // Exact lifetime from A's ack (no deadline extension from B's later rejection).
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 10_001);
    expect(board.clear).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(board.clearCalls).toEqual([receiptA]);
    expect(board.currentValue()).toBeNull();
  });

  it("expires both receipts at their exact deadlines when acknowledgements arrive reversed, without clearing newer native owner", async () => {
    vi.useFakeTimers();
    const board = createDummyNativeClipboard();
    const first = deferred<number>();
    const second = deferred<number>();
    const adapter = {
      write: vi.fn().mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);

    const firstWrite = lease.write("dummy-a");
    const secondWrite = lease.write("dummy-b");

    // Native side commits B first (receipt 1), then A second (receipt 2).
    const receiptB = board.acquire("dummy-b", 1);
    second.resolve(receiptB);
    expect(await secondWrite).toBe(true);

    await vi.advanceTimersByTimeAsync(5_000);
    const receiptA = board.acquire("dummy-a", 2);
    first.resolve(receiptA);
    // UI credit stays false for the superseded JS request, while A owns the native clipboard.
    expect(await firstWrite).toBe(false);
    expect(board.currentValue()).toBe("dummy-a");

    // At B's deadline (55_000ms later), conditional clear(1) fires but native equality preserves A.
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 5_000);
    expect(board.clearCalls).toEqual([receiptB]);
    expect(board.currentValue()).toBe("dummy-a");

    // At A's exact deadline (5_000ms later), conditional clear(2) clears A.
    await vi.advanceTimersByTimeAsync(4_999);
    expect(board.currentValue()).toBe("dummy-a");
    await vi.advanceTimersByTimeAsync(1);
    expect(board.clearCalls).toEqual([receiptB, receiptA]);
    expect(board.currentValue()).toBeNull();
  });

  it("treats native receipts as opaque across decreasing rollover values (0xffffffff -> 1)", async () => {
    vi.useFakeTimers();
    const board = createDummyNativeClipboard();
    const adapter = {
      write: vi.fn()
        .mockImplementationOnce(async (value: string) => board.acquire(value, 0xffffffff))
        .mockImplementationOnce(async (value: string) => board.acquire(value, 1)),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);

    expect(await lease.write("before-wrap")).toBe(true);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(await lease.write("after-wrap")).toBe(true);
    expect(board.currentValue()).toBe("after-wrap");

    // At first receipt's deadline (50_000ms later), conditional clear(0xffffffff) must NOT clear receipt 1.
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 10_000);
    expect(board.clearCalls).toEqual([0xffffffff]);
    expect(board.currentValue()).toBe("after-wrap");

    // At rolled-over receipt 1's exact deadline (10_000ms later), clear(1) clears it.
    await vi.advanceTimersByTimeAsync(9_999);
    expect(board.currentValue()).toBe("after-wrap");
    await vi.advanceTimersByTimeAsync(1);
    expect(board.clearCalls).toEqual([0xffffffff, 1]);
    expect(board.currentValue()).toBeNull();
  });

  it("preserves an unrelated external clipboard overwrite when the native token no longer owns the board", async () => {
    vi.useFakeTimers();
    const board = createDummyNativeClipboard();
    const adapter = {
      write: vi.fn(async (value: string) => board.acquire(value)),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);

    const receipt = await lease.write("dummy-secret");
    expect(receipt).toBe(true);
    board.externalOverwrite("unrelated-user-copy");

    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS);
    expect(board.clearCalls).toEqual([1]);
    expect(board.currentValue()).toBe("unrelated-user-copy");
  });

  it("expires after elapsed lifetime even when the system clock moves backward during a pending lease", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-10-18T12:00:00Z"));
    const board = createDummyNativeClipboard();
    const adapter = {
      write: vi.fn(async (value: string) => board.acquire(value)),
      clear: board.clear,
    };
    const lease = secretClipboardLease(adapter);

    expect(await lease.write("private-secret")).toBe(true);
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS / 2);

    // Roll system wall clock backward by 1 hour while the lease is pending.
    vi.setSystemTime(new Date("2026-10-18T11:00:00Z"));

    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS / 2 - 1);
    expect(board.clear).not.toHaveBeenCalled();
    expect(board.currentValue()).toBe("private-secret");

    await vi.advanceTimersByTimeAsync(1);
    expect(board.clearCalls).toEqual([1]);
    expect(board.currentValue()).toBeNull();
  });

  it("retries clearing an expired secret and notifies the user if retries are exhausted while still owned", async () => {
    vi.useFakeTimers();
    const onClearFailed = vi.fn();
    const clear = vi.fn(async () => {
      throw new Error("clipboard busy");
    });
    const lease = secretClipboardLease({
      write: vi.fn(async () => 42),
      clear,
      onClearFailed,
    });

    expect(await lease.write("top-secret")).toBe(true);
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS);
    expect(clear).toHaveBeenCalledTimes(1);
    expect(onClearFailed).not.toHaveBeenCalled();

    // Advance through limited retries; user is notified once retries exhaust.
    await vi.advanceTimersByTimeAsync(30_000);
    expect(clear.mock.calls.length).toBeGreaterThan(1);
    expect(clear.mock.calls.length).toBeLessThanOrEqual(4);
    expect(onClearFailed).toHaveBeenCalledOnce();
  });

  it("stops retrying and does not notify when a newer copy supersedes a failed clear", async () => {
    vi.useFakeTimers();
    const onClearFailed = vi.fn();
    const clear = vi.fn(async (copy: number) => {
      if (copy === 1) throw new Error("clipboard busy");
    });
    let nextCopy = 0;
    const lease = secretClipboardLease({
      write: vi.fn(async () => ++nextCopy),
      clear,
      onClearFailed,
    });

    expect(await lease.write("first")).toBe(true);
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS);
    expect(clear).toHaveBeenCalledTimes(1);

    // A newer copy takes ownership before retries exhaust.
    expect(await lease.write("second")).toBe(true);
    await vi.advanceTimersByTimeAsync(10_000);
    expect(clear.mock.calls.filter(([c]) => c === 1)).toHaveLength(1);
    expect(onClearFailed).not.toHaveBeenCalled();
  });

  it("retries and reports clear failure for the highest native copy even when answers arrive in reverse order (newer request owns higher copy)", async () => {
    vi.useFakeTimers();
    const first = deferred<number>();
    const onClearFailed = vi.fn();
    const clear = vi.fn(async (copy: number) => {
      if (copy === 2) throw new Error("clear failed for 2");
    });
    const adapter = {
      write: vi.fn().mockReturnValueOnce(first.promise).mockResolvedValueOnce(2),
      clear,
      onClearFailed,
    };
    const lease = secretClipboardLease(adapter);
    const p1 = lease.write("first");
    expect(await lease.write("second")).toBe(true);
    // Older request resolves late with lower native copy 1.
    first.resolve(1);
    expect(await p1).toBe(false);

    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS + 10_000);
    // Copy 2 is the highest native copy, so it must retry and report failure.
    expect(clear.mock.calls.filter(([c]) => c === 2)).toHaveLength(4);
    expect(onClearFailed).toHaveBeenCalledTimes(1);
  });

  it("retries and reports clear failure for the highest native copy when an older request reaches the clipboard last", async () => {
    vi.useFakeTimers();
    const first = deferred<number>();
    const onClearFailed = vi.fn();
    const clear = vi.fn(async (copy: number) => {
      if (copy === 2) throw new Error("clear failed for older-but-last 2");
    });
    const adapter = {
      write: vi.fn().mockReturnValueOnce(first.promise).mockResolvedValueOnce(1),
      clear,
      onClearFailed,
    };
    const lease = secretClipboardLease(adapter);
    const p1 = lease.write("first");
    expect(await lease.write("second")).toBe(true);
    // Older request actually reached the native clipboard last, receiving higher copy 2.
    first.resolve(2);
    expect(await p1).toBe(false);

    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS + 10_000);
    // Copy 2 holds the clipboard, so it must retry and report failure.
    expect(clear.mock.calls.filter(([c]) => c === 2)).toHaveLength(4);
    expect(onClearFailed).toHaveBeenCalledTimes(1);
  });
});

describe("secret clipboard commands", () => {
  afterEach(() => {
    isTauriRuntime.mockReturnValue(false);
    invoke.mockReset();
  });

  it("writes and clears through the host commands in the desktop shell", async () => {
    isTauriRuntime.mockReturnValue(true);
    invoke.mockResolvedValueOnce(7).mockResolvedValueOnce(undefined);
    await expect(writeSecretClipboardText("private")).resolves.toBe(7);
    await clearSecretClipboardText(7);
    expect(invoke.mock.calls).toEqual([
      ["write_secret_text", { text: "private" }],
      ["clear_secret_text", { copy: 7 }],
    ]);
  });

  it("refuses to write and skips clearing outside the desktop shell", async () => {
    await expect(writeSecretClipboardText("private")).rejects.toThrow("Secret clipboard is unavailable");
    await expect(clearSecretClipboardText(1)).resolves.toBeUndefined();
    expect(invoke).not.toHaveBeenCalled();
  });
});
