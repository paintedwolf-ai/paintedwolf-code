import { fireEvent, render, screen } from "@solidjs/testing-library";
import { For, createEffect, createSignal, flush, onCleanup } from "solid-js";
import type { JSX } from "@solidjs/web";
import { describe, expect, it, vi } from "vitest";
import { StageSplitHost } from "./StageSplitHost.tsx";
import { WindowControls } from "./WindowControls.tsx";
import { windowEdgeClaims, type WindowEdgeClaim, type WindowEdgeLayout } from "./window-edges.ts";

// The desktop draws its buttons on the right.
vi.mock("../../platform/windows/window-chrome-layout.ts", async (importOriginal) => ({
  ...await importOriginal<typeof import("../../platform/windows/window-chrome-layout.ts")>(),
  windowEdgeChrome: (side: "left" | "right") => (side === "right" ? "drawn" : null),
}));
const closeWindow = vi.fn(async () => undefined);
vi.mock("../../platform/windows/current-window.ts", () => ({
  currentWindow: async () => ({ close: closeWindow }),
}));
vi.mock("./AppMenuButton.tsx", () => ({ AppMenuButton: () => null }));

function Host(props: {
  splitLive?: boolean;
  contextHidden?: boolean;
  mirrored?: boolean;
  narrowSurvivor?: "conversation" | "stage";
  onWidth?: (width: number) => void;
  drawerEdges?: readonly WindowEdgeClaim[];
  chatColumn?: JSX.Element;
}) {
  return (
    <StageSplitHost
      onWidth={props.onWidth}
      splitLive={props.splitLive ?? true}
      contextHidden={props.contextHidden}
      stageColumnOccupied
      chatColumnOccupied
      stageOnLeft={!props.mirrored}
      narrowSurvivor={props.narrowSurvivor ?? "conversation"}
      chatWidthPx={440}
      washed={false}
      stageColDual={false}
      chatColDual
      onStageEnter={vi.fn()}
      onChatEnter={vi.fn()}
      stageColumn={<input data-testid="stage-body" />}
      chatColumn={props.chatColumn ?? <input data-testid="chat-body" />}
      divider={<div data-testid="split-divider" />}
      drawer={<div data-testid="drawer" />}
      drawerEdges={props.drawerEdges ?? []}
    />
  );
}

