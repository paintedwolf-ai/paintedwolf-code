import { assertNamedControl } from "../../test/controls.ts";
import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen, waitFor } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { GrantMenu } from "./GrantMenu.tsx";

type MenuProps = Parameters<typeof GrantMenu>[0];

function mountMenu(props: { face: MenuProps["face"]; items: MenuProps["items"]; note?: string }) {
  const [open, setOpen] = createSignal(false);
  const onPick = vi.fn();
  render(() => (
    <GrantMenu face={props.face} items={props.items} note={props.note} open={open()} onOpenChange={setOpen} onPick={onPick} />
  ));
  return { open, setOpen, onPick };
}

const focusedOffer = () => document.activeElement?.getAttribute("data-offer-id");

describe("GrantMenu keyboard", () => {
  it("walks the items with wraparound and returns focus to the face on Escape", async () => {
    const { open } = mountMenu({
      face: { title: "Face" },
      items: [{ id: "a", title: "A" }, { id: "b", title: "B" }, { id: "c", title: "C" }],
    });
    const face = screen.getByTestId("approval-grant-face");
    expect(face.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(face);
    flush();
    expect(face.getAttribute("aria-expanded")).toBe("true");
    await waitFor(() => expect(focusedOffer()).toBe("a"));

    const steps: Array<[string, string]> = [
      ["ArrowDown", "b"], ["ArrowUp", "a"], ["ArrowUp", "c"], ["ArrowDown", "a"], ["End", "c"], ["Home", "a"],
    ];
    for (const [key, expected] of steps) {
      fireEvent.keyDown(document.activeElement!, { key });
      flush();
      await waitFor(() => expect(focusedOffer()).toBe(expected));
    }

    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    flush();
    expect(open()).toBe(false);
    expect(screen.queryByTestId("approval-grant-menu")).toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(face));
  });

  it("closes without taking focus back when dismissed from outside", async () => {
    const { open } = mountMenu({ face: { title: "Face" }, items: [{ id: "a", title: "A" }] });
    const face = screen.getByTestId("approval-grant-face");
    fireEvent.click(face);
    flush();
    await waitFor(() => expect(focusedOffer()).toBe("a"));
    fireEvent.pointerDown(document.body);
    flush();
    expect(open()).toBe(false);
    expect(document.activeElement).not.toBe(face);
  });

  it("skips disabled first, middle, and last entries on open and keyboard navigation", async () => {
    mountMenu({
      face: { title: "Face" },
      items: [
        { id: "first-disabled", title: "First disabled", disabled: true, note: "unavailable" },
        { id: "b", title: "B" },
        { id: "mid-disabled", title: "Middle disabled", disabled: true, note: "unavailable" },
        { id: "d", title: "D" },
        { id: "last-disabled", title: "Last disabled", disabled: true, note: "unavailable" },
      ],
    });
    const face = screen.getByTestId("approval-grant-face");
    fireEvent.click(face);
    flush();
    await waitFor(() => expect(focusedOffer()).toBe("b"));

    const steps: Array<[string, string]> = [
      ["ArrowDown", "d"],
      ["ArrowDown", "b"],
      ["ArrowUp", "d"],
      ["ArrowUp", "b"],
      ["End", "d"],
      ["Home", "b"],
    ];
    for (const [key, expected] of steps) {
      fireEvent.keyDown(document.activeElement!, { key });
      flush();
      await waitFor(() => expect(focusedOffer()).toBe(expected));
    }
  });

  it("keeps focus on the current option when an earlier option becomes enabled while open", async () => {
    const [open, setOpen] = createSignal(false);
    const [items, setItems] = createSignal<MenuProps["items"]>([
      { id: "first", title: "First", disabled: true, note: "temporarily unavailable" },
      { id: "second", title: "Second" },
      { id: "third", title: "Third" },
    ]);
    render(() => (
      <GrantMenu face={{ title: "Face" }} items={items()} open={open()} onOpenChange={setOpen} onPick={vi.fn()} />
    ));

    fireEvent.click(screen.getByTestId("approval-grant-face"));
    flush();
    await waitFor(() => expect(focusedOffer()).toBe("second"));

    fireEvent.keyDown(document.activeElement!, { key: "ArrowDown" });
    flush();
    await waitFor(() => expect(focusedOffer()).toBe("third"));

    // Enabling the first option while open must not steal focus from the third option.
    setItems([
      { id: "first", title: "First" },
      { id: "second", title: "Second" },
      { id: "third", title: "Third" },
    ]);
    flush();
    await Promise.resolve();
    await Promise.resolve();
    expect(focusedOffer()).toBe("third");

    // Disabling the currently focused option must not jump focus onto a broader option.
    setItems([
      { id: "first", title: "First" },
      { id: "second", title: "Second" },
      { id: "third", title: "Third", disabled: true, note: "no longer available" },
      { id: "broader", title: "Broader approval" },
    ]);
    flush();
    await Promise.resolve();
    await Promise.resolve();
    expect(focusedOffer()).not.toBe("broader");
  });
});

