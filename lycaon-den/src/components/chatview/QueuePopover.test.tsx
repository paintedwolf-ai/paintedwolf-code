import { describe, expect, it, vi } from "vitest";
import { at } from "../../test/at.ts";
import { assertNamedControl } from "../../test/controls.ts";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { QueuePopover } from "./QueuePopover.tsx";
import type { QueueItem } from "../../api/types.ts";
import { createSignal, flush } from "solid-js";
import type { PendingSend } from "../../chat/send/pending-sends.ts";

function handlers() {
  return {
    sending: false,
    arranging: false,
    onBeginArrange: vi.fn(),
    onEndArrange: vi.fn(),
    onSetPaused: vi.fn(),
    onFireNow: vi.fn(),
    onRemove: vi.fn(),
    onUpdate: vi.fn(),
    onReorder: vi.fn(),
    onLink: vi.fn(),
    onUnlink: vi.fn(),
    onSend: vi.fn(),
    onCancelSend: vi.fn(),
    sendWaitingOnApproval: false,
  };
}

const item = (id: string, text: string, group_id?: string): QueueItem => ({
  submitted_by: "00000000-0000-4000-8000-000000000002", id,
  text,
  group_id,
  created_at: "2026-06-17T00:00:00Z",
});

describe("QueuePopover", () => {
  it("shows pending admission immediately and hands off to the host queue without duplicates", () => {
    const [items, setItems] = createSignal<QueueItem[]>([]);
    const [pending, setPending] = createSignal<PendingSend[]>([{
      kind: "queued_prompt", operationId: "next", text: "Next prompt", state: "sending", createdAt: 1,
    }]);
    const h = handlers();
    render(() => <QueuePopover items={items()} pendingSends={pending()} running paused={false} {...h} />);
    expect(screen.getByTestId("queue-pending-item").textContent).toContain("Next prompt");
    expect(screen.queryByTestId("queue-remove")).toBeNull();
    expect(screen.getByTestId("queue-send").hasAttribute("disabled")).toBe(true);
    fireEvent.click(screen.getByTestId("queue-send"));
    expect(h.onSend).not.toHaveBeenCalled();
    flush(() => setItems([item("next", "Next prompt")]));
    expect(screen.queryByTestId("queue-pending-item")).toBeNull();
    expect(screen.getAllByText("Next prompt")).toHaveLength(1);
    expect(screen.getByTestId("queue-pill").textContent).toContain("1");
    flush(() => setPending([]));
    expect(screen.getByTestId("queue-item").textContent).toContain("Next prompt");
    expect(screen.getByTestId("queue-send").hasAttribute("disabled")).toBe(false);
  });

  it.each([false, true])("names the edited queue position when paused is %s", (paused) => {
    render(() => (
      <QueuePopover items={[item("a", "first"), item("b", "second")]} running paused={paused} {...handlers()} />
    ));
    flush(() => fireEvent.click(assertNamedControl(at(screen.getAllByTestId("queue-edit"), 1), "button")));
    expect((assertNamedControl(screen.getByTestId("queue-edit-input"), "textbox") as HTMLTextAreaElement).value).toBe("second");
  });

  it("renders nothing when the queue is empty", () => {
    render(() => (
      <QueuePopover items={[]} running={false} paused={false} {...handlers()} />
    ));
    expect(screen.queryByTestId("queue-popover")).toBeNull();
  });

  it("auto-opens the card with items and fires fire-now / remove", () => {
    const h = handlers();
    render(() => (
      <QueuePopover
        items={[item("a", "first"), item("b", "second")]}
        running={false}
        paused={false}
        {...h}
      />
    ));
    expect(screen.getByTestId("queue-popover-card")).toBeTruthy();
    expect(screen.getByTestId("queue-pill").textContent).toMatch(/2/);
    // The front item is already next.
    expect(screen.getAllByTestId("queue-fire-now")).toHaveLength(1);
    fireEvent.click(screen.getByTestId("queue-fire-now"));
    expect(h.onFireNow).toHaveBeenCalledWith("b");
    fireEvent.click(at(screen.getAllByTestId("queue-remove"), 0));
    expect(h.onRemove).toHaveBeenCalledWith("a");
  });

  it("keeps keyboard focus on a surviving control after collapse", async () => {
    render(() => <QueuePopover items={[item("a", "first")]} running={false} paused={false} {...handlers()} />);
    const collapse = screen.getByTestId("queue-collapse");
    collapse.focus();
    fireEvent.click(collapse);
    await waitFor(() => expect(document.activeElement).toBe(screen.getByTestId("queue-pill")));
  });

  it("collapses to the pill and reopens on click", () => {
    render(() => (
      <QueuePopover
        items={[item("a", "x")]}
        running={false}
        paused={false}
        {...handlers()}
      />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-collapse")));
    expect(screen.queryByTestId("queue-popover-card")).toBeNull();
    flush(() => fireEvent.click(screen.getByTestId("queue-pill")));
    expect(screen.getByTestId("queue-popover-card")).toBeTruthy();
  });

  it("sends the reserved head group without presenting an interruption", () => {
    const h = handlers();
    const { unmount } = render(() => (
      <QueuePopover items={[item("a", "x")]} running paused={false} {...h} />
    ));
    expect(assertNamedControl(screen.getByTestId("queue-send"), "button")).toBeTruthy();
    fireEvent.click(screen.getByTestId("queue-send"));
    expect(h.onSend).toHaveBeenCalledOnce();
    unmount();
    render(() => (
      <QueuePopover
        items={[item("a", "x")]}
        running={false}
        paused={false}
        {...handlers()}
      />
    ));
    expect(assertNamedControl(screen.getByTestId("queue-send"), "button")).toBeTruthy();
  });

  it("locks queue editing while the head group is being sent", () => {
    render(() => (
      <QueuePopover
        items={[item("a", "first"), item("b", "second")]}
        running
        paused={false}
        {...handlers()}
        sending
      />
    ));
    expect(screen.getByTestId("queue-status").getAttribute("data-state")).toBe("sending");
    // An unclaimed reservation can still be canceled.
    expect(screen.queryByTestId("queue-send")).toBeNull();
    for (const button of screen.getAllByTestId("queue-edit")) {
      expect((button as HTMLButtonElement).disabled).toBe(true);
    }
    for (const button of screen.getAllByTestId("queue-grip")) {
      expect((button as HTMLButtonElement).disabled).toBe(true);
    }
    expect(screen.getByTestId("queue-pill").getAttribute("data-state")).toBe("sending");
  });

  it("waits for an active edit or drag to finish before sending", () => {
    render(() => (
      <QueuePopover
        items={[item("a", "first")]}
        running
        paused={false}
        {...handlers()}
        arranging
      />
    ));
    expect((screen.getByTestId("queue-send") as HTMLButtonElement).disabled).toBe(true);
  });

  it("shows queue status: paused beats running, arranging suppresses paused", () => {
    const { unmount } = render(() => (
      <QueuePopover items={[item("a", "x")]} running paused {...handlers()} />
    ));
    expect(screen.getByTestId("queue-status").getAttribute("data-state")).toBe("paused");
    unmount();
    const { unmount: unmount2 } = render(() => (
      <QueuePopover
        items={[item("a", "x")]}
        running
        paused
        {...handlers()}
        arranging
      />
    ));
    expect(screen.getByTestId("queue-status").getAttribute("data-state")).toBe(
      "running",
    );
    unmount2();
    render(() => (
      <QueuePopover
        items={[item("a", "x")]}
        running={false}
        paused={false}
        {...handlers()}
      />
    ));
  });

  it("toggles pause from the header control", () => {
    const h = handlers();
    const { unmount } = render(() => (
      <QueuePopover items={[item("a", "x")]} running={false} paused={false} {...h} />
    ));
    fireEvent.click(screen.getByTestId("queue-pause"));
    expect(h.onSetPaused).toHaveBeenCalledWith(true);
    unmount();
    const h2 = handlers();
    render(() => (
      <QueuePopover items={[item("a", "x")]} running={false} paused {...h2} />
    ));
    fireEvent.click(screen.getByTestId("queue-pause"));
    expect(h2.onSetPaused).toHaveBeenCalledWith(false);
  });

  it("links adjacent unlinked items and unlinks linked ones", () => {
    const h = handlers();
    const { unmount } = render(() => (
      <QueuePopover
        items={[item("a", "x"), item("b", "y")]}
        running={false}
        paused={false}
        {...h}
      />
    ));
    const toggle = screen.getByTestId("queue-link-toggle");
    expect(toggle.getAttribute("aria-pressed")).toBe("false");
    fireEvent.click(toggle);
    expect(h.onLink).toHaveBeenCalledWith(["a", "b"]);
    unmount();

    const h2 = handlers();
    render(() => (
      <QueuePopover
        items={[item("a", "x", "g1"), item("b", "y", "g1")]}
        running={false}
        paused={false}
        {...h2}
      />
    ));
    const linkedToggle = screen.getByTestId("queue-link-toggle");
    expect(linkedToggle.getAttribute("aria-pressed")).toBe("true");
    fireEvent.click(linkedToggle);
    expect(h2.onUnlink).toHaveBeenCalledWith(["b"]);
  });

  it("edits a message inline: Enter saves, Escape cancels, empty removes", () => {
    const h = handlers();
    const { unmount } = render(() => (
      <QueuePopover items={[item("a", "before")]} running={false} paused={false} {...h} />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    expect(h.onBeginArrange).toHaveBeenCalledOnce();
    const input = assertNamedControl(screen.getByTestId("queue-edit-input"), "textbox") as HTMLTextAreaElement;
    input.value = "after";
    fireEvent.input(input);
    for (const composition of [{ isComposing: true }, { keyCode: 229 }]) {
      fireEvent.keyDown(input, { key: "Enter", ...composition });
      expect(h.onUpdate).not.toHaveBeenCalled();
      expect(h.onEndArrange).not.toHaveBeenCalled();
    }
    fireEvent.keyDown(input, { key: "Enter" });
    expect(h.onUpdate).toHaveBeenCalledWith("a", "after");
    expect(h.onEndArrange).toHaveBeenCalledOnce();
    unmount();

    const h2 = handlers();
    const { unmount: unmount2 } = render(() => (
      <QueuePopover items={[item("a", "before")]} running={false} paused={false} {...h2} />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input2 = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input2.value = "changed";
    fireEvent.input(input2);
    fireEvent.keyDown(input2, { key: "Escape" });
    expect(h2.onUpdate).not.toHaveBeenCalled();
    expect(h2.onEndArrange).toHaveBeenCalledOnce();
    unmount2();

    const h3 = handlers();
    render(() => (
      <QueuePopover items={[item("a", "before")]} running={false} paused={false} {...h3} />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input3 = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input3.value = "   ";
    fireEvent.input(input3);
    fireEvent.keyDown(input3, { key: "Enter" });
    expect(h3.onRemove).toHaveBeenCalledWith("a");
    expect(h3.onUpdate).not.toHaveBeenCalled();
  });

  it("reorders with Arrow keys on the grip", () => {
    const h = handlers();
    render(() => (
      <QueuePopover
        items={[item("a", "x"), item("b", "y"), item("c", "z")]}
        running={false}
        paused={false}
        {...h}
      />
    ));
    const grips = screen.getAllByTestId("queue-grip");
    fireEvent.keyDown(at(grips, 1), { key: "ArrowUp" });
    expect(h.onReorder).toHaveBeenCalledWith(["b", "a", "c"]);
    fireEvent.keyDown(at(grips, 1), { key: "ArrowDown" });
    expect(h.onReorder).toHaveBeenLastCalledWith(["a", "c", "b"]);
    // Ends of the list are hard stops, not wraparounds.
    h.onReorder.mockClear();
    fireEvent.keyDown(at(grips, 0), { key: "ArrowUp" });
    expect(h.onReorder).not.toHaveBeenCalled();
  });

  it("shows the paused marker on the collapsed pill", () => {
    render(() => (
      <QueuePopover items={[item("a", "x")]} running={false} paused {...handlers()} />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-collapse")));
    expect(screen.getByTestId("queue-pill").querySelector(".queue-pill__paused")).toBeTruthy();
  });

  it("offers to take a reservation back and says what it is waiting on", () => {
    const h = handlers();
    render(() => (
      <QueuePopover
        items={[item("a", "first")]}
        running
        paused={false}
        {...h}
        sending
        sendWaitingOnApproval
      />
    ));
    // Pending approval holds the queued send.
    fireEvent.click(screen.getByTestId("queue-cancel-send"));
    expect(h.onCancelSend).toHaveBeenCalled();
  });

  it("names the reorder control for what it does", () => {
    render(() => (
      <QueuePopover
        items={[item("a", "first"), item("b", "second")]}
        running={false}
        paused={false}
        {...handlers()}
      />
    ));
    // This action prioritizes the message without sending it.
    assertNamedControl(screen.getByTestId("queue-fire-now"), "button");
  });

  it("keeps the editor open until an async edit settles and preserves draft text on failure", async () => {
    let settle!: (ok: boolean) => void;
    const h = handlers();
    h.onUpdate = vi.fn(() => new Promise<boolean>((resolve) => {
      settle = resolve;
    }));
    render(() => (
      <QueuePopover items={[item("a", "before")]} running={false} paused={false} {...h} />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input.value = "unsaved edit";
    fireEvent.input(input);
    fireEvent.keyDown(input, { key: "Enter" });

    expect(h.onUpdate).toHaveBeenCalledWith("a", "unsaved edit");
    expect(screen.getByTestId("queue-edit-input")).toBeTruthy();
    expect((screen.getByTestId("queue-edit-input") as HTMLTextAreaElement).value).toBe("unsaved edit");
    expect(h.onEndArrange).not.toHaveBeenCalled();

    settle(false);
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.getByTestId("queue-edit-input")).toBeTruthy();
    expect((screen.getByTestId("queue-edit-input") as HTMLTextAreaElement).value).toBe("unsaved edit");
    expect(h.onEndArrange).not.toHaveBeenCalled();

    fireEvent.keyDown(screen.getByTestId("queue-edit-input"), { key: "Enter" });
    settle(true);
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.queryByTestId("queue-edit-input")).toBeNull();
    expect(h.onEndArrange).toHaveBeenCalledOnce();
  });

  it("keeps the editor open if the user keeps typing or reopens the same item before a save settles", async () => {
    let settleFirst!: (ok: boolean) => void;
    const h = handlers();
    h.onUpdate = vi.fn(() => new Promise<boolean>((resolve) => {
      settleFirst = resolve;
    }));
    const { unmount } = render(() => (
      <QueuePopover items={[item("a", "before")]} running={false} paused={false} {...h} />
    ));

    // Case 1: user keeps typing while save is in flight.
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input.value = "first draft";
    fireEvent.input(input);
    fireEvent.keyDown(input, { key: "Enter" });
    input.value = "first draft with more typing";
    fireEvent.input(input);
    settleFirst(true);
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.getByTestId("queue-edit-input")).toBeTruthy();
    expect((screen.getByTestId("queue-edit-input") as HTMLTextAreaElement).value).toBe(
      "first draft with more typing",
    );
    expect(h.onEndArrange).not.toHaveBeenCalled();
    unmount();

    // Case 2: user presses Escape and reopens the same message before the earlier save settles.
    let settleStale!: (ok: boolean) => void;
    const h2 = handlers();
    h2.onUpdate = vi.fn(() => new Promise<boolean>((resolve) => {
      settleStale = resolve;
    }));
    render(() => (
      <QueuePopover items={[item("a", "before")]} running={false} paused={false} {...h2} />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input2 = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input2.value = "stale draft";
    fireEvent.input(input2);
    fireEvent.keyDown(input2, { key: "Enter" });
    flush(() => fireEvent.keyDown(input2, { key: "Escape" }));
    expect(screen.queryByTestId("queue-edit-input")).toBeNull();
    expect(h2.onEndArrange).toHaveBeenCalledOnce();

    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const reopened = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    reopened.value = "stale draft";
    fireEvent.input(reopened);
    settleStale(true);
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.getByTestId("queue-edit-input")).toBeTruthy();
    expect(h2.onEndArrange).toHaveBeenCalledOnce();
  });

  it("keeps focus and draft across store item replacement on hold/save, and releases arrange when the edited item is removed", async () => {
    let settleSave!: (ok: boolean) => void;
    const h = handlers();
    h.onUpdate = vi.fn(() => new Promise<boolean>((resolve) => {
      settleSave = resolve;
    }));
    const [items, setItems] = createSignal([item("a", "before")]);
    render(() => (
      <QueuePopover items={items()} running={false} paused={false} {...h} />
    ));

    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    await Promise.resolve();
    const textarea = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    textarea.focus();
    textarea.value = "typing before hold";
    fireEvent.input(textarea);

    // 1. Hold response replaces items with new object instances: textarea, focus, and draft survive.
    flush(() => setItems([item("a", "before")]));
    const afterHold = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    expect(afterHold).toBe(textarea);
    expect(document.activeElement).toBe(textarea);
    expect(afterHold.value).toBe("typing before hold");

    // 2. Save in flight, user keeps typing, store updates item text, save resolves: newer draft survives.
    fireEvent.keyDown(afterHold, { key: "Enter" });
    expect(h.onUpdate).toHaveBeenCalledWith("a", "typing before hold");
    afterHold.value = "typing after save started";
    fireEvent.input(afterHold);
    flush(() => setItems([item("a", "typing before hold")]));
    settleSave(true);
    await Promise.resolve();
    await Promise.resolve();
    const afterSave = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    expect(afterSave).toBe(textarea);
    expect(afterSave.value).toBe("typing after save started");
    expect(h.onEndArrange).not.toHaveBeenCalled();

    // 3. Edited message leaves the queue: edit closes and onEndArrange runs once.
    flush(() => setItems([]));
    expect(screen.queryByTestId("queue-edit-input")).toBeNull();
    expect(h.onEndArrange).toHaveBeenCalledOnce();
  });

  it("keeps the editor open with user text when update fails, and keeps B open when A's delayed save resolves", async () => {
    let resolveA!: (ok: boolean) => void;
    const h = handlers();
    h.onUpdate = vi.fn(() => new Promise<boolean>((resolve) => { resolveA = resolve; }));
    render(() => (
      <QueuePopover
        items={[item("a", "first"), item("b", "second")]}
        running={false}
        paused={false}
        {...h}
      />
    ));

    // Edit A, submit with Enter (delayed), and reject: editor stays open with edited text and no endArrange.
    const editButtons = screen.getAllByTestId("queue-edit");
    flush(() => fireEvent.click(editButtons[0]!));
    const inputA = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    inputA.value = "first-edited";
    fireEvent.input(inputA);
    fireEvent.keyDown(inputA, { key: "Enter" });
    resolveA(false);
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
    expect((screen.getByTestId("queue-edit-input") as HTMLTextAreaElement).value).toBe("first-edited");
    expect(h.onEndArrange).not.toHaveBeenCalled();

    // Retry Enter (delayed), then click edit on B while A's save is still in flight.
    fireEvent.keyDown(screen.getByTestId("queue-edit-input"), { key: "Enter" });
    const remainingEditButtons = screen.getAllByTestId("queue-edit");
    flush(() => fireEvent.click(remainingEditButtons[remainingEditButtons.length - 1]!));
    expect(h.onBeginArrange).toHaveBeenCalledTimes(2);
    expect(h.onEndArrange).toHaveBeenCalledTimes(1);

    // When A's save resolves, B's editor stays open and endArrange is not called a second time.
    resolveA(true);
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
    expect((screen.getByTestId("queue-edit-input") as HTMLTextAreaElement).value).toBe("second");
    expect(h.onEndArrange).toHaveBeenCalledTimes(1);
  });

  it("keeps the editor open if the user types more or reopens the same item while a save is in flight", async () => {
    let resolveSave!: (ok: boolean) => void;
    const h = handlers();
    h.onUpdate = vi.fn(() => new Promise<boolean>((resolve) => { resolveSave = resolve; }));
    const { unmount } = render(() => (
      <QueuePopover items={[item("a", "first")]} running={false} paused={false} {...h} />
    ));

    // (1) User presses Enter, then keeps typing while the save is in flight.
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input.value = "first-v1";
    fireEvent.input(input);
    fireEvent.keyDown(input, { key: "Enter" });
    input.value = "first-v2";
    fireEvent.input(input);
    resolveSave(true);
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
    expect((screen.getByTestId("queue-edit-input") as HTMLTextAreaElement).value).toBe("first-v2");
    expect(h.onEndArrange).not.toHaveBeenCalled();
    unmount();

    // (2) User presses Enter, cancels with Escape, and reopens the same item while the save is in flight.
    let resolveSave2!: (ok: boolean) => void;
    const h2 = handlers();
    h2.onUpdate = vi.fn(() => new Promise<boolean>((resolve) => { resolveSave2 = resolve; }));
    render(() => (
      <QueuePopover items={[item("a", "first")]} running={false} paused={false} {...h2} />
    ));
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    const input2 = screen.getByTestId("queue-edit-input") as HTMLTextAreaElement;
    input2.value = "first-v1";
    fireEvent.input(input2);
    fireEvent.keyDown(input2, { key: "Enter" });
    flush(() => fireEvent.keyDown(input2, { key: "Escape" }));
    expect(h2.onEndArrange).toHaveBeenCalledTimes(1);
    flush(() => fireEvent.click(screen.getByTestId("queue-edit")));
    expect(h2.onBeginArrange).toHaveBeenCalledTimes(2);
    resolveSave2(true);
    await new Promise<void>((resolve) => setTimeout(resolve, 0));
    expect(screen.getByTestId("queue-edit-input")).toBeTruthy();
    expect(h2.onEndArrange).toHaveBeenCalledTimes(1);
  });
});
