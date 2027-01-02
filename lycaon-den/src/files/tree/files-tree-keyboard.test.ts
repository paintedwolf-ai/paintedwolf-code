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
        collapseFolder: vi.fn(),
        openRowMenuAt: vi.fn(),
        restoreWorkspace: vi.fn(),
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

it.each(["while the parent is looked up", "while the tree scrolls"])(
  "leaves focus in the field the person clicked %s", async (moment) => {
    let navGen = 0;
    const located = deferred<number>();
    let finishScroll: (() => void) | undefined;
    const scrollToDisplayIndex = vi.fn((_index: number, _align?: string, complete?: () => void) => {
      finishScroll = complete;
      return true;
    });
    const view = { locate: () => located.promise } as never;
    const nav = document.createElement("div");
    const label = (kind: "dir" | "file", path: string) => {
      const button = document.createElement("button");
      button.className = `den-files-tree__label den-files-tree__label--${kind}`;
      button.dataset.root = "r1";
      button.dataset.path = path;
      nav.append(button);
      return button;
    };
    label("dir", "src");
    const file = label("file", "src/app.ts");
    const field = document.createElement("input");
    document.body.append(nav, field);
    const parent = { kind: "entry", entry: { rootId: "r1", path: "src", isDir: true } };

    let keyboard!: ReturnType<typeof createFilesTreeKeyboard>;
    const dispose = createRoot((stop) => {
      keyboard = createFilesTreeKeyboard({
        navElement: () => nav,
        roots: () => [],
        surfaceLive: () => true,
        displayModel: () => ({
          length: 1, rowAt: () => parent, displayIndex: (i: number) => i,
          sourceIndex: (i: number) => i, indexOfEntry: () => 0,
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
        scrollToDisplayIndex,
        reportTreeError: (error) => { throw error; },
        collapseFolder: vi.fn(),
        openRowMenuAt: vi.fn(),
        restoreWorkspace: vi.fn(),
      });
      return stop;
    });
    const settle = () => new Promise<void>((resolve) => { setTimeout(resolve); });

    try {
      file.focus();
      keyboard.onKeyDown({ key: "ArrowLeft", target: file, preventDefault: vi.fn() } as unknown as KeyboardEvent);
      if (moment === "while the parent is looked up") {
        field.focus();
        located.resolve(0);
        await settle();
        expect(scrollToDisplayIndex).not.toHaveBeenCalled();
      } else {
        located.resolve(0);
        await vi.waitFor(() => expect(finishScroll).toBeTypeOf("function"));
        field.focus();
        finishScroll!();
        await settle();
      }
      expect(document.activeElement).toBe(field);
    } finally {
      dispose();
      nav.remove();
      field.remove();
    }
  });
