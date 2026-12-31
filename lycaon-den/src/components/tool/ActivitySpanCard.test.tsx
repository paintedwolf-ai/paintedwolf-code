import { clickAndCommit } from "../../test/tool-surface-fixture.ts";
import { disclosureToggle, isDisclosureOpen, expectSameCollapsedFace } from "../../test/transcript-disclosure-fixture.ts";

import { createSignal, flush } from "solid-js";
import type { ComponentProps } from "@solidjs/web";
import { afterEach, describe, expect, it, vi } from "vitest";
import { render, waitFor } from "@solidjs/testing-library";
import { ActivitySpanCard as ActivitySpanCardView } from "./ActivitySpanCard.tsx";
import { ToolPartCard } from "./ToolPartCard.tsx";
import { TranscriptDiffGroup } from "../transcript/TranscriptDiffGroup.tsx";
import { foldFileEdits  } from "../../chat/file-edit/file-edit-fold.ts";
import {
  createTranscriptDisclosureStore,
  TranscriptDisclosureProvider,
} from "../../chat/transcript/presentation/disclosure-state.tsx";
import { transcriptDisclosureKey } from "../../chat/transcript/presentation/transcript-disclosure-key.ts";
import type { ToolPartView } from "../../chat/tool/tool-part-model.ts";
import type { ActivitySpanEntry } from "../../chat/transcript/projection/transcript-item-model.ts";
import {
  clearTranscriptEntryMemory,
  hasTranscriptEntryMemory,
  rememberTranscriptEntry,
  activitySpanEnterFadeKey,
} from "../../chat/transcript/presentation/transcript-entry.ts";
import { fileEditPreviewFixture, fileEditStepsFromParts } from "../../test/file-edit-fixture.ts";

function ActivitySpanCard(
  props: Omit<ComponentProps<typeof ActivitySpanCardView>, "renderToolEntry">,
) {
  return (
    <ActivitySpanCardView
      {...props}
      renderToolEntry={(part) => (
        <ToolPartCard
          part={part()}
          sessionId={props.sessionId}
        />
      )}
    />
  );
}

const parts: ToolPartView[] = [
  {
    id: "r1",
    toolCallId: "r1",
    assistantMessageId: "assistant-message",
    messageId: "m1",
    tool: "read",
    kind: "read",
    status: "completed",
    title: "main.go",
    args: { path: "main.go" },
    output: "package main",
    error: null,
  },
  {
    id: "r2",
    toolCallId: "r2",
    assistantMessageId: "assistant-message",
    messageId: "m1",
    tool: "read",
    kind: "read",
    status: "completed",
    title: "handler.go",
    args: { path: "handler.go" },
    output: "package handler",
    error: null,
  },
];

const entries: ActivitySpanEntry[] = parts.map((part) => ({
  kind: "tool",
  part,
}));

afterEach(() => {
  vi.useRealTimers();
  clearTranscriptEntryMemory();
});

describe("ActivitySpanCard live layout", () => {
  it("keeps output links mounted when entries are rebuilt", () => {
    const [current, setCurrent] = createSignal(entries);
    const { container } = render(() => (
      <ActivitySpanCard label="read" entries={current()} />
    ));
    clickAndCommit(container.querySelector(".den-activity-span > .den-transcript-disclosure-header")!);
    clickAndCommit(container.querySelector(".den-tool-part > .den-transcript-disclosure-header")!);
    const output = container.querySelector('[data-testid="action-link-output"]');
    expect(output).not.toBeNull();
    setCurrent(parts.map((part) => ({ kind: "tool", part: { ...part } })));
    flush();
    expect(container.querySelector('[data-testid="action-link-output"]')).toBe(output);
  });
});

