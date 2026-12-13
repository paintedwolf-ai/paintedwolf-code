import {
  denScrollDebugLog,
  isStreamScrollDebugEnabled,
  isStreamScrollTraceVerbose,
} from "../../chat/stream/den-scroll-debug.ts";
import {
  cancelScrollportFrame,
  scheduleScrollportFrame,
  scrollportFrameGeneration,
} from "./scrollport-frame.ts";
import {
  SCROLL_EPSILON_PX,
  type ScrollportCommitSource,
} from "./scrollport-motion-types.ts";

/** Maximum frames a natural-height excursion may last to count as a transient. */
const NATURAL_HEIGHT_TRANSIENT_MAX_FRAMES = 3;

const SCROLLPORT_SOURCE_IS_NON_APPLICATION = {
  thumb_drag: true,
  track_click: true,
  repin_tail: false,
  restore_anchor: false,
  layout_compensation: false,
  content_shift: false,
  reveal: false,
  tab_inset: false,
  jump: false,
  tail_bound: false,
  range_end_reseat: true,
  pointer_reseat: true,
} as const satisfies Record<ScrollportCommitSource, boolean>;

export const NON_APPLICATION_SOURCES: ReadonlySet<ScrollportCommitSource> = new Set(
  (Object.keys(SCROLLPORT_SOURCE_IS_NON_APPLICATION) as ScrollportCommitSource[]).filter(
    (source) => SCROLLPORT_SOURCE_IS_NON_APPLICATION[source],
  ),
);

export type RowHeightObservation =
  | { kind: "resize"; key: string; from: number; to: number }
  | { kind: "enter"; key: string; virtualHeight: number | undefined; mountedHeight: number }
  | { kind: "leave"; key: string; virtualHeight: number | undefined; mountedHeight: number | undefined };

type MotionWrite = {
  source: ScrollportCommitSource;
  from: number;
  to: number;
  delta: number;
};

type NaturalHeightSample = {
  frame: number;
  natural: number;
  hovered: string;
  rows: RowHeightObservation[];
};

const traceByViewport = new WeakMap<HTMLElement, ScrollportTrace>();

/** Stable label naming a scrollport's host element in trace records. */
export function scrollportHostLabel(host: HTMLElement): string {
  return (
    host.dataset.testid ??
    `${host.tagName.toLowerCase()}.${host.classList[0] ?? ""}`
  );
}

/** Deepest element currently matching `:hover`, or `"none"`. */
function hoveredElementLabel(doc: Document | null | undefined): string {
  if (!doc) return "none";
  const matches = doc.querySelectorAll(":hover");
  const deepest = matches.length > 0 ? matches[matches.length - 1] : null;
  if (!deepest) return "none";
  const tag = deepest.tagName.toLowerCase();
  const testId = deepest.getAttribute("data-testid");
  if (testId) return `${tag}[data-testid=${testId}]`;
  const cls = typeof deepest.className === "string"
    ? deepest.className.trim().split(/\s+/)[0]
    : "";
  if (cls) return `${tag}.${cls}`;
  const role = deepest.getAttribute("role");
  return role ? `${tag}[role=${role}]` : tag;
}

/** Records a mounted-row height change, entry, or exit against its viewport's trace. */
export function recordScrollportRowChange(
  viewport: HTMLElement | null | undefined,
  observation: RowHeightObservation,
): void {
  if (!viewport || !isStreamScrollDebugEnabled()) return;
  traceByViewport.get(viewport)?.recordRowChange(observation);
}

function formatHeight(value: number | undefined): string {
  return value === undefined || !Number.isFinite(value) ? "?" : String(Math.round(value));
}

function formatRowObservation(obs: RowHeightObservation): string {
  if (obs.kind === "resize") {
    return `${obs.key}:${Math.round(obs.from)}->${Math.round(obs.to)}`;
  }
  const prefix = obs.kind === "enter" ? "+" : "-";
  return `${prefix}${obs.key}(virtual=${formatHeight(obs.virtualHeight)},mounted=${formatHeight(obs.mountedHeight)})`;
}

/** Per-scrollport trace state for offset reversals and natural-height transients. */
export class ScrollportTrace {
  private activeDisclosures = 0;
  private lastMotionWrite: MotionWrite | null = null;
  private firstFrameWrite: { generation: number; source: ScrollportCommitSource; from: number; to: number } | null = null;
  private frameCounter = 0;
  private frameScheduled = false;
  private samples: NaturalHeightSample[] = [];
  private recentRowChanges: RowHeightObservation[] = [];
  private disposed = false;