describe("StageSplitHost", () => {
  it("publishes the latest observed width once per frame and releases pending work", () => {
    const observers: Array<{ callback: ResizeObserverCallback; observed: Element[]; disconnect: ReturnType<typeof vi.fn> }> = [];
    vi.stubGlobal("ResizeObserver", class {
      observed: Element[] = [];
      disconnect = vi.fn();
      constructor(readonly callback: ResizeObserverCallback) { observers.push(this); }
      observe(element: Element) { this.observed.push(element); }
      unobserve() {}
    });
    const frames = new Map<number, FrameRequestCallback>();
    let nextFrame = 0;
    vi.spyOn(globalThis, "requestAnimationFrame").mockImplementation((callback) => {
      frames.set(++nextFrame, callback);
      return nextFrame;
    });
    vi.spyOn(globalThis, "cancelAnimationFrame").mockImplementation((id) => { frames.delete(id); });
    const flush = () => {
      const pending = [...frames.values()];
      frames.clear();
      for (const callback of pending) callback(0);
    };
    const onWidth = vi.fn();
    let unmount: (() => void) | undefined;
    try {
      const view = render(() => <Host onWidth={onWidth} />);
      unmount = view.unmount;
      const host = screen.getByTestId("shell-stage-host");
      const observer = observers.filter((entry) => entry.observed.includes(host)).at(-1)!;
      const resize = (width: number) => observer.callback(
        [{ target: host, contentRect: { width } } as unknown as ResizeObserverEntry],
        observer as unknown as ResizeObserver,
      );
      expect(onWidth).toHaveBeenCalledWith(0);
      onWidth.mockClear();
      resize(100.4);
      resize(200.6);
      expect(onWidth).not.toHaveBeenCalled();
      flush();
      expect(onWidth.mock.calls).toEqual([[200.6]]);
      resize(200.6);
      flush();
      expect(onWidth).toHaveBeenCalledOnce();
      resize(Number.NaN);
      flush();
      expect(onWidth).toHaveBeenLastCalledWith(0);
      resize(500);
      view.unmount();
      unmount = undefined;
      expect(observer.disconnect).toHaveBeenCalledOnce();
      flush();
      expect(onWidth.mock.calls).toEqual([[200.6], [0]]);
    } finally {
      unmount?.();
      vi.restoreAllMocks();
      vi.unstubAllGlobals();
    }
  });

  it("hides context without remounting its content", () => {
    const [hidden, setHidden] = createSignal(false);
    render(() => <Host contextHidden={hidden()} />);
    const input = screen.getByTestId("stage-body") as HTMLInputElement;
    input.value = "Retain the editor";
    setHidden(true);
    flush();
    expect(screen.getByTestId("split-col-stage").getAttribute("aria-hidden")).toBe("true");
    expect(screen.getByTestId("split-col-stage").hasAttribute("inert")).toBe(true);
    setHidden(false);
    flush();
    expect(screen.getByTestId("stage-body")).toBe(input);
    expect(input.value).toBe("Retain the editor");
    expect(screen.getByTestId("split-col-stage").hasAttribute("inert")).toBe(false);
  });

  it("keeps both views mounted in inline and split layouts", () => {
    const { unmount } = render(() => <Host splitLive={false} />);
    expect(screen.getByTestId("split-col-stage")).toBeTruthy();
    // Occupancy CSS controls the mounted columns.
    expect(screen.getByTestId("split-col-chat")).toBeTruthy();
    // A named column crashes WebKitGTK's text queries; the transcript log names the conversation.
    expect(screen.getByTestId("split-col-chat").hasAttribute("aria-label")).toBe(false);
    expect(screen.queryByTestId("split-divider")).toBeNull();
    unmount();

    render(() => <Host />);
    const host = screen.getByTestId("shell-stage-host");
    expect(host.classList.contains("den-shell-stage-host--split")).toBe(true);
    expect(host.style.getPropertyValue("--den-split-chat-w")).toBe("440px");
    expect(screen.getByTestId("split-divider")).toBeTruthy();
    expect(screen.getByTestId("split-col-chat")).toBeTruthy();
    expect(screen.getByTestId("split-col-chat").classList.contains("den-split-col--dual")).toBe(
      true,
    );
  });

  it("bounds concurrent chat surfaces to one column", () => {
    // Concurrent surfaces need the same column bounds.
    render(() => <Host splitLive={false} />);
    expect(
      screen.getByTestId("split-col-chat").classList.contains("den-split-col--dual"),
    ).toBe(true);
  });

  it("bounds both columns during an inline stage handoff", () => {
    render(() => <Host splitLive={false} />);
    expect(
      screen
        .getByTestId("shell-stage-host")
        .classList.contains("den-shell-stage-host--handoff"),
    ).toBe(true);
  });

  it("names the entered column on pointer entry, not only on focus", () => {
    const onStageEnter = vi.fn();
    const onChatEnter = vi.fn();
    render(() => (
      <StageSplitHost
        splitLive
        stageColumnOccupied
        chatColumnOccupied
        stageOnLeft={true}
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={onStageEnter}
        onChatEnter={onChatEnter}
        stageColumn={<p data-testid="stage-prose">stage</p>}
        chatColumn={<p data-testid="chat-prose">chat</p>}
        divider={<div data-testid="split-divider" />}
        drawer={null}
        drawerEdges={[]}
      />
    ));

    // Pointer entry covers non-focusable content.
    fireEvent.pointerDown(screen.getByTestId("chat-prose"));
    expect(onChatEnter).toHaveBeenCalled();
    expect(onStageEnter).not.toHaveBeenCalled();

    fireEvent.pointerDown(screen.getByTestId("stage-prose"));
    expect(onStageEnter).toHaveBeenCalled();
  });

  it("hears a column entry a child handler stops from bubbling", () => {
    const onChatEnter = vi.fn();
    const { unmount } = render(() => (
      <StageSplitHost
        splitLive
        stageColumnOccupied
        chatColumnOccupied
        stageOnLeft={true}
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={vi.fn()}
        onChatEnter={onChatEnter}
        stageColumn={<p>stage</p>}
        chatColumn={
          // Capture observes pointer entry stopped by child controls.
          <button
            type="button"
            data-testid="chat-swallow"
            onPointerDown={(e) => e.stopPropagation()}
          >
            row
          </button>
        }
        divider={<div data-testid="split-divider" />}
        drawer={null}
        drawerEdges={[]}
      />
    ));

    const column = screen.getByTestId("split-col-chat");
    fireEvent.pointerDown(screen.getByTestId("chat-swallow"));
    expect(onChatEnter).toHaveBeenCalledOnce();
    unmount();
    fireEvent.pointerDown(column);
    expect(onChatEnter).toHaveBeenCalledOnce();
  });

  it("publishes column occupancy so an empty column can collapse in CSS", () => {
    render(() => (
      <StageSplitHost
        splitLive={false}
        stageColumnOccupied={false}
        chatColumnOccupied
        stageOnLeft={true}
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={vi.fn()}
        onChatEnter={vi.fn()}
        stageColumn={null}
        chatColumn={<div>chat</div>}
        divider={<div data-testid="split-divider" />}
        drawer={null}
        drawerEdges={[]}
      />
    ));
    const host = screen.getByTestId("shell-stage-host");
    expect(host.getAttribute("data-stage-occupied")).toBe("false");
    expect(host.getAttribute("data-chat-occupied")).toBe("true");
    expect(host.classList.contains("den-shell-stage-host--handoff")).toBe(false);
  });

  it("survives the split threshold without rebuilding the conversation", () => {
    // Threshold changes preserve the mounted conversation and its view state.
    const [splitLive, setSplitLive] = createSignal(true);
    const mounted = vi.fn();
    const disposed = vi.fn();
    const StatefulChat = () => {
      createEffect(() => undefined, mounted, { schedule: true });
      onCleanup(disposed);
      return <input data-testid="chat-input" />;
    };
    render(() => (
      <StageSplitHost
        splitLive={splitLive()}
        stageColumnOccupied
        chatColumnOccupied
        stageOnLeft={true}
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={vi.fn()}
        onChatEnter={vi.fn()}
        stageColumn={<div>stage</div>}
        chatColumn={<StatefulChat />}
        divider={<div data-testid="split-divider" />}
        drawer={null}
        drawerEdges={[]}
      />
    ));

    const chatCol = screen.getByTestId("split-col-chat");
    const input = screen.getByTestId("chat-input") as HTMLInputElement;
    input.value = "half-typed message";
    input.focus();

    setSplitLive(false);
    flush();
    expect(screen.queryByTestId("split-divider")).toBeNull();
    expect(screen.getByTestId("split-col-chat")).toBe(chatCol);
    expect(screen.getByTestId("chat-input")).toBe(input);
    expect(input.value).toBe("half-typed message");
    expect(document.activeElement).toBe(input);

    setSplitLive(true);
    flush();
    expect(screen.getByTestId("split-divider")).toBeTruthy();
    expect(screen.getByTestId("chat-input")).toBe(input);
    expect(mounted).toHaveBeenCalledOnce();
    expect(disposed).not.toHaveBeenCalled();
  });

  it("swaps physical sides without reordering, remounting, or losing focus", () => {
    const [orientation, setOrientation] = createSignal<"standard" | "mirrored">(
      "standard",
    );
    const mounted = vi.fn();
    const disposed = vi.fn();
    const StatefulChat = () => {
      createEffect(() => undefined, mounted, { schedule: true });
      onCleanup(disposed);
      return <input data-testid="chat-input" />;
    };
    render(() => (
      <StageSplitHost
        splitLive
        stageColumnOccupied
        chatColumnOccupied
        stageOnLeft={orientation() === "standard"}
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={vi.fn()}
        onChatEnter={vi.fn()}
        stageColumn={<div>stage</div>}
        chatColumn={<StatefulChat />}
        divider={<div data-testid="split-divider" />}
        drawer={null}
        drawerEdges={[]}
      />
    ));

    const host = screen.getByTestId("shell-stage-host");
    const chat = screen.getByTestId("split-col-chat");
    const input = screen.getByTestId("chat-input") as HTMLInputElement;
    input.value = "Keep my draft";
    input.focus();
    const orderBefore = [...host.children];

    setOrientation("mirrored");
    flush();
    expect(host.getAttribute("data-stage-leading")).toBe("false");
    expect([...host.children]).toEqual(orderBefore);
    expect(screen.getByTestId("split-col-chat")).toBe(chat);
    expect(document.activeElement).toBe(input);
    expect(input.value).toBe("Keep my draft");
    expect(mounted).toHaveBeenCalledOnce();
    expect(disposed).not.toHaveBeenCalled();
  });

  it("publishes only the conversation width, never a measured stage width", () => {
    render(() => <Host />);
    const host = screen.getByTestId("shell-stage-host");
    const stage = screen.getByTestId("split-col-stage") as HTMLElement;
    // A stage width here would be a JS measurement from an earlier frame; CSS
    // gives the stage whatever the live host box leaves beside the conversation.
    expect(host.style.getPropertyValue("--den-split-chat-w")).toBe("440px");
    expect(host.style.getPropertyValue("--den-split-stage-width")).toBe("");
    expect(stage.style.width).toBe("");
  });

  it("hides the conversation inside the split without unmounting it", () => {
    const [hidden, setHidden] = createSignal<"preview" | "hidden" | null>(null);
    const mounted = vi.fn();
    const disposed = vi.fn();
    const StatefulChat = () => {
      createEffect(() => undefined, mounted, { schedule: true });
      onCleanup(disposed);
      return <input data-testid="chat-input" />;
    };
    render(() => (
      <StageSplitHost
        splitLive
        stageColumnOccupied
        chatColumnOccupied
        stageOnLeft={true}
        conversationHidden={hidden()}
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={vi.fn()}
        onChatEnter={vi.fn()}
        stageColumn={<div>stage</div>}
        chatColumn={<StatefulChat />}
        divider={<div data-testid="split-divider" />}
        drawer={null}
        drawerEdges={[]}
      />
    ));
    const host = screen.getByTestId("shell-stage-host");
    const chat = screen.getByTestId("split-col-chat");
    const input = screen.getByTestId("chat-input") as HTMLInputElement;
    input.value = "half-typed message";
    expect(host.hasAttribute("data-conversation-hidden")).toBe(false);

    // A drag preview keeps the column reachable and the divider under the pointer.
    setHidden("preview");
    flush();
    expect(host.getAttribute("data-conversation-hidden")).toBe("preview");
    expect(chat.hasAttribute("inert")).toBe(false);
    expect(screen.getByTestId("split-divider")).toBeTruthy();

    setHidden("hidden");
    flush();
    expect(host.getAttribute("data-conversation-hidden")).toBe("hidden");
    expect(host.classList.contains("den-shell-stage-host--split")).toBe(true);
    expect(chat.hasAttribute("inert")).toBe(true);
    expect(chat.getAttribute("aria-hidden")).toBe("true");

    setHidden(null);
    flush();
    expect(chat.hasAttribute("inert")).toBe(false);
    expect(screen.getByTestId("split-col-chat")).toBe(chat);
    expect(screen.getByTestId("chat-input")).toBe(input);
    expect(input.value).toBe("half-typed message");
    expect(mounted).toHaveBeenCalledOnce();
    expect(disposed).not.toHaveBeenCalled();
  });

  it("declares the column a narrow host would keep, only while split", () => {
    const [survivor, setSurvivor] = createSignal<"conversation" | "stage">(
      "conversation",
    );
    const [live, setLive] = createSignal(true);
    render(() => <Host splitLive={live()} narrowSurvivor={survivor()} />);
    const host = screen.getByTestId("shell-stage-host");
    expect(host.getAttribute("data-narrow-survivor")).toBe("conversation");

    // The stylesheet reads this; nothing here measures a width to set it.
    setSurvivor("stage");
    flush();
    expect(host.getAttribute("data-narrow-survivor")).toBe("stage");

    setLive(false);
    flush();
    expect(host.hasAttribute("data-narrow-survivor")).toBe(false);
  });

  it("ignores a stored hide outside a live split", () => {
    render(() => (
      <StageSplitHost
        splitLive={false}
        stageColumnOccupied
        chatColumnOccupied
        stageOnLeft={true}
        conversationHidden="hidden"
        narrowSurvivor="conversation"
        chatWidthPx={440}
        washed={false}
        stageColDual={false}
        chatColDual={false}
        onStageEnter={vi.fn()}
        onChatEnter={vi.fn()}
        stageColumn={<div>stage</div>}
        chatColumn={<div>chat</div>}
        divider={<div data-testid="split-divider" />}
        drawer={null}
        drawerEdges={[]}
      />
    ));
    expect(
      screen.getByTestId("shell-stage-host").hasAttribute("data-conversation-hidden"),
    ).toBe(false);
    expect(screen.getByTestId("split-col-chat").hasAttribute("inert")).toBe(false);
  });

  it("holds the drawer in its own layer, outside the columns a hidden pane makes inert", () => {
    render(() => <Host contextHidden />);
    const drawer = screen.getByTestId("drawer");
    expect(screen.getByTestId("split-col-stage").hasAttribute("inert")).toBe(true);
    expect(screen.getByTestId("split-col-stage").contains(drawer)).toBe(false);
    expect(screen.getByTestId("split-col-chat").contains(drawer)).toBe(false);
    expect(screen.getByTestId("shell-stage-host").contains(drawer)).toBe(true);
  });

  it("hands the edge's window buttons to an open drawer and back, drawing them once throughout", async () => {
    const [open, setOpen] = createSignal(false);
    const layout = (): WindowEdgeLayout => ({
      navSide: null, split: true, stageOccupied: true, contextHidden: false, conversationHidden: false,
      stageSide: "left", narrowSurvivor: "chat", drawerSide: open() ? "right" : null,
    });
    render(() => (
      <Host
        drawerEdges={windowEdgeClaims("drawer", layout())}
        chatColumn={
          <div data-testid="chat-body">
            <For each={windowEdgeClaims("chat", layout())}>{(claim) => <WindowControls {...claim} />}</For>
          </div>
        }
      />
    ));
    const layer = screen.getByTestId("drawer").parentElement!;
    const closeButton = () => {
      const buttons = screen.getAllByTestId("window-close");
      expect(buttons).toHaveLength(1);
      return buttons[0]!;
    };
    expect(screen.getByTestId("chat-body").contains(closeButton())).toBe(true);
    expect(layer.hasAttribute("data-window-edge")).toBe(false);

    setOpen(true);
    flush();
    expect(layer.contains(closeButton())).toBe(true);
    expect(layer.getAttribute("data-window-edge")).toBe("right");
    fireEvent.click(closeButton());
    await vi.waitFor(() => expect(closeWindow).toHaveBeenCalledTimes(1));

    setOpen(false);
    flush();
    expect(screen.getByTestId("chat-body").contains(closeButton())).toBe(true);
    expect(layer.hasAttribute("data-window-edge")).toBe(false);
  });
});
