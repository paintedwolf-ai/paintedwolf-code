import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { resetSharedResizeObserverForTests } from "../../layout/shared-resize-observer.ts";
import { MessageActions, buildUserMessageActions } from "./MessageActions.tsx";
import type { ViewPlace } from "./view-places.ts";

const config: ViewPlace = {
  icon: "file", name: "config.go", detail: "internal/config", tip: "internal/config/config.go",
  target: { rootId: "a", path: "internal/config/config.go", entryKind: "file", startLine: 8, endLine: 10 },
};
const main: ViewPlace = {
  icon: "diff", name: "main.go", detail: "cmd, diff", tip: "cmd/main.go, diff",
  target: { rootId: "a", path: "cmd/main.go", entryKind: "file" },
};
const search: ViewPlace = { icon: "search", name: "“Load”", detail: "Search", tip: "“Load”, search" };

function show(places: ViewPlace[]) {
  const onOpen = vi.fn();
  render(() => <MessageActions actions={buildUserMessageActions({ onCopy: () => {} })} view={{ places, onOpen }} />);
  return onOpen;
}

afterEach(() => {
  cleanup();
  resetSharedResizeObserverForTests();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("the view in the message bar", () => {
  it("opens the only place directly", () => {
    const onOpen = show([config]);
    fireEvent.click(screen.getByTestId("message-view"));
    expect(onOpen).toHaveBeenCalledWith(config.target);
    expect(screen.queryByRole("menu")).toBeNull();
  });

  it("states a place that names no file without offering to open it", () => {
    const onOpen = show([search]);
    const view = screen.getByTestId("message-view");
    expect(view.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(view);
    expect(onOpen).not.toHaveBeenCalled();
  });

  it("lists several places and holds the bar while the list is open", async () => {
    const onOpen = show([config, main, search]);
    const view = screen.getByTestId("message-view");
    const bar = screen.getByTestId("message-actions");
    fireEvent.click(view);
    const rows = await screen.findAllByRole("menuitem");
    expect(rows.map((row) => (row as HTMLButtonElement).disabled)).toEqual([false, false, true]);
    expect(view.getAttribute("aria-expanded")).toBe("true");
    expect(bar.hasAttribute("data-list-open")).toBe(true);
    expect(onOpen).not.toHaveBeenCalled();

    fireEvent.click(rows[1]!);
    expect(onOpen).toHaveBeenCalledWith(main.target);
    await waitFor(() => expect(screen.queryByRole("menu")).toBeNull());
    expect(bar.hasAttribute("data-list-open")).toBe(false);
  });

  it("closes the list when the view is pressed again", async () => {
    show([config, main]);
    const view = screen.getByTestId("message-view");
    fireEvent.click(view);
    await screen.findByRole("menu");
    fireEvent.click(view);
    await waitFor(() => expect(view.getAttribute("aria-expanded")).toBe("false"));
  });

  it("joins the bar's arrow-key order ahead of the actions", async () => {
    show([config]);
    const view = screen.getByTestId("message-view");
    expect(view.tabIndex).toBe(0);
    view.focus();
    fireEvent.keyDown(view, { key: "ArrowRight" });
    await waitFor(() => expect(document.activeElement).toBe(screen.getByTestId("bubble-copy")));
    expect(view.tabIndex).toBe(-1);
  });

  it("adds nothing for an empty view", () => {
    show([]);
    expect(screen.queryByTestId("message-view")).toBeNull();
    expect(screen.getByTestId("bubble-copy").tabIndex).toBe(0);
  });

  it("cuts a name to the width its box is given", async () => {
    let resize: ResizeObserverCallback = () => {};
    vi.stubGlobal("ResizeObserver", class {
      constructor(callback: ResizeObserverCallback) { resize = callback; }
      observe() {}
      unobserve() {}
      disconnect() {}
    });
    vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue(
      { measureText: (text: string) => ({ width: text.length * 6 }) } as unknown as CanvasRenderingContext2D,
    );
    const name = "settings-controller.test.tsx";
    show([{ ...config, name }]);
    const box = screen.getByTestId("message-view").querySelector<HTMLElement>("[data-name]")!;
    const give = (width: number) => resize([{ target: box, contentRect: { width, height: 16 } } as unknown as ResizeObserverEntry], {} as ResizeObserver);
    give(16 * 6);
    await waitFor(() => expect(box.textContent).toBe("setting…test.tsx"));
    give(16 * 6 - 0.8);
    await waitFor(() => expect(box.textContent).toBe("settin…test.tsx"));
    give(name.length * 6);
    await waitFor(() => expect(box.textContent).toBe(name));
  });
});
