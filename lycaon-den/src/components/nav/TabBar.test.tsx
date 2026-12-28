import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createEffect, createSignal, flush, getOwner } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { TabBar } from "./TabBar.tsx";
import { nextOpen } from "../chatview/tabs.ts";
import {
  requestedFirstTimeTips,
  resetFirstTimeTipRequestsForTests,
} from "../../first-time-tips/first-time-tips-service.ts";
import { resetFirstTimeTipsPrefsForTests } from "../../settings/system/first-time-tips-prefs.ts";

const startDragging = vi.fn().mockResolvedValue(undefined);

vi.mock("../../platform/runtime.ts", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../platform/runtime.ts")>()),
  usesCustomWindowChrome: () => true,
}));
vi.mock("@tauri-apps/api/window", () => ({
  getCurrentWindow: () => ({ startDragging }),
}));

function dragRail(rail: HTMLElement, dy: number, options?: { cancel?: boolean }) {
  rail.dispatchEvent(
    new MouseEvent("pointerdown", { button: 0, clientX: 80, clientY: 10, bubbles: true }),
  );
  if (options?.cancel) {
    window.dispatchEvent(new MouseEvent("pointercancel"));
  }
  if (dy !== 0) {
    window.dispatchEvent(new MouseEvent("pointermove", { clientX: 80, clientY: 10 + dy }));
  }
  window.dispatchEvent(new MouseEvent("pointerup", {}));
}

function pointerClick(element: HTMLElement) {
  fireEvent.click(element, { detail: 1 });
  flush();
}

function keyboardActivate(element: HTMLElement) {
  fireEvent.click(element, { detail: 0 });
  flush();
}

function stubResizeObserver() {
  class WorkingResizeObserver {
    constructor(_callback: ResizeObserverCallback) {}
    observe() {}
    disconnect() {}
  }
  vi.stubGlobal("ResizeObserver", WorkingResizeObserver);
}

/** The mounted panel reports `panelHeight`; the clip reports it once open. */
function mockOpenPanelHeight(panelHeight: number): HTMLElement {
  const rect = (height: number): DOMRect => ({
    x: 0,
    y: 0,
    top: 0,
    right: 100,
    bottom: height,
    left: 0,
    width: 100,
    height,
    toJSON: () => ({}),
  });
  const clip = screen.getByTestId("tabs-clip") as HTMLElement;
  const panel = screen.getByTestId("tabs-panel") as HTMLElement;
  vi.spyOn(clip, "getBoundingClientRect").mockImplementation(() =>
    rect(clip.style.height === "0px" ? 0 : panelHeight),
  );
  vi.spyOn(panel, "getBoundingClientRect").mockImplementation(() => rect(panelHeight));
  return clip;
}

describe("tabs helpers", () => {
  it("nextOpen toggles the clicked tab and switches between tabs", () => {
    expect(nextOpen(null, "progress")).toBe("progress");
    expect(nextOpen("progress", "progress")).toBeNull();
    expect(nextOpen("progress", "git")).toBe("git");
  });
});

function click(element: HTMLElement) {
  fireEvent.click(element);
  flush();
}

const tabs = [
  {
    id: "progress" as const,
    label: "Progress",
    panel: () => <div data-testid="p-progress">progress body</div>,
  },
  {
    id: "git" as const,
    label: "Git",
    panel: () => <div data-testid="p-git">git body</div>,
  },
];

beforeEach(() => {
  startDragging.mockReset();
  startDragging.mockResolvedValue(undefined);
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  resetFirstTimeTipRequestsForTests();
  resetFirstTimeTipsPrefsForTests(undefined, false);
});

