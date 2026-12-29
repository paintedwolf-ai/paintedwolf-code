// @vitest-environment jsdom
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
    let live = true;
    const reportTreeError = vi.fn();
    const staleLocate = deferred<number>();
    const activeLocate = deferred<number>();
    const locate = vi
      .fn()
      .mockReturnValueOnce(staleLocate.promise)
      .mockReturnValueOnce(activeLocate.promise);
    const view = { locate } as never;

    const keyboard = createFilesTreeKeyboard({
      listEl: () => undefined,
      sourceView: () => view,
      displayModel: () =>
        ({
          firstEntryIndex: () => 0,
          lastEntryIndex: () => 0,
          displayIndex: (i: number) => i,
          rowAt: () => undefined,
        }) as never,
      surfaceLive: () => live,
      navigationGeneration: () => navGen,
      advanceNavigation: () => ++navGen,
      ensureEntryRendered: vi.fn(async () => {}),
      focusRowAtIndex: vi.fn(),
      focusRowElement: vi.fn(),
      openRowMenuAt: vi.fn(),
      reportTreeError,
      setPendingFocusPath: vi.fn(),
    });

    const row = document.createElement("div");
    row.dataset.root = "r1";
    row.dataset.path = "src/app.ts";
    row.dataset.kind = "file";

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

    live = false;
  });
});
