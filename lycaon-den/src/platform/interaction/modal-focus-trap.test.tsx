// @vitest-environment jsdom
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { Portal } from "@solidjs/web";
import { createSignal, flush, Show } from "solid-js";
import { ResidentPresenceProvider } from "../../ui/resident-presence-context.tsx";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  resetDispatcherForTests,
  shortcutCommandsSuspended,
} from "../../shortcuts/dispatcher.ts";
import {
  createAnchoredPopoverFocus,
  createModalFocusTrap,
  createOverlayScopeFocusTrap,
} from "./modal-focus-trap.ts";

afterEach(() => {
  resetDispatcherForTests();
  document.body.replaceChildren();
});

describe("modal focus traps", () => {
  it("cancels queued popover focus after the popover closes", async () => {
    const [open, setOpen] = createSignal(false);

    function Harness() {
      let trigger: HTMLButtonElement | undefined;
      let panel: HTMLDivElement | undefined;
      createAnchoredPopoverFocus(open, () => panel, {
        trigger: () => trigger,
        onEscape: () => setOpen(false),
      });
      return (
        <>
          <button ref={trigger}>Open</button>
          <div ref={panel}><button>Popover control</button></div>
          <button>Destination</button>
        </>
      );
    }

    const view = render(() => <Harness />);
    const control = view.getByRole("button", { name: "Popover control" });
    const destination = view.getByRole("button", { name: "Destination" });
    destination.focus();

    // Open and close synchronously before the queued initial-focus microtask runs.
    setOpen(true);
    flush();
    expect(document.activeElement).toBe(destination);
    setOpen(false);
    flush();
    destination.focus();

    // Drain microtasks; the cancelled focusInitial callback must not steal focus.
    await Promise.resolve();
    await Promise.resolve();
    expect(document.activeElement).toBe(destination);

    // Reopening focuses the popover control and ignores IME-composing Escape.
    setOpen(true);
    await waitFor(() => expect(document.activeElement).toBe(control));
    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(control, { key: "Escape", ...composition });
      expect(open()).toBe(true);
    }
    fireEvent.keyDown(control, { key: "Escape" });
    flush();
    expect(open()).toBe(false);
  });

  it("controls and releases the app shortcut boundary with the modal", async () => {
    const [open, setOpen] = createSignal(false);

    function Harness() {
      let dialog: HTMLDivElement | undefined;
      createModalFocusTrap(open, () => dialog);
      return (
        <Show when={open()}>
          <div ref={dialog} role="dialog" aria-modal="true">
            <button>Close</button>
          </div>
        </Show>
      );
    }

    render(() => <Harness />);
    expect(shortcutCommandsSuspended()).toBe(false);
    setOpen(true);
    await waitFor(() => expect(shortcutCommandsSuspended()).toBe(true));
    setOpen(false);
    await waitFor(() => expect(shortcutCommandsSuspended()).toBe(false));
  });

  it("releases a retained modal's shortcut and focus claims without closing it", async () => {
    const [interactive, setInteractive] = createSignal(true);
    function Harness() {
      let dialog: HTMLDivElement | undefined;
      createModalFocusTrap(() => true, () => dialog);
      return <div ref={dialog} role="dialog"><button>Modal control</button></div>;
    }
    const view = render(() => <>
      <button>Destination</button>
      <ResidentPresenceProvider presence="active" interactive={interactive()}><Harness /></ResidentPresenceProvider>
    </>);
    await waitFor(() => expect(shortcutCommandsSuspended()).toBe(true));
    const dialog = view.getByRole("dialog");
    setInteractive(false);
    flush();
    expect(shortcutCommandsSuspended()).toBe(false);
    const destination = view.getByRole("button", { name: "Destination" });
    destination.focus();
    await Promise.resolve();
    expect(document.activeElement).toBe(destination);
    setInteractive(true);
    await waitFor(() => expect(shortcutCommandsSuspended()).toBe(true));
    expect(view.getByRole("dialog")).toBe(dialog);
  });

  it("keeps overlay commands outside the modal suspension boundary", async () => {
    function Harness() {
      let dialog: HTMLDivElement | undefined;
      createOverlayScopeFocusTrap(() => true, () => dialog);
      return (
        <div ref={dialog} role="dialog" aria-modal="true">
          <button>Close</button>
        </div>
      );
    }

    render(() => <Harness />);
    await Promise.resolve();
    expect(shortcutCommandsSuspended()).toBe(false);
  });

  it("rebinds focus, Escape, and inertness to the current dialog when an in-root plain-ref modal reopens", async () => {
    const appRoot = document.createElement("div");
    appRoot.id = "root";
    document.body.append(appRoot);

    const [open, setOpen] = createSignal(false);
    const onEscape = vi.fn(() => setOpen(false));

    function Harness() {
      let dialog: HTMLDivElement | undefined;
      createModalFocusTrap(open, () => dialog, { onEscape });
      return (
        <>
          <button type="button" onClick={() => setOpen(true)}>Open modal</button>
          <Show when={open()}>
            <div ref={dialog} role="dialog" aria-modal="true">
              <button type="button" onClick={() => setOpen(false)}>Close</button>
              <button type="button">Confirm</button>
            </div>
          </Show>
        </>
      );
    }

    const view = render(() => <Harness />, { container: appRoot });
    const opener = view.getByRole("button", { name: "Open modal" });
    opener.focus();

    // First open
    fireEvent.click(opener);
    const firstDialog = await view.findByRole("dialog");
    const firstClose = view.getByRole("button", { name: "Close" });
    await waitFor(() => expect(document.activeElement).toBe(firstClose));
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(shortcutCommandsSuspended()).toBe(true);

    // Dismiss via button
    fireEvent.click(firstClose);
    await waitFor(() => expect(view.queryByRole("dialog")).toBeNull());
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(shortcutCommandsSuspended()).toBe(false);
    expect(document.activeElement).toBe(opener);

    // Reopen: plain ref previously pointed to detached firstDialog
    fireEvent.click(opener);
    const secondDialog = await view.findByRole("dialog");
    expect(secondDialog).not.toBe(firstDialog);
    expect(secondDialog.isConnected).toBe(true);
    const secondClose = view.getByRole("button", { name: "Close" });
    await waitFor(() => expect(document.activeElement).toBe(secondClose));
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(secondClose.closest("[inert]")).toBeNull();
    expect(shortcutCommandsSuspended()).toBe(true);

    // Escape is bound to the current connected dialog, not the detached one
    fireEvent.keyDown(secondClose, { key: "Escape" });
    await waitFor(() => expect(view.queryByRole("dialog")).toBeNull());
    expect(onEscape).toHaveBeenCalledTimes(1);
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(shortcutCommandsSuspended()).toBe(false);
    expect(document.activeElement).toBe(opener);
  });

  it("makes #root inert while an outside-root Portal modal is open and restores it across reopens", async () => {
    const appRoot = document.createElement("div");
    appRoot.id = "root";
    document.body.append(appRoot);

    const [open, setOpen] = createSignal(false);
    const onEscape = vi.fn(() => setOpen(false));

    function Harness() {
      let dialog: HTMLDivElement | undefined;
      createModalFocusTrap(open, () => dialog, { onEscape });
      return (
        <>
          <button type="button" onClick={() => setOpen(true)}>Open portal</button>
          <Show when={open()}>
            <Portal mount={document.body}>
              <div ref={dialog} role="dialog" aria-modal="true">
                <button type="button" onClick={() => setOpen(false)}>Close portal</button>
              </div>
            </Portal>
          </Show>
        </>
      );
    }

    const view = render(() => <Harness />, { container: appRoot });
    const opener = view.getByRole("button", { name: "Open portal" });
    opener.focus();

    for (let cycle = 1; cycle <= 2; cycle += 1) {
      fireEvent.click(opener);
      const closeBtn = await screen.findByRole("button", { name: "Close portal" });
      await waitFor(() => expect(document.activeElement).toBe(closeBtn));
      expect(appRoot.hasAttribute("inert")).toBe(true);
      expect(closeBtn.closest("[inert]")).toBeNull();
      expect(shortcutCommandsSuspended()).toBe(true);

      fireEvent.keyDown(closeBtn, { key: "Escape" });
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
      expect(onEscape).toHaveBeenCalledTimes(cycle);
      expect(appRoot.hasAttribute("inert")).toBe(false);
      expect(shortcutCommandsSuspended()).toBe(false);
      expect(document.activeElement).toBe(opener);
    }
  });

  it("restores focus and interactivity across nested portaled modals", async () => {
    const appRoot = document.createElement("div");
    appRoot.id = "root";
    document.body.append(appRoot);

    const [outerOpen, setOuterOpen] = createSignal(false);
    const [innerOpen, setInnerOpen] = createSignal(false);

    function Harness() {
      let outerDialog: HTMLDivElement | undefined;
      let innerDialog: HTMLDivElement | undefined;
      createModalFocusTrap(outerOpen, () => outerDialog, {
        onEscape: () => setOuterOpen(false),
      });
      createModalFocusTrap(innerOpen, () => innerDialog, {
        onEscape: () => setInnerOpen(false),
      });
      return (
        <>
          <button type="button" onClick={() => setOuterOpen(true)}>Open outer</button>
          <Show when={outerOpen()}>
            <Portal mount={document.body}>
              <div ref={outerDialog} role="dialog" aria-modal="true" aria-label="Outer">
                <button type="button" onClick={() => setInnerOpen(true)}>Open inner</button>
                <button type="button" onClick={() => setOuterOpen(false)}>Close outer</button>
              </div>
            </Portal>
          </Show>
          <Show when={innerOpen()}>
            <Portal mount={document.body}>
              <div ref={innerDialog} role="dialog" aria-modal="true" aria-label="Inner">
                <button type="button" onClick={() => setInnerOpen(false)}>Close inner</button>
              </div>
            </Portal>
          </Show>
        </>
      );
    }

    const view = render(() => <Harness />, { container: appRoot });
    const openOuter = view.getByRole("button", { name: "Open outer" });
    openOuter.focus();

    fireEvent.click(openOuter);
    const openInner = await screen.findByRole("button", { name: "Open inner" });
    await waitFor(() => expect(document.activeElement).toBe(openInner));
    expect(appRoot.hasAttribute("inert")).toBe(true);
    expect(shortcutCommandsSuspended()).toBe(true);

    // Open second modal over the first
    fireEvent.click(openInner);
    const closeInner = await screen.findByRole("button", { name: "Close inner" });
    await waitFor(() => expect(document.activeElement).toBe(closeInner));
    expect(appRoot.hasAttribute("inert")).toBe(true);
    expect(shortcutCommandsSuspended()).toBe(true);

    // Closing top modal restores focus and interactivity to underlying modal
    fireEvent.keyDown(closeInner, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Inner" })).toBeNull());
    expect(screen.getByRole("dialog", { name: "Outer" }).isConnected).toBe(true);
    expect(document.activeElement).toBe(openInner);
    expect(openInner.closest("[inert]")).toBeNull();
    expect(appRoot.hasAttribute("inert")).toBe(true);
    expect(shortcutCommandsSuspended()).toBe(true);

    // Closing underlying modal restores focus and interactivity to #root
    fireEvent.keyDown(openInner, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Outer" })).toBeNull());
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(shortcutCommandsSuspended()).toBe(false);
    expect(document.activeElement).toBe(openOuter);
  });

  it("restores focus and interactivity when a portaled modal opens over an in-root modal", async () => {
    const appRoot = document.createElement("div");
    appRoot.id = "root";
    document.body.append(appRoot);

    const [outerOpen, setOuterOpen] = createSignal(false);
    const [innerOpen, setInnerOpen] = createSignal(false);

    function Harness() {
      let outerDialog: HTMLDivElement | undefined;
      let innerDialog: HTMLDivElement | undefined;
      createModalFocusTrap(outerOpen, () => outerDialog, {
        onEscape: () => setOuterOpen(false),
      });
      createModalFocusTrap(innerOpen, () => innerDialog, {
        onEscape: () => setInnerOpen(false),
      });
      return (
        <>
          <button type="button" onClick={() => setOuterOpen(true)}>Open outer</button>
          <Show when={outerOpen()}>
            <div ref={outerDialog} role="dialog" aria-modal="true" aria-label="In-root outer">
              <button type="button" onClick={() => setInnerOpen(true)}>Open confirm</button>
              <button type="button" onClick={() => setOuterOpen(false)}>Close outer</button>
            </div>
          </Show>
          <Show when={innerOpen()}>
            <Portal mount={document.body}>
              <div ref={innerDialog} role="dialog" aria-modal="true" aria-label="Portaled confirm">
                <button type="button" onClick={() => setInnerOpen(false)}>Cancel confirm</button>
              </div>
            </Portal>
          </Show>
        </>
      );
    }

    const view = render(() => <Harness />, { container: appRoot });
    const openOuter = view.getByRole("button", { name: "Open outer" });
    openOuter.focus();

    fireEvent.click(openOuter);
    const openConfirm = await screen.findByRole("button", { name: "Open confirm" });
    await waitFor(() => expect(document.activeElement).toBe(openConfirm));
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(shortcutCommandsSuspended()).toBe(true);

    // Open portaled confirmation modal over in-root modal
    fireEvent.click(openConfirm);
    const cancelConfirm = await screen.findByRole("button", { name: "Cancel confirm" });
    await waitFor(() => expect(document.activeElement).toBe(cancelConfirm));
    expect(appRoot.hasAttribute("inert")).toBe(true);
    expect(shortcutCommandsSuspended()).toBe(true);

    // Closing portaled modal removes #root inertness and restores focus to in-root modal
    fireEvent.keyDown(cancelConfirm, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "Portaled confirm" })).toBeNull());
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(document.activeElement).toBe(openConfirm);
    expect(openConfirm.closest("[inert]")).toBeNull();
    expect(shortcutCommandsSuspended()).toBe(true);

    // Closing in-root modal restores focus to #root opener and releases shortcut boundary
    fireEvent.keyDown(openConfirm, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog", { name: "In-root outer" })).toBeNull());
    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(shortcutCommandsSuspended()).toBe(false);
    expect(document.activeElement).toBe(openOuter);
  });

  it("does not claim shortcut boundary or inert #root when container is disconnected", async () => {
    const appRoot = document.createElement("div");
    appRoot.id = "root";
    document.body.append(appRoot);

    const detached = document.createElement("div");
    const [open, setOpen] = createSignal(false);

    function Harness() {
      createModalFocusTrap(open, () => detached);
      return <button type="button">Page control</button>;
    }

    render(() => <Harness />, { container: appRoot });
    setOpen(true);
    flush();
    await Promise.resolve();

    expect(appRoot.hasAttribute("inert")).toBe(false);
    expect(shortcutCommandsSuspended()).toBe(false);
  });

  it("rebinds anchored popover focus when reopened with a plain ref", async () => {
    const [open, setOpen] = createSignal(false);

    function Harness() {
      let trigger: HTMLButtonElement | undefined;
      let panel: HTMLDivElement | undefined;
      createAnchoredPopoverFocus(open, () => panel, {
        trigger: () => trigger,
        onEscape: () => setOpen(false),
      });
      return (
        <>
          <button ref={trigger} type="button" onClick={() => setOpen(true)}>Trigger</button>
          <Show when={open()}>
            <div ref={panel} data-testid="popover">
              <button type="button">Action</button>
            </div>
          </Show>
        </>
      );
    }

    const view = render(() => <Harness />);
    const trigger = view.getByRole("button", { name: "Trigger" });
    trigger.focus();

    for (let cycle = 0; cycle < 2; cycle += 1) {
      fireEvent.click(trigger);
      const action = await view.findByRole("button", { name: "Action" });
      await waitFor(() => expect(document.activeElement).toBe(action));
      fireEvent.keyDown(action, { key: "Escape" });
      await waitFor(() => expect(view.queryByTestId("popover")).toBeNull());
      expect(document.activeElement).toBe(trigger);
    }
  });

  it("updates background inertness when an explicit inertTarget changes while the modal stays open", async () => {
    const [open, setOpen] = createSignal(false);
    const [activeBg, setActiveBg] = createSignal<"a" | "b">("a");

    function Harness() {
      let bgA: HTMLDivElement | undefined;
      let bgB: HTMLDivElement | undefined;
      let dialog: HTMLDivElement | undefined;
      createModalFocusTrap(open, () => dialog, {
        inertTarget: () => (activeBg() === "a" ? bgA : bgB),
      });
      return (
        <>
          <div ref={bgA} data-testid="bg-a"><button type="button">A</button></div>
          <div ref={bgB} data-testid="bg-b"><button type="button">B</button></div>
          <Show when={open()}>
            <div ref={dialog} role="dialog" aria-modal="true">
              <button type="button">Dialog control</button>
            </div>
          </Show>
        </>
      );
    }

    const view = render(() => <Harness />);
    const bgA = view.getByTestId("bg-a");
    const bgB = view.getByTestId("bg-b");

    setOpen(true);
    await waitFor(() => expect(bgA.hasAttribute("inert")).toBe(true));
    expect(bgB.hasAttribute("inert")).toBe(false);

    // Switch explicit inertTarget while modal stays open
    setActiveBg("b");
    await waitFor(() => expect(bgB.hasAttribute("inert")).toBe(true));
    expect(bgA.hasAttribute("inert")).toBe(false);

    // Closing releases the latest inertTarget
    setOpen(false);
    await waitFor(() => expect(bgB.hasAttribute("inert")).toBe(false));
    expect(bgA.hasAttribute("inert")).toBe(false);
  });

  it("rebinds anchored popover focus and return trigger when switching directly from chip A to chip B without closing", async () => {
    const [activeChip, setActiveChip] = createSignal<"a" | "b" | null>(null);

    function Harness() {
      let triggerA: HTMLButtonElement | undefined;
      let triggerB: HTMLButtonElement | undefined;
      let popoverEl: HTMLDivElement | undefined;
      createAnchoredPopoverFocus(
        () => activeChip() != null,
        () => popoverEl,
        {
          trigger: () => (activeChip() === "a" ? triggerA : activeChip() === "b" ? triggerB : undefined),
          onEscape: () => setActiveChip(null),
        },
      );
      return (
        <>
          <button ref={triggerA} type="button" onClick={() => setActiveChip("a")}>Chip A</button>
          <button ref={triggerB} type="button" onClick={() => setActiveChip("b")}>Chip B</button>
          <Show when={activeChip()} keyed>
            {(chip) => (
              <div ref={popoverEl} data-testid={`popover-${chip}`}>
                <button type="button">{chip === "a" ? "Action A" : "Action B"}</button>
              </div>
            )}
          </Show>
        </>
      );
    }

    const view = render(() => <Harness />);
    const chipA = view.getByRole("button", { name: "Chip A" });
    const chipB = view.getByRole("button", { name: "Chip B" });

    // Open chip A
    fireEvent.click(chipA);
    const actionA = await view.findByRole("button", { name: "Action A" });
    await waitFor(() => expect(document.activeElement).toBe(actionA));

    // Switch directly to chip B without closing
    fireEvent.click(chipB);
    const actionB = await view.findByRole("button", { name: "Action B" });
    await waitFor(() => expect(document.activeElement).toBe(actionB));

    // Dismissing chip B restores focus to chip B's trigger
    fireEvent.keyDown(actionB, { key: "Escape" });
    await waitFor(() => expect(view.queryByTestId("popover-b")).toBeNull());
    expect(document.activeElement).toBe(chipB);
  });
});
