import { assertNamedControl } from "../../../test/controls.ts";
import { describe, expect, it, onTestFinished, vi } from "vitest";
import { applyWebEngineFact } from "../../../platform/desktop/webkit-atspi-workaround.ts";
import { fireEvent, render } from "@solidjs/testing-library";
import { createRoot, createSignal, flush, onCleanup } from "solid-js";
import { bindScrollportMotion, scrollportMotionForHost, unbindScrollportMotion } from "../../../platform/scrolling/scrollport-motion.ts";
import {
  TranscriptViewportProvider,
  createTranscriptViewportController,
} from "../../stream/transcript-viewport.tsx";
import {
  TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT,
  TranscriptDisclosurePanel,
  TranscriptDisclosureShell,
  TranscriptDisclosureSummary,
  TranscriptDisclosureToggle,
  useTranscriptDisclosure,
} from "./transcript-disclosure.tsx";
import { transcriptDisclosureKey } from "./transcript-disclosure-key.ts";

const ROW = transcriptDisclosureKey.tool("row-1");

function Disclosure() {
  const disclosure = useTranscriptDisclosure(() => ROW);
  return (
    <TranscriptDisclosureShell disclosure={disclosure} data-testid="shell">
      <TranscriptDisclosureToggle disclosure={disclosure} data-testid="details">Details</TranscriptDisclosureToggle>
      <TranscriptDisclosurePanel disclosure={disclosure} data-testid="panel">Body</TranscriptDisclosurePanel>
    </TranscriptDisclosureShell>
  );
}

/** A disclosure assembled by hand, so motion runs against stubbed geometry. */
function manualDisclosure() {
  const { disclosure, dispose } = createRoot((dispose) => ({
    disclosure: useTranscriptDisclosure(),
    dispose,
  }));
  const shell = document.createElement("div");
  shell.setAttribute("data-transcript-disclosure", "");
  const toggle = document.createElement("button");
  const body = document.createElement("div");
  shell.append(toggle, body);
  document.body.append(shell);
  Object.defineProperty(shell, "scrollHeight", { value: 180 });
  shell.getBoundingClientRect = () => ({ height: disclosure.open() ? 180 : 28 }) as DOMRect;
  toggle.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
  const animations: Animation[] = [];
  shell.animate = vi.fn(() => {
    const animation = { cancel: vi.fn(), onfinish: null } as unknown as Animation;
    animations.push(animation);
    return animation;
  });
  const click = () => {
    disclosure.onToggleClick({ currentTarget: toggle, target: toggle } as unknown as
      MouseEvent & { currentTarget: HTMLElement; target: Element });
    flush();
  };
  onTestFinished(() => {
    shell.remove();
    dispose();
  });
  return { disclosure, shell, body, animations, click };
}

