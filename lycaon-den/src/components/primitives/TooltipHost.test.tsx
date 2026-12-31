import { assertNamedControl } from "../../test/controls.ts";
import { cleanup, fireEvent, render, screen } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { TooltipHost } from "./TooltipHost.tsx";

describe("TooltipHost", () => {
  beforeEach(() => vi.useFakeTimers());

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it("portals delegated data-tip labels onto the shared anchored layer", async () => {
    render(() => (
      <>
        <button
          type="button"
          data-testid="reject"
          data-tip="Restore these lines"
          data-tip-pos="end"
        >
          Reject
        </button>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("reject"), "button");
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(349);
    expect(screen.queryByRole("tooltip")).toBeNull();
    await vi.advanceTimersByTimeAsync(1);

    const tooltip = screen.getByRole("tooltip");
    expect(tooltip.textContent).toBe("Restore these lines");
    expect(document.body.contains(tooltip)).toBe(true);
    expect(tooltip.dataset.denAnchoredSurface).toBeTruthy();
    expect(tooltip.style.zIndex).toBe("var(--den-z-anchored-surface)");
    expect(tooltip.dataset.side).toBe("right");

    fireEvent.mouseOut(button);
    flush();
    expect(screen.queryByRole("tooltip")).toBeNull();
  });

  it("uses the same layer for keyboard focus and honors below placement", async () => {
    render(() => (
      <>
        <button
          type="button"
          data-testid="files"
          data-tip="Open files"
          data-tip-pos="below"
        >
          Files
        </button>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("files"), "button");
    fireEvent.focusIn(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").dataset.side).toBe("bottom");

    fireEvent.focusOut(button);
    flush();
    expect(screen.queryByRole("tooltip")).toBeNull();
  });

  it("shows conditional tips only when their visible label is hidden or clipped", async () => {
    render(() => (
      <>
        <button
          type="button"
          data-testid="progress"
          data-tip="Progress"
          data-tip-when-clipped=".label"
        >
          <span class="label">Progress</span>
        </button>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("progress"), "button");
    const label = button.querySelector<HTMLElement>(".label")!;
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.queryByRole("tooltip")).toBeNull();

    label.style.display = "none";
    fireEvent.mouseOut(button);
    flush();
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").textContent).toBe("Progress");
  });

  it("supports clipping checks on the tooltip anchor itself", async () => {
    render(() => (
      <>
        <span data-tip="A long path" data-tip-when-clipped>
          A long path
        </span>
        <TooltipHost />
      </>
    ));

    const label = screen.getByText("A long path");
    Object.defineProperties(label, {
      clientWidth: { configurable: true, value: 40 },
      scrollWidth: { configurable: true, value: 80 },
    });
    fireEvent.mouseOver(label);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").textContent).toBe("A long path");
  });

  it("dismisses a visible tip when its anchor disappears", async () => {
    render(() => (
      <>
        <button type="button" data-testid="current" data-tip="Back to the current file">
          Current
        </button>
        <button type="button" data-testid="copy" data-tip="Copy path">
          Copy
        </button>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("current"), "button");
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").textContent).toBe(
      "Back to the current file",
    );

    fireEvent.focusIn(button);
    button.remove();
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByRole("tooltip")).toBeNull();

    fireEvent.mouseOver(assertNamedControl(screen.getByTestId("copy"), "button"));
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").textContent).toBe("Copy path");
  });

  it("drops the tip of a control whose click hides the pane it lives in", async () => {
    const [collapsed, setCollapsed] = createSignal(false);
    render(() => (
      <>
        <aside aria-hidden={collapsed() ? "true" : "false"} inert={collapsed() ? true : undefined}>
          <button
            type="button"
            data-testid="hide"
            data-tip="Hide sidebar"
            onClick={() => setCollapsed(true)}
          >
            Hide
          </button>
        </aside>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("hide"), "button");
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").textContent).toBe("Hide sidebar");

    fireEvent.click(button);
    flush();
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.queryByRole("tooltip")).toBeNull();
  });

  it("shows the tip of a disabled control, which dispatches no pointer events", async () => {
    render(() => (
      <>
        <div>
          <button type="button" disabled data-testid="land" data-tip="Needs a repository">
            Land
          </button>
        </div>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("land"), "button");
    button.getBoundingClientRect = () =>
      ({ left: 10, right: 90, top: 10, bottom: 30 }) as DOMRect;
    // The event targets the parent: a disabled control never receives one.
    fireEvent.mouseMove(button.parentElement as HTMLElement, {
      clientX: 50,
      clientY: 20,
    });
    flush();
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").textContent).toBe("Needs a repository");

    fireEvent.mouseMove(button.parentElement as HTMLElement, {
      clientX: 500,
      clientY: 500,
    });
    flush();
    expect(screen.queryByRole("tooltip")).toBeNull();
  });

  it("dismisses on press and stays suppressed while a popup trigger is expanded", async () => {
    const [expanded, setExpanded] = createSignal(false);
    render(() => (
      <>
        <button
          type="button"
          data-testid="facts"
          data-tip="Read lines 16–17"
          data-tip-pos="end"
          aria-haspopup="dialog"
          aria-expanded={expanded() ? "true" : "false"}
          onClick={() => setExpanded((prev) => !prev)}
        >
          16
        </button>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("facts"), "button");
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.queryByRole("tooltip")).not.toBeNull();

    fireEvent.pointerDown(button);
    flush();
    fireEvent.click(button);
    flush();
    expect(screen.queryByRole("tooltip")).toBeNull();

    fireEvent.mouseOut(button);
    flush();
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.queryByRole("tooltip")).toBeNull();

    fireEvent.pointerDown(button);
    flush();
    fireEvent.click(button);
    flush();
    fireEvent.mouseOut(button);
    flush();
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.queryByRole("tooltip")).not.toBeNull();
  });

  it("keeps a clipped label inside an expanded popup trigger quiet until the popup closes", async () => {
    const [expanded, setExpanded] = createSignal(true);
    render(() => (
      <>
        <button type="button" aria-haspopup="dialog" aria-expanded={expanded() ? "true" : "false"}>
          <span data-tip="feature/long-branch" data-tip-when-clipped>feature/long-branch</span>
        </button>
        <TooltipHost />
      </>
    ));

    const label = screen.getByText("feature/long-branch");
    Object.defineProperties(label, {
      clientWidth: { configurable: true, value: 40 },
      scrollWidth: { configurable: true, value: 80 },
    });
    fireEvent.mouseOver(label);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.queryByRole("tooltip")).toBeNull();

    fireEvent.mouseOut(label);
    setExpanded(false);
    flush();
    fireEvent.mouseOver(label);
    await vi.advanceTimersByTimeAsync(350);
    expect(screen.getByRole("tooltip").textContent).toBe("feature/long-branch");
  });

  it("reads the current data-tip value after the delay instead of showing stale text", async () => {
    render(() => (
      <>
        <button type="button" data-testid="dynamic" data-tip="Initial tip">
          Dynamic
        </button>
        <TooltipHost />
      </>
    ));

    const button = assertNamedControl(screen.getByTestId("dynamic"), "button");
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(200);
    button.dataset.tip = "Updated tip";
    await vi.advanceTimersByTimeAsync(150);

    expect(screen.getByRole("tooltip").textContent).toBe("Updated tip");

    fireEvent.mouseOut(button);
    flush();
    fireEvent.mouseOver(button);
    await vi.advanceTimersByTimeAsync(200);
    button.dataset.tip = "";
    await vi.advanceTimersByTimeAsync(150);
    expect(screen.queryByRole("tooltip")).toBeNull();
  });
});
