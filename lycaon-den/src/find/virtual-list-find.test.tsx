import { afterEach, describe, expect, it, vi } from "vitest";
import { createSignal } from "solid-js";
import { render, screen } from "@solidjs/testing-library";
import {
  findController,
  findMatchCount,
  formatFindCountLabel,
  openFind,
  resetFindControllerForTests,
  setFindQuery,
} from "./find-controller.ts";
import { bindFindableView } from "./use-findable-view.ts";
import { bindVirtualListFind } from "./virtual-list-find.ts";
import { FindBar } from "./FindBar.tsx";

afterEach(() => {
  vi.useRealTimers();
  resetFindControllerForTests();
  document.body.replaceChildren();
});

type Item = { id: string; text: string; fail?: boolean };

function VirtualHost(props: { items: readonly Item[] }) {
  const [root, setRoot] = createSignal<HTMLElement | null>(null);
  bindFindableView({ id: "virtual-test-view", root });
  bindVirtualListFind({
    items: () => props.items,
    host: () => root() ?? undefined,
    enabled: () => true,
    search: async (item, query) => {
      if (item.fail) throw new Error("unreadable item");
      const at = item.text.indexOf(query);
      return at >= 0 ? [{ from: at, to: at + query.length }] : [];
    },
    reveal: () => {},
  });
  return (
    <>
      <FindBar />
      <div data-testid="virtual-root" ref={setRoot} />
    </>
  );
}

describe("bindVirtualListFind error isolation", () => {
  it("skips an unreadable item, keeps matches from other items, and marks results incomplete", async () => {
    vi.useFakeTimers();
    const items: Item[] = [
      { id: "a", text: "alpha needle one" },
      { id: "b", text: "broken needle", fail: true },
      { id: "c", text: "gamma needle two" },
    ];
    render(() => <VirtualHost items={items} />);
    const root = screen.getByTestId("virtual-root");
    root.dispatchEvent(new FocusEvent("focusin", { bubbles: true }));
    openFind();
    setFindQuery("needle");

    await vi.advanceTimersByTimeAsync(150);

    expect(findController.matches()).toHaveLength(2);
    const count = findMatchCount();
    expect(count.total).toBe(2);
    expect(formatFindCountLabel(count)).toContain("incomplete");
    expect(screen.getByTestId("find-bar-count").textContent).toContain("incomplete");
  });
});
