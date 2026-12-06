import {
  denScrollDebugLog,
  isStreamScrollDebugEnabled,
} from "../../chat/stream/den-scroll-debug.ts";
import {
  SCROLL_EPSILON_PX,
  type ScrollportCommitSource,
} from "./scrollport-motion-types.ts";

/** Maximum frames a natural-height excursion may last to count as a transient. */
export const NATURAL_HEIGHT_TRANSIENT_MAX_FRAMES = 3;

const NON_APPLICATION_SOURCES: ReadonlySet<ScrollportCommitSource> = new Set([
  "thumb_drag",
  "track_click",
  "range_end_reseat",
  "pointer_reseat",
]);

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

type HeightExcursion = {
  baseline: number;
  peak: number;
  delta: number;
  framesElapsed: number;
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
export function hoveredElementLabel(doc: Document | null | undefined): string {
  if (!doc) return "none";
  try {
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
  } catch {
    return "none";
  }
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

function observationDelta(obs: RowHeightObservation): number {
  if (obs.kind === "resize") return Math.abs(obs.to - obs.from);
  if (obs.virtualHeight === undefined || obs.mountedHeight === undefined) return 0;
  return Math.abs(obs.mountedHeight - obs.virtualHeight);
}

function primaryRowKey(rows: readonly RowHeightObservation[], targetDelta: number): string {
  if (rows.length === 0) return "none";
  const wanted = Math.abs(targetDelta);
  let best = rows[0]!;
  let bestScore = Math.abs(observationDelta(best) - wanted);
  for (let i = 1; i < rows.length; i += 1) {
    const candidate = rows[i]!;
    const score = Math.abs(observationDelta(candidate) - wanted);
    if (score < bestScore) {
      best = candidate;
      bestScore = score;
    }
  }
  return best.key;
}

/** Per-scrollport trace state for offset reversals and natural-height transients. */
export class ScrollportTrace {
  private activeDisclosures = 0;
  private lastMotionWrite: MotionWrite | null = null;
  private lastNaturalHeight: number | null = null;
  private excursion: HeightExcursion | null = null;
  private excursionFrame: number | undefined;
  private recentRowChanges: RowHeightObservation[] = [];
  private recentRowClearFrame: number | undefined;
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

  recordRowChange(observation: RowHeightObservation): void {
    if (this.disposed) return;
    if (this.excursion) {
      if (this.excursion.rows.length < 16) this.excursion.rows.push(observation);
      return;
    }
    if (this.recentRowChanges.length < 16) this.recentRowChanges.push(observation);
    if (this.recentRowClearFrame === undefined && typeof requestAnimationFrame === "function") {
      this.recentRowClearFrame = requestAnimationFrame(() => {
        this.recentRowClearFrame = undefined;
        this.recentRowChanges = [];
      });
    }
  }

  observeNaturalHeight(natural: number): void {
    if (this.disposed || !isStreamScrollDebugEnabled() || !Number.isFinite(natural)) return;
    const previous = this.lastNaturalHeight;
    this.lastNaturalHeight = natural;
    if (previous === null) return;

    const excursion = this.excursion;
    if (!excursion) {
      const delta = natural - previous;
      if (Math.abs(delta) <= SCROLL_EPSILON_PX) return;
      this.excursion = {
        baseline: previous,
        peak: natural,
        delta,
        framesElapsed: 0,
        hovered: hoveredElementLabel(this.viewport.ownerDocument),
        rows: this.recentRowChanges.splice(0),
      };
      this.cancelRecentRowClear();
      this.scheduleExcursionTick();
      return;
    }

    if (
      Math.abs(natural - excursion.baseline) <= SCROLL_EPSILON_PX &&
      excursion.framesElapsed <= NATURAL_HEIGHT_TRANSIENT_MAX_FRAMES
    ) {
      const hovered = excursion.hovered !== "none"
        ? excursion.hovered
        : hoveredElementLabel(this.viewport.ownerDocument);
      denScrollDebugLog("scroll", "natural-height-transient", {
        host: this.hostLabel(),
        baseline: Math.round(excursion.baseline),
        peak: Math.round(excursion.peak),
        delta: Math.round(excursion.delta),
        frames: excursion.framesElapsed,
        row: primaryRowKey(excursion.rows, excursion.delta),
        rows: excursion.rows.map(formatRowObservation).join("; ") || "none",
        hovered,
      });
      this.clearExcursion();
      return;
    }

    const fromBaseline = natural - excursion.baseline;
    if (Math.abs(fromBaseline) > Math.abs(excursion.delta)) {
      excursion.peak = natural;
      excursion.delta = fromBaseline;
    }
  }

  private scheduleExcursionTick(): void {
    if (this.excursionFrame !== undefined || typeof requestAnimationFrame !== "function") return;
    this.excursionFrame = requestAnimationFrame(this.onExcursionFrame);
  }

  private readonly onExcursionFrame = (): void => {
    this.excursionFrame = undefined;
    if (this.disposed || !this.excursion) return;
    this.excursion.framesElapsed += 1;
    if (this.excursion.framesElapsed > NATURAL_HEIGHT_TRANSIENT_MAX_FRAMES) {
      this.excursion = null;
      return;
    }
    this.scheduleExcursionTick();
  };

  private clearExcursion(): void {
    this.excursion = null;
    if (this.excursionFrame !== undefined && typeof cancelAnimationFrame === "function") {
      cancelAnimationFrame(this.excursionFrame);
      this.excursionFrame = undefined;
    }
  }

  private cancelRecentRowClear(): void {
    if (this.recentRowClearFrame !== undefined && typeof cancelAnimationFrame === "function") {
      cancelAnimationFrame(this.recentRowClearFrame);
      this.recentRowClearFrame = undefined;
    }
  }

  dispose(): void {
    this.disposed = true;
    this.clearExcursion();
    this.cancelRecentRowClear();
    this.recentRowChanges = [];
    this.lastMotionWrite = null;
    if (traceByViewport.get(this.viewport) === this) {
      traceByViewport.delete(this.viewport);
    }
  }
}
