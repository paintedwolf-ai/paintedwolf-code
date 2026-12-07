import { cleanup, fireEvent, render, waitFor } from "@solidjs/testing-library";
import { createSignal, flush, untrack } from "solid-js";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import {
  openFind, registerFindableView, resetFindControllerForTests, setFindQuery, setPrimaryFindableView,
} from "../../find/find-controller.ts";
import { listFindRevealHosts } from "../../find/find-reveal.ts";
import { VirtualCardList } from "./VirtualCardList.tsx";
import { ActivityGroupCard } from "../transcript/activity-group/ActivityGroupCard.tsx";
import type { ActivityGroupItem } from "../../chat/transcript/projection/transcript-item-model.ts";
import { createScrollportFixture, unbindTrackedScrollportMotion } from "../../platform/scrolling/scrollport-motion-test-harness.ts";
import type { SharedResizeListener } from "../../layout/shared-resize-observer.ts";

const measurements = vi.hoisted(() => new Map<Element, SharedResizeListener>());
vi.mock("../../layout/shared-resize-observer.ts", () => ({
  observeSharedContentBox: (element: Element, listener: SharedResizeListener) => {
    measurements.set(element,listener);
    return () => measurements.delete(element);
  },
}));

afterEach(() => { cleanup(); unbindTrackedScrollportMotion(); });

