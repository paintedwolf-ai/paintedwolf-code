import { vi } from "vitest";
import { mockScrollerMotion } from "../../test/scroll-mock.ts";
import { scrollportFrameGeneration } from "./scrollport-frame.ts";
import { bindScrollportMotion, unbindScrollportMotion } from "./scrollport-motion.ts";
import type { DeclaredHeightChange } from "./scrollport-press-anchor.ts";
import type { ScrollportCommitSource } from "./scrollport-motion-types.ts";
import { extentHoldPx } from "./scrollport-motion-test-harness.ts";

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

export type CloseMotionRecord = {
  id: number;
  rowIndex: number;
  startFrame: number;
  endFrame: number;
  /** True if direct input, a reversal, a viewport resize, or a content growth transient occurred during this close. */
  disruptedByExternalChange: boolean;
  writes: ApplicationWrite[];
  endOffset: number;
  endTail: number;
  endExtentHold: number;
  postSettleWrites: ApplicationWrite[];
};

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
  leaseObservations: number;
  finalOffset: number;
  finalTail: number;
  finalExtentHold: number;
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

const NON_APPLICATION_SOURCES: ReadonlySet<ScrollportCommitSource> = new Set([
  "thumb_drag",
  "track_click",
  "range_end_reseat",
  "pointer_reseat",
]);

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
  /** Advance timers and flush frames at the end of drain so all leases and glides settle. */
  settleAtEnd?: boolean;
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
 * Drives the real `ScrollportMotion` over a multi-row layout model with a manual frame clock.
 * Designed as a shared property harness for CB02 (I2, I4) and future cards CB03/CB04 (I1, I3, I6, I7).
 */