describe("GrantMenu face", () => {
  it("renders nothing with neither a pickable face nor items", () => {
    mountMenu({ face: { title: "Face" }, items: [] });
    expect(screen.queryByTestId("approval-grant-face")).toBeNull();
  });

  it("offers a pickable face alone when there is nothing more to choose", () => {
    const { onPick } = mountMenu({ face: { id: "once", title: "Face" }, items: [] });
    fireEvent.click(screen.getByTestId("approval-grant-face"));
    expect(onPick).toHaveBeenCalledWith("once");
    expect(screen.queryByTestId("approval-grant-caret")).toBeNull();
  });

  it("splits picking the face from opening the other items", () => {
    const { open, onPick } = mountMenu({ face: { id: "once", title: "Face" }, items: [{ id: "chat", title: "Chat" }] });
    fireEvent.click(screen.getByTestId("approval-grant-face"));
    flush();
    expect(onPick).toHaveBeenCalledWith("once");
    expect(open()).toBe(false);

    const caret = screen.getByTestId("approval-grant-caret");
    fireEvent.click(caret);
    flush();
    expect(open()).toBe(true);
    expect(caret.getAttribute("aria-expanded")).toBe("true");
    fireEvent.click(screen.getByTestId("approval-grant-menu").querySelector('[data-offer-id="chat"]')!);
    flush();
    expect(onPick).toHaveBeenLastCalledWith("chat");
    expect(open()).toBe(false);
  });
});

describe("GrantMenu rows", () => {
  it("heads consecutive group members once and separates each change of group", () => {
    const { setOpen } = mountMenu({
      face: { title: "Face" },
      items: [
        { id: "a", title: "A", group: "First" },
        { id: "b", title: "B", group: "First" },
        { id: "c", title: "C", group: "Second" },
        { id: "d", title: "D" },
      ],
    });
    setOpen(true);
    flush();
    const list = screen.getByTestId("approval-grant-menu").querySelector(".den-approval-grant-list")!;
    const rows = [...list.children].map((row) =>
      row.getAttribute("data-offer-id") ??
      (row.getAttribute("data-testid") === "approval-grant-group" ? `group:${row.textContent}` : "sep"));
    expect(rows).toEqual(["group:First", "a", "b", "sep", "group:Second", "c", "sep", "d"]);
  });

  it("shows a held rung's note in place of its coverage and does not pick it", () => {
    const { setOpen, onPick } = mountMenu({
      face: { title: "Face" },
      items: [
        { id: "open", title: "Open", meta: "open coverage", slot: 2 },
        { id: "held", title: "Held", meta: "held coverage", note: "held note", disabled: true, slot: 3 },
      ],
      note: "menu note",
    });
    setOpen(true);
    flush();
    const menu = screen.getByTestId("approval-grant-menu");
    const held = menu.querySelector<HTMLButtonElement>('[data-offer-id="held"]')!;
    const note = held.querySelector<HTMLElement>('[data-testid="approval-grant-item-note"]')!;
    expect(menu.querySelector('[data-offer-id="open"]')?.querySelector('[data-testid="approval-grant-item-meta"]')?.textContent).toBe("open coverage");
    expect(note.textContent).toBe("held note");
    expect(note.id).toBeTruthy();
    expect(held.getAttribute("aria-describedby")).toBe(note.id);
    expect(menu.querySelector('[data-offer-id="open"]')?.getAttribute("aria-describedby")).toBeNull();
    expect(held.textContent).not.toContain("held coverage");
    expect(held.disabled).toBe(true);
    fireEvent.click(held);
    flush();
    expect(onPick).not.toHaveBeenCalled();
    expect(menu.textContent).toContain("menu note");
  });
});

describe("GrantMenu pick", () => {
  it("hands the pick over while the chosen item still holds focus, then closes", () => {
    const [open, setOpen] = createSignal(false);
    let focusedAtPick: Element | null = null;
    const onPick = vi.fn(() => {
      focusedAtPick = document.activeElement;
    });
    const view = render(() => (
      <GrantMenu
        face={{ title: "Other choices" }}
        items={[{ id: "chat", title: "For this chat" }]}
        open={open()}
        onOpenChange={setOpen}
        onPick={onPick}
      />
    ));
    fireEvent.click(assertNamedControl(view.getByTestId("approval-grant-face"), "button"));
    flush();
    const item = screen.getByTestId("approval-grant-menu").querySelector<HTMLButtonElement>("[role=menuitem]")!;
    item.focus();
    fireEvent.click(item);
    flush();
    expect(onPick).toHaveBeenCalledWith("chat");
    expect(focusedAtPick).toBe(item);
    expect(open()).toBe(false);
  });

  it("opens cleanly when items and disabled are reactive signals", async () => {
    const [open, setOpen] = createSignal(false);
    const [disabled] = createSignal(false);
    const [items] = createSignal<MenuProps["items"]>([
      { id: "blocked", title: "Blocked", disabled: true },
      { id: "chat", title: "For this chat" },
    ]);
    render(() => (
      <GrantMenu
        face={{ title: "Other choices" }}
        items={items()}
        disabled={disabled()}
        open={open()}
        onOpenChange={setOpen}
        onPick={() => undefined}
      />
    ));
    fireEvent.click(screen.getByTestId("approval-grant-face"));
    flush();
    await waitFor(() => expect(focusedOffer()).toBe("chat"));
  });
});