  constructor(
    private readonly host: HTMLElement,
    private readonly viewport: HTMLElement,
  ) {
    traceByViewport.set(viewport, this);
  }

  hostLabel(): string {
    return scrollportHostLabel(this.host);
  }

  beginDisclosure(motionAlreadyActive: boolean): void {
    if (this.activeDisclosures === 0 && !motionAlreadyActive) {
      this.lastMotionWrite = null;
    }
    this.activeDisclosures += 1;
  }

  endDisclosure(motionStillActive: boolean): void {
    this.activeDisclosures = Math.max(0, this.activeDisclosures - 1);
    if (this.activeDisclosures === 0 && !motionStillActive) {
      this.lastMotionWrite = null;
    }
  }

  resetDisclosure(): void {
    this.lastMotionWrite = null;
  }

  noteCommit(
    source: ScrollportCommitSource,
    beforeY: number,
    landedY: number,
    motionActive: boolean,
  ): void {
    const inDisclosure = this.activeDisclosures > 0 || motionActive;
    if (!inDisclosure) {
      this.lastMotionWrite = null;
      return;
    }
    if (NON_APPLICATION_SOURCES.has(source)) return;
    const delta = landedY - beforeY;
    if (Math.abs(delta) <= SCROLL_EPSILON_PX) return;
    const previous = this.lastMotionWrite;
    if (previous && delta * previous.delta < 0 && isStreamScrollDebugEnabled()) {
      denScrollDebugLog("scroll", "offset-reversal", {
        host: this.hostLabel(),
        previousSource: previous.source,
        previousFrom: Math.round(previous.from),
        previousTo: Math.round(previous.to),
        previousDelta: Math.round(previous.delta),
        source,
        from: Math.round(beforeY),
        to: Math.round(landedY),
        delta: Math.round(delta),
      });
    }
    this.lastMotionWrite = { source, from: beforeY, to: landedY, delta };
  }

  noteFrameWrite(
    source: ScrollportCommitSource,
    beforeY: number,
    landedY: number,
  ): void {
    if (this.disposed || !isStreamScrollTraceVerbose() || NON_APPLICATION_SOURCES.has(source)) return;
    const generation = scrollportFrameGeneration(this.viewport);
    const first = this.firstFrameWrite;
    if (first && first.generation === generation) {
      denScrollDebugLog("scroll", "second-write", {
        host: this.hostLabel(),
        firstSource: first.source,
        firstFrom: Math.round(first.from),
        firstTo: Math.round(first.to),
        secondSource: source,
        from: Math.round(beforeY),
        to: Math.round(landedY),
      });
      return;
    }
    this.firstFrameWrite = { generation, source, from: beforeY, to: landedY };
    scheduleScrollportFrame(this.viewport, "render", this.resetFrameWrite);
  }

  private readonly resetFrameWrite = (): void => {
    this.firstFrameWrite = null;
  };

  recordRowChange(observation: RowHeightObservation): void {
    if (this.disposed) return;
    if (this.recentRowChanges.length < 16) this.recentRowChanges.push(observation);
    this.scheduleFrameTick();
  }

  observeNaturalHeight(natural: number): void {
    if (this.disposed || !isStreamScrollDebugEnabled() || !Number.isFinite(natural)) return;
    const nowFrame = this.frameCounter;
    this.pruneSamples(nowFrame);
    const last = this.samples[this.samples.length - 1];
    const heightChanged = !last || Math.abs(last.natural - natural) > SCROLL_EPSILON_PX;
    const hovered = heightChanged
      ? hoveredElementLabel(this.viewport.ownerDocument)
      : last.hovered;
    const rows = this.recentRowChanges.splice(0);
    const current: NaturalHeightSample = { frame: nowFrame, natural, hovered, rows };

    const detected = this.findTransient(current);
    if (detected) {
      const { start, firstChanged, peak, allRows, hoveredLabel } = detected;
      denScrollDebugLog("scroll", "natural-height-transient", {
        host: this.hostLabel(),
        baseline: Math.round(start.natural),
        peak: Math.round(peak.natural),
        delta: Math.round(peak.natural - start.natural),
        frames: nowFrame - firstChanged.frame,
        rows: allRows.map(formatRowObservation).join("; ") || "none",
        hovered: hoveredLabel,
      });
      this.samples = [current];
      this.scheduleFrameTick();
      return;
    }

    if (last && last.frame === nowFrame && !heightChanged) {
      if (rows.length > 0 && last.rows.length < 16) last.rows.push(...rows);
      if (last.hovered === "none" && hovered !== "none") last.hovered = hovered;
    } else {
      this.samples.push(current);
      if (this.samples.length > 16) this.samples.shift();
    }
    this.scheduleFrameTick();
  }