export function runScrollportSequence(opts: RunOptions): InvariantRunResult {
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
  let leaseObservations = 0;
  let disclosureId = 0;
  let activeCloses: CloseMotionRecord[] = [];
  let activeDisclosures: DisclosureMotionRecord[] = [];
  let pendingPostSettleClose: CloseMotionRecord | null = null;
  let lastCloseFrame = -Infinity;
  let lastOffsetBeforeCommit = scrollTopValue;
  let inExternalShift = false;
  let frameClamp: { frame: number; from: number; to: number } | null = null;
  let injectedApplied = false;
  let injectedFramesLeft = 0;
  let injectedRow: RowModel | undefined;
  let injectedDelta = 0;

  const checkI3 = (phase: string) => {
    if (!motion.extent.hasActiveLease()) return;
    const floor = motion.extent.maxLeaseFloor();
    const naturalMax = Math.max(0, naturalHeight() - clientHeight);
    if (floor <= naturalMax + 1) return;
    leaseObservations += 1;
    const reachableMax = Math.max(0, viewport.scrollHeight - clientHeight);
    if (reachableMax < floor - 1) {
      i3Violations.push(
        `seed=${opts.seed} start=${opts.start} reduced=${opts.reducedMotion} f=${frame} (${phase}): ` +
          `reachable range ${reachableMax} shrank below live lease floor ${floor} (owners=${motion.extent.activeLeaseOwners().join(",")})`,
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
      const leaseFloor = motion.extent.maxLeaseFloor();
      const allowedMax = Math.max(tail, leaseFloor);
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
      scrollTopValue = max;
      lastOffsetBeforeCommit = max;
      frameClamp = { frame, from: prev, to: max };
      i6Observations += 1;
      viewport.dispatchEvent(new Event("scroll"));
    }
  };

  const markActiveClosesDisrupted = () => {
    for (const c of activeCloses) c.disruptedByExternalChange = true;
    for (const d of activeDisclosures) d.disruptedByExternalChange = true;
  };

  const pointerClick = (el: Element) => {
    el.dispatchEvent(new MouseEvent("click", { bubbles: true, cancelable: true, detail: 1 }));
  };

  const startToggle = (row: RowModel, direction: "open" | "close") => {
    // Do not capture a fresh press-anchor rect during an injected transient; I7 compares
    // the same motion with and without a transient inside it.
    if (opts.start !== "tail" && injectedFramesLeft > 0) return;
    if (row.animating) {
      if (row.animating.direction === direction) return;
      // Reverse mid-motion.
      if (row.animating.closeRecord) {
        row.animating.closeRecord.disruptedByExternalChange = true;
        activeCloses = activeCloses.filter((c) => c !== row.animating!.closeRecord);
      }
      row.animating.disclosureRecord.disruptedByExternalChange = true;
      activeDisclosures = activeDisclosures.filter((d) => d !== row.animating!.disclosureRecord);
      row.animating.change.end();
      row.animating = undefined;
    }
    if (direction === "open") {
      following = false;
      // Two opposing disclosure motions (an open overlapping a close) are no longer a single disclosure motion (I2).
      for (const c of activeCloses) c.disruptedByExternalChange = true;
      for (const d of activeDisclosures) {
        if (d.direction === "close") d.disruptedByExternalChange = true;
      }
    } else {
      for (const d of activeDisclosures) {
        if (d.direction === "open") d.disruptedByExternalChange = true;
      }
    }
    pointerClick(row.press);
    const targetHeight = direction === "open" ? row.expandedHeight : row.collapsedHeight;
    const change = motion.declareHeightChange(row.shell);
    disclosureId += 1;
    const opposingInFlight = rows.some((r) => r.animating && r.animating.direction !== direction);
    const disruptedAtStart =
      motion.input.isDirectInputActive() || extentHoldPx(viewport) > 0 || opposingInFlight;
    const disclosureRecord: DisclosureMotionRecord = {
      id: disclosureId,
      direction,
      rowIndex: row.index,
      startFrame: frame,
      endFrame: frame,
      disruptedByExternalChange: disruptedAtStart,
      writes: [],
    };
    disclosures.push(disclosureRecord);
    activeDisclosures.push(disclosureRecord);
    let closeRecord: CloseMotionRecord | undefined;
    if (direction === "close") {
      closeId += 1;
      const closeDisruptedAtStart =
        motion.input.isDirectInputActive() || extentHoldPx(viewport) > 0 || opposingInFlight;
      closeRecord = {
        id: closeId,
        rowIndex: row.index,
        startFrame: frame,
        endFrame: frame,
        disruptedByExternalChange: closeDisruptedAtStart,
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
        injectedRow = undefined;
        injectedDelta = 0;
      }
    }
    if (opts.injectedTransient && !injectedApplied && frame === opts.injectedTransient.frame) {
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

    if (layoutChanged) {
      applyNativeClamp();
      motion.notifyLayoutMutated();
      checkI3("layout");
    }

    flushOneBrowserFrame(frame * 16);
    vi.advanceTimersByTime(16);
    checkI3("frame");

    for (const row of rows) {
      const anim = row.animating;
      if (anim && anim.framesLeft <= 0) {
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
        flushOneBrowserFrame(frame * 16);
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
        markActiveClosesDisrupted();
        const delta = Math.round((next() - 0.5) * 140);
        const max = Math.max(0, viewport.scrollHeight - clientHeight);
        if (delta < 0) following = false;
        scrollTopValue = Math.max(0, Math.min(max, scrollTopValue + delta));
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
          if (isAbove) markActiveClosesDisrupted();
          target.transientDelta = delta;
          target.transientFramesLeft = 1 + Math.floor(next() * 3);
          applyNativeClamp();
          motion.notifyLayoutMutated();
        }
      } else if (kind === "viewport-resize") {
        markActiveClosesDisrupted();
        clientHeight = 480 + Math.floor(next() * 240);
        applyNativeClamp();
        motion.notifyLayoutMutated();
      } else if (kind === "section-resize-above") {
        // Simulates a section resizing inside an activity group above the reading line
        // when the view is not following (ActivityGroupCard.reconcileSectionOffsets).
        if (!following) {
          const candidates = rows.filter((r) => !r.animating && documentTopOf(r.index) < scrollTopValue);
          if (candidates.length > 0) {
            markActiveClosesDisrupted();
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
        markActiveClosesDisrupted();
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

      stepFrame();
      // Periodically let direct input settle between bursts so closes run both under input and quiet.
      if (rows.every((r) => !r.animating && r.transientFramesLeft === 0) && next() < 0.2) {
        vi.advanceTimersByTime(650);
        for (let q = 0; q < 4; q += 1) {
          frame += 1;
          frameClamp = null;
          flushOneBrowserFrame(frame * 16 + 650);
        }
      }
    }

    // Drain any in-flight animations and transients.
    for (let drain = 0; drain < 12; drain += 1) {
      frame += 1;
      frameClamp = null;
      stepFrame();
      // Periodically let direct input settle between bursts so closes run both under input and quiet.
      if (rows.every((r) => !r.animating && r.transientFramesLeft === 0) && next() < 0.2) {
        vi.advanceTimersByTime(650);
        for (let q = 0; q < 4; q += 1) {
          frame += 1;
          frameClamp = null;
          flushOneBrowserFrame(frame * 16 + 650);
        }
        checkI3("settle");
      }
    }

    if (opts.settleAtEnd) {
      vi.advanceTimersByTime(700);
      for (let t = 0; t < 40; t += 1) {
        frame += 1;
        frameClamp = null;
        flushOneBrowserFrame(frame * 16 + 700);
        vi.advanceTimersByTime(16);
      }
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
      leaseObservations,
      finalOffset: viewport.scrollTop,
      finalTail: motion.extent.tailOffsetY(),
      finalExtentHold: extentHoldPx(viewport),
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
 * I2: During one disclosure close motion (without external disruption), the offset does not reverse:
 * after the first application write, no later write moves it the other way by more than one pixel.
 */
export function findI2ViolationsForCloses(result: InvariantRunResult): string[] {
  const violations: string[] = [];
  for (const close of result.closes) {
    if (close.disruptedByExternalChange) continue;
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
 */
export function findI4ViolationsForCloses(result: InvariantRunResult): string[] {
  const violations: string[] = [];
  for (const close of result.closes) {
    if (close.disruptedByExternalChange) continue;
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
  return violations;
}
