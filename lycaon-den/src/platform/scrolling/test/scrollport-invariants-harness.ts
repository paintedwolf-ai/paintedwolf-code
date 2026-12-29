import { vi } from "vitest";
import { mockScrollerMotion } from "../../../test/scroll-mock.ts";
import { scrollportFrameGeneration } from "../scrollport-frame.ts";
import { bindScrollportMotion, unbindScrollportMotion } from "../scrollport-motion.ts";
import type { DeclaredHeightChange } from "../scrollport-press-anchor.ts";
import { NON_APPLICATION_SOURCES, type ScrollportCommitSource } from "../scrollport-motion-types.ts";
import { extentHoldPx } from "../scrollport-motion-test-harness.ts";

export type StartPosition = "tail" | "near-tail" | "mid-history";

export type SequenceActionKind =
  | "open"
  | "close"
  | "reverse"
  | "second-click"
  | "wheel"
  | "transient-above"
  | "transient-below"
  | "viewport-resize"
  | "section-resize-above"
  | "row-count-change";

export type ApplicationWrite = {
  frame: number;
  frameGen: number;
  source: ScrollportCommitSource;
  from: number;
  to: number;
  delta: number;
  /** True for synchronous external `shiftContent` calls (virtualizer / ActivityGroupCard section shifts). */
  externalShift?: boolean;
};

export type DisclosureMotionRecord = {
  id: number;
  direction: "open" | "close";
  rowIndex: number;
  startFrame: number;
  endFrame: number;
  disruptedByExternalChange: boolean;
  writes: ApplicationWrite[];
};

export type CloseDisruptionReason =
  | "direct_input"
  | "concurrent_open"
  | "reversed"
  | "growth_transient"
  | "viewport_resize"
  | "section_resize_above";

export type CloseMotionRecord = {
  id: number;
  rowIndex: number;
  startFrame: number;
  endFrame: number;
  /** External disruptions that occurred before or during this close motion. */
  disruptions: Set<CloseDisruptionReason>;
  writes: ApplicationWrite[];
  endOffset: number;
  endTail: number;
  endExtentHold: number;
  postSettleWrites: ApplicationWrite[];
};

export type CloseCoverageSummary = {
  generated: number;
  i2Checked: number;
  i2Skipped: number;
  i4Checked: number;
  i4Skipped: number;
  reasons: Record<CloseDisruptionReason, number>;
};

export type I7ExclusionReason =
  | "press_during_transient_above"
  | "press_ended_before_transient"
  | "unpinned_negative_clamp"
  | "wheel_clamped_during_transient";

export type InvariantRunResult = {
  seed: number;
  start: StartPosition;
  reducedMotion: boolean;
  actions: SequenceActionKind[];
  writes: ApplicationWrite[];
  closes: CloseMotionRecord[];
  disclosures: DisclosureMotionRecord[];
  i3Violations: string[];
  i6Violations: string[];
  i6Observations: number;
  i7Exclusions: Set<I7ExclusionReason>;
  injectedTransientApplied: boolean;
  leaseObservations: number;
  finalOffset: number;
  finalTail: number;
  finalExtentHold: number;
  finalState: string;
};

type RowModel = {
  index: number;
  shell: HTMLElement;
  press: HTMLElement;
  collapsedHeight: number;
  expandedHeight: number;
  height: number;
  open: boolean;
  transientDelta: number;
  transientFramesLeft: number;
  animating?: {
    direction: "open" | "close";
    targetHeight: number;
    framesLeft: number;
    stepPx: number;
    change: DeclaredHeightChange;
    closeRecord?: CloseMotionRecord;
    disclosureRecord: DisclosureMotionRecord;
  };
};


/** Deterministic xorshift32 PRNG so any failing seed replays identically. */
export function createRng(seed: number): () => number {
  let state = seed >>> 0 || 1;
  return () => {
    state ^= state << 13;
    state ^= state >>> 17;
    state ^= state << 5;
    return (state >>> 0) / 0x1_0000_0000;
  };
}

export type InjectedTransient = {
  /** Frame number at which to inject the height transient. */
  frame: number;
  /** Row index to perturb (0..11). */
  rowIndex: number;
  /** Signed height delta in px. */
  delta: number;
  /** Number of frames (1..3) the transient persists before returning to 0. */
  durationFrames: number;
};

export interface RunOptions {
  seed: number;
  start: StartPosition;
  reducedMotion: boolean;
  steps?: number;
  /** Restrict actions (defaults to all 8 action kinds from systemic-invariants.md). */
  allowedActions?: readonly SequenceActionKind[];
  /** Optional deterministic height transient injected without perturbing the action PRNG. */
  injectedTransient?: InjectedTransient;
}

const ALL_ACTIONS: readonly SequenceActionKind[] = [
  "open",
  "close",
  "reverse",
  "second-click",
  "wheel",
  "transient-above",
  "transient-below",
  "viewport-resize",
  "section-resize-above",
  "row-count-change",
];

