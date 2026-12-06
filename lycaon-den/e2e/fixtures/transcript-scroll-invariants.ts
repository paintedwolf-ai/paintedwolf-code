export type TranscriptScrollState = {
  index: number | null;
  scrollTop: number;
  maxTop: number;
};

export type TranscriptScrollSample = TranscriptScrollState & {
  viewportHeight: number;
  firstVisibleKey: string | null;
  firstVisibleTop: number | null;
};

export type WheelObservationOutcome = {
  wheelDelivered: boolean;
  settled: boolean;
  frames: number;
  signature: string;
};

export type WheelObservationHandle = {
  settled: Promise<WheelObservationOutcome>;
  startFallback: () => void;
  cleanup: () => void;
};

/**
 * Self-contained browser callback (zero outer closure references) so Playwright's
 * `locator.evaluateHandle(observeWheelSettlement)` executes the exact same code
 * exercised by unit tests.
 */
export function observeWheelSettlement(element: Element): WheelObservationHandle {
  const maxFrames = 60;
  const stableTarget = 3;
  let frame = 0;
  let previous: string | null = null;
  let stable = 0;
  let frames = 0;
  let started = false;
  let wheelDelivered = false;
  let onWheel = () => {};
  const cleanup = () => {
    cancelAnimationFrame(frame);
    element.removeEventListener("wheel", onWheel, true);
  };
  let start = () => {};
  const settled = new Promise<WheelObservationOutcome>((resolve) => {
    const sample = () => {
      frames += 1;
      const rows = element.querySelectorAll<HTMLElement>(".transcript-viewport-row[data-msg-id]");
      const first = rows.item(0);
      const last = rows.item(rows.length - 1);
      const signature = [
        element.scrollTop,
        element.scrollHeight,
        first?.dataset.msgId,
        first?.getBoundingClientRect().top,
        last?.dataset.msgId,
        last?.getBoundingClientRect().bottom,
      ].join(":");
      if (wheelDelivered) {
        stable = signature === previous ? stable + 1 : 0;
        previous = signature;
        if (stable >= stableTarget) {
          cleanup();
          resolve({
            wheelDelivered: true,
            settled: true,
            frames,
            signature,
          });
          return;
        }
      }
      if (frames >= maxFrames) {
        cleanup();
        resolve({
          wheelDelivered,
          settled: false,
          frames,
          signature,
        });
      } else {
        frame = requestAnimationFrame(sample);
      }
    };
    start = () => {
      if (started) return;
      started = true;
      frame = requestAnimationFrame(sample);
    };
    onWheel = () => {
      wheelDelivered = true;
      previous = null;
      stable = 0;
      start();
    };
    element.addEventListener("wheel", onWheel, { capture: true, once: true });
  });
  return { settled, startFallback: () => start(), cleanup };
}

export function forwardScrollReversal(
  samples: readonly TranscriptScrollSample[],
): string | null {
  for (let index = 1; index < samples.length; index += 1) {
    const previous = samples[index - 1]!;
    const current = samples[index]!;
    // This fixed corpus keeps row order stable, including time rows and tool spans.
    const before = previous.index;
    const after = current.index;
    // Only allow up to 2px of same-row sub-pixel remeasurement jitter when already
    // at max scroll and maxTop grows (without scrollTop moving backward).
    const atGrowingBottomBoundary =
      previous.scrollTop >= previous.maxTop - 1 &&
      current.maxTop > previous.maxTop &&
      current.scrollTop >= previous.scrollTop;
    const sameRowTolerance = atGrowingBottomBoundary ? 2 : 1;
    // Virtual range compensation can decrease scrollTop while the reading row stays still.
    const reversed = before !== null && after !== null
      ? after < before || (after === before && current.firstVisibleTop !== null && previous.firstVisibleTop !== null && current.firstVisibleTop > previous.firstVisibleTop + sameRowTolerance)
      : current.scrollTop + 1 < previous.scrollTop;
    if (reversed) {
      return `sample=${index} scroll=${previous.scrollTop}->${current.scrollTop} max=${previous.maxTop}->${current.maxTop} row=${before}:${previous.firstVisibleKey}@${previous.firstVisibleTop}->${after}:${current.firstVisibleKey}@${current.firstVisibleTop}`;
    }
  }
  return null;
}

export function assertWheelObservationSettled(
  deltaY: number,
  outcome: WheelObservationOutcome,
): void {
  if (!outcome.wheelDelivered) {
    throw new Error(
      `wheelTranscript(${deltaY}): wheel input was not delivered to .den-chat-stream within ${outcome.frames} frames (last signature=${outcome.signature})`,
    );
  }
  if (!outcome.settled) {
    throw new Error(
      `wheelTranscript(${deltaY}): transcript layout did not settle within ${outcome.frames} frames (last signature=${outcome.signature})`,
    );
  }
}