describe("TabBar", () => {
  it("mounts panel components under a Solid owner", () => {
    let panelOwner: ReturnType<typeof getOwner> = null;
    const OwnedPanel = () => {
      panelOwner = getOwner();
      return <div>panel</div>;
    };
    render(() => (
      <TabBar
        open="progress"
        onOpenChange={() => {}}
        tabs={[{ id: "progress", label: "Progress", panel: OwnedPanel }]}
      />
    ));
    expect(panelOwner).toBeTruthy();
  });

  it("requests its first-time tip when rendered and opens the anchored panel on click", () => {
    resetFirstTimeTipsPrefsForTests({ enabled: true, dismissed: [] });
    render(() => (
      <TabBar
        tabs={[
          {
            id: "workflows",
            label: "Workflows",
            firstTimeTip: "workflows",
            panel: () => <div>Workflow panel</div>,
          },
        ]}
      />
    ));
    const workflows = screen.getByTestId("tab-workflows");
    expect(workflows.getAttribute("data-first-time-tip-anchor")).toBe("workflows");
    expect(requestedFirstTimeTips()).toEqual(["workflows"]);

    click(workflows);
    expect(screen.getByTestId("tabs-panel")).toBeTruthy();
  });

  it("renders chips collapsed with no panel until a tab is opened", () => {
    render(() => <TabBar tabs={tabs} />);
    const rail = screen.getByTestId("tabs").querySelector(".tabs__rail");
    expect(rail?.classList.contains("tabs__rail--compact")).toBe(true);
    expect(screen.getByTestId("tab-progress")).toBeTruthy();
    expect(screen.getByTestId("tab-git")).toBeTruthy();
    expect(screen.queryByTestId("tabs-panel")).toBeNull();
    expect(
      screen.getByTestId("tab-progress").getAttribute("aria-expanded"),
    ).toBe("false");
  });

  it("ends the rail in the window controls, outside the side slots and above the dock", () => {
    render(() => (
      <TabBar
        tabs={tabs}
        leading={<span data-testid="lead" />}
        trailing={<span data-testid="trail" />}
        dock={<span data-testid="dock-row" />}
        windowControlsStart={<span data-testid="controls-start" />}
        windowControlsEnd={<span data-testid="controls-end" />}
      />
    ));
    const rail = screen.getByTestId("tabs").querySelector(".tabs__rail");
    expect(rail?.firstElementChild).toBe(screen.getByTestId("controls-start"));
    expect(rail?.lastElementChild).toBe(screen.getByTestId("controls-end"));
    expect(rail?.contains(screen.getByTestId("dock-row"))).toBe(false);
  });

  it("offers a tab label tooltip only for an icon chip whose label can disappear", () => {
    render(() => (
      <TabBar
        tabs={[
          { id: "progress", label: "Progress", panel: () => <div /> },
          {
            id: "git",
            label: "Git",
            icon: <span aria-hidden="true">G</span>,
            panel: () => <div />,
          },
        ]}
      />
    ));

    expect(screen.getByTestId("tab-progress").hasAttribute("data-tip")).toBe(false);
    expect(screen.getByTestId("tab-git").getAttribute("data-tip")).toBe("Git");
    expect(screen.getByTestId("tab-git").getAttribute("data-tip-when-clipped")).toBe(
      ".tabs__chip-label",
    );
  });

  it("uses compact rail labels until a tab opens, then shows full chrome", () => {
    vi.useFakeTimers();
    render(() => <TabBar tabs={tabs} />);
    const rail = () =>
      screen.getByTestId("tabs").querySelector(".tabs__rail") as HTMLElement;
    expect(rail().classList.contains("tabs__rail--compact")).toBe(true);
    click(screen.getByTestId("tab-git"));
    expect(rail().classList.contains("tabs__rail--compact")).toBe(false);
    click(screen.getByTestId("tab-git"));
    vi.advanceTimersByTime(200);
    flush();
    expect(rail().classList.contains("tabs__rail--compact")).toBe(true);
  });

  it("renders leading and trailing chrome without tab chips", () => {
    render(() => (
      <TabBar
        tabs={[]}
        leading={<button type="button" data-testid="expand-btn" />}
        trailing={<button type="button" data-testid="trailing-btn" />}
      />
    ));
    expect(screen.getByTestId("tabs")).toBeTruthy();
    expect(screen.getByTestId("expand-btn")).toBeTruthy();
    expect(screen.getByTestId("trailing-btn")).toBeTruthy();
    expect(screen.queryByTestId("tabs-panel")).toBeNull();
  });

  it("keeps sidebar expand separate from the chip rail", () => {
    render(() => (
      <TabBar
        tabs={tabs}
        leading={<button type="button" data-testid="expand-btn" />}
      />
    ));
    expect(
      screen.getByTestId("tabs").querySelector(".tabs__rail-leading"),
    ).toBeTruthy();
    click(screen.getByTestId("tab-progress"));
    expect(
      screen.getByTestId("tabs").querySelector(".tabs__rail-leading"),
    ).toBeTruthy();
    const progress = screen.getByTestId("tab-progress");
    expect(screen.getByTestId("expand-btn")).toBeTruthy();
    expect(progress.getAttribute("aria-expanded")).toBe("true");
    expect(
      screen.getByTestId("tabs-panel").closest(".tabs__strip"),
    ).toBeTruthy();
    expect(
      screen.getByTestId("tabs-panel").closest(".tabs__rail-leading"),
    ).toBeNull();
  });

  it("keeps trailing controls separate and the fade on the overlay wash", () => {
    render(() => (
      <TabBar
        tabs={tabs}
        trailing={<button type="button" data-testid="trailing-btn" />}
      />
    ));
    expect(
      screen.getByTestId("tabs").querySelector(".tabs__rail-trailing"),
    ).toBeTruthy();
    expect(screen.getByTestId("trailing-btn")).toBeTruthy();
    expect(
      screen.getByTestId("trailing-btn").closest(".tabs__rail-trailing"),
    ).toBeTruthy();
    click(screen.getByTestId("tab-git"));
    const fade = screen.getByTestId("tabs").querySelector(".tabs__panel-fade");
    expect(fade?.parentElement?.classList.contains("tabs__panel-wash")).toBe(true);
    expect(fade?.closest(".tabs__panel-shell")).toBeNull();
  });

  it("measures the first open after two layout frames", () => {
    const frames: FrameRequestCallback[] = [];
    vi.spyOn(globalThis, "requestAnimationFrame").mockImplementation((cb) => {
      frames.push(cb);
      return frames.length;
    });
    render(() => <TabBar tabs={tabs} />);
    click(screen.getByTestId("tab-git"));
    const clip = screen.getByTestId("tabs-clip") as HTMLElement;
    expect(clip.style.height).toBe("0px");
    expect(frames.length).toBe(1);
    frames.shift()!(0);
    flush();
    expect(clip.style.height).toBe("0px");
    expect(frames.length).toBe(1);
    frames.shift()!(0);
    flush();
    expect(clip.style.height === "auto" || clip.style.height.endsWith("px")).toBe(
      true,
    );
    vi.restoreAllMocks();
  });

  it("clicking a tab slides its panel down", () => {
    render(() => <TabBar tabs={tabs} />);
    click(screen.getByTestId("tab-git"));
    const panel = screen.getByTestId("tabs-panel");
    expect(panel.dataset.tab).toBe("git");
    expect(
      screen.getByTestId("tab-git").getAttribute("aria-expanded"),
    ).toBe("true");
  });

  it("clicking the open tab again slides the panel back up", () => {
    vi.useFakeTimers();
    render(() => <TabBar tabs={tabs} />);
    click(screen.getByTestId("tab-progress"));
    click(screen.getByTestId("tab-progress"));
    // Selection clears before the closing slide.
    expect(
      screen.getByTestId("tab-progress").getAttribute("aria-expanded"),
    ).toBe("false");
    expect(
      screen.getByTestId("tabs").querySelector(".tabs__rail")?.classList.contains(
        "tabs__rail--compact",
      ),
    ).toBe(false);
    vi.advanceTimersByTime(200);
    flush();
    expect(screen.queryByTestId("tabs-panel")).toBeNull();
  });

  it("clicking a different tab swaps the panel after the slide", () => {
    vi.useFakeTimers();
    render(() => <TabBar tabs={tabs} />);
    click(screen.getByTestId("tab-progress"));
    expect(screen.getByTestId("tabs-panel").dataset.tab).toBe("progress");
    click(screen.getByTestId("tab-git"));
    // Selection updates before content swaps.
    expect(
      screen.getByTestId("tab-progress").getAttribute("aria-expanded"),
    ).toBe("false");
    expect(
      screen.getByTestId("tab-git").getAttribute("aria-expanded"),
    ).toBe("true");
    vi.runAllTimers();
    flush();
    expect(screen.getByTestId("tabs-panel").dataset.tab).toBe("git");
  });

  it("is controllable via open / onOpenChange", () => {
    const onOpenChange = vi.fn();
    render(() => (
      <TabBar tabs={tabs} open="git" onOpenChange={onOpenChange} />
    ));
    expect(screen.getByTestId("tabs-panel").dataset.tab).toBe("git");
    click(screen.getByTestId("tab-git"));
    expect(onOpenChange).toHaveBeenCalledWith(null);
  });

  it("opens an empty tab's panel fully", () => {
    render(() => (
      <TabBar
        tabs={[
          {
            id: "progress",
            label: "Progress",
            empty: true,
            panel: () => <div data-testid="p-progress">nothing yet</div>,
          },
          { id: "git", label: "Git", panel: () => <div data-testid="p-git" /> },
        ]}
      />
    ));
    const chip = screen.getByTestId("tab-progress");
    expect(chip.hasAttribute("disabled")).toBe(false);
    expect(chip.classList.contains("tabs__chip--empty")).toBe(true);
    click(chip);
    expect(chip.classList.contains("tabs__chip--empty")).toBe(false);
    expect(chip.getAttribute("aria-expanded")).toBe("true");
    const panel = screen.getByTestId("tabs-panel");
    expect(panel.dataset.tab).toBe("progress");
    expect(panel.textContent).toContain("nothing yet");
  });

  it("closes the open panel by clicking the active tab again", () => {
    vi.useFakeTimers();
    render(() => <TabBar tabs={tabs} />);
    click(screen.getByTestId("tab-progress"));
    expect(screen.getByTestId("tabs-panel")).toBeTruthy();
    click(screen.getByTestId("tab-progress"));
    expect(
      screen.getByTestId("tab-progress").getAttribute("aria-expanded"),
    ).toBe("false");
    vi.advanceTimersByTime(200);
    flush();
    expect(screen.queryByTestId("tabs-panel")).toBeNull();
  });

  it("keeps an open tab open when it empties", () => {
    vi.useFakeTimers();
    const [empty, setEmpty] = createSignal(false);
    render(() => (
      <TabBar
        open="git"
        onOpenChange={() => {}}
        tabs={[
          { id: "progress", label: "Progress", panel: () => <div /> },
          {
            id: "git",
            label: "Git",
            empty: empty(),
            panel: () => <div data-testid="p-git">git body</div>,
          },
        ]}
      />
    ));
    const chip = () => screen.getByTestId("tab-git");
    expect(screen.getByTestId("tabs-panel").dataset.tab).toBe("git");
    expect(chip().getAttribute("aria-expanded")).toBe("true");

    setEmpty(true);
    flush();
    expect(chip().getAttribute("aria-expanded")).toBe("true");
    expect(chip().classList.contains("tabs__chip--empty")).toBe(false);
    vi.runAllTimers();
    flush();
    expect(screen.getByTestId("tabs-panel").dataset.tab).toBe("git");

    setEmpty(false);
    flush();
    vi.runAllTimers();
    flush();
    expect(screen.getByTestId("tabs-panel").dataset.tab).toBe("git");
  });

  it("keeps the open panel mounted when tab specs are replaced", () => {
    let mounts = 0;
    const GitPanel = () => {
      createEffect(() => undefined, () => {
        mounts += 1;
      });
      return <div data-testid="p-git">git body</div>;
    };
    const [badge, setBadge] = createSignal("7");
    render(() => (
      <TabBar
        open="git"
        onOpenChange={() => {}}
        tabs={[
          {
            id: "git",
            label: "Git",
            badge: badge(),
            empty: badge() === "0",
            panel: () => <GitPanel />,
          },
        ]}
      />
    ));
    expect(screen.getByTestId("p-git")).toBeTruthy();
    expect(mounts).toBe(1);
    setBadge("8");
    flush();
    setBadge("0");
    flush();
    setBadge("8");
    flush();
    expect(screen.getByTestId("p-git")).toBeTruthy();
    expect(mounts).toBe(1);
  });

  it("keeps chip DOM nodes across badge and empty pulses", () => {
    const [badge, setBadge] = createSignal<string | undefined>("1");
    const [empty, setEmpty] = createSignal(false);
    const [active, setActive] = createSignal(false);
    render(() => (
      <TabBar
        tabs={[
          {
            id: "progress",
            label: "Progress",
            badge: badge(),
            empty: empty(),
            active: active(),
            panel: () => <div />,
          },
          { id: "git", label: "Git", panel: () => <div /> },
        ]}
      />
    ));
    const chip = screen.getByTestId("tab-progress");
    expect(chip.querySelector(".tabs__chip-badge")?.textContent).toBe("1");

    setBadge("2");
    flush();
    setEmpty(true);
    flush();
    setActive(true);
    flush();
    expect(screen.getByTestId("tab-progress")).toBe(chip);
    expect(chip.querySelector(".tabs__chip-badge")?.textContent).toBe("2");
    expect(chip.classList.contains("tabs__chip--empty")).toBe(true);
    expect(chip.classList.contains("tabs__chip--active")).toBe(true);

    click(chip);
    expect(chip.getAttribute("aria-expanded")).toBe("true");
  });

  it("a drag on the rail moves the window without selecting the tab", async () => {
    const onOpenChange = vi.fn();
    render(() => <TabBar tabs={tabs} open={null} onOpenChange={onOpenChange} />);
    const chip = screen.getByTestId("tab-progress");
    dragRail(chip, 30);
    pointerClick(chip);
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(1);
    });
    expect(onOpenChange).not.toHaveBeenCalled();
  });

  it("a tap or sub-threshold movement on a chip selects it without starting a drag", async () => {
    const onOpenChange = vi.fn();
    render(() => <TabBar tabs={tabs} open={null} onOpenChange={onOpenChange} />);
    const chip = screen.getByTestId("tab-git");
    dragRail(chip, 5);
    pointerClick(chip);
    await Promise.resolve();
    expect(startDragging).not.toHaveBeenCalled();
    expect(onOpenChange).toHaveBeenCalledWith("git");
  });

  it("a drag with no trailing click does not swallow keyboard activation or selecting another tab", async () => {
    const onOpenChange = vi.fn();
    render(() => <TabBar tabs={tabs} open={null} onOpenChange={onOpenChange} />);
    const progressChip = screen.getByTestId("tab-progress");
    const gitChip = screen.getByTestId("tab-git");

    // Drag on progress with no trailing click, then keyboard-activate progress.
    dragRail(progressChip, 30);
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(1);
    });
    keyboardActivate(progressChip);
    expect(onOpenChange).toHaveBeenCalledWith("progress");

    // Drag on progress with no trailing click, then click another tab (git).
    onOpenChange.mockClear();
    dragRail(progressChip, 30);
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(2);
    });
    pointerClick(gitChip);
    expect(onOpenChange).toHaveBeenCalledWith("git");

    // Drag starting on blank tab bar space must not consume a subsequent chip pointer click
    // even without an intervening pointerdown.
    onOpenChange.mockClear();
    dragRail(progressChip.parentElement as HTMLElement, 30);
    await vi.waitFor(() => {
      expect(startDragging).toHaveBeenCalledTimes(3);
    });
    pointerClick(progressChip);
    expect(onOpenChange).toHaveBeenCalledWith("progress");
  });

  it("pointercancel before movement aborts the drag listener and preserves click activation", async () => {
    const onOpenChange = vi.fn();
    render(() => <TabBar tabs={tabs} open={null} onOpenChange={onOpenChange} />);
    const chip = screen.getByTestId("tab-git");
    dragRail(chip, 30, { cancel: true });
    pointerClick(chip);
    await Promise.resolve();
    expect(startDragging).not.toHaveBeenCalled();
    expect(onOpenChange).toHaveBeenCalledWith("git");
  });

  it("handles rejected native startDragging without an unhandled rejection", async () => {
    const debugSpy = vi.spyOn(console, "debug").mockImplementation(() => {});
    const unhandled: unknown[] = [];
    const onUnhandled = (reason: unknown) => {
      unhandled.push(reason);
    };
    process.on("unhandledRejection", onUnhandled);
    try {
      startDragging.mockRejectedValueOnce(new Error("native drag unavailable"));
      const onOpenChange = vi.fn();
      render(() => <TabBar tabs={tabs} open={null} onOpenChange={onOpenChange} />);
      const chip = screen.getByTestId("tab-progress");
      dragRail(chip, 30);
      await vi.waitFor(() => {
        expect(debugSpy).toHaveBeenCalledTimes(1);
      });
      expect(unhandled).toEqual([]);
      keyboardActivate(chip);
      expect(onOpenChange).toHaveBeenCalledWith("progress");
    } finally {
      process.off("unhandledRejection", onUnhandled);
    }
  });

  it("mousedown on a chip does not steal focus from another element", () => {
    render(() => <TabBar tabs={tabs} />);
    const input = document.createElement("textarea");
    document.body.appendChild(input);
    input.focus();
    fireEvent.mouseDown(screen.getByTestId("tab-progress"));
    expect(document.activeElement).toBe(input);
    document.body.removeChild(input);
  });

  it("starts retracted when open with retracted prop", () => {
    render(() => (
      <TabBar tabs={tabs} open="progress" retracted onOpenChange={() => {}} />
    ));
    expect(screen.getByTestId("tabs-panel")).toBeTruthy();
    expect(screen.getByTestId("tab-progress").getAttribute("aria-expanded")).toBe(
      "true",
    );
    expect((screen.getByTestId("tabs-clip") as HTMLElement).style.height).toBe("0px");
  });

  it("expands the panel when retracted becomes false", () => {
    vi.useFakeTimers();
    stubResizeObserver();
    const [retracted, setRetracted] = createSignal(true);
    const panelHeight = 120;
    const onPanelHeightChange = vi.fn();
    render(() => (
      <TabBar
        tabs={tabs}
        open="progress"
        retracted={retracted()}
        onOpenChange={() => {}}
        onPanelHeightChange={onPanelHeightChange}
      />
    ));
    const clip = mockOpenPanelHeight(panelHeight);
    setRetracted(false);
    flush();
    vi.runAllTimers();
    flush();
    expect(clip.style.height === "auto" || clip.style.height.endsWith("px")).toBe(
      true,
    );
    expect(clip.style.height).not.toBe("0px");
    expect(onPanelHeightChange).toHaveBeenCalledWith(panelHeight);
  });

  it("slides the dock down by the settled panel height", () => {
    vi.useFakeTimers();
    stubResizeObserver();
    const [retracted, setRetracted] = createSignal(true);
    const panelHeight = 96;
    render(() => (
      <TabBar
        tabs={tabs}
        open="progress"
        retracted={retracted()}
        onOpenChange={() => {}}
        dock={<div data-testid="dock-row" />}
      />
    ));
    const dock = screen.getByTestId("dock-row").parentElement as HTMLElement;
    expect(dock.classList.contains("tabs__dock")).toBe(true);
    // The retracted panel leaves the dock in its header slot.
    expect(dock.style.transform).toBe("");
    mockOpenPanelHeight(panelHeight);
    setRetracted(false);
    flush();
    vi.runAllTimers();
    flush();
    expect(dock.style.transform).toBe(`translateY(${panelHeight}px)`);
    setRetracted(true);
    flush();
    vi.runAllTimers();
    flush();
    expect(dock.style.transform).toBe("");
  });

  it("manages vertical overflow so the clip scrolls when open and clips while closed", () => {
    vi.useFakeTimers();
    stubResizeObserver();
    render(() => <TabBar tabs={tabs} />);
    expect(screen.queryByTestId("tabs-clip")).toBeNull();
    click(screen.getByTestId("tab-git"));
    const clip = screen.getByTestId("tabs-clip") as HTMLElement;
    const viewport = clip.querySelector<HTMLElement>(".den-scrollport__viewport")!;
    expect(clip.getAttribute("data-den-scrollport")).toBe("y");
    vi.runAllTimers();
    flush();
    expect(viewport.style.overflowY).toBe("");
    click(screen.getByTestId("tab-git"));
    expect(viewport.style.overflowY).toBe("hidden");
  });
});