/**
 * Drives the real `ScrollportMotion` over a multi-row layout model with an injected frame clock
 * to check scrollport invariants across generated disclosure and input sequences.
 */
export async function runScrollportSequence(opts: RunOptions): Promise<InvariantRunResult> {
  const next = createRng(opts.seed);
  const allowed = opts.allowedActions ?? ALL_ACTIONS;
  const steps = opts.steps ?? 24;

  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
  const rafQueue: Array<{ id: number; cb: FrameRequestCallback }> = [];
  let rafId = 0;
  vi.stubGlobal(
    "requestAnimationFrame",
    vi.fn((callback: FrameRequestCallback) => {
      rafId += 1;
      rafQueue.push({ id: rafId, cb: callback });
      return rafId;
    }),
  );
  vi.stubGlobal(
    "cancelAnimationFrame",
    vi.fn((id: number) => {
      const index = rafQueue.findIndex((entry) => entry.id === id);
      if (index >= 0) rafQueue.splice(index, 1);
    }),
  );
  /** Runs the rAF batch queued for the current frame; callbacks scheduled during delivery wait for the next frame. */
  const flushOneBrowserFrame = (timestamp: number) => {
    const batch = rafQueue.splice(0);
    for (const entry of batch) entry.cb(timestamp);
  };
  vi.stubGlobal("matchMedia", () => ({ matches: opts.reducedMotion }));

  let clientHeight = 600;
  let scrollTopValue = 0;
  let frame = 0;
  let closeId = 0;
  let following = opts.start === "tail";

  const host = document.createElement("div");
  host.className = "den-chat-stream";
  const inner = document.createElement("section");
  inner.className = "den-chat-stream-inner";
  const afterRunway = document.createElement("div");
  afterRunway.setAttribute("data-transcript-runway", "after");
  inner.appendChild(afterRunway);
  const viewport = document.createElement("div");
  viewport.appendChild(inner);
  host.appendChild(viewport);
  document.body.appendChild(host);

  const rows: RowModel[] = [];
  const rowCount = 12;
  for (let i = 0; i < rowCount; i += 1) {
    const shell = document.createElement("details");
    const press = document.createElement("summary");
    shell.appendChild(press);
    inner.insertBefore(shell, afterRunway);
    const collapsedHeight = 48;
    const expandedHeight = 240 + Math.floor(next() * 120);
    const open = i >= rowCount - 4 || next() < 0.5;
    const row: RowModel = {
      index: i,
      shell,
      press,
      collapsedHeight,
      expandedHeight,
      height: open ? expandedHeight : collapsedHeight,
      open,
      transientDelta: 0,
      transientFramesLeft: 0,
    };
    rows.push(row);
  }

  const naturalHeight = () =>
    rows.reduce((sum, r) => sum + Math.max(24, r.height + r.transientDelta), 0);

  const documentTopOf = (rowIndex: number) => {
    let top = 0;
    for (let i = 0; i < rowIndex; i += 1) {
      top += Math.max(24, rows[i]!.height + rows[i]!.transientDelta);
    }
    return top;
  };

  for (const row of rows) {
    const rect = () =>
      ({
        top: documentTopOf(row.index) - scrollTopValue,
        height: Math.max(24, row.height + row.transientDelta),
      }) as DOMRect;
    row.shell.getBoundingClientRect = rect;
    row.press.getBoundingClientRect = rect;
  }

  const initialTail = Math.max(0, naturalHeight() - clientHeight);
  if (opts.start === "tail") {
    scrollTopValue = initialTail;
  } else if (opts.start === "near-tail") {
    scrollTopValue = Math.max(0, initialTail - 120);
  } else {
    scrollTopValue = Math.max(0, Math.floor(initialTail * 0.35));
  }

  Object.defineProperties(viewport, {
    clientHeight: { get: () => clientHeight, configurable: true },
    clientWidth: { value: 400, configurable: true },
    scrollWidth: { value: 400, configurable: true },
    scrollTop: {
      get: () => scrollTopValue,
      set: (value: number) => {
        scrollTopValue = Number(value);
      },
      configurable: true,
    },
    scrollLeft: { value: 0, writable: true, configurable: true },
    scrollHeight: {
      get: () => naturalHeight() + extentHoldPx(viewport),
      configurable: true,
    },
  });
  mockScrollerMotion(viewport);
  Object.defineProperty(viewport.style, "scrollBehavior", {
    value: "auto",
    writable: true,
    configurable: true,
  });

  const motion = bindScrollportMotion(host, viewport, inner);
  motion.tail.setTailPin(() => following);

  const writes: ApplicationWrite[] = [];
  const closes: CloseMotionRecord[] = [];
  const disclosures: DisclosureMotionRecord[] = [];
  const i3Violations: string[] = [];
  const i6Violations: string[] = [];
  let i6Observations = 0;
  const i7Exclusions = new Set<I7ExclusionReason>();
  let leaseObservations = 0;
  let disclosureId = 0;
  let activeCloses: CloseMotionRecord[] = [];
  let activeDisclosures: DisclosureMotionRecord[] = [];
  const opposingAnchorDrift = new WeakMap<object, { openAbove: boolean; closeAbove: boolean }>();
  let pendingPostSettleClose: CloseMotionRecord | null = null;
  let lastCloseFrame = -Infinity;
  let lastOffsetBeforeCommit = scrollTopValue;
  let inExternalShift = false;
  let frameClamp: { frame: number; from: number; to: number } | null = null;
  let injectedApplied = false;
  let injectedFramesLeft = 0;
  let injectedRow: RowModel | undefined;
  let injectedDelta = 0;
  let carriedDuringTransient = false;
  let recoveringCarriedTransient = false;
  let activePressedRow: RowModel | undefined;
  let heldRangeFloor = 0;
  let prevDirectLease = false;
  let prevPendingLease = false;
  let prevContractionLease = false;

  const checkI3 = (phase: string) => {
    const held = extentHoldPx(viewport);
    const reachableMax = Math.max(0, viewport.scrollHeight - clientHeight);
    const hasDirect = motion.extent.hasActiveLease("direct_input");
    const hasPending = motion.extent.hasActiveLease("pending_correction");
    const hasContraction = motion.extent.hasActiveLease("undeclared_contraction");
    const leaseReleased =
      (prevDirectLease && !hasDirect) ||
      (prevPendingLease && !hasPending) ||
      (prevContractionLease && !hasContraction);
    prevDirectLease = hasDirect;
    prevPendingLease = hasPending;
    prevContractionLease = hasContraction;
    if (!hasDirect && !hasPending && !hasContraction) {
      heldRangeFloor = 0;
      return;
    }
    if (leaseReleased) {
      heldRangeFloor = held > 0 ? reachableMax : 0;
      return;
    }
    if (held > 0) {
      if (heldRangeFloor === 0) {
        heldRangeFloor = reachableMax;
      } else if (motion.tail.glidingToTail) {
        heldRangeFloor = Math.min(heldRangeFloor, reachableMax);
      }
    } else if (!motion.input.isDirectInputActive() && !motion.tail.glidingToTail) {
      heldRangeFloor = 0;
      return;
    }
    if (heldRangeFloor <= 0) return;
    const naturalMax = Math.max(0, naturalHeight() - clientHeight);
    if (heldRangeFloor <= naturalMax + 1) return;
    leaseObservations += 1;
    if (reachableMax < heldRangeFloor - 1) {
      i3Violations.push(
        `seed=${opts.seed} start=${opts.start} reduced=${opts.reducedMotion} f=${frame} (${phase}): ` +
          `reachable range ${reachableMax} shrank below held floor ${heldRangeFloor}`,
      );
    }
  };

  motion.subscribeCommits((source, pos) => {
    if (NON_APPLICATION_SOURCES.has(source)) {
      lastOffsetBeforeCommit = pos.top;
      return;
    }
    const from = lastOffsetBeforeCommit;
    const to = pos.top;
    lastOffsetBeforeCommit = to;
    const delta = to - from;
    if (Math.abs(delta) <= 0.5) return;
    const record: ApplicationWrite = {
      frame,
      frameGen: scrollportFrameGeneration(viewport),
      source,
      from,
      to,
      delta,
      externalShift: inExternalShift || undefined,
    };
    writes.push(record);
    if (source === "tail_bound" || source === "repin_tail" || source === "jump") {
      heldRangeFloor = 0;
    } else if (
      (source === "layout_compensation" || source === "content_shift" || source === "reveal") &&
      heldRangeFloor > 0 &&
      to < heldRangeFloor
    ) {
      heldRangeFloor = to;
    }
    if (source === "content_shift" && injectedFramesLeft > 0) {
      carriedDuringTransient = true;
    }
    if (source === "content_shift" && recoveringCarriedTransient) {
      recoveringCarriedTransient = false;
    }
    for (const c of activeCloses) c.writes.push(record);
    for (const d of activeDisclosures) d.writes.push(record);
    if (pendingPostSettleClose) pendingPostSettleClose.postSettleWrites.push(record);

    // I6: no layout correction is computed from an offset that layout clamped in the same frame.
    if (
      frameClamp &&
      frameClamp.frame === frame &&
      (source === "content_shift" || source === "layout_compensation")
    ) {
      i6Observations += 1;
      const tail = motion.extent.tailOffsetY();
      const reachableMax = Math.max(0, viewport.scrollHeight - clientHeight);
      const allowedMax = Math.max(tail, reachableMax);
      if (source === "content_shift" && to > allowedMax + 1) {
        i6Violations.push(
          `seed=${opts.seed} start=${opts.start} reduced=${opts.reducedMotion} f=${frame}: ` +
            `content_shift pushed offset ${to} past allowed range ${allowedMax} after same-frame clamp ${frameClamp.from}->${frameClamp.to}`,
        );
      }
      if (source === "layout_compensation" && to > allowedMax + 1) {
        i6Violations.push(
          `seed=${opts.seed} start=${opts.start} reduced=${opts.reducedMotion} f=${frame}: ` +
            `layout_compensation targeted ${to} past allowed range ${allowedMax} after same-frame clamp ${frameClamp.from}->${frameClamp.to}`,
        );
      }
    }
  });

  const applyNativeClamp = () => {
    const max = Math.max(0, naturalHeight() + extentHoldPx(viewport) - clientHeight);
    if (scrollTopValue > max) {
      const prev = scrollTopValue;
      if (injectedFramesLeft > 0 && injectedDelta < 0 && !following && extentHoldPx(viewport) === 0 && !motion.input.isDirectInputActive()) {
        i7Exclusions.add("unpinned_negative_clamp");
      }
      scrollTopValue = max;
      lastOffsetBeforeCommit = max;
      frameClamp = { frame, from: prev, to: max };
      i6Observations += 1;
      viewport.dispatchEvent(new Event("scroll"));
    }
  };

  const markActiveClosesDisrupted = (reason: CloseDisruptionReason) => {
    for (const c of activeCloses) c.disruptions.add(reason);
    for (const d of activeDisclosures) d.disruptedByExternalChange = true;
  };

  const pointerClick = (el: Element) => {
    el.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
  };

  const startToggle = (row: RowModel, direction: "open" | "close") => {
    if (row.animating) {
      if (row.animating.direction === direction) return;
      // Reverse mid-motion.
      if (row.animating.closeRecord) {
        row.animating.closeRecord.disruptions.add("reversed");
        activeCloses = activeCloses.filter((c) => c !== row.animating!.closeRecord);
      }
      row.animating.disclosureRecord.disruptedByExternalChange = true;
      activeDisclosures = activeDisclosures.filter((d) => d !== row.animating!.disclosureRecord);
      row.animating.change.end();
      row.animating = undefined;
    }
    if (direction === "open") {
      following = false;
    }
    if (injectedRow && injectedFramesLeft > 0 && injectedRow.index < row.index) {
      i7Exclusions.add("press_during_transient_above");
    }
    if (carriedDuringTransient && injectedFramesLeft > 0) {
      i7Exclusions.add("press_ended_before_transient");
    }
    activePressedRow = row;
    pointerClick(row.press);
    const targetHeight = direction === "open" ? row.expandedHeight : row.collapsedHeight;
    const change = motion.declareHeightChange(row.shell, direction);
    disclosureId += 1;
    const disclosureDisruptedAtStart =
      motion.input.isDirectInputActive() || extentHoldPx(viewport) > 0;
    const disclosureRecord: DisclosureMotionRecord = {
      id: disclosureId,
      direction,
      rowIndex: row.index,
      startFrame: frame,
      endFrame: frame,
      disruptedByExternalChange: disclosureDisruptedAtStart,
      writes: [],
    };
    disclosures.push(disclosureRecord);
    activeDisclosures.push(disclosureRecord);
    let closeRecord: CloseMotionRecord | undefined;
    if (direction === "close") {
      closeId += 1;
      const disruptions = new Set<CloseDisruptionReason>();
      if (motion.input.isDirectInputActive() || extentHoldPx(viewport) > 0) {
        disruptions.add("direct_input");
      }
      if (rows.some((r) => r.transientFramesLeft > 0)) {
        disruptions.add("growth_transient");
      }
      closeRecord = {
        id: closeId,
        rowIndex: row.index,
        startFrame: frame,
        endFrame: frame,
        disruptions,
        writes: [],
        endOffset: scrollTopValue,
        endTail: motion.extent.tailOffsetY(),
        endExtentHold: extentHoldPx(viewport),
        postSettleWrites: [],
      };
      closes.push(closeRecord);
      activeCloses.push(closeRecord);
    }

    if (opts.reducedMotion) {
      row.height = targetHeight;
      row.open = direction === "open";
      applyNativeClamp();
      motion.notifyLayoutMutated();
      change.end();
      disclosureRecord.endFrame = frame;
      activeDisclosures = activeDisclosures.filter((d) => d !== disclosureRecord);
      if (closeRecord) {
        closeRecord.endFrame = frame;
        closeRecord.endOffset = viewport.scrollTop;
        closeRecord.endTail = motion.extent.tailOffsetY();
        closeRecord.endExtentHold = extentHoldPx(viewport);
        activeCloses = activeCloses.filter((c) => c !== closeRecord);
        lastCloseFrame = frame;
      }
      return;
    }

    const totalFrames = 2 + Math.floor(next() * 3);
    row.animating = {
      direction,
      targetHeight,
      framesLeft: totalFrames,
      stepPx: (targetHeight - row.height) / totalFrames,
      change,
      closeRecord,
      disclosureRecord,
    };
  };

  const stepFrame = () => {
    frame += 1;
    frameClamp = null;
    let layoutChanged = false;

    for (const row of rows) {
      if (row.transientFramesLeft > 0) {
        row.transientFramesLeft -= 1;
        if (row.transientFramesLeft === 0) {
          row.transientDelta = 0;
          layoutChanged = true;
        }
      }
    }

    if (injectedFramesLeft > 0) {
      injectedFramesLeft -= 1;
      if (injectedFramesLeft === 0 && injectedRow) {
        if (injectedDelta !== 0) {
          injectedRow.transientDelta -= injectedDelta;
          layoutChanged = true;
        }
        if (carriedDuringTransient) {
          recoveringCarriedTransient = true;
        }
        injectedRow = undefined;
        injectedDelta = 0;
        carriedDuringTransient = false;
      }
    }
    if (opts.injectedTransient && !injectedApplied && frame >= opts.injectedTransient.frame) {
      injectedApplied = true;
      const target = rows[opts.injectedTransient.rowIndex % rows.length]!;
      injectedRow = target;
      injectedDelta = opts.injectedTransient.delta;
      injectedFramesLeft = opts.injectedTransient.durationFrames;
      if (injectedDelta !== 0) {
        target.transientDelta += injectedDelta;
        layoutChanged = true;
      }
    }

    const finishedCloses: CloseMotionRecord[] = [];
    for (const row of rows) {
      const anim = row.animating;
      if (!anim) continue;
      anim.framesLeft -= 1;
      if (anim.framesLeft <= 0) {
        row.height = anim.targetHeight;
        row.open = anim.direction === "open";
        layoutChanged = true;
      } else {
        row.height += anim.stepPx;
        layoutChanged = true;
      }
    }

    if (activePressedRow) {
      const anchorIndex = activePressedRow.index;
      const openAbove = rows.some((r) => r.animating?.direction === "open" && r.index < anchorIndex);
      const closeAbove = rows.some((r) => r.animating?.direction === "close" && r.index < anchorIndex);
      if (openAbove || closeAbove) {
        for (const c of activeCloses) {
          const state = opposingAnchorDrift.get(c) ?? { openAbove: false, closeAbove: false };
          if (openAbove) state.openAbove = true;
          if (closeAbove) state.closeAbove = true;
          opposingAnchorDrift.set(c, state);
          if (state.openAbove && state.closeAbove) c.disruptions.add("concurrent_open");
        }
        for (const d of activeDisclosures) {
          const state = opposingAnchorDrift.get(d) ?? { openAbove: false, closeAbove: false };
          if (openAbove) state.openAbove = true;
          if (closeAbove) state.closeAbove = true;
          opposingAnchorDrift.set(d, state);
          if (state.openAbove && state.closeAbove) d.disruptedByExternalChange = true;
        }
      }
    }

    if (layoutChanged) {
      applyNativeClamp();
      motion.notifyLayoutMutated();
      checkI3("layout");
    }

    flushOneBrowserFrame(performance.now());
    vi.advanceTimersByTime(16);
    checkI3("frame");

    for (const row of rows) {
      const anim = row.animating;
      if (anim && anim.framesLeft <= 0) {
        if (injectedRow && injectedFramesLeft > 0 && injectedRow.index < row.index) {
          i7Exclusions.add("press_ended_before_transient");
        }
        anim.change.end();
        anim.disclosureRecord.endFrame = frame;
        activeDisclosures = activeDisclosures.filter((d) => d !== anim.disclosureRecord);
        if (anim.closeRecord) {
          anim.closeRecord.endFrame = frame;
          anim.closeRecord.endOffset = viewport.scrollTop;
          anim.closeRecord.endTail = motion.extent.tailOffsetY();
          anim.closeRecord.endExtentHold = extentHoldPx(viewport);
          activeCloses = activeCloses.filter((c) => c !== anim.closeRecord);
          finishedCloses.push(anim.closeRecord);
          lastCloseFrame = frame;
        }
        row.animating = undefined;
      }
    }
    if (recoveringCarriedTransient) {
      i7Exclusions.add("press_ended_before_transient");
      recoveringCarriedTransient = false;
    }
    if (
      injectedRow &&
      injectedFramesLeft > 0 &&
      carriedDuringTransient &&
      !activePressedRow?.animating
    ) {
      i7Exclusions.add("press_ended_before_transient");
    }

    // Verify I4 quiet-settle window on a finished close when nothing else is active.
    if (
      finishedCloses.length > 0 &&
      activeCloses.length === 0 &&
      !motion.input.isDirectInputActive() &&
      injectedFramesLeft === 0 &&
      rows.every((r) => !r.animating && r.transientFramesLeft === 0)
    ) {
      const last = finishedCloses[finishedCloses.length - 1]!;
      pendingPostSettleClose = last;
      for (let settle = 0; settle < 3; settle += 1) {
        frame += 1;
        frameClamp = null;
        flushOneBrowserFrame(performance.now());
        vi.advanceTimersByTime(16);
      }
      pendingPostSettleClose = null;
    }
  };

  const actionsTaken: SequenceActionKind[] = [];

  try {
    for (let s = 0; s < steps; s += 1) {
      frame += 1;
      frameClamp = null;
      const kind = allowed[Math.floor(next() * allowed.length)]!;
      actionsTaken.push(kind);

      if (kind === "open") {
        const closed = rows.filter((r) => !r.open && !r.animating);
        if (closed.length > 0) {
          startToggle(closed[Math.floor(next() * closed.length)]!, "open");
        }
      } else if (kind === "close") {
        const opened = rows.filter((r) => r.open && !r.animating);
        if (opened.length > 0) {
          startToggle(opened[Math.floor(next() * opened.length)]!, "close");
        }
      } else if (kind === "reverse") {
        const live = rows.filter((r) => r.animating !== undefined);
        if (live.length > 0) {
          const pick = live[Math.floor(next() * live.length)]!;
          startToggle(pick, pick.animating!.direction === "open" ? "close" : "open");
        }
      } else if (kind === "second-click") {
        // Click within the 500 ms window after a close.
        if (frame - lastCloseFrame <= 20) {
          const target = rows[rows.length - 1]!;
          startToggle(target, target.open ? "close" : "open");
        }
      } else if (kind === "wheel") {
        markActiveClosesDisrupted("direct_input");
        const delta = Math.round((next() - 0.5) * 140);
        const max = Math.max(0, viewport.scrollHeight - clientHeight);
        if (injectedFramesLeft > 0 && scrollTopValue + delta > max) {
          i7Exclusions.add("wheel_clamped_during_transient");
        }
        if (delta < 0) following = false;
        scrollTopValue = Math.max(0, Math.min(max, scrollTopValue + delta));
        if (heldRangeFloor > 0 && scrollTopValue < heldRangeFloor) {
          heldRangeFloor = scrollTopValue;
        }
        lastOffsetBeforeCommit = scrollTopValue;
        motion.input.noteNativeInput("wheel");
        viewport.dispatchEvent(new Event("scroll"));
      } else if (kind === "transient-above" || kind === "transient-below") {
        const isAbove = kind === "transient-above";
        const candidates = rows.filter((r) => {
          if (r.transientFramesLeft > 0 || r.animating) return false;
          const top = documentTopOf(r.index);
          return isAbove ? top < scrollTopValue : top >= scrollTopValue + clientHeight;
        });
        if (candidates.length > 0) {
          const target = candidates[Math.floor(next() * candidates.length)]!;
          const delta = (next() < 0.5 ? -1 : 1) * (30 + Math.floor(next() * 70));
          // A transient above the viewport physically shifts content above the anchor down then up.
          // Growth transients below the viewport are never skipped (I7).
          if (isAbove) markActiveClosesDisrupted("growth_transient");
          target.transientDelta = delta;
          target.transientFramesLeft = 1 + Math.floor(next() * 3);
          applyNativeClamp();
          motion.notifyLayoutMutated();
        }
      } else if (kind === "viewport-resize") {
        markActiveClosesDisrupted("viewport_resize");
        clientHeight = 480 + Math.floor(next() * 240);
        applyNativeClamp();
        motion.notifyLayoutMutated();
      } else if (kind === "section-resize-above") {
        // Simulates a section resizing inside an activity group above the reading line
        // when the view is not following (ActivityGroupCard.reconcileSectionOffsets).
        if (!following) {
          const candidates = rows.filter((r) => !r.animating && documentTopOf(r.index) < scrollTopValue);
          if (candidates.length > 0) {
            markActiveClosesDisrupted("section_resize_above");
            const target = candidates[Math.floor(next() * candidates.length)]!;
            const delta = (next() < 0.5 ? -1 : 1) * (20 + Math.floor(next() * 60));
            const nextHeight = Math.max(24, target.height + delta);
            const appliedDelta = nextHeight - target.height;
            if (appliedDelta !== 0) {
              target.height = nextHeight;
              inExternalShift = true;
              try {
                motion.shiftContent(appliedDelta, motion.offsetY());
              } finally {
                inExternalShift = false;
              }
              applyNativeClamp();
              motion.notifyLayoutMutated();
            }
          }
        }
      } else if (kind === "row-count-change") {
        // Simulates rows being appended or removed (e.g. streaming turn arrival or pruning) during motions.
        markActiveClosesDisrupted("viewport_resize");
        const shouldRemove = rows.length > 6 && next() < 0.45;
        if (shouldRemove) {
          const removable = rows.filter((r) => !r.animating && r.transientFramesLeft === 0 && r !== injectedRow);
          if (removable.length > 0) {
            const victim = removable[Math.floor(next() * removable.length)]!;
            victim.shell.remove();
            const idx = rows.indexOf(victim);
            if (idx >= 0) rows.splice(idx, 1);
            for (let i = 0; i < rows.length; i += 1) rows[i]!.index = i;
            applyNativeClamp();
            motion.notifyLayoutMutated();
          }
        } else {
          const shell = document.createElement("details");
          const press = document.createElement("summary");
          shell.appendChild(press);
          inner.insertBefore(shell, afterRunway);
          const collapsedHeight = 48;
          const expandedHeight = 200 + Math.floor(next() * 120);
          const open = next() < 0.5;
          const row: RowModel = {
            index: rows.length,
            shell,
            press,
            collapsedHeight,
            expandedHeight,
            height: open ? expandedHeight : collapsedHeight,
            open,
            transientDelta: 0,
            transientFramesLeft: 0,
          };
          const rect = () =>
            ({
              top: documentTopOf(row.index) - scrollTopValue,
              height: Math.max(24, row.height + row.transientDelta),
            }) as DOMRect;
          shell.getBoundingClientRect = rect;
          press.getBoundingClientRect = rect;
          rows.push(row);
          applyNativeClamp();
          motion.notifyLayoutMutated();
        }
      }

      // Half the time advance 1 frame to create mid-motion overlaps; half the time let motions finish.
      const framesToAdvance = next() < 0.5 ? 1 : 4;
      for (let f = 0; f < framesToAdvance; f += 1) {
        stepFrame();
        await Promise.resolve();
      }
      // Periodically let direct input settle between bursts so closes run both under input and quiet.
      if (rows.every((r) => !r.animating && r.transientFramesLeft === 0) && next() < 0.45) {
        vi.advanceTimersByTime(650);
        heldRangeFloor = 0;
        for (let settle = 0; settle < 40 && (extentHoldPx(viewport) > 0 || motion.tail.glidingToTail); settle += 1) {
          frame += 1;
          frameClamp = null;
          flushOneBrowserFrame(performance.now());
          await Promise.resolve();
          vi.advanceTimersByTime(16);
        }
        frame += 1;
        frameClamp = null;
        flushOneBrowserFrame(performance.now());
        await Promise.resolve();
      }
    }

    // Drain any in-flight animations, transients, direct-input holds, and settle glides.
    for (let drain = 0; drain < 12; drain += 1) {
      stepFrame();
      await Promise.resolve();
    }
    vi.advanceTimersByTime(700);
    heldRangeFloor = 0;
    for (let settle = 0; settle < 200; settle += 1) {
      frame += 1;
      frameClamp = null;
      vi.advanceTimersByTime(16);
      flushOneBrowserFrame(performance.now());
      await Promise.resolve();
      checkI3("settle");
      if (extentHoldPx(viewport) === 0 && !motion.tail.glidingToTail && settle >= 8) break;
    }

    return {
      seed: opts.seed,
      start: opts.start,
      reducedMotion: opts.reducedMotion,
      actions: actionsTaken,
      writes,
      closes,
      disclosures,
      i3Violations,
      i6Violations,
      i6Observations,
      i7Exclusions,
      injectedTransientApplied: injectedApplied,
      leaseObservations,
      finalOffset: viewport.scrollTop,
      finalTail: motion.extent.tailOffsetY(),
      finalExtentHold: extentHoldPx(viewport),
      finalState: `gliding=${motion.tail.glidingToTail} directInput=${motion.input.isDirectInputActive()} pinned=${motion.tail.isTailPinned()} released=${motion.tail.tailRangeReleased} scrollHeight=${viewport.scrollHeight} clientHeight=${clientHeight}`,
    };
  } finally {
    unbindScrollportMotion(host);
    host.remove();
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  }
}

