import type { Page } from "@playwright/test";
import type { TranscriptScrollSample } from "./transcript-scroll-invariants.ts";

type TraceWindow = Window & { stopTranscriptTrace?: () => TranscriptScrollSample[] };

// Playwright serializes this function into the browser for both one-shot and continuous reads.
function readTranscript(trace: boolean): TranscriptScrollSample {
  const viewport = document.querySelector<HTMLElement>(
    ".den-resident-surface:not([data-resident=idle]) .den-shell-stage--chat .den-chat-stream",
  );
  if (!viewport) throw new Error("transcript viewport is unavailable");
  const sample = (): TranscriptScrollSample => {
    const viewportTop = viewport.getBoundingClientRect().top;
    const row = [
      ...viewport.querySelectorAll<HTMLElement>(
        ".transcript-viewport-row[data-index]",
      ),
    ].find((candidate) => candidate.getBoundingClientRect().bottom > viewportTop);
    const index = Number.parseInt(row?.dataset.index ?? "", 10);
    return {
      index: Number.isFinite(index) ? index : null,
      scrollTop: viewport.scrollTop,
      maxTop: Math.max(0, viewport.scrollHeight - viewport.clientHeight),
      viewportHeight: viewport.clientHeight,
      firstVisibleKey: (row?.dataset.msgId || row?.dataset.timeRow) ?? null,
      firstVisibleTop: row
        ? row.getBoundingClientRect().top - viewportTop
        : null,
    };
  };
  const initial = sample();
  if (!trace) return initial;

  const target = window as TraceWindow;
  target.stopTranscriptTrace?.();
  const samples = [initial];
  let pending: TranscriptScrollSample | undefined;
  const publish = () => {
    if (pending) samples.push(pending);
    pending = undefined;
  };
  // A timer can force the next animation layout before row compensation.
  // Keep the last resize delivery of each frame, including scroll-only frames.
  const observer = new ResizeObserver(() => { pending = sample(); });
  const frame = () => {
    publish();
    observer.unobserve(viewport);
    observer.observe(viewport);
    frameId = requestAnimationFrame(frame);
  };
  for (const child of viewport.querySelectorAll(".den-chat-stream-body, .den-chat-stream-inner")) {
    observer.observe(child, { box: "border-box" });
  }
  let frameId = requestAnimationFrame(frame);
  target.stopTranscriptTrace = () => {
    cancelAnimationFrame(frameId);
    observer.disconnect();
    publish();
    samples.push(sample());
    delete target.stopTranscriptTrace;
    return samples;
  };
  return initial;
}

export function transcriptScrollSample(page: Page) {
  return page.evaluate(readTranscript, false);
}

export function startTranscriptScrollTrace(page: Page) {
  return page.evaluate(readTranscript, true);
}

export function stopTranscriptScrollTrace(page: Page) {
  return page.evaluate(() => {
    const stop = (window as TraceWindow).stopTranscriptTrace;
    if (!stop) throw new Error("transcript trace was not started");
    return stop();
  });
}