describe("TabBar in a stage title bar", () => {
  afterEach(() => vi.unstubAllGlobals());

  function mountStageBar() {
    stubResizeObserver();
    const [open, setOpen] = createSignal<"progress" | "git" | null>(null);
    render(() => (
      <TabBar
        placement="stage"
        open={open()}
        onOpenChange={(next) => setOpen(next as "progress" | "git" | null)}
        dock={<div data-testid="dock-row">Notice</div>}
        tabs={[
          { id: "progress", label: "Progress", icon: <svg />, badge: "2", panel: () => <p>Plan</p> },
          { id: "git", label: "Git", icon: <svg />, firstTimeTip: "workflows", panel: () => <p>Changes</p> },
        ]}
      />
    ));
    return { open };
  }

  it("names each icon chip for assistive tech and the hover tip, and keeps its count", () => {
    mountStageBar();
    const chip = screen.getByTestId("stage-tab-progress");
    expect(chip.getAttribute("aria-label")).toBe("Progress");
    expect(chip.getAttribute("data-tip")).toBe("Progress");
    expect(chip.hasAttribute("data-tip-when-clipped")).toBe(false);
    expect(chip.querySelector(".tabs__chip-badge")?.textContent).toBe("2");
  });

  it("opens one tab's panel at a time and closes it from its own chip", () => {
    const { open } = mountStageBar();
    click(screen.getByTestId("stage-tab-progress"));
    expect(open()).toBe("progress");
    const chip = screen.getByTestId("stage-tab-progress");
    const panel = screen.getByTestId("stage-tabs-panel");
    expect(panel.textContent).toBe("Plan");
    expect(chip.getAttribute("aria-expanded")).toBe("true");
    expect(chip.getAttribute("aria-controls")).toBe(panel.id);
    click(chip);
    expect(open()).toBeNull();
    expect(chip.getAttribute("aria-expanded")).toBe("false");
  });

  it("leaves the conversation's dock rows and guidance to the conversation's bar", () => {
    resetFirstTimeTipRequestsForTests();
    mountStageBar();
    expect(screen.queryByTestId("dock-row")).toBeNull();
    expect(requestedFirstTimeTips()).toEqual([]);
  });

  it("gives the conversation's bar and the stage's bar separate panels", () => {
    stubResizeObserver();
    const tabs = [{ id: "git" as const, label: "Git", icon: <svg />, panel: () => <p>Changes</p> }];
    render(() => (
      <>
        <TabBar open="git" onOpenChange={() => {}} tabs={tabs} />
        <TabBar placement="stage" open="git" onOpenChange={() => {}} tabs={tabs} />
      </>
    ));
    const conversationPanel = screen.getByTestId("tabs-panel");
    const stagePanel = screen.getByTestId("stage-tabs-panel");
    expect(conversationPanel.id).not.toBe(stagePanel.id);
    expect(screen.getByTestId("tab-git").getAttribute("aria-controls")).toBe(conversationPanel.id);
    expect(screen.getByTestId("stage-tab-git").getAttribute("aria-controls")).toBe(stagePanel.id);
  });
});