/**
 * I1: A scrollport makes at most one application offset write per frame.
 * Synchronous external `shiftContent` calls (virtualizer / ActivityGroupCard section shifts)
 * keep their synchronous return contract as a named exception.
 */
export function findI1Violations(result: InvariantRunResult): string[] {
  const violations: string[] = [];
  const byFrame = new Map<string, ApplicationWrite[]>();
  for (const write of result.writes) {
    if (write.externalShift) continue;
    const key = `${write.frame}:${write.frameGen}`;
    const list = byFrame.get(key) ?? [];
    list.push(write);
    byFrame.set(key, list);
  }
  for (const [key, list] of byFrame) {
    if (list.length <= 1) continue;
    const summary = list.map((w) => `${w.source}:${Math.round(w.from)}->${Math.round(w.to)}`).join(", ");
    violations.push(
      `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion} frame=${key}: ` +
        `${list.length} application writes in one frame (${summary})`,
    );
  }
  return violations;
}

/**
 * I2: During one disclosure motion (open or close, without external disruption), the offset does not reverse:
 * after the first application write, no later write moves it the other way by more than one pixel.
 */
export function findI2ViolationsForDisclosures(result: InvariantRunResult): string[] {
  const violations: string[] = [];
  for (const disclosure of result.disclosures) {
    if (disclosure.disruptedByExternalChange) continue;
    let firstSign = 0;
    for (const write of disclosure.writes) {
      if (Math.abs(write.delta) <= 1) continue;
      const sign = Math.sign(write.delta);
      if (firstSign === 0) {
        firstSign = sign;
      } else if (sign !== firstSign) {
        violations.push(
          `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion} ` +
            `${disclosure.direction}#${disclosure.id}: offset reversed on frame ${write.frame} ` +
            `(${write.source}: ${write.from} -> ${write.to}, delta=${write.delta})`,
        );
      }
    }
  }
  return violations;
}

