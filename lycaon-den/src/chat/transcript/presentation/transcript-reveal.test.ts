// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { createSignal } from "solid-js";
import { createTranscriptViewportController } from "../../stream/transcript-viewport.tsx";
import { registerTranscriptViewport } from "../../stream/transcript-viewport.tsx";
import { revealChicklet } from "./transcript-reveal.ts";
import { transcriptDisclosureKey } from "./transcript-disclosure-key.ts";

const CARD = transcriptDisclosureKey.checkpoint("card-1");

afterEach(() => {
  document.body.replaceChildren();
});

function fixture(sessionId: string, matchText?: string) {
  const stream = document.createElement("div");
  stream.className = "den-chat-stream";
  stream.dataset.sessionId = sessionId;
  const body = document.createElement("div");
  body.className = "den-chat-stream-body";
  const row = document.createElement("div");
  row.dataset.msgId = "m1";
  row.dataset.disclosureKey = CARD;
  row.className = "transcript-viewport-row";
  const card = document.createElement("article");
  card.textContent = matchText ?? "body";
  row.append(card);
  body.append(row);
  stream.append(body);
  document.body.append(stream);

  const controller = createTranscriptViewportController({ sessionId: () => sessionId });
  controller.attachStream(stream);
  const releaseController = registerTranscriptViewport(controller);
  const scrollToIndex = vi.fn();
  const releaseView = controller.attachVirtualWindow({
    items: () => [{ kind: "user", key: "m1", text: "body" }],
    readingPosition: () => null,
    offsetForPosition: () => null,
    scrollToIndex,
    scrollToOffset: vi.fn(),
    ensureAnchorLoaded: async () => {},
    ensureRowLoaded: async () => {},
    readingDay: () => null,
    measureOrigin: () => {},
  });
  vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});
  return {
    stream,
    row,
    controller,
    scrollToIndex,
    releaseController,
    releaseView,
  };
}

