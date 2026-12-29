// @vitest-environment jsdom
import { createRoot } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { createFilesTreeKeyboard } from "./files-tree-keyboard.ts";

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("files-tree-keyboard Left Arrow lookup errors", () => {
  it("ignores a stale Left Arrow lookup failure while reporting an active failure", async () => {
    let navGen = 0;
    const live = true;
    const reportTreeError = vi.fn();
    const staleLocate = deferred<number>();
    const activeLocate = deferred<number>();
    const locate = vi
      .fn()
      .mockReturnValueOnce(staleLocate.promise)
      .mockReturnValueOnce(activeLocate.promise);
    const view = { locate } as never;

    const nav = document.createElement("div");
    const row = document.createElement("button");
    row.className = "den-files-tree__label";
    row.dataset.root = "r1";
    row.dataset.path = "src/app.ts";
    nav.append(row);

    let keyboard!: ReturnType<typeof createFilesTreeKeyboard>;
    const dispose = createRoot((stop) => {
      keyboard = createFilesTreeKeyboard({
        navElement: () => nav,
        roots: () => [],
        surfaceLive: () => live,
        displayModel: () =>
          ({
            firstEntryIndex: () => 0,
            lastEntryIndex: () => 0,
            displayIndex: (i: number) => i,
          }) as never,
        sourceView: () => view,
        virtualViewportHeight: () => 400,
        advanceNavigation: () => ++navGen,
        navigationGeneration: () => navGen,
        cancelTreeReveal: vi.fn(),
        cancelScrollbarNavigation: vi.fn(),
        setNavigatingViewport: vi.fn(),
        cancelRebase: vi.fn(),
        clearViewport: vi.fn(),
        scrollToDisplayIndex: vi.fn(() => true),
        reportTreeError,
        openRowMenuAt: vi.fn(),
      });
      return stop;
    });

    try {
      // 1. Trigger Left Arrow, then advance navigation so the lookup becomes stale before failing.
      keyboard.onKeyDown({
        key: "ArrowLeft",
        target: row,
        preventDefault: vi.fn(),
      } as unknown as KeyboardEvent);
      expect(locate).toHaveBeenCalledTimes(1);

      navGen += 1;
      staleLocate.reject(new Error("stale locate failed"));
      await Promise.resolve();
      await Promise.resolve();
      expect(reportTreeError).not.toHaveBeenCalled();

      // 2. Active Left Arrow lookup failure IS reported.
      keyboard.onKeyDown({
        key: "ArrowLeft",
        target: row,
        preventDefault: vi.fn(),
      } as unknown as KeyboardEvent);
      expect(locate).toHaveBeenCalledTimes(2);

      const activeErr = new Error("active locate failed");
      activeLocate.reject(activeErr);
      await Promise.resolve();
      await Promise.resolve();
      expect(reportTreeError).toHaveBeenCalledExactlyOnceWith(activeErr);
    } finally {
      dispose();
    }
  });
});