describe("ActivitySpanCard status and failures", () => {
  const withStatus = (
    part: ToolPartView,
    status: ToolPartView["status"],
  ): ActivitySpanEntry => ({ kind: "tool", part: { ...part, status } });

  const dotStatus = (span: ActivitySpanEntry[]): string | null => {
    const { container } = render(() => (
      <ActivitySpanCard label="read" entries={span} />
    ));
    return container
      .querySelector('[data-testid="activity-span-card"]')
      ?.getAttribute("data-status") ?? null;
  };

  it("takes the status from the newest settled row", () => {
    expect(
      dotStatus([withStatus(parts[0]!, "error"), withStatus(parts[1]!, "completed")]),
    ).toBe("done");
    expect(
      dotStatus([withStatus(parts[0]!, "completed"), withStatus(parts[1]!, "error")]),
    ).toBe("error");
    expect(
      dotStatus([withStatus(parts[0]!, "error"), withStatus(parts[1]!, "running")]),
    ).toBe("running");
  });

  it("keeps one running cue across brief gaps while reporting the actual status", () => {
    vi.useFakeTimers();
    const active = [withStatus(parts[0]!, "running"), withStatus(parts[1]!, "completed")];
    const [current, setCurrent] = createSignal(active);
    const { container } = render(() => <ActivitySpanCard label="read" entries={current()} />);
    const card = container.querySelector('[data-testid="activity-span-card"]')!;
    const cue = card.querySelector(".den-activity-span-running");
    expect(cue).not.toBeNull();
    const toggle = disclosureToggle(card);
    toggle.focus();
    const activeName = toggle.ariaLabel;
    vi.advanceTimersByTime(80);
    flush(() => setCurrent(entries));
    const settledName = toggle.ariaLabel;
    expect(settledName).not.toBe(activeName);
    expect(card.getAttribute("data-status")).toBe("done");
    vi.advanceTimersByTime(80);
    flush(() => setCurrent(active));
    expect(toggle.ariaLabel).toBe(activeName);
    vi.advanceTimersByTime(260);
    flush(() => setCurrent(entries));
    expect(card.querySelector(".den-activity-span-running")).toBe(cue);
    expect(card.getAttribute("data-running-cue")).toBe("visible");
    vi.advanceTimersByTime(80);
    flush();
    expect(card.getAttribute("data-running-cue")).toBe("leaving");
    vi.advanceTimersByTime(120);
    flush();
    expect(document.activeElement).toBe(toggle);
    expect(toggle.ariaLabel).toBe(settledName);
    expect(card.querySelector(".den-activity-span-running")).toBeNull();
    expect(card.hasAttribute("data-running-cue")).toBe(false);
  });

  it("clears a fading cue immediately on failure and never replays it", () => {
    vi.useFakeTimers();
    const [current, setCurrent] = createSignal([withStatus(parts[0]!, "running")]);
    const { container } = render(() => <ActivitySpanCard label="read" entries={current()} />);
    const card = container.querySelector('[data-testid="activity-span-card"]')!;
    vi.advanceTimersByTime(600);
    flush(() => setCurrent(entries));
    expect(card.getAttribute("data-running-cue")).toBe("leaving");
    flush(() => setCurrent([withStatus(parts[0]!, "error")]));
    expect(card.hasAttribute("data-running-cue")).toBe(false);
    expect(card.querySelector('[data-testid="activity-span-failed"]')).toBeTruthy();
    flush(() => setCurrent([withStatus(parts[0]!, "running")]));
    vi.advanceTimersByTime(150);
    flush();
    expect(card.getAttribute("data-running-cue")).toBe("visible");
  });

  it("shows the running status after the sequence in an activity group section", () => {
    const { container } = render(() => (
      <ActivitySpanCard label="read" entries={[withStatus(parts[0]!, "running")]} chrome="section" sequence="Reading files" />
    ));
    const row = container.querySelector(".den-activity-span-chicklet--section")!;
    expect(row.firstElementChild?.classList.contains("den-activity-span-chip")).toBe(true);
    expect(row.querySelector(".den-activity-span-running")?.textContent).toBe("Running");
    expect([...row.children].map((child) => child.className)).toEqual([
      "den-activity-span-chip", "den-activity-span-hint den-activity-span-hint--inline", "den-activity-span-running", "den-disclosure-chevron",
    ]);
  });

  it("omits the failure chip when nothing failed", () => {
    const { container } = render(() => (
      <ActivitySpanCard label="read" entries={entries} />
    ));
    expect(
      container.querySelector('[data-testid="activity-span-failed"]'),
    ).toBeNull();
  });
});