describe("bounded card lists", () => {
  // jsdom has no scrolling; a bounded list writes its viewport natively until its scrollbar binds.
  beforeAll(() => {
    HTMLElement.prototype.scrollTo ??= function scrollTo() {};
  });

  it("uses the enclosing scroll viewport for long transcript lists", async () => {
    const view = render(() => <div ref={element => { element.scrollTo = vi.fn(); }} style={{ height: "400px", "overflow-y": "auto" }} data-testid="transcript">
      <VirtualCardList scroll="ancestor" items={Array.from({ length: 10000 }, (_, i) => String(i))} keyOf={item => item} label="Actions">
        {item => <span data-row={item()}>{item()}</span>}
      </VirtualCardList>
    </div>);
    const list = view.getByTestId("virtual-card-list");
    expect(list.style.height).toBe("");
    expect(list.style.overflow).toBe("");
    expect(list.closest("[data-den-scrollport]")).toBeNull();
    const scroller = view.getByTestId("transcript");
    scroller.scrollTop = 4800;
    fireEvent.scroll(scroller);
    await waitFor(() => expect(view.container.querySelector('[data-row="100"]')).not.toBeNull());
    // One viewport of rows plus twelve rows of overscan either side, out of ten thousand.
    expect(view.container.querySelectorAll("[data-row]").length).toBeLessThan(60);
    expect(list.scrollTop).toBe(0);
  });
  it("keeps a row mounted while the window slides past it", async () => {
    const mounts = new Map<string, number>();
    const view = render(() => <div ref={element => { element.scrollTo = vi.fn(); }} style={{ height: "400px", "overflow-y": "auto" }} data-testid="page">
      <VirtualCardList scroll="ancestor" items={Array.from({ length: 1000 }, (_, i) => String(i))} keyOf={item => item} label="Rows" estimateSize={48}>
        {item => {
          const mounted = untrack(item);
          mounts.set(mounted, (mounts.get(mounted) ?? 0) + 1);
          return <span data-row={item()}>{item()}</span>;
        }}
      </VirtualCardList>
    </div>);
    const scroller = view.getByTestId("page");
    await waitFor(() => expect(view.container.querySelector('[data-row="10"]')).not.toBeNull());
    const held = view.container.querySelector('[data-row="10"]');
    // Row 20 at the top keeps row 10 inside the twelve-row overscan while row 0 leaves it.
    scroller.scrollTop = 20 * 48;
    fireEvent.scroll(scroller);
    await waitFor(() => expect(view.container.querySelector('[data-row="0"]')).toBeNull());
    expect(view.container.querySelector('[data-row="10"]')).toBe(held);
    expect(mounts.get("10")).toBe(1);
  });
  it("sizes rows it has not measured from their own estimate", async () => {
    const view = render(() => <VirtualCardList items={Array.from({ length: 100 }, (_, i) => i)} keyOf={item => String(item)} label="Rows"
      estimateSize={item => (item === 0 ? 500 : 20)}>{item => <span>{item()}</span>}</VirtualCardList>);
    const second = view.container.querySelector('[data-index="1"]') as HTMLElement;
    await waitFor(() => expect(second.style.transform).toBe("translateY(500px)"));
  });
  it("prepares a bounded number of rows for a large collapsed list", () => {
    const items = Array.from({ length: 10000 }, (_, i) => ({ id: String(i) }));
    const view = render(() => <details><summary>Actions</summary><VirtualCardList items={items} keyOf={item => item.id} label="Actions">{item => <span data-row={item().id}>{item().id}</span>}</VirtualCardList></details>);
    const rows = view.container.querySelectorAll("[data-row]");
    expect(rows.length).toBeGreaterThan(0);
    expect(rows.length).toBeLessThan(30);
  });
  it("keeps short lists in flow", () => {
    const view = render(() => <VirtualCardList items={["one", "two"]} keyOf={item => item} label="Actions">{item => <span>{item()}</span>}</VirtualCardList>);
    expect(view.queryByTestId("virtual-card-list")).toBeNull();
    expect(view.getByText("one")).toBeTruthy();
    expect(view.getByText("two")).toBeTruthy();
  });
  it("keeps lists below ancestor threshold in flow when scrolling with ancestor", () => {
    const items = Array.from({ length: 50 }, (_, i) => String(i));
    const view = render(() => (
      <VirtualCardList scroll="ancestor" items={items} keyOf={item => item} label="Actions">
        {item => <span data-row={item()}>{item()}</span>}
      </VirtualCardList>
    ));
    expect(view.queryByTestId("virtual-card-list")).toBeNull();
    expect(view.container.querySelectorAll("[data-row]")).toHaveLength(50);
  });
  it("moves following cards when an expanded card grows and ignores hidden geometry", async () => {
    const view=render(()=><VirtualCardList items={Array.from({length:1000},(_,i)=>String(i))} keyOf={item=>item} label="Actions">{item=><span>{item()}</span>}</VirtualCardList>);
    const first=view.container.querySelector('[data-index="0"]')!;
    const second=view.container.querySelector('[data-index="1"]')!;
    measurements.get(first)!({width:640,height:240,borderHeight:240});
    await waitFor(()=>expect((second as HTMLElement).style.transform).toBe("translateY(240px)"));
    measurements.get(first)!({width:0,height:0,borderHeight:0});
    expect((second as HTMLElement).style.transform).toBe("translateY(240px)");
    view.unmount();
    expect(measurements.has(first)).toBe(false);
  });
  it("keeps Find registered for the virtual data until the list is disposed", async () => {
    const view = render(() => (
      <VirtualCardList items={Array.from({ length: 100 }, (_, index) => String(index))}
        keyOf={item => item} label="Actions" corpus={item => item === "99" ? "needle" : ""}>
        {item => <span data-row={item()}>{item()}</span>}
      </VirtualCardList>
    ));
    const unregister = registerFindableView({
      id: "virtual-cards-test", rootEl: () => view.container, scrollMatchIntoView: () => {},
    });
    try {
      const host = listFindRevealHosts().find(candidate => candidate.hostEl() === view.getByTestId("virtual-card-list"));
      expect(host).toBeDefined();
      expect(view.container.querySelector('[data-row="99"]')).toBeNull();

      setPrimaryFindableView("virtual-cards-test");
      flush();
      openFind();
      setFindQuery("needle");
      flush();
      await waitFor(() => expect(host?.remoteMatches?.()).toEqual([{ index: 99, from: 0, to: 6 }]));

      view.unmount();
      expect(listFindRevealHosts()).not.toContain(host);
    } finally {
      unregister();
      resetFindControllerForTests();
      flush();
    }
  });
  it("carries the reader's row across an insertion before the next paint", () => {
    const fixture = createScrollportFixture({ initialScrollTop: 55, clientHeight: 80 });
    fixture.viewport.style.overflowY = "auto";
    document.body.append(fixture.host);
    const [items, setItems] = createSignal(["a", "b", "c"]);
    try {
      const view = render(() => (
        <VirtualCardList scroll="ancestor" keepReadingPosition items={items()} keyOf={item => item} label="Actions">
          {item => <div data-row={item()} ref={(element) => {
            element.getBoundingClientRect = () => {
              const index = [...(element.parentElement?.children ?? [])].indexOf(element);
              return new DOMRect(0, index * 40 - fixture.viewport.scrollTop, 100, 40);
            };
          }}>{item()}</div>}
        </VirtualCardList>
      ), { container: fixture.viewport.firstElementChild as HTMLElement });
      const held = view.container.querySelector('[data-row="b"]')!;
      const top = held.getBoundingClientRect().top;
      expect(top).toBe(-15);

      setItems(["earlier", "a", "b", "c"]);
      flush();

      expect(view.container.querySelector('[data-row="b"]')).toBe(held);
      expect(fixture.viewport.scrollTop).toBe(95);
      expect(held.getBoundingClientRect().top).toBe(top);
    } finally {
      cleanup();
      fixture.host.remove();
    }
  });
  it("holds a bounded list in a scrollport frame, the viewport scrolling the rows", () => {
    const view = render(() => <VirtualCardList items={Array.from({ length: 100 }, (_, i) => String(i))} keyOf={item => item} label="Rows">{item => <span>{item()}</span>}</VirtualCardList>);
    const viewport = view.getByTestId("virtual-card-list");
    expect(viewport.classList.contains("den-scrollport__viewport")).toBe(true);
    expect(viewport.getAttribute("aria-label")).toBe("Rows");
    expect(viewport.tabIndex).toBe(0);
    const frame = viewport.parentElement!;
    expect(frame.getAttribute("data-den-scrollport")).toBe("y");
    expect(frame.style.height).toBe("min(26rem, 50vh)");
    expect(viewport.querySelector('[data-index="0"]')).not.toBeNull();
  });

  it("drops removed virtual rows cleanly when shrinking and reflects same-key item updates", () => {
    type Row = { key: string; text: string };
    const makeRows = (start: number, end: number): Row[] =>
      Array.from({ length: end - start }, (_, index) => {
        const id = start + index;
        return { key: `row-${id}`, text: `v1-${id}` };
      });
    const [items, setItems] = createSignal<Row[]>(makeRows(0, 30));
    const view = render(() => (
      <VirtualCardList items={items()} keyOf={item => item.key} label="Rows">
        {item => <span data-row={item().key}>{item().text}</span>}
      </VirtualCardList>
    ));
    const viewport = view.getByTestId("virtual-card-list");
    expect(viewport.querySelector('[data-virtual-key="row-0"]')?.textContent).toBe("v1-0");
    expect(viewport.querySelector('[data-virtual-key="row-1"]')?.textContent).toBe("v1-1");

    // Shrink while the mounted virtual range covers the removed leading rows.
    const shrunk = makeRows(3, 30);
    setItems(shrunk);
    flush();

    expect(viewport.querySelector('[data-virtual-key="row-0"]')).toBeNull();
    expect(viewport.querySelector('[data-virtual-key="row-1"]')).toBeNull();
    expect(viewport.querySelector('[data-virtual-key="row-2"]')).toBeNull();
    expect(viewport.querySelector('[data-virtual-key="row-3"]')?.textContent).toBe("v1-3");

    // Replace an item under the same key and verify the reader sees its new content.
    setItems(shrunk.map(row => (row.key === "row-3" ? { key: "row-3", text: "v2-3" } : row)));
    flush();

    expect(viewport.querySelector('[data-virtual-key="row-3"]')?.textContent).toBe("v2-3");
  });

  it("remeasures an ancestor-scrolling list when a disclosure inside a sibling ActivityGroupCard toggles", async () => {
    const groupItem: ActivityGroupItem = {
      kind: "activity_group",
      key: "ag-sibling",
      anchorMessageId: "a1",
      headline: "Read main.go",
      sectionOrder: ["activities"],
      entries: [
        {
          kind: "tool",
          part: {
            id: "tool-1",
            toolCallId: "c1",
            assistantMessageId: "a1",
            messageId: "m1",
            tool: "read",
            kind: "read",
            args: { path: "main.go" },
            status: "completed",
            output: "package main",
          },
        },
      ],
      approvals: [],
      folds: [],
      filesOmitted: 0,
    };

    let listTop = 40;
    const view = render(() => (
      <div
        ref={(element) => {
          element.scrollTo = vi.fn();
          element.getBoundingClientRect = () => new DOMRect(0, 0, 600, 400);
        }}
        style={{ height: "400px", "overflow-y": "auto" }}
        data-testid="shared-scroller"
      >
        <ActivityGroupCard
          item={groupItem}
          taskMatches={new Map()}
          sessionWorkers={[]}
          messages={[]}
          sessionId="s-vcl-sibling"
        />
        <VirtualCardList
          scroll="ancestor"
          items={Array.from({ length: 100 }, (_, i) => String(i))}
          keyOf={(item) => item}
          label="Rows"
          estimateSize={48}
        >
          {(item) => <span data-row={item()}>{item()}</span>}
        </VirtualCardList>
      </div>
    ));

    const scroller = view.getByTestId("shared-scroller");
    const list = view.getByTestId("virtual-card-list");
    list.getClientRects = () => ({ length: 1 } as DOMRectList);
    list.getBoundingClientRect = () => new DOMRect(0, listTop - scroller.scrollTop, 600, 4800);

    // Let mount-time microtask + rAF origin measurement finish before scrolling away from row 0.
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    scroller.scrollTop = 1800;
    fireEvent.scroll(scroller);
    await waitFor(() => {
      expect(view.container.querySelector('[data-row="36"]')).not.toBeNull();
      expect(view.container.querySelector('[data-row="0"]')).toBeNull();
    });

    // Opening the disclosure inside the sibling ActivityGroupCard shifts the list down to y=1800,
    // so only the bubbling disclosure-layout event can trigger VirtualCardList's origin re-measure.
    listTop = 1800;
    const toggle = view.container.querySelector<HTMLButtonElement>(
      '[data-testid="activity-group-card"] button.den-transcript-disclosure-toggle',
    )!;
    fireEvent.click(toggle);
    flush();

    expect(view.container.querySelector('[data-row="0"]')).not.toBeNull();
  });
});