describe("transcript disclosure leases", () => {
  it.each([true, false])("opening a bound disclosure holds the reader (animated=%s)", async (animated) => {
    const viewport = createTranscriptViewportController({ sessionId: () => "s-bound" });
    const view = render(() => (
      <TranscriptViewportProvider value={viewport}><Disclosure /></TranscriptViewportProvider>
    ));
    const host = view.container;
    const details = view.getByTestId("shell");
    const summary = view.getByRole("button");
    let height = 300;
    Object.defineProperties(host, {
      clientHeight: { get: () => 300 },
      scrollHeight: { get: () => animated ? height : details.getAttribute("data-expanded") === "true" ? 900 : 300 },
    });
    host.getBoundingClientRect = () => ({ top: 0, bottom: 300, height: 300 }) as DOMRect;
    bindScrollportMotion(host, host, host);
    viewport.attachStream(host);
    const motion = scrollportMotionForHost(host)!;
    const animation = { cancel: vi.fn(), onfinish: null } as unknown as Animation;
    if (animated) {
      Object.defineProperty(details, "scrollHeight", { value: 700 });
      details.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
      summary.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
      details.animate = vi.fn(() => animation);
    }
    try {
      fireEvent.click(summary);
      height = 900;
      motion.notifyLayoutMutated();
      expect(host.scrollTop).toBe(0);
      if (animated) {
        await Promise.resolve();
        expect(details.animate).toHaveBeenCalledOnce();
        animation.onfinish?.call(animation, new Event("finish") as AnimationPlaybackEvent);
        await new Promise<void>(resolve => requestAnimationFrame(() => resolve()));
      }
      expect(viewport.following()).toBe(false);
      motion.notifyLayoutMutated();
      expect(host.scrollTop).toBe(0);
    } finally {
      viewport.attachStream(null);
      unbindScrollportMotion(host);
    }
  });

  it("keeps following through the animated disclosure path", async () => {
    const viewport = createTranscriptViewportController({ sessionId: () => "s1" });
    const view = render(() => (
      <TranscriptViewportProvider value={viewport}>
        <Disclosure />
      </TranscriptViewportProvider>
    ));
    const details = view.getByTestId("shell");
    const summary = view.getByRole("button");
    Object.defineProperty(details, "scrollHeight", { value: 180 });
    details.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
    summary.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
    const animation = { cancel: vi.fn(), onfinish: null } as unknown as Animation;
    details.animate = vi.fn(() => animation);

    fireEvent.click(summary);
    await Promise.resolve();
    expect(details.animate).toHaveBeenCalledOnce();
    expect(viewport.following()).toBe(true);
    animation.onfinish?.call(animation, new Event("finish") as AnimationPlaybackEvent);
    expect(viewport.following()).toBe(true);
  });

  it.each([true, false])("preserves following=%s when opening and closing a transcript disclosure", (following) => {
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    if (!following) controller.stopFollowing();
    const view = render(() => (
      <TranscriptViewportProvider value={controller}>
        <Disclosure />
      </TranscriptViewportProvider>
    ));

    fireEvent.click(view.getByTestId("details"));
    flush();

    expect(controller.following()).toBe(following);
    expect(controller.disclosures.isOpen(ROW)).toBe(true);
    fireEvent.click(view.getByTestId("details"));
    flush();
    expect(controller.following()).toBe(following);
    expect(controller.disclosures.isOpen(ROW)).toBe(false);
  });
  it("keeps human state across keyed remounts", () => {
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const first = render(() => (
      <TranscriptViewportProvider value={controller}>
        <Disclosure />
      </TranscriptViewportProvider>
    ));
    fireEvent.click(first.getByTestId("details"));
    flush();
    expect(controller.disclosures.isOpen(ROW)).toBe(true);
    first.unmount();

    const second = render(() => (
      <TranscriptViewportProvider value={controller}>
        <Disclosure />
      </TranscriptViewportProvider>
    ));
    expect(second.getByTestId("shell").getAttribute("data-expanded") === "true").toBe(true);
  });

  it("mounts the panel only while open under the WebKitGTK workaround", () => {
    applyWebEngineFact({ engine: "webkitgtk", version: "2.52.6" });
    flush();
    onTestFinished(() => { applyWebEngineFact(null); flush(); });
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const view = render(() => (
      <TranscriptViewportProvider value={controller}>
        <Disclosure />
      </TranscriptViewportProvider>
    ));
    const toggle = assertNamedControl(view.getByTestId("details"), "button");
    expect(view.queryByTestId("panel")).toBeNull();
    expect(toggle.hasAttribute("aria-controls")).toBe(false);
    fireEvent.click(toggle);
    flush();
    const panel = view.getByTestId("panel");
    expect(panel.hidden).toBe(false);
    expect(toggle.getAttribute("aria-controls")).toBe(panel.id);
  });

  it("measures an opening animation after its deferred panel body mounts", async () => {
    const view = render(() => {
      const disclosure = useTranscriptDisclosure();
      return (
        <TranscriptDisclosureShell disclosure={disclosure} data-testid="shell">
          <TranscriptDisclosureToggle disclosure={disclosure}>Details</TranscriptDisclosureToggle>
          <TranscriptDisclosurePanel disclosure={disclosure}>
            <span data-testid="measured-body">Body</span>
          </TranscriptDisclosurePanel>
        </TranscriptDisclosureShell>
      );
    });
    const shell = view.getByTestId("shell");
    const toggle = view.getByRole("button");
    Object.defineProperty(shell, "scrollHeight", {
      get: () => view.queryByTestId("measured-body") ? 180 : 28,
    });
    shell.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
    shell.animate = vi.fn(() => ({ cancel: vi.fn() }) as unknown as Animation);
    expect(view.queryByTestId("measured-body")).toBeNull();
    fireEvent.click(toggle);
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    expect(view.getByTestId("measured-body")).toBeTruthy();
    expect(shell.animate).toHaveBeenCalledWith(
      { height: ["28px", "180px"] },
      expect.objectContaining({ duration: 240 }),
    );
  });

  it.each([false, true])("reverses a pending opening before measurement (reopen=%s)", async (reopen) => {
    const view = render(() => <Disclosure />);
    const shell = view.getByTestId("shell");
    const toggle = view.getByRole("button");
    Object.defineProperty(shell, "scrollHeight", { value: 180 });
    shell.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
    shell.animate = vi.fn(() => ({ cancel: vi.fn() }) as unknown as Animation);

    fireEvent.click(toggle);
    expect(shell.style.height).toBe("28px");
    expect(shell.animate).not.toHaveBeenCalled();
    fireEvent.click(toggle);
    expect(shell.hasAttribute("data-animating")).toBe(false);
    if (reopen) fireEvent.click(toggle);
    await Promise.resolve();

    expect(shell.animate).toHaveBeenCalledTimes(reopen ? 1 : 0);
    expect(shell.getAttribute("data-expanded")).toBe(String(reopen));
    expect(view.getByTestId("panel").hidden).toBe(!reopen);
  });

  it("releases the waiting lock when a disclosure unmounts before measurement", async () => {
    const view = render(() => <Disclosure />);
    const shell = view.getByTestId("shell");
    shell.getBoundingClientRect = () => ({ height: 28 }) as DOMRect;
    shell.animate = vi.fn(() => ({ cancel: vi.fn() }) as unknown as Animation);

    fireEvent.click(view.getByRole("button"));
    expect(shell.style.height).toBe("28px");
    view.unmount();
    await Promise.resolve();

    expect(shell.animate).not.toHaveBeenCalled();
    expect(shell.style.height).toBe("");
    expect(shell.hasAttribute("data-animating")).toBe(false);
  });

  it("exposes the toggle as a button that controls its panel", () => {
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const view = render(() => (
      <TranscriptViewportProvider value={controller}>
        <Disclosure />
      </TranscriptViewportProvider>
    ));
    const toggle = assertNamedControl(view.getByTestId("details"), "button");
    const panel = view.getByTestId("panel");
    expect(toggle.getAttribute("type")).toBe("button");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(toggle.getAttribute("aria-controls")).toBe(panel.id);
    expect(toggle.classList.contains("den-transcript-disclosure-header")).toBe(true);
    expect(panel.hidden).toBe(true);
    const layouts = vi.fn();
    view.getByTestId("shell").addEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, layouts);
    fireEvent.click(toggle);
    flush();
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(panel.hidden).toBe(false);
    expect(view.getByTestId("shell").getAttribute("data-expanded") === "true").toBe(true);
    expect(layouts).toHaveBeenCalled();
  });

  it("routes a click anywhere in a summary to the toggle it holds", () => {
    const onClick = vi.fn();
    const view = render(() => {
      const disclosure = useTranscriptDisclosure();
      return (
        <TranscriptDisclosureShell disclosure={disclosure} data-testid="shell">
          <TranscriptDisclosureSummary disclosure={disclosure} data-testid="summary">
            <TranscriptDisclosureToggle disclosure={disclosure} onClick={(event) => { onClick(); disclosure.onToggleClick(event); }} data-testid="toggle">
              Open
            </TranscriptDisclosureToggle>
            <span data-testid="words">Subject</span>
          </TranscriptDisclosureSummary>
          <TranscriptDisclosurePanel disclosure={disclosure}>Body</TranscriptDisclosurePanel>
        </TranscriptDisclosureShell>
      );
    });
    const toggle = assertNamedControl(view.getByTestId("toggle"), "button");
    expect(toggle.classList.contains("den-transcript-disclosure-header")).toBe(false);
    fireEvent.click(view.getByTestId("words"));
    flush();
    expect(onClick).toHaveBeenCalledOnce();
    expect(view.getByTestId("shell").getAttribute("data-expanded")).toBe("true");
    fireEvent.click(view.getByTestId("summary"));
    flush();
    expect(view.getByTestId("shell").getAttribute("data-expanded")).toBe("false");
  });

  it("ignores a toggle outside any disclosure card", () => {
    createRoot((dispose) => {
      const disclosure = useTranscriptDisclosure();
      const toggle = document.createElement("button");
      disclosure.onToggleClick({ currentTarget: toggle, target: toggle } as unknown as
        MouseEvent & { currentTarget: HTMLElement; target: Element });
      expect(disclosure.open()).toBe(false);
      dispose();
    });
  });

  it("layers temporary leases without mutating human state", () => {
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const releaseFind = controller.disclosures.acquire(ROW);
    const releaseNavigation = controller.disclosures.acquire(ROW);
    expect(controller.disclosures.isOpen(ROW)).toBe(true);
    expect(controller.disclosures.isUserOpen(ROW)).toBe(false);
    expect(controller.disclosures.userOpenKeys()).toEqual([]);
    releaseFind();
    expect(controller.disclosures.isOpen(ROW)).toBe(true);
    releaseNavigation();
    expect(controller.disclosures.isOpen(ROW)).toBe(false);
  });

  it("lets direct human intent supersede temporary leases", () => {
    const controller = createTranscriptViewportController({ sessionId: () => "s1" });
    const release = controller.disclosures.acquire(ROW);
    controller.disclosures.setUserOpen(ROW, true);
    release();
    expect(controller.disclosures.isUserOpen(ROW)).toBe(true);
    expect(controller.disclosures.userOpenKeys()).toEqual([ROW]);
    expect(controller.disclosures.isOpen(ROW)).toBe(true);
  });

  it("animates measured open and close heights without dropping the body early", async () => {
    const { disclosure, shell, body, animations, click } = manualDisclosure();
    const layouts = vi.fn();
    shell.addEventListener(TRANSCRIPT_DISCLOSURE_LAYOUT_EVENT, layouts);

    click();
    await Promise.resolve();
    expect(layouts).toHaveBeenCalledTimes(1);
    expect(disclosure.open()).toBe(true);
    expect(shell.style.height).toBe("28px");
    expect(shell.hasAttribute("data-animating")).toBe(true);
    expect(shell.animate).toHaveBeenLastCalledWith(
      { height: ["28px", "180px"] },
      expect.objectContaining({ duration: 240, fill: "forwards" }),
    );
    animations[0]!.onfinish?.call(animations[0]!, new Event("finish") as AnimationPlaybackEvent);
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    expect(layouts).toHaveBeenCalledTimes(2);

    click();
    expect(layouts).toHaveBeenCalledTimes(3);
    expect(disclosure.open()).toBe(true);
    expect(shell.dataset.closing).toBe("true");
    expect(shell.animate).toHaveBeenLastCalledWith(
      { height: ["180px", "28px"] },
      expect.objectContaining({ duration: 240, fill: "forwards" }),
    );
    animations[1]!.onfinish?.call(animations[1]!, new Event("finish") as AnimationPlaybackEvent);
    flush();
    expect(disclosure.open()).toBe(false);
    expect(body.style.display).toBe("none");
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    expect(layouts).toHaveBeenCalledTimes(4);
    expect(shell.style.height).toBe("");
    expect(body.style.display).toBe("");
    expect(shell.hasAttribute("data-animating")).toBe(false);
  });

  it("reverses an in-flight close instead of swallowing the second click", async () => {
    const { shell, animations, click } = manualDisclosure();
    click();
    await Promise.resolve();
    animations[0]!.onfinish?.call(animations[0]!, new Event("finish") as AnimationPlaybackEvent);
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    click();
    click();
    await Promise.resolve();
    expect(animations).toHaveLength(3);
    expect(animations[1]!.cancel).toHaveBeenCalledOnce();
    expect(shell.dataset.closing).toBeUndefined();
  });

  it("tracks dynamic key changes reactively", () => {
    const { disclosure, dispose, setKey } = createRoot((dispose) => {
      const [key, setKey] = createSignal("initial");
      return { disclosure: useTranscriptDisclosure(() => transcriptDisclosureKey.tool(key())), dispose, setKey };
    });
    onTestFinished(dispose);
    expect(disclosure.key).toBe(transcriptDisclosureKey.tool("initial"));
    setKey("updated");
    flush();
    expect(disclosure.key).toBe(transcriptDisclosureKey.tool("updated"));
  });

  it("defers panel child creation until open and disposes it when closed", () => {
    const mounts = vi.fn();
    const cleanups = vi.fn();
    function Child() {
      mounts();
      onCleanup(() => cleanups());
      return <span data-testid="child">Body</span>;
    }

    const view = render(() => {
      const disclosure = useTranscriptDisclosure();
      return (
        <TranscriptDisclosureShell disclosure={disclosure} data-testid="shell">
          <TranscriptDisclosureToggle disclosure={disclosure} data-testid="toggle">
            Open
          </TranscriptDisclosureToggle>
          <TranscriptDisclosurePanel disclosure={disclosure} data-testid="panel">
            <Child />
          </TranscriptDisclosurePanel>
        </TranscriptDisclosureShell>
      );
    });

    const toggle = assertNamedControl(view.getByTestId("toggle"), "button");
    const panel = view.getByTestId("panel");
    expect(toggle.getAttribute("aria-controls")).toBe(panel.id);
    expect(mounts).not.toHaveBeenCalled();
    expect(view.queryByTestId("child")).toBeNull();

    fireEvent.click(toggle);
    flush();
    expect(mounts).toHaveBeenCalledTimes(1);
    expect(view.getByTestId("child")).toBeTruthy();

    fireEvent.click(toggle);
    flush();
    expect(cleanups).toHaveBeenCalledTimes(1);
    expect(view.queryByTestId("child")).toBeNull();
    expect(toggle.getAttribute("aria-controls")).toBe(panel.id);
  });

  it("returns focus to the toggle when a focused descendant closes", async () => {
    const { disclosure, shell, body, animations, click } = manualDisclosure();
    shell.querySelector("button")?.classList.add("den-transcript-disclosure-toggle");

    click();
    await Promise.resolve();
    animations[0]!.onfinish?.call(animations[0]!, new Event("finish") as AnimationPlaybackEvent);
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));

    const inside = document.createElement("button");
    inside.textContent = "Inside";
    body.appendChild(inside);
    inside.focus();
    expect(document.activeElement).toBe(inside);

    click();
    animations[1]!.onfinish?.call(animations[1]!, new Event("finish") as AnimationPlaybackEvent);
    flush();
    expect(disclosure.open()).toBe(false);
    expect(document.activeElement).toBe(shell.querySelector("button"));
  });
});