describe("ActivitySpanCard", () => {
  it("renders collapsed span chip with count", () => {
    const { container } = render(() => (
      <ActivitySpanCard
        label="read"
        entries={entries}
      />
    ));
    const span = container.querySelector('[data-testid="activity-span-card"]');
    expect(span).toBeTruthy();
    expect(span?.getAttribute("data-count")).toBe("2");
    expect(disclosureToggle(span).textContent).toBe("Read×2");
  });

  it("renders a singleton through the same span without a redundant count", () => {
    const { container } = render(() => (
      <ActivitySpanCard
        label="investigating"
        entries={[entries[0]!]}
      />
    ));
    const span = container.querySelector('[data-testid="activity-span-card"]');
    expect(span?.getAttribute("data-count")).toBe("1");
    expect(disclosureToggle(span).getAttribute("aria-label")).toBe(
      "Investigating, done",
    );
    expect(span?.querySelector(".den-activity-span-count")).toBeNull();
  });

  it("opens the sole tool use when its activity card is opened", async () => {
    const store = createTranscriptDisclosureStore();
    const { container } = render(() => (
      <TranscriptDisclosureProvider value={store}>
        <ActivitySpanCard
          label="investigating"
          entries={[entries[0]!]}
          sessionId="s1"
          entryKey="r1"
        />
      </TranscriptDisclosureProvider>
    ));
    const span = container.querySelector(
      '[data-testid="activity-span-card"]',
    ) as HTMLElement;

    clickAndCommit(disclosureToggle(span));
    expect(isDisclosureOpen(span)).toBe(true);
    const tool = container.querySelector(
      ".den-activity-span-items .den-tool-part",
    ) as HTMLElement;
    expect(tool).not.toBeNull();
    await waitFor(() => expect(isDisclosureOpen(tool)).toBe(true));
    expect(store.isOpen(transcriptDisclosureKey.activitySpan("r1"))).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.tool("r1"))).toBe(true);
  });

  it("renders an activity card for mixed investigation", () => {
    const mixed: ActivitySpanEntry[] = [
      ...entries,
      {
        kind: "tool",
        part: {
          id: "g1",
          toolCallId: "g1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "grep",
          kind: "generic",
          status: "completed",
          title: "TODO",
          args: { pattern: "TODO", path: "." },
          output: "ok",
          error: null,
        },
      },
      {
        kind: "tool",
        part: {
          id: "g2",
          toolCallId: "g2",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "grep",
          kind: "generic",
          status: "completed",
          title: "FIXME",
          args: { pattern: "FIXME", path: "." },
          output: "ok",
          error: null,
        },
      },
    ];
    const { container } = render(() => (
      <ActivitySpanCard
        label="investigating"
        entries={mixed}
      />
    ));
    const span = container.querySelector('[data-testid="activity-span-card"]');
    expect(span?.getAttribute("data-count")).toBe("4");
    expect(disclosureToggle(span).getAttribute("aria-label")).toBe(
      "Investigating, done, 4 actions",
    );
  });

  it("keeps span arrival state independent from nested rows", () => {
    rememberTranscriptEntry("s1", "r1");
    const { container } = render(() => (
      <ActivitySpanCard
        label="terminal"
        entries={entries}
        sessionId="s1"
        entryKey="r1"
      />
    ));
    const span = container.querySelector('[data-testid="activity-span-card"]');
    expect(span?.classList.contains("den-enter-fade")).toBe(true);
    expect(
      hasTranscriptEntryMemory("s1", activitySpanEnterFadeKey("r1")),
    ).toBe(true);
  });

  it("fades in on first appearance", () => {
    const { container } = render(() => (
      <ActivitySpanCard
        label="terminal"
        entries={entries}
        sessionId="s1"
        entryKey="r1"
      />
    ));
    const span = container.querySelector('[data-testid="activity-span-card"]');
    expect(span?.classList.contains("den-enter-fade")).toBe(true);
  });

  it("expanding the span does not expand the first child card", () => {
    // Span and row disclosures use separate keys in the shared store.
    const store = createTranscriptDisclosureStore();
    const renderSpan = () =>
      render(() => (
        <TranscriptDisclosureProvider value={store}>
          <ActivitySpanCard
            label="read"
            entries={entries}
            sessionId="s1"
            entryKey="r1"
          />
        </TranscriptDisclosureProvider>
      ));

    const first = renderSpan();
    const span = first.container.querySelector(
      '[data-testid="activity-span-card"]',
    ) as HTMLElement;
    clickAndCommit(disclosureToggle(span));
    expect(isDisclosureOpen(span)).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.activitySpan("r1"))).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.tool("r1"))).toBe(false);
    const firstChild = first.container.querySelector(
      '.den-activity-span-items .den-tool-part[data-tool-call-id="r1"]',
    ) as HTMLElement | null;
    expect(firstChild).not.toBeNull();
    expect(isDisclosureOpen(firstChild!)).toBe(false);

    // Key isolation holds across unmount and remount against the same store.
    first.unmount();
    expect(store.isOpen(transcriptDisclosureKey.activitySpan("r1"))).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.tool("r1"))).toBe(false);

    const remounted = renderSpan();
    const remountedSpan = remounted.container.querySelector(
      '[data-testid="activity-span-card"]',
    ) as HTMLElement;
    const remountedFirstChild = remounted.container.querySelector(
      '.den-activity-span-items .den-tool-part[data-tool-call-id="r1"]',
    ) as HTMLElement | null;
    expect(isDisclosureOpen(remountedSpan)).toBe(true);
    expect(remountedFirstChild).not.toBeNull();
    expect(isDisclosureOpen(remountedFirstChild!)).toBe(false);

    clickAndCommit(disclosureToggle(remountedFirstChild!));
    expect(isDisclosureOpen(remountedFirstChild!)).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.activitySpan("r1"))).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.tool("r1"))).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.tool("r2"))).toBe(false);
    remounted.unmount();
  });

  it("keeps nested tool rows mounted across streaming entry patches", () => {
    const [streamEntries, setStreamEntries] = createSignal<ActivitySpanEntry[]>([
      {
        kind: "tool",
        part: {
          id: "r1",
          toolCallId: "r1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "read",
          kind: "read",
          status: "running",
          title: "main.go",
          args: { path: "main.go" },
          output: "",
          error: null,
        },
      },
      {
        kind: "tool",
        part: {
          id: "r2",
          toolCallId: "r2",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "read",
          kind: "read",
          status: "running",
          title: "handler.go",
          args: { path: "handler.go" },
          output: "",
          error: null,
        },
      },
    ]);
    const { container } = render(() => (
      <ActivitySpanCard
        label="read"
        entries={streamEntries()}
        sessionId="s1"
        entryKey="r1"
      />
    ));
    clickAndCommit(disclosureToggle(container.querySelector('[data-testid="activity-span-card"]')));
    const before = container.querySelector(
      '.den-activity-span-items .den-tool-part',
    ) as HTMLElement;
    expect(before).toBeTruthy();
    expect(before.getAttribute("data-status")).toBe("running");

    setStreamEntries([
      {
        kind: "tool",
        part: {
          id: "r1",
          toolCallId: "r1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "read",
          kind: "read",
          status: "completed",
          title: "main.go",
          args: { path: "main.go" },
          output: "package main",
          error: null,
        },
      },
      {
        kind: "tool",
        part: {
          id: "r2",
          toolCallId: "r2",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "read",
          kind: "read",
          status: "running",
          title: "handler.go",
          args: { path: "handler.go" },
          output: "",
          error: null,
        },
      },
    ]);
    flush();

    const after = container.querySelector(
      '.den-activity-span-items .den-tool-part',
    ) as HTMLElement;
    // Stable DOM identity preserves disclosure and fade state.
    expect(after).toBe(before);
    expect(after.getAttribute("data-status")).toBe("done");
  });

  it("keeps meta-span rows mounted across entry patches", () => {
    const [mixed, setMixed] = createSignal<ActivitySpanEntry[]>([
      ...entries.map((entry) =>
        entry.kind === "tool"
          ? {
              kind: "tool" as const,
              part: { ...entry.part, status: "running" as const, output: "" },
            }
          : entry,
      ),
      {
        kind: "tool",
        part: {
          id: "g1",
          toolCallId: "g1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "grep",
          kind: "generic",
          status: "running",
          title: "TODO",
          args: { pattern: "TODO", path: "." },
          output: "",
          error: null,
        },
      },
      {
        kind: "tool",
        part: {
          id: "g2",
          toolCallId: "g2",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "grep",
          kind: "generic",
          status: "running",
          title: "FIXME",
          args: { pattern: "FIXME", path: "." },
          output: "",
          error: null,
        },
      },
    ]);
    const { container } = render(() => (
      <ActivitySpanCard
        label="investigating"
        entries={mixed()}
        sessionId="s1"
        entryKey="r1"
      />
    ));
    clickAndCommit(disclosureToggle(container.querySelector('[data-testid="activity-span-card"]')));
    const before = container.querySelector(
      ".den-activity-span-items .den-tool-part",
    ) as HTMLElement;
    expect(before).toBeTruthy();
    expect(before.getAttribute("data-status")).toBe("running");
    const fading = before.classList.contains("den-enter-fade");

    setMixed(
      mixed().map((entry) => {
        if (entry.kind !== "tool") return entry;
        return {
          kind: "tool",
          part: {
            ...entry.part,
            status: "completed",
            output: entry.part.output || "ok",
          },
        };
      }),
    );
    flush();

    const after = container.querySelector(
      ".den-activity-span-items .den-tool-part",
    ) as HTMLElement;
    expect(after).toBe(before);
    expect(after.classList.contains("den-enter-fade")).toBe(fading);
    expect(after.getAttribute("data-status")).toBe("done");
  });

  it("renders index warming activity inside a web research span", () => {
    const webEntries: ActivitySpanEntry[] = [
      {
        kind: "tool",
        part: {
          id: "ws1",
          toolCallId: "ws1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "web_search",
          kind: "generic",
          status: "completed",
          title: "solid virtualizer",
          args: { query: "solid virtualizer" },
          output: "ok",
          error: null,
        },
      },
      {
        kind: "index_warming",
        key: "iw1",
        meta: { trigger: "declared_url", tier: "crawl", topic: "docs.example", pages: 3 },
      },
    ];
    const { container } = render(() => (
      <ActivitySpanCard
        label="web research"
        entries={webEntries}
      />
    ));
    const span = container.querySelector('[data-testid="activity-span-card"]');
    expect(span?.getAttribute("data-tool")).toBe("web research");
    expect(span?.getAttribute("data-count")).toBe("2");
    clickAndCommit(disclosureToggle(span));
    expect(
      container.querySelector('[data-testid="index-warming-chicklet"]'),
    ).toBeTruthy();
  });

  it("opens an index warming row as one of the span's accordion rows", () => {
    const webEntries: ActivitySpanEntry[] = [
      { kind: "tool", part: parts[0]! },
      { kind: "index_warming", key: "iw-accordion", meta: { trigger: "fetch", tier: "crawl", hosts: ["docs.example"], pages: 2 } },
    ];
    const { container } = render(() => (
      <ActivitySpanCard label="web research" entries={webEntries} sessionId="s1" entryKey="iw-span" />
    ));
    clickAndCommit(disclosureToggle(container.querySelector('[data-testid="activity-span-card"]')));
    const tool = container.querySelector<HTMLElement>(".den-activity-span-items [data-testid='action-card']")!;
    const warming = container.querySelector<HTMLElement>("[data-testid='index-warming-chicklet']")!;
    expect(warming.querySelector(".den-row-mark")).toBeTruthy();
    expect(warming.querySelector(".den-tool-chicklet-caret")).toBeNull();
    clickAndCommit(disclosureToggle(tool));
    expect(isDisclosureOpen(tool)).toBe(true);
    clickAndCommit(disclosureToggle(warming));
    expect(isDisclosureOpen(warming)).toBe(true);
    expect(isDisclosureOpen(tool)).toBe(false);
  });

  it("marks activity-span rows with plus/minus and keeps the caret on the span header", () => {
    const { container } = render(() => (
      <ActivitySpanCard
        label="read"
        entries={entries}
      />
    ));
    const caret = container.querySelector(
      ".den-activity-span > .den-transcript-disclosure-header .den-tool-chicklet-caret",
    );
    expect(caret).toBeTruthy();
    expect(caret?.parentElement?.className).toBe("den-activity-span-chicklet");
    clickAndCommit(disclosureToggle(container.querySelector('[data-testid="activity-span-card"]')));
    const rows = container.querySelectorAll(".den-activity-span-items .den-tool-part");
    expect(rows).toHaveLength(2);
    for (const row of rows) {
      expect(row.querySelector(".den-row-mark")).toBeTruthy();
      expect(row.querySelector(".den-tool-chicklet-caret")).toBeNull();
    }
  });

  it("opens one row at a time — a second row closes the first", () => {
    const { container } = render(() => (
      <ActivitySpanCard
        label="read"
        entries={entries}
        sessionId="s1"
        entryKey="r1"
      />
    ));
    clickAndCommit(disclosureToggle(container.querySelector('[data-testid="activity-span-card"]')));
    const rows = [
      ...container.querySelectorAll(".den-activity-span-items .den-tool-part"),
    ] as HTMLElement[];
    expect(rows).toHaveLength(2);
    expect(rows.filter((r) => isDisclosureOpen(r))).toHaveLength(0);

    clickAndCommit(disclosureToggle(rows[0]!));
    expect(isDisclosureOpen(rows[0]!)).toBe(true);
    expect(isDisclosureOpen(rows[1]!)).toBe(false);

    clickAndCommit(disclosureToggle(rows[1]!));
    expect(isDisclosureOpen(rows[0]!)).toBe(false);
    expect(isDisclosureOpen(rows[1]!)).toBe(true);

    clickAndCommit(disclosureToggle(rows[1]!));
    expect(rows.filter((r) => isDisclosureOpen(r))).toHaveLength(0);
  });

  it("renders a mixed investigating span as flat rows", () => {
    const mixed: ActivitySpanEntry[] = [
      ...entries,
      {
        kind: "tool",
        part: {
          id: "g1",
          toolCallId: "g1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "grep",
          kind: "generic",
          status: "completed",
          title: "TODO",
          args: { pattern: "TODO", path: "." },
          output: "ok",
          error: null,
        },
      },
      {
        kind: "tool",
        part: {
          id: "g2",
          toolCallId: "g2",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "grep",
          kind: "generic",
          status: "completed",
          title: "FIXME",
          args: { pattern: "FIXME", path: "." },
          output: "ok",
          error: null,
        },
      },
    ];
    const { container } = render(() => (
      <ActivitySpanCard
        label="investigating"
        entries={mixed}
      />
    ));
    const span = container.querySelector(
      '[data-testid="activity-span-card"]',
    ) as HTMLElement;
    expect(span.getAttribute("data-count")).toBe("4");
    clickAndCommit(disclosureToggle(span));

    const rows = [
      ...container.querySelectorAll(".den-activity-span-items .den-tool-part"),
    ];
    expect(rows.map((r) => r.getAttribute("data-tool"))).toEqual([
      "read",
      "read",
      "grep",
      "grep",
    ]);
    for (const row of rows) {
      expect(row.parentElement?.className).toBe("den-activity-span-item");
    }
  });

  it("renders a mixed editing span as flat rows", () => {
    const mixed: ActivitySpanEntry[] = [
      {
        kind: "tool",
        part: {
          id: "w1",
          toolCallId: "w1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "write",
          kind: "write",
          status: "completed",
          title: "a.go",
          args: { path: "a.go" },
          output: "ok",
          error: null,
          fileEdits: [fileEditPreviewFixture({ path: "a.go", before: "", after: "a" })],
        },
      },
      {
        kind: "tool",
        part: {
          id: "e1",
          toolCallId: "e1",
          assistantMessageId: "assistant-message",
          messageId: "m1",
          tool: "edit",
          kind: "write",
          status: "completed",
          title: "c.go",
          args: { path: "c.go" },
          output: "ok",
          error: null,
          fileEdits: [fileEditPreviewFixture({ path: "c.go", before: "x", after: "y" })],
        },
      },
    ];
    const { container } = render(() => (
      <ActivitySpanCard
        label="editing"
        entries={mixed}
      />
    ));
    const span = container.querySelector(
      '[data-testid="activity-span-card"]',
    ) as HTMLElement;
    expect(span.getAttribute("data-tool")).toBe("editing");
    clickAndCommit(disclosureToggle(span));

    expect(
      [...container.querySelectorAll(".den-activity-span-items .den-tool-part")].map(
        (r) => r.getAttribute("data-tool"),
      ),
    ).toEqual(["write", "edit"]);
  });

  it("opens a write row while the turn's diff group shows the same file", async () => {
    const writes: ToolPartView[] = ["package.json", "src/db.js"].map((path, i) => ({
      id: `a1:w${i}`,
      toolCallId: `w${i}`,
      assistantMessageId: "a1",
      messageId: "m1",
      tool: "write",
      kind: "write",
      status: "completed",
      title: path,
      args: { path, content: "{}" },
      output: "ok",
      error: null,
      fileEdits: [fileEditPreviewFixture({ path, before: null, after: "{}" })],
    }));
    const store = createTranscriptDisclosureStore();
    const { container } = render(() => (
      <TranscriptDisclosureProvider value={store}>
        <ActivitySpanCard
          label="making changes"
          entries={writes.map((part) => ({ kind: "tool", part }))}
          sessionId="s1"
          entryKey="span-w"
        />
        <TranscriptDiffGroup
          folds={foldFileEdits(fileEditStepsFromParts(writes))}
          sessionId="s1"
          entryKey="turn-diffs"
        />
      </TranscriptDisclosureProvider>
    ));
    clickAndCommit(container.querySelector(".den-activity-span > .den-transcript-disclosure-header")!);
    const diffGroup = container.querySelector(".den-diff-group") as HTMLElement;
    clickAndCommit(container.querySelector(".den-diff-group > .den-transcript-disclosure-header")!);
    const row = container.querySelector('.den-tool-part[data-tool-call-id="w0"]') as HTMLElement;
    clickAndCommit(disclosureToggle(row));
    await waitFor(() => expect(isDisclosureOpen(row)).toBe(true));
    expect(store.isOpen(transcriptDisclosureKey.tool(writes[0]!.id))).toBe(true);
    expect(store.isOpen(transcriptDisclosureKey.diffGroup("turn-diffs"))).toBe(true);
    expect(isDisclosureOpen(diffGroup)).toBe(true);
  });

  it("renders 16 entries in natural flow without virtualizing or expanding beyond contained changes", () => {
    const sixteenEntries: ActivitySpanEntry[] = Array.from({ length: 16 }, (_, i) => ({
      kind: "tool",
      part: {
        id: `tool-${i}`,
        toolCallId: `call-${i}`,
        assistantMessageId: "assistant-1",
        messageId: `msg-${i}`,
        tool: i % 2 === 0 ? "read" : "grep",
        kind: i % 2 === 0 ? "read" : "generic",
        status: "completed",
        title: `item-${i}.txt`,
        args: { path: `item-${i}.txt` },
        output: "ok",
        error: null,
      },
    }));

    const { container } = render(() => (
      <ActivitySpanCard
        label="investigating"
        entries={sixteenEntries}
      />
    ));

    const span = container.querySelector(
      '[data-testid="activity-span-card"]',
    ) as HTMLElement;
    expect(span.getAttribute("data-count")).toBe("16");
    expect(container.querySelectorAll(".den-activity-span-items .den-tool-part")).toHaveLength(0);
    clickAndCommit(disclosureToggle(span));

    const renderedParts = container.querySelectorAll(
      ".den-activity-span-items .den-tool-part",
    );
    expect(renderedParts).toHaveLength(16);
    expect(container.querySelector('[data-testid="virtual-card-list"]')).toBeNull();
  });

  it("mounts zero detail rows while closed for 1, 100, and 101 actions and disposes on close", () => {
    for (const total of [1, 100, 101]) {
      const batch: ActivitySpanEntry[] = Array.from({ length: total }, (_, i) => ({
        kind: "tool",
        part: {
          id: `lc02-tool-${total}-${i}`,
          toolCallId: `lc02-call-${total}-${i}`,
          assistantMessageId: "assistant-1",
          messageId: `msg-${i}`,
          tool: "read",
          kind: "read",
          status: "completed",
          title: `file-${i}.ts`,
          args: { path: `file-${i}.ts` },
          output: `output-${i}`,
          error: null,
        },
      }));
      const view = render(() => (
        <ActivitySpanCard
          label="read"
          entries={batch}
          sessionId={`s-${total}`}
          entryKey={`span-${total}`}
        />
      ));
      try {
        const span = view.container.querySelector('[data-testid="activity-span-card"]') as HTMLElement;
        expect(view.container.querySelectorAll(".den-activity-span-items .den-tool-part")).toHaveLength(0);
        clickAndCommit(disclosureToggle(span));
        const openedCount = view.container.querySelectorAll(".den-activity-span-items .den-tool-part").length;
        if (total <= 100) expect(openedCount).toBe(total);
        else expect(openedCount).toBeGreaterThan(0);

        clickAndCommit(disclosureToggle(span));
        expect(view.container.querySelectorAll(".den-activity-span-items .den-tool-part")).toHaveLength(0);
      } finally {
        view.unmount();
      }
    }
  });
});

describe("ActivitySpanCard under the WebKitGTK AT-SPI workaround", () => {
  it("shows the same collapsed span", async () => {
    await expectSameCollapsedFace(() => {
      const view = render(() => <ActivitySpanCard label="read" entries={entries} />);
      return { card: () => view.container.querySelector('[data-testid="activity-span-card"]'), unmount: view.unmount };
    });
  });
});
