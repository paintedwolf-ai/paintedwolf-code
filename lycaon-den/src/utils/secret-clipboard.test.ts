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

function createDummyNativeClipboard() {
  let nextReceipt = 0;
  let owner: { receipt: number; value: string } | null = null;
  let externalValue: string | null = null;
  const clearCalls: number[] = [];
  return {
    acquire(value: string): number {
      const receipt = ++nextReceipt;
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

  it("restarts the timer for a second copy and clears only that copy", async () => {
    vi.useFakeTimers();
    const adapter = { write: vi.fn().mockResolvedValueOnce(1).mockResolvedValueOnce(2), clear: vi.fn(async () => {}) };
    const lease = secretClipboardLease(adapter);
    await lease.write("first");
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS / 2);
    await lease.write("second");
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 1);
    expect(adapter.clear).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(adapter.clear.mock.calls).toEqual([[2]]);
  });

  it("ignores a late completion from an earlier copy", async () => {
    vi.useFakeTimers();
    const first = deferred<number>();
    const adapter = { write: vi.fn().mockReturnValueOnce(first.promise).mockResolvedValueOnce(2), clear: vi.fn(async () => {}) };
    const lease = secretClipboardLease(adapter);
    const old = lease.write("first");
    expect(await lease.write("second")).toBe(true);
    first.resolve(1);
    expect(await old).toBe(false);
    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS);
    expect(adapter.clear.mock.calls).toEqual([[2]]);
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

  it("expires the actual newest native receipt when acknowledgements arrive in reversed native ownership order", async () => {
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
    const receiptB = board.acquire("dummy-b");
    second.resolve(receiptB);
    expect(await secondWrite).toBe(true);

    await vi.advanceTimersByTimeAsync(5_000);
    const receiptA = board.acquire("dummy-a");
    first.resolve(receiptA);
    // UI credit stays false for the superseded JS request, while expiry tracks the actual native owner (receipt 2).
    expect(await firstWrite).toBe(false);
    expect(board.currentValue()).toBe("dummy-a");

    await vi.advanceTimersByTimeAsync(SECRET_COPY_LIFETIME_MS - 1);
    expect(board.clear).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(board.clearCalls).toEqual([receiptA]);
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
