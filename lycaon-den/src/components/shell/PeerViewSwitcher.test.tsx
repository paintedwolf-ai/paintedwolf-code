import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import {
  PeerViewSwitcher,
  type PeerViewSwitcherHandle,
} from "./PeerViewSwitcher.tsx";
import type { EditorWindow } from "../../platform/windows/editor-windows.ts";

const VIEWS: EditorWindow[] = [
  {
    clientId: "window:session:s1:1",
    label: "Window 1",
    slot: 1,
    nativeLabel: "session:s1:1",
    title: "First",
  },
  {
    clientId: "window:session:s1:2",
    label: "Window 2",
    slot: 2,
    nativeLabel: "session:s1:2",
    title: "Second",
  },
];

const MAIN: EditorWindow = {
  clientId: "window:main",
  label: "Main window",
  slot: 0,
  nativeLabel: "main",
  title: "First",
};

describe("PeerViewSwitcher", () => {
  let handle: PeerViewSwitcherHandle | undefined;

  beforeEach(() => {
    handle = undefined;
  });

  afterEach(() => {
    handle?.cancel();
  });

  it("focuses the selected peer and closes on blur", () => {
    const onFocus = vi.fn();
    const onClose = vi.fn();
    const onOpenChange = vi.fn();
    render(() => (
      <PeerViewSwitcher
        ref={(h) => {
          handle = h;
        }}
        views={VIEWS}
        onFocus={onFocus}
        onClose={onClose}
        onOpenChange={onOpenChange}
      />
    ));
    flush(() => handle?.open());
    expect(onOpenChange).toHaveBeenCalledWith(true);
    const dialog = screen.getByTestId("peer-view-switcher");
    expect(dialog).toBeTruthy();
    expect(screen.getAllByTestId("peer-view-switcher-row")).toHaveLength(2);

    flush(() => fireEvent.keyDown(dialog, { key: "ArrowDown" }));
    fireEvent.keyDown(dialog, { key: "Enter" });
    expect(onFocus).toHaveBeenCalledWith(VIEWS[1]);
    expect(onOpenChange).toHaveBeenCalledWith(false);

    flush(() => handle?.open());
    flush(() => fireEvent.blur(window));
    expect(screen.queryByTestId("peer-view-switcher")).toBeNull();
  });

  it("closes a peer from the row action without focusing it", () => {
    const onFocus = vi.fn();
    const onClose = vi.fn();
    render(() => (
      <PeerViewSwitcher
        ref={(h) => {
          handle = h;
        }}
        views={VIEWS}
        onFocus={onFocus}
        onClose={onClose}
      />
    ));
    flush(() => handle?.open());
    fireEvent.click(screen.getAllByTestId("peer-view-switcher-close")[0]!);
    expect(onClose).toHaveBeenCalledWith(VIEWS[0]);
    expect(onFocus).not.toHaveBeenCalled();
  });

  it("focuses the main window but never closes it", () => {
    const onFocus = vi.fn();
    const onClose = vi.fn();
    render(() => (
      <PeerViewSwitcher
        ref={(h) => {
          handle = h;
        }}
        views={[MAIN, VIEWS[1]!]}
        onFocus={onFocus}
        onClose={onClose}
      />
    ));
    flush(() => handle?.open());
    expect(screen.getAllByTestId("peer-view-switcher-row")[0]!.textContent).toContain("Main window");
    expect(screen.getAllByTestId("peer-view-switcher-close")).toHaveLength(1);
    const dialog = screen.getByTestId("peer-view-switcher");
    fireEvent.keyDown(dialog, { key: "Delete" });
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.keyDown(dialog, { key: "Enter" });
    expect(onFocus).toHaveBeenCalledWith(MAIN);
  });

  it("preserves selection by clientId when an earlier view disappears", () => {
    const third: EditorWindow = {
      clientId: "window:session:s1:3",
      label: "Window 3",
      slot: 3,
      nativeLabel: "session:s1:3",
      title: "Third",
    };
    const [views, setViews] = createSignal<readonly EditorWindow[]>([
      VIEWS[0]!,
      VIEWS[1]!,
      third,
    ]);
    const onFocus = vi.fn();

    render(() => (
      <PeerViewSwitcher
        ref={(h) => {
          handle = h;
        }}
        views={views()}
        onFocus={onFocus}
        onClose={vi.fn()}
      />
    ));

    flush(() => handle?.open());
    const dialog = screen.getByTestId("peer-view-switcher");
    flush(() => fireEvent.keyDown(dialog, { key: "ArrowDown" }));
    expect(
      screen.getAllByTestId("peer-view-switcher-row")[1]?.getAttribute("data-active"),
    ).toBe("true");

    flush(() => setViews([VIEWS[1]!, third]));
    const rows = screen.getAllByTestId("peer-view-switcher-row");
    expect(rows).toHaveLength(2);
    expect(rows[0]?.getAttribute("data-active")).toBe("true");
    expect(rows[1]?.getAttribute("data-active")).toBeNull();

    fireEvent.keyDown(dialog, { key: "Enter" });
    expect(onFocus).toHaveBeenCalledExactlyOnceWith(VIEWS[1]);
  });

  it("moves selection to the deterministic neighbor when the selected last view closes", () => {
    const [views, setViews] = createSignal<readonly EditorWindow[]>(VIEWS);
    const onFocus = vi.fn();
    const onClose = vi.fn((view: EditorWindow) => {
      setViews((prev) => prev.filter((item) => item.clientId !== view.clientId));
      return true;
    });

    render(() => (
      <PeerViewSwitcher
        ref={(h) => {
          handle = h;
        }}
        views={views()}
        onFocus={onFocus}
        onClose={onClose}
      />
    ));

    flush(() => handle?.open());
    const dialog = screen.getByTestId("peer-view-switcher");
    flush(() => fireEvent.keyDown(dialog, { key: "ArrowDown" }));
    flush(() =>
      fireEvent.click(screen.getAllByTestId("peer-view-switcher-close")[1]!),
    );
    expect(onClose).toHaveBeenCalledExactlyOnceWith(VIEWS[1]);

    const surviving = screen.getAllByTestId("peer-view-switcher-row");
    expect(surviving).toHaveLength(1);
    expect(surviving[0]?.getAttribute("data-active")).toBe("true");

    fireEvent.keyDown(dialog, { key: "Enter" });
    expect(onFocus).toHaveBeenCalledExactlyOnceWith(VIEWS[0]);
  });

  it("keeps target selected and blocks neighbor close across asynchronous refusal and live reorder", async () => {
    const [views, setViews] = createSignal<readonly EditorWindow[]>(VIEWS);
    let resolveClose!: (closed: boolean) => void;
    const onClose = vi.fn(
      () =>
        new Promise<boolean>((resolve) => {
          resolveClose = resolve;
        }),
    );

    render(() => (
      <PeerViewSwitcher
        ref={(h) => {
          handle = h;
        }}
        views={views()}
        onFocus={vi.fn()}
        onClose={onClose}
      />
    ));

    flush(() => handle?.open());
    const dialog = screen.getByTestId("peer-view-switcher");
    flush(() => fireEvent.keyDown(dialog, { key: "ArrowDown" }));

    // Trigger close on VIEWS[1] while async refusal is pending
    flush(() => fireEvent.keyDown(dialog, { key: "Delete" }));
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenLastCalledWith(VIEWS[1]);

    // Selection remains on VIEWS[1]; repeated Delete does not close neighbor VIEWS[0] or duplicate VIEWS[1]
    expect(
      screen.getAllByTestId("peer-view-switcher-row")[1]?.getAttribute("data-active"),
    ).toBe("true");
    flush(() => fireEvent.keyDown(dialog, { key: "Delete" }));
    expect(onClose).toHaveBeenCalledTimes(1);

    // Live list shrinks/reorders while refusal is still in flight
    flush(() => setViews([VIEWS[1]!]));
    expect(
      screen.getAllByTestId("peer-view-switcher-row")[0]?.getAttribute("data-active"),
    ).toBe("true");

    // Asynchronous refusal settles; target remains selected and switcher stays open
    resolveClose(false);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(handle?.isOpen()).toBe(true);
    expect(
      screen.getAllByTestId("peer-view-switcher-row")[0]?.getAttribute("data-active"),
    ).toBe("true");

    // Retry Delete after refusal settles dispatches against VIEWS[1] again
    flush(() => fireEvent.keyDown(dialog, { key: "Delete" }));
    expect(onClose).toHaveBeenCalledTimes(2);
    expect(onClose).toHaveBeenLastCalledWith(VIEWS[1]);
    resolveClose(false);
    await new Promise((resolve) => setTimeout(resolve, 0));
  });

  it("closes cleanly and releases focus capture when the live list becomes empty", async () => {
    const [views, setViews] = createSignal<readonly EditorWindow[]>([VIEWS[0]!]);
    const onOpenChange = vi.fn();

    render(() => (
      <>
        <button type="button" data-testid="outside-control">
          Outside
        </button>
        <PeerViewSwitcher
          ref={(h) => {
            handle = h;
          }}
          views={views()}
          onFocus={vi.fn()}
          onClose={vi.fn()}
          onOpenChange={onOpenChange}
        />
      </>
    ));

    flush(() => handle?.open());
    expect(handle?.isOpen()).toBe(true);
    expect(onOpenChange).toHaveBeenCalledWith(true);

    flush(() => setViews([]));
    expect(screen.queryByTestId("peer-view-switcher")).toBeNull();
    expect(handle?.isOpen()).toBe(false);
    expect(onOpenChange).toHaveBeenCalledWith(false);

    // Focus capture is released and outside controls remain focusable
    const outside = screen.getByTestId("outside-control");
    outside.focus();
    await Promise.resolve();
    expect(document.activeElement).toBe(outside);

    // Re-populating views does not reopen a closed switcher
    flush(() => setViews([VIEWS[0]!]));
    expect(screen.queryByTestId("peer-view-switcher")).toBeNull();
    expect(handle?.isOpen()).toBe(false);
  });
});
