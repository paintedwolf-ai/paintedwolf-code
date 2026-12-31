import { afterEach, describe, expect, it, vi } from "vitest";
import { render } from "@solidjs/testing-library";
import { TranscriptViewportProvider } from "./transcript-viewport.tsx";
import { type TranscriptViewportController } from "./transcript-viewport-types.ts";
import { TranscriptDayChip } from "./transcript-day-chip.tsx";
import { viewerCalendarTimeFormat } from "../../time/calendar-time.ts";

function controller(opts: {
  following: () => boolean;
  readingDay: () => number | null;
  stream: HTMLElement;
}): TranscriptViewportController {
  return {
    following: opts.following,
    readingDay: opts.readingDay,
    stream: () => opts.stream,
  } as unknown as TranscriptViewportController;
}

describe("TranscriptDayChip", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("names the day at the top once its label scrolls away, and hides when it returns", async () => {
    vi.stubGlobal("requestAnimationFrame", (cb: FrameRequestCallback) => {
      cb(0);
      return 1;
    });
    const stream = document.createElement("div");
    const inner = document.createElement("section");
    inner.className = "den-chat-stream-inner";
    stream.append(inner);
    let day: number | null = Date.parse("2026-09-10T20:00:00Z");
    const { getByTestId } = render(() => (
      <TranscriptViewportProvider
        value={controller({ following: () => true, readingDay: () => day, stream })}
      >
        <TranscriptDayChip />
      </TranscriptViewportProvider>
    ));
    const chip = getByTestId("transcript-day-chip");
    const calendar = viewerCalendarTimeFormat();
    expect(chip.classList.contains("den-transcript-day-chip--visible")).toBe(true);
    expect(chip.textContent).toBe(calendar.dayLabel(day, Date.now()));
    expect(chip.querySelector("span")?.getAttribute("data-tip")).toBe(calendar.fullDate(day));

    day = null;
    stream.dispatchEvent(new Event("scroll"));
    await Promise.resolve();
    expect(chip.classList.contains("den-transcript-day-chip--visible")).toBe(false);
  });
});