  /**
   * Detects a transient against the recent sample path within the frame window:
   * - a return to within epsilon of a recent baseline after an intermediate excursion, or
   * - a spike or dip during a monotonic contraction or growth where `prev -> start` and
   *   `start -> current` share a direction while an intermediate sample lies outside `[start, current]`.
   */
  private findTransient(current: NaturalHeightSample): {
    start: NaturalHeightSample;
    firstChanged: NaturalHeightSample;
    peak: NaturalHeightSample;
    allRows: RowHeightObservation[];
    hoveredLabel: string;
  } | null {
    const count = this.samples.length;
    if (count < 2) return null;
    for (let startIdx = count - 2; startIdx >= 0; startIdx -= 1) {
      const start = this.samples[startIdx]!;
      const firstChanged = this.samples[startIdx + 1]!;
      if (current.frame - firstChanged.frame > NATURAL_HEIGHT_TRANSIENT_MAX_FRAMES) break;
      const returnedToBaseline = Math.abs(current.natural - start.natural) <= SCROLL_EPSILON_PX;
      const prev = startIdx > 0 ? this.samples[startIdx - 1] : undefined;
      const priorStep = prev ? start.natural - prev.natural : 0;
      const netStep = current.natural - start.natural;
      const continuesTrend =
        Math.abs(priorStep) > SCROLL_EPSILON_PX &&
        Math.abs(netStep) > SCROLL_EPSILON_PX &&
        priorStep * netStep > 0;
      if (!returnedToBaseline && !continuesTrend) continue;

      const hi = Math.max(start.natural, current.natural);
      const lo = Math.min(start.natural, current.natural);
      let bestPeak: NaturalHeightSample | null = null;
      let bestExcursion = 0;
      for (let midIdx = startIdx + 1; midIdx < count; midIdx += 1) {
        const mid = this.samples[midIdx]!;
        const excursion = Math.max(mid.natural - hi, lo - mid.natural);
        if (excursion > SCROLL_EPSILON_PX && excursion > bestExcursion) {
          bestExcursion = excursion;
          bestPeak = mid;
        }
      }
      if (!bestPeak) continue;
      const allRows: RowHeightObservation[] = [];
      for (let idx = startIdx + 1; idx < count; idx += 1) {
        allRows.push(...this.samples[idx]!.rows);
      }
      allRows.push(...current.rows);
      const hoveredLabel =
        bestPeak.hovered !== "none"
          ? bestPeak.hovered
          : current.hovered !== "none"
            ? current.hovered
            : start.hovered;
      return { start, firstChanged, peak: bestPeak, allRows, hoveredLabel };
    }
    return null;
  }

  private pruneSamples(nowFrame: number): void {
    const cutoff = nowFrame - NATURAL_HEIGHT_TRANSIENT_MAX_FRAMES;
    while (this.samples.length > 1 && this.samples[1]!.frame < cutoff) {
      this.samples.shift();
    }
  }

  private scheduleFrameTick(): void {
    if (this.disposed || this.frameScheduled) return;
    this.frameScheduled = true;
    scheduleScrollportFrame(this.viewport, "observe", this.onFrame);
  }

  private readonly onFrame = (): void => {
    this.frameScheduled = false;
    if (this.disposed) return;
    this.frameCounter += 1;
    this.recentRowChanges = [];
    this.pruneSamples(this.frameCounter);
    if (this.samples.length > 1) {
      this.scheduleFrameTick();
    }
  };

  dispose(): void {
    this.disposed = true;
    if (this.frameScheduled) {
      cancelScrollportFrame(this.viewport, this.onFrame);
      this.frameScheduled = false;
    }
    cancelScrollportFrame(this.viewport, this.resetFrameWrite);
    this.firstFrameWrite = null;
    this.samples = [];
    this.recentRowChanges = [];
    this.lastMotionWrite = null;
    if (traceByViewport.get(this.viewport) === this) {
      traceByViewport.delete(this.viewport);
    }
  }
}