describe("transcript reveal", () => {
  it("routes windowing, temporary expansion, alignment, and focus through one controller", async () => {
    const test = fixture("s1");
    try {
      await expect(
        revealChicklet(test.stream, {
          sessionId: "s1",
          anchor: { chicklet: "message", anchorId: "m1" },
        }),
      ).resolves.toBe("revealed");
      expect(test.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
      expect(test.controller.disclosures.isOpen(CARD)).toBe(true);
      expect(test.controller.ensureVisible).toHaveBeenCalledWith(
        test.row,
        expect.objectContaining({ align: "start" }),
      );
      expect(document.activeElement).toBe(test.row);
    } finally {
      test.releaseView();
      test.releaseController();
    }
  });

  it("waits for a worker transcript to mount before revealing its row", async () => {
    const revealing = revealChicklet(() => document.querySelector(".den-chat-stream"), {
      sessionId: "late-worker", anchor: { chicklet: "message", anchorId: "m1" },
    }, { waitForMount: true, timeoutMs: 1000 });
    const test = fixture("late-worker");
    try {
      expect(await revealing).toBe("revealed");
      expect(document.activeElement).toBe(test.row);
    } finally {
      test.releaseView();
      test.releaseController();
    }
  });

  it("paints a text match without changing selection state", async () => {
    const test = fixture("s2", "the retry budget is exhausted");
    try {
      await revealChicklet(test.stream, {
        sessionId: "s2",
        anchor: {
          chicklet: "message",
          anchorId: "m1",
          matchText: "retry budget",
        },
      });
      expect(test.row.querySelector("[data-den-find-mark]")).not.toBeNull();
    } finally {
      test.releaseView();
      test.releaseController();
    }
  });

  it("rejects empty and cross-session anchors", async () => {
    const test = fixture("s3");
    try {
      await expect(
        revealChicklet(test.stream, {
          sessionId: "missing",
          anchor: { chicklet: "message", anchorId: "m1" },
        }),
      ).resolves.toBe("missing");
      await expect(
        revealChicklet(test.stream, {
          sessionId: "s3",
          anchor: { chicklet: "message", anchorId: "" },
        }),
      ).resolves.toBe("missing");
    } finally {
      test.releaseView();
      test.releaseController();
    }
  });

  it("drops a mounted reveal target after its viewport changes sessions", async () => {
    const [sessionId, setSessionId] = createSignal("s4");
    const stream = document.createElement("div");
    stream.className = "den-chat-stream";
    stream.dataset.sessionId = "s4";
    document.body.append(stream);
    const controller = createTranscriptViewportController({ sessionId });
    controller.attachStream(stream);
    const releaseController = registerTranscriptViewport(controller);
    const releaseView = controller.attachVirtualWindow({
      items: () => [{ kind: "user", key: "m1", text: "body" }],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async () => {},
      ensureRowLoaded: async () => {},
      readingDay: () => null,
    measureOrigin: () => {},
    });

    try {
      const revealing = revealChicklet(stream, {
        sessionId: "s4",
        anchor: { chicklet: "message", anchorId: "m1" },
      });
      await Promise.resolve();
      setSessionId("s5");

      const row = document.createElement("div");
      row.dataset.msgId = "m1";
      row.className = "transcript-viewport-row";
      stream.append(row);

      await expect(revealing).resolves.toBe("superseded");
      expect(document.activeElement).not.toBe(row);
    } finally {
      releaseView();
      releaseController();
    }
  });

  it("does not let an earlier reveal cleanup close disclosures opened by a newer reveal", async () => {
    vi.useFakeTimers();
    const cardA = transcriptDisclosureKey.checkpoint("card-a");
    const cardB = transcriptDisclosureKey.checkpoint("card-b");
    const stream = document.createElement("div");
    stream.className = "den-chat-stream";
    stream.dataset.sessionId = "s-overlap";
    const body = document.createElement("div");
    body.className = "den-chat-stream-body";

    const rowA = document.createElement("div");
    rowA.dataset.msgId = "m1";
    rowA.dataset.disclosureKey = cardA;
    rowA.className = "transcript-viewport-row";
    rowA.textContent = "first";

    const rowB = document.createElement("div");
    rowB.dataset.msgId = "m2";
    rowB.dataset.disclosureKey = cardB;
    rowB.className = "transcript-viewport-row";
    rowB.textContent = "second";

    body.append(rowA, rowB);
    stream.append(body);
    document.body.append(stream);

    const controller = createTranscriptViewportController({ sessionId: () => "s-overlap" });
    controller.attachStream(stream);
    const releaseController = registerTranscriptViewport(controller);
    const releaseView = controller.attachVirtualWindow({
      items: () => [
        { kind: "user", key: "m1", text: "first" },
        { kind: "user", key: "m2", text: "second" },
      ],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async () => {},
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });
    vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});

    try {
      const firstReveal = revealChicklet(stream, {
        sessionId: "s-overlap",
        anchor: { chicklet: "message", anchorId: "m1" },
      });
      await vi.advanceTimersByTimeAsync(100);
      await expect(firstReveal).resolves.toBe("revealed");
      expect(controller.disclosures.isOpen(cardA)).toBe(true);

      // Halfway through the first reveal's flash window, a second reveal opens cardB.
      await vi.advanceTimersByTimeAsync(1000);
      const secondReveal = revealChicklet(stream, {
        sessionId: "s-overlap",
        anchor: { chicklet: "message", anchorId: "m2" },
      });
      await vi.advanceTimersByTimeAsync(100);
      await expect(secondReveal).resolves.toBe("revealed");
      expect(controller.disclosures.isOpen(cardB)).toBe(true);

      // When the first reveal's timer expires, it must not close cardB.
      await vi.advanceTimersByTimeAsync(1500);
      expect(controller.disclosures.isOpen(cardB)).toBe(true);

      // Once the second reveal's own timer expires, cardB closes normally.
      await vi.advanceTimersByTimeAsync(2000);
      expect(controller.disclosures.isOpen(cardB)).toBe(false);
    } finally {
      releaseView();
      releaseController();
      vi.useRealTimers();
    }
  });

  it("lets the later call win even when the earlier call's row mounts afterwards", async () => {
    const cardA = transcriptDisclosureKey.checkpoint("card-order-a");
    const cardB = transcriptDisclosureKey.checkpoint("card-order-b");
    const stream = document.createElement("div");
    stream.className = "den-chat-stream";
    stream.dataset.sessionId = "s-call-order";
    const body = document.createElement("div");
    body.className = "den-chat-stream-body";

    const rowB = document.createElement("div");
    rowB.dataset.msgId = "m2";
    rowB.dataset.disclosureKey = cardB;
    rowB.className = "transcript-viewport-row";
    rowB.textContent = "second";
    body.append(rowB);
    stream.append(body);
    document.body.append(stream);

    const controller = createTranscriptViewportController({ sessionId: () => "s-call-order" });
    controller.attachStream(stream);
    const releaseController = registerTranscriptViewport(controller);
    const releaseView = controller.attachVirtualWindow({
      items: () => [
        { kind: "user", key: "m1", text: "first" },
        { kind: "user", key: "m2", text: "second" },
      ],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async () => {},
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });
    vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});

    try {
      // Earlier call starts first while m1 is not in the DOM yet, and reaches waitForRevealElement.
      const earlierReveal = revealChicklet(stream, {
        sessionId: "s-call-order",
        anchor: { chicklet: "message", anchorId: "m1" },
      }, { timeoutMs: 1000 });
      await Promise.resolve();
      await Promise.resolve();

      // Later call starts second and its row is already mounted.
      const laterReveal = revealChicklet(stream, {
        sessionId: "s-call-order",
        anchor: { chicklet: "message", anchorId: "m2" },
      }, { timeoutMs: 1000 });

      await expect(laterReveal).resolves.toBe("revealed");
      expect(controller.disclosures.isOpen(cardB)).toBe(true);

      // Now m1 finally appears in the DOM; the superseded earlier call must not take ownership.
      const rowA = document.createElement("div");
      rowA.dataset.msgId = "m1";
      rowA.dataset.disclosureKey = cardA;
      rowA.className = "transcript-viewport-row";
      rowA.textContent = "first";
      body.prepend(rowA);

      await expect(earlierReveal).resolves.toBe("superseded");
      expect(controller.disclosures.isOpen(cardB)).toBe(true);
      expect(controller.disclosures.isOpen(cardA)).toBe(false);
      expect(document.activeElement).toBe(rowB);
    } finally {
      releaseView();
      releaseController();
    }
  });

  it("still closes the first reveal's disclosure when a later reveal fails before opening cards", async () => {
    vi.useFakeTimers();
    const cardA = transcriptDisclosureKey.checkpoint("card-a");
    const stream = document.createElement("div");
    stream.className = "den-chat-stream";
    stream.dataset.sessionId = "s-failed-second";
    const body = document.createElement("div");
    body.className = "den-chat-stream-body";

    const rowA = document.createElement("div");
    rowA.dataset.msgId = "m1";
    rowA.dataset.disclosureKey = cardA;
    rowA.className = "transcript-viewport-row";
    rowA.textContent = "first";
    body.append(rowA);
    stream.append(body);
    document.body.append(stream);

    const controller = createTranscriptViewportController({ sessionId: () => "s-failed-second" });
    controller.attachStream(stream);
    const releaseController = registerTranscriptViewport(controller);
    const releaseView = controller.attachVirtualWindow({
      items: () => [
        { kind: "user", key: "m1", text: "first" },
        { kind: "user", key: "missing-row", text: "unmounted" },
      ],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async () => {},
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });
    vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});

    try {
      const firstReveal = revealChicklet(stream, {
        sessionId: "s-failed-second",
        anchor: { chicklet: "message", anchorId: "m1" },
      });
      await vi.advanceTimersByTimeAsync(100);
      await expect(firstReveal).resolves.toBe("revealed");
      expect(controller.disclosures.isOpen(cardA)).toBe(true);

      // A second reveal for an unmounted row fails before opening any disclosures.
      const failedSecond = revealChicklet(stream, {
        sessionId: "s-failed-second",
        anchor: { chicklet: "message", anchorId: "missing-row" },
      }, { timeoutMs: 200 });
      await Promise.resolve();
      await Promise.resolve();
      await vi.advanceTimersByTimeAsync(250);
      await expect(failedSecond).resolves.toBe("missing");
      expect(controller.disclosures.isOpen(cardA)).toBe(true);

      // Reveal A's timer must still close cardA once its flash window ends.
      await vi.advanceTimersByTimeAsync(2500);
      expect(controller.disclosures.isOpen(cardA)).toBe(false);
    } finally {
      releaseView();
      releaseController();
      vi.useRealTimers();
    }
  });

  it("reports missing instead of revealed when the target row detaches during paint and does not return", async () => {
    vi.useFakeTimers();
    const stream = document.createElement("div");
    stream.className = "den-chat-stream";
    stream.dataset.sessionId = "s-detach-paint";
    const row = document.createElement("div");
    row.dataset.msgId = "m-ephemeral";
    stream.append(row);
    document.body.append(stream);

    const controller = createTranscriptViewportController({ sessionId: () => "s-detach-paint" });
    controller.attachStream(stream);
    const releaseController = registerTranscriptViewport(controller);
    const releaseView = controller.attachVirtualWindow({
      items: () => [{ kind: "user", key: "m-ephemeral", text: "bye" }],
      readingPosition: () => null,
      offsetForPosition: () => null,
      scrollToIndex: vi.fn(),
      scrollToOffset: vi.fn(),
      ensureAnchorLoaded: async () => {},
      ensureRowLoaded: async () => {},
      readingDay: () => null,
      measureOrigin: () => {},
    });
    vi.spyOn(controller, "ensureVisible").mockImplementation(() => {});

    try {
      const revealing = revealChicklet(stream, {
        sessionId: "s-detach-paint",
        anchor: { chicklet: "message", anchorId: "m-ephemeral" },
      }, { timeoutMs: 200 });
      await Promise.resolve();
      await Promise.resolve();
      // Detach the row before paint completes.
      row.remove();
      await vi.advanceTimersByTimeAsync(500);
      await expect(revealing).resolves.toBe("missing");
    } finally {
      releaseView();
      releaseController();
      stream.remove();
      vi.useRealTimers();
    }
  });
});
