import { describe, expect, it, vi } from "vitest";
import { createSignal, flush } from "solid-js";
import { fireEvent, render, screen } from "@solidjs/testing-library";
import { ProgressStrip } from "./ProgressStrip.tsx";
import type { ProgressStep } from "../api/types.ts";

describe("ProgressStrip", () => {
  it("replaces verification status and its receipt tip on updates", () => {
    const [steps, setSteps] = createSignal<ProgressStep[]>([
      { state: "pending", label: "Build app", verification: { status: "unverified", subject: "Den" } },
    ]);
    render(() => <ProgressStrip steps={steps()} />);
    const status = screen.getByText("Unverified");
    expect(status.getAttribute("data-tip")).toBe("Den");
    expect(status.hasAttribute("title")).toBe(false);

    flush(() => setSteps([{
      state: "done", label: "Build app",
      verification: { status: "verified", subject: "Den", version: "2.0.4", receipt_id: "receipt-1" },
    }]));
    expect(screen.getByText("Verified").getAttribute("data-tip")).toBe("Den · 2.0.4 · receipt-1");
    expect(screen.queryByText("Unverified")).toBeNull();
    expect(screen.getByTestId("progress-strip-item").getAttribute("data-state")).toBe("done");

    flush(() => setSteps([{
      state: "done", label: "Build app",
      verification: { status: "failed", subject: "Den", version: "2.0.4", receipt_id: "receipt-1" },
    }]));
    expect(screen.getByText("Failed")).toBeTruthy();
    expect(screen.queryByText("Verified")).toBeNull();

    flush(() => setSteps([{ state: "done", label: "Build app" }]));
    expect(screen.queryByText("Failed")).toBeNull();
  });

  it("renders block-looking labels with inline formatting at row size", () => {
    const { container } = render(() => <ProgressStrip steps={[
      { state: "pending", label: "## **Synthesis**" },
      { state: "pending", label: "1. Survey dependencies" },
      { state: "pending", label: "> Check the result" },
    ]} />);
    expect(container.querySelector(".markdown-body h2, .markdown-body ol, .markdown-body ul, .markdown-body blockquote")).toBeNull();
    expect(container.querySelector("strong")?.textContent).toBe("Synthesis");
  });

  it("marks only the live checklist as a scrollbar host", () => {
    const { container } = render(() => (
      <ProgressStrip
        steps={[
          { state: "pending", label: "Build the lexer" },
          { state: "pending", label: "Verify the grammar" },
        ]}
      />
    ));

    expect(
      container.querySelector(".progress-strip__body")?.hasAttribute(
        "data-den-scrollport",
      ),
    ).toBe(false);
    expect(
      container.querySelector(".progress-strip__list")?.closest(
        ".progress-strip__list-scroll[data-den-scrollport]",
      ),
    ).toBeTruthy();
    expect(
      container.querySelectorAll("[data-den-scrollport]"),
    ).toHaveLength(1);
  });

  it("uses one scrollbar host for the embedded checklist", () => {
    const { container } = render(() => (
      <ProgressStrip
        embedded
        steps={[{ state: "pending", label: "Build the lexer" }]}
      />
    ));

    expect(
      container.querySelector(".progress-strip__body")?.hasAttribute(
        "data-den-scrollport",
      ),
    ).toBe(false);
    expect(
      container.querySelector(".progress-strip__columns")?.hasAttribute(
        "data-den-scrollport",
      ),
    ).toBe(true);
    expect(
      container.querySelectorAll("[data-den-scrollport]"),
    ).toHaveLength(1);
  });

  it("subscribes to the shared clock only while the turn clock runs", () => {
    const interval = vi.spyOn(globalThis, "setInterval");
    const clear = vi.spyOn(globalThis, "clearInterval");
    const [running, setRunning] = createSignal(true);
    const { unmount } = render(() => (
      <ProgressStrip
        running={running()}
        runningSince="2026-01-01T00:00:00Z"
        steps={[{ state: "pending", label: "Build" }]}
      />
    ));

    const elapsedTimers = interval.mock.calls.flatMap(([, delay], index) =>
      delay === 1000 ? [interval.mock.results[index]?.value] : [],
    );
    expect(elapsedTimers).toHaveLength(1);
    flush(() => setRunning(false));
    expect(clear).toHaveBeenCalledWith(elapsedTimers[0]);

    unmount();
    interval.mockRestore();
    clear.mockRestore();
  });

  it("is hidden when there is no phase chip and no rows", () => {
    render(() => <ProgressStrip steps={[]} />);
    expect(screen.queryByTestId("progress-strip")).toBeNull();
  });

  it("renders the batch phase chip and hides it when closed", () => {
    const { unmount } = render(() => (
      <ProgressStrip batchPhase="integrate" steps={[]} />
    ));
    expect(screen.getByTestId("progress-batch-phase").textContent).toBe(
      "Combining results",
    );
    unmount();
    render(() => <ProgressStrip batchPhase="closed" steps={[]} />);
    expect(screen.queryByTestId("progress-batch-phase")).toBeNull();
  });

  it("renders the coordinator plan checklist with plain and markdown labels", () => {
    render(() => (
      <ProgressStrip
        steps={[
          { state: "pending", label: "Build the lexer" },
          { state: "done", label: "Sketch the **grammar**" },
        ]}
      />
    ));
    expect(screen.getAllByTestId("progress-strip-item")).toHaveLength(2);
    expect(screen.getByText("Build the lexer")).toBeTruthy();
    expect(screen.getByText("grammar")).toBeTruthy();
    const grammar = screen.getByText("grammar");
    expect(grammar.tagName).toBe("STRONG");
  });

  it("keeps row DOM nodes when a fresh-but-identical plan array arrives", () => {
    const [items, setItems] = createSignal<ProgressStep[]>([
      { state: "pending", label: "Build the lexer" },
    ]);
    render(() => <ProgressStrip steps={items()} />);
    const before = screen.getByText("Build the lexer");

    // Identical updates retain the row node.
    flush(() => setItems([{ state: "pending", label: "Build the lexer" }]));
    expect(screen.getByText("Build the lexer")).toBe(before);

    // Rendered state changes replace the node.
    flush(() => setItems([{ state: "done", label: "Build the lexer" }]));
    expect(screen.getByText("Build the lexer")).not.toBe(before);
  });

  it("counts the plan items in the header", () => {
    render(() => (
      <ProgressStrip
        steps={[
          { state: "pending", label: "a" },
          { state: "pending", label: "b" },
        ]}
      />
    ));
    expect(screen.getByTestId("progress-strip-count").textContent).toBe("2");
  });

  it("pins the Worklog opener to the left of the progress header", () => {
    const { container } = render(() => (
      <ProgressStrip
        embedded
        batchPhase="dispatch"
        worklogOpen
        onOpenWorklog={() => undefined}
        steps={[{ state: "pending", label: "Plan" }]}
      />
    ));
    const header = container.querySelector(".progress-strip__header");
    const opener = screen.getByTestId("worklog-open");
    expect(header?.firstElementChild).toBe(opener);
    expect(opener.getAttribute("aria-expanded")).toBe("true");
  });

  it("opens the worklog from its opener", () => {
    let opened = 0;
    render(() => (
      <ProgressStrip embedded onOpenWorklog={() => { opened += 1; }} steps={[{ state: "pending", label: "Plan" }]} />
    ));
    fireEvent.click(screen.getByTestId("worklog-open"));
    expect(opened).toBe(1);
  });

  it("collapses to its header and expands again", () => {
    render(() => <ProgressStrip steps={[{ state: "pending", label: "Plan" }]} />);
    const toggle = screen.getByTestId("progress-strip-toggle");
    expect(screen.getAllByTestId("progress-strip-item")).toHaveLength(1);

    flush(() => fireEvent.click(toggle));
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryAllByTestId("progress-strip-item")).toHaveLength(0);

    flush(() => fireEvent.click(toggle));
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getAllByTestId("progress-strip-item")).toHaveLength(1);
  });

  it("renders an n/a step muted and struck-through", () => {
    render(() => (
      <ProgressStrip
        steps={[
          { state: "done", label: "shipped" },
          { state: "na", label: "dropped scope" },
        ]}
      />
    ));
    const items = screen.getAllByTestId("progress-strip-item");
    const na = items.find((el) => el.getAttribute("data-state") === "na");
    if (!na) throw new Error("expected an n/a item row");
    expect(na.textContent).toContain("dropped scope");
  });

  it("hides elapsed before the first turn (no time banked, not running)", () => {
    render(() => (
      <ProgressStrip
        steps={[{ state: "pending", label: "a" }]}
        activeMs={0}
        running={false}
      />
    ));
    expect(screen.queryByTestId("progress-strip-elapsed")).toBeNull();
  });

  it("shows frozen banked elapsed when paused", () => {
    render(() => (
      <ProgressStrip
        steps={[{ state: "pending", label: "a" }]}
        activeMs={204_000}
        running={false}
      />
    ));
    expect(screen.getByTestId("progress-strip-elapsed").textContent).toBe(
      "3m 24s",
    );
  });

  it("adds the live span to banked time while running", () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      const since = new Date(Date.now() - 5_000).toISOString();
      render(() => (
        <ProgressStrip
          steps={[{ state: "pending", label: "a" }]}
          activeMs={60_000}
          running
          runningSince={since}
        />
      ));
      expect(screen.getByTestId("progress-strip-elapsed").textContent).toBe("1m 5s");
    } finally { vi.useRealTimers(); }
  });

  it("renders the context meter with the window percentage and tooltip", () => {
    render(() => (
      <ProgressStrip
        steps={[{ state: "pending", label: "a" }]}
        contextPrompt={40_000}
        contextWindow={200_000}
        compactionThreshold={140_000}
      />
    ));
    const meter = screen.getByTestId("progress-context-meter");
    expect(meter.textContent).toContain("20%");
    expect(meter.getAttribute("data-tier")).toBe("ok");
    expect(meter.getAttribute("aria-label")).toBe(
      "40,000 / 200,000 tokens (20% of context) · compacts at 140,000",
    );
  });

  it("tips the context meter to warn past the compaction threshold", () => {
    render(() => (
      <ProgressStrip
        steps={[{ state: "pending", label: "a" }]}
        contextPrompt={150_000}
        contextWindow={200_000}
        compactionThreshold={140_000}
      />
    ));
    expect(
      screen.getByTestId("progress-context-meter").getAttribute("data-tier"),
    ).toBe("warn");
  });

  it("marks the context meter critical near the window ceiling", () => {
    render(() => (
      <ProgressStrip
        steps={[{ state: "pending", label: "a" }]}
        contextPrompt={190_000}
        contextWindow={200_000}
      />
    ));
    expect(
      screen.getByTestId("progress-context-meter").getAttribute("data-tier"),
    ).toBe("critical");
  });

  it("hides the context meter when the window is unknown", () => {
    render(() => (
      <ProgressStrip
        steps={[{ state: "pending", label: "a" }]}
        contextPrompt={40_000}
        contextWindow={0}
      />
    ));
    expect(screen.queryByTestId("progress-context-meter")).toBeNull();
  });

  it("keeps completed rows in the embedded panel until archived", () => {
    const [items, setItems] = createSignal<ProgressStep[]>([
      { state: "pending", label: "Ship auth" },
    ]);
    render(() => <ProgressStrip steps={items()} embedded />);
    flush(() => setItems([{ state: "done", label: "Ship auth" }]));
    expect(screen.getByTestId("progress-strip-item")).toBeTruthy();
    expect(screen.getByTestId("progress-strip-item").getAttribute("data-state")).toBe(
      "done",
    );
  });

  it("drops completed rows from the embedded panel once archived in chat", () => {
    const [items] = createSignal<ProgressStep[]>([
      { state: "done", label: "Ship auth" },
    ]);
    const [archived, setArchived] = createSignal(false);
    render(() => (
      <ProgressStrip
        steps={items()}
        embedded
        archivedInTranscript={archived()}
      />
    ));
    expect(screen.getByTestId("progress-strip-item")).toBeTruthy();
    flush(() => setArchived(true));
    expect(screen.queryByTestId("progress-strip-item")).toBeNull();
  });

  it("fades out a row once archived outside the embedded panel", async () => {
    vi.useFakeTimers();
    const [items] = createSignal<ProgressStep[]>([
      { state: "done", label: "Ship auth" },
    ]);
    const [archived, setArchived] = createSignal(false);
    render(() => (
      <ProgressStrip
        steps={items()}
        archivedInTranscript={archived()}
      />
    ));
    const row = () => screen.getByTestId("progress-strip-item");
    expect(row().classList.contains("progress-strip__item--leaving")).toBe(false);

    flush(() => setArchived(true));
    expect(row().classList.contains("progress-strip__item--done")).toBe(true);
    expect(row().classList.contains("progress-strip__item--leaving")).toBe(true);

    await vi.advanceTimersByTimeAsync(240);
    expect(screen.queryByTestId("progress-strip-item")).toBeNull();
    vi.useRealTimers();
  });

  it("keeps a done row visible while the plan is still in flight", () => {
    render(() => (
      <ProgressStrip
        steps={[
          { state: "done", label: "Ship auth" },
          { state: "pending", label: "Verify" },
        ]}
      />
    ));
    expect(screen.getAllByTestId("progress-strip-item")).toHaveLength(2);
  });

  it("counts only open rows in the live header", () => {
    render(() => (
      <ProgressStrip
        steps={[
          { state: "done", label: "a" },
          { state: "pending", label: "b" },
        ]}
      />
    ));
    expect(screen.getByTestId("progress-strip-count").textContent).toBe("1");
  });

  it("renders every embedded checklist row in one scrollable list", () => {
    const items = Array.from({ length: 5 }, (_, i) => ({
      state: "pending" as const,
      label: `Step ${i + 1}`,
    }));
    render(() => <ProgressStrip steps={items} embedded />);
    expect(screen.getByTestId("progress-strip-columns")).toBeTruthy();
    expect(screen.getAllByTestId("progress-strip-item")).toHaveLength(5);
    expect(screen.getByText("Step 5")).toBeTruthy();
  });

  it("renders distinct steps that share a label and follows updated step ordering", () => {
    const [steps, setSteps] = createSignal<ProgressStep[]>([
      { state: "done", label: "Verify" },
      { state: "pending", label: "Verify" },
    ]);
    render(() => <ProgressStrip steps={steps()} />);
    const initial = screen.getAllByTestId("progress-strip-item");
    expect(initial).toHaveLength(2);
    expect(initial.map((el) => el.getAttribute("data-state"))).toEqual(["done", "pending"]);

    flush(() => setSteps([
      { state: "pending", label: "First" },
      { state: "pending", label: "Second" },
    ]));
    flush(() => setSteps([
      { state: "pending", label: "Second" },
      { state: "pending", label: "First" },
    ]));
    const activeLabels = screen
      .getAllByTestId("progress-strip-item")
      .filter((el) => !el.classList.contains("progress-strip__item--leaving"))
      .map((el) => el.querySelector(".progress-strip__label")?.textContent?.trim());
    expect(activeLabels).toEqual(["Second", "First"]);
  });

  it("keeps a disappearing step in its original place while fading out", async () => {
    vi.useFakeTimers();
    try {
      const [steps, setSteps] = createSignal<ProgressStep[]>([
        { state: "pending", label: "Alpha" },
        { state: "pending", label: "Beta" },
        { state: "pending", label: "Gamma" },
      ]);
      render(() => <ProgressStrip steps={steps()} />);

      flush(() => setSteps([
        { state: "pending", label: "Alpha" },
        { state: "pending", label: "Gamma" },
      ]));
      const items = screen.getAllByTestId("progress-strip-item");
      expect(
        items.map((el) => el.querySelector(".progress-strip__label")?.textContent?.trim()),
      ).toEqual(["Alpha", "Beta", "Gamma"]);
      expect(items[1]?.classList.contains("progress-strip__item--leaving")).toBe(true);

      await vi.advanceTimersByTimeAsync(240);
      expect(
        screen
          .getAllByTestId("progress-strip-item")
          .map((el) => el.querySelector(".progress-strip__label")?.textContent?.trim()),
      ).toEqual(["Alpha", "Gamma"]);
    } finally {
      vi.useRealTimers();
    }
  });
});