/**
 * I2 applies to a single disclosure motion: direct input, reversal, growth transients,
 * viewport resizes, or a concurrent open moving the press anchor the opposite way all
 * introduce a second offset driver.
 */
function skipsI2(close: CloseMotionRecord): boolean {
  return close.disruptions.size > 0;
}

function skipsI4(close: CloseMotionRecord): boolean {
  return close.disruptions.has("direct_input") || close.disruptions.has("reversed");
}

/** Summarizes how many closes were generated, checked for I2 and I4, and skipped by disruption reason. */
export function summarizeCloseCoverage(results: readonly InvariantRunResult[]): CloseCoverageSummary {
  const reasons: Record<CloseDisruptionReason, number> = {
    direct_input: 0,
    concurrent_open: 0,
    reversed: 0,
    growth_transient: 0,
    viewport_resize: 0,
    section_resize_above: 0,
  };
  let generated = 0;
  let i2Checked = 0;
  let i2Skipped = 0;
  let i4Checked = 0;
  let i4Skipped = 0;
  for (const result of results) {
    for (const close of result.closes) {
      generated += 1;
      if (!skipsI2(close)) {
        i2Checked += 1;
      } else {
        i2Skipped += 1;
        for (const reason of close.disruptions) reasons[reason] += 1;
      }
      if (!skipsI4(close)) {
        i4Checked += 1;
      } else {
        i4Skipped += 1;
      }
    }
  }
  return { generated, i2Checked, i2Skipped, i4Checked, i4Skipped, reasons };
}

/**
 * I2: During one disclosure close motion (without external disruption), the offset does not reverse:
 * after the first application write, no later write moves it the other way by more than one pixel.
 */
export function findI2ViolationsForCloses(result: InvariantRunResult): string[] {
  const violations: string[] = [];
  for (const close of result.closes) {
    if (skipsI2(close)) continue;
    let firstSign = 0;
    for (const write of close.writes) {
      if (Math.abs(write.delta) <= 1) continue;
      const sign = Math.sign(write.delta);
      if (firstSign === 0) {
        firstSign = sign;
      } else if (sign !== firstSign) {
        violations.push(
          `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion} close#${close.id}: ` +
            `offset reversed on frame ${write.frame} (${write.source}: ${write.from} -> ${write.to}, delta=${write.delta})`,
        );
      }
    }
  }
  return violations;
}

/**
 * I4: After the last frame of a close (with no direct input active), the offset is at or before
 * the painted tail and no further application write follows without new input or new content.
 * Also verifies that after any direct input settles, the final offset lands at or before the painted tail.
 */
export function findI4ViolationsForCloses(result: InvariantRunResult): string[] {
  const violations: string[] = [];
  for (const close of result.closes) {
    if (skipsI4(close)) continue;
    if (close.endOffset > close.endTail + 0.5) {
      violations.push(
        `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion} close#${close.id}: ` +
          `ended past painted tail (${close.endOffset} > ${close.endTail})`,
      );
    }
    if (close.endExtentHold > 0) {
      violations.push(
        `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion} close#${close.id}: ` +
          `retained extent hold (${close.endExtentHold}px) after close`,
      );
    }
    if (close.postSettleWrites.length > 0) {
      const summary = close.postSettleWrites
        .map((w) => `${w.source}:${w.from}->${w.to}@f${w.frame}`)
        .join(", ");
      violations.push(
        `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion} close#${close.id}: ` +
          `post-settle writes after close (${summary})`,
      );
    }
  }
  if (result.finalOffset > result.finalTail + 0.5) {
    violations.push(
      `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion}: ` +
        `final offset past painted tail after settle (${result.finalOffset} > ${result.finalTail}; ${result.finalState})`,
    );
  }
  if (result.finalExtentHold > 0) {
    violations.push(
      `seed=${result.seed} start=${result.start} reduced=${result.reducedMotion}: ` +
        `retained extent hold (${result.finalExtentHold}px) after settle`,
    );
  }
  return violations;
}
