import {
  animateScrollportReveal,
  scrollportRevealDelta,
  type ScrollportRevealOptions,
} from "./scrollport-reveal.ts";
import { prefersReducedMotion } from "../interaction/reduced-motion.ts";
import { cancelScrollportFrame, scheduleScrollportFrame } from "./scrollport-frame.ts";
import { observeScrollportOffset } from "./scrollport-offset.ts";
import { ScrollportPressAnchor, type DeclaredHeightChange } from "./scrollport-press-anchor.ts";
import {
  denScrollDebugLog,
  isStreamScrollDebugEnabled,
  isStreamScrollTraceVerbose,
} from "../../chat/stream/den-scroll-debug.ts";

import { ScrollportInput } from "./scrollport-input.ts";
import { ScrollportExtent, type ExtentLease } from "./scrollport-extent.ts";
import { ScrollportTail } from "./scrollport-tail.ts";
import { ScrollportTrace } from "./scrollport-trace.ts";
import { SCROLL_EPSILON_PX, TAIL_BOUND_CONFIRM_FRAMES, type CommitHandler, type ScrollportCommitSource, type ScrollportTailPolicy } from "./scrollport-motion-types.ts";
const ANCHOR_ENDING_SOURCES: ReadonlySet<ScrollportCommitSource> = new Set(["thumb_drag", "track_click", "restore_anchor", "reveal", "jump"]);
const motionByHost = new WeakMap<HTMLElement, ScrollportMotion>();
const motionByViewport = new WeakMap<HTMLElement, ScrollportMotion>();
const tailPolicyByHost = new WeakMap<HTMLElement, ScrollportTailPolicy>();

class ScrollportMotion {
  readonly viewport: HTMLElement;
  readonly host: HTMLElement;
  readonly content: HTMLElement;
  readonly input: ScrollportInput;
  readonly extent: ScrollportExtent;
  readonly tail: ScrollportTail;
  private layoutReconcileFrame: number | undefined;
  private lastObservedOffsetY = 0;
  private intendedOffsetY = 0;
  private clampDetected = false;
  private contentShiftRemainder = 0;
  private readonly commitHandlers = new Map<CommitHandler, object>();
  private disposed = false;
  private reveal: ReturnType<typeof animateScrollportReveal> | undefined;
  private readonly stopOffsetObservation: () => void;
  private readonly pressAnchor: ScrollportPressAnchor;
  private readonly trace: ScrollportTrace;
  private activeCloseChanges = 0;
  private closeChangeSettling = false;
  private pendingCorrectionLease: ExtentLease | undefined;
  private pendingCorrectionFloor = 0;

  constructor(host: HTMLElement, viewport: HTMLElement, content: HTMLElement) {
    this.host = host;
    this.viewport = viewport;
    this.content = content;
    this.trace = new ScrollportTrace(host, viewport);
    this.extent = new ScrollportExtent(host, viewport, content, {
      isDirectInputActive: () => this.input.isDirectInputActive(),
      isTailPinned: () => this.tail.isTailPinned(),
      lastObservedOffset: () => this.lastObservedOffsetY,
      resolveTail: (natural) => this.tail.tailOffsetResolver?.(natural),
      claimsInput: (event) => claimedInputEvents.get(event) === this,
      observeNaturalHeight: (natural) => this.trace.observeNaturalHeight(natural),
    });
    this.tail = new ScrollportTail(viewport, {
      invalidateGeometry: () => this.extent.invalidateGeometry(),
      measureGeometry: (run) => this.extent.measureGeometry(run),
      tailOffsetY: () => this.extent.tailOffsetY(),
      intendedOffsetY: () => this.intendedOffsetY,
      extentHeld: () => this.extent.extentHoldAppliedPx,
      isDirectInputActive: () => this.input.isDirectInputActive(),
      isThumbGestureActive: () => this.input.isThumbGestureActive(),
      nativeStreamLive: () => this.input.nativeStreamLive(),
      inputDeadline: () => this.input.inputDeadline(),
      pressActive: () => this.pressAnchor.active,
      commit: (offset, source, opts) => this.commit(offset, source, opts),
      revealOffset: (offset, options) => this.revealOffset(offset, options),
      acquireExtentLease: (owner, floorOffset, opts) => this.extent.acquire(owner, floorOffset, opts),
    });
    this.input = new ScrollportInput(host, viewport, {
      invalidateGeometry: () => this.extent.invalidateGeometry(),
      measureGeometry: (run) => this.extent.measureGeometry(run),
      nativeMaxOffsetY: () => this.extent.nativeMaxOffsetY(),
      reconcilePinnedTail: () => this.tail.reconcilePinnedTail(),
      measuredTail: (refresh) => {
        if (refresh || (!this.extent.lastMeasuredTail && this.tail.tailOffsetResolver)) this.extent.tailOffsetY();
        return this.extent.lastMeasuredTail;
      },
      commitTailBound: (offset) => this.commit(offset, "tail_bound"),
      scheduleTailBoundReconcile: (attempts) => this.tail.scheduleTailBoundReconcile(attempts),
      handOffHeldRange: (offset, caller) => this.tail.holdUndeclaredContraction(offset, caller),
      directInputFloor: () => {
        const nativeOffset = this.viewport.scrollTop;
        return this.extent.hasActiveLease("direct_input") && this.isNativelyClamped(nativeOffset)
          ? this.intendedOffsetY
          : nativeOffset;
      },
      acquireExtentLease: (owner, floorOffset, opts) => this.extent.acquire(owner, floorOffset, opts),
      extentHeld: () => this.extent.extentHoldAppliedPx,
      resetApplicationClaim: (floorOffset) => {
        const nativeOffset = this.viewport.scrollTop;
        this.lastObservedOffsetY = nativeOffset;
        if (Math.abs(floorOffset - nativeOffset) <= SCROLL_EPSILON_PX) {
          this.intendedOffsetY = nativeOffset;
          this.clampDetected = false;
        }
        this.pressAnchor.end();
        this.trace.resetDisclosure();
        this.contentShiftRemainder = 0;
        this.tail.tailRangeReleased = false;
        this.releasePendingCorrection("direct_input");
        this.tail.releaseContractionLease("direct_input");
        this.cancelReveal();
      },
    });

    // A rebound scrollport inherits the offset it is already showing.
    this.lastObservedOffsetY = viewport.scrollTop;
    this.intendedOffsetY = viewport.scrollTop;
    this.host.addEventListener("pointerdown", this.cancelReveal);
    this.host.addEventListener("keydown", this.cancelReveal);
    this.stopOffsetObservation = observeScrollportOffset(viewport, this.noteObservedOffset);
    this.pressAnchor = new ScrollportPressAnchor(host, viewport, {
      scheduleCorrection: () => this.scheduleLayoutCorrection(),
      released: () => this.tail.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES),
    });
  }

  private isDeclaredCloseActive(): boolean {
    return this.activeCloseChanges > 0 || this.closeChangeSettling;
  }

  private readonly finishCloseChangeSettle = (): void => {
    this.closeChangeSettling = false;
  };

  declareHeightChange(shell: HTMLElement, direction: "open" | "close"): DeclaredHeightChange {
    this.input.reconcileLease();
    const closing = direction === "close";
    if (this.extent.extentHoldAppliedPx === 0) {
      this.tail.releaseContractionLease("declareHeightChange");
      if (closing && !this.input.nativeStreamLive() && !this.input.isThumbGestureActive()) {
        // A quiet prior wheel's grace lease holds no spacer; drop it so a declared close
        // follows the painted tail in one motion without a mid-close clamp-and-restore bounce.
        if (this.input.isDirectInputActive()) this.input.interruptDirectInput();
      }
      if (closing && !this.input.isDirectInputActive()) {
        if (this.tail.glidingToTail) this.cancelReveal();
        // A declared close holds no range past the painted tail.
        this.tail.tailRangeReleased = true;
      }
    }
    this.trace.beginDisclosure(this.pressAnchor.active || this.tail.glidingToTail);
    if (closing) {
      this.activeCloseChanges += 1;
      this.closeChangeSettling = false;
      cancelScrollportFrame(this.viewport, this.finishCloseChangeSettle);
    }
    const change = closing && this.tail.isTailPinned()
      ? undefined
      : this.pressAnchor.declare(shell);
    let ended = false;
    return {
      end: () => {
        if (ended) return;
        ended = true;
        if (closing) {
          this.activeCloseChanges = Math.max(0, this.activeCloseChanges - 1);
        }
        change?.end();
        this.trace.endDisclosure(this.pressAnchor.active || this.tail.glidingToTail);
        if (closing && this.activeCloseChanges === 0 && !this.disposed) {
          this.closeChangeSettling = true;
          scheduleScrollportFrame(this.viewport, "measure", this.finishCloseChangeSettle);
        }
      },
    };
  }

  private scheduleLayoutCorrection(): void {
    if (this.disposed) return;
    if (this.clampDetected) {
      this.tail.cancelPendingTailBoundConfirmation();
    }
    scheduleScrollportFrame(this.viewport, "measure", this.runLayoutCorrection);
  }

  private isNativelyClamped(
    nativeOffset: number,
    intendedOffset = this.intendedOffsetY,
  ): boolean {
    if (nativeOffset >= intendedOffset - SCROLL_EPSILON_PX) return false;
    const publishedMax = Math.max(
      0,
      this.extent.geometry("scrollHeight") - this.extent.geometry("clientHeight"),
    );
    return (
      intendedOffset > publishedMax + SCROLL_EPSILON_PX &&
      Math.abs(nativeOffset - publishedMax) <= SCROLL_EPSILON_PX
    );
  }

  private readonly runLayoutCorrection = (): void => {
    if (this.disposed) return;
    this.extent.measureGeometry(() => {
      const nativeOffset = this.viewport.scrollTop;
      const intended = this.intendedOffsetY;
      const wasClamped = this.clampDetected;
      this.clampDetected = false;

      const clampedNow = this.isNativelyClamped(nativeOffset, intended);
      const nativeClamped =
        (wasClamped && nativeOffset < intended - SCROLL_EPSILON_PX) || clampedNow;

      // Sample press-anchor drift in document coordinates, invariant to any same-frame clamp.
      const anchorSample = this.pressAnchor.sampleDrift();
      const drift = anchorSample?.drift ?? 0;

      if (
        anchorSample &&
        (drift !== 0 || Math.abs(anchorSample.target - nativeOffset) >= SCROLL_EPSILON_PX)
      ) {
        const target = anchorSample.target;
        const tail = this.extent.tailOffsetY();
        if (target > tail + SCROLL_EPSILON_PX) {
          // A close never holds range past the painted tail; yield and adopt the clamped offset.
          this.pressAnchor.end();
          this.intendedOffsetY = nativeOffset;
          this.lastObservedOffsetY = nativeOffset;
          return;
        }
        if (Math.abs(target - nativeOffset) >= 0.5) {
          this.commit(target, "content_shift");
        } else {
          this.intendedOffsetY = nativeOffset;
          this.lastObservedOffsetY = nativeOffset;
        }
        if (anchorSample.keepObserving && this.pressAnchor.active) {
          this.scheduleLayoutCorrection();
        } else if (this.pressAnchor.active) {
          this.pressAnchor.end();
        }
        return;
      }

      if (nativeClamped) {
        const coveredByLease =
          this.extent.hasActiveLease("direct_input") ||
          this.extent.hasActiveLease("pending_correction") ||
          this.extent.hasActiveLease("undeclared_contraction");
        if (
          !this.extent.canRetainExtent() ||
          this.input.isThumbGestureActive() ||
          (!coveredByLease &&
            (this.isDeclaredCloseActive() ||
              this.pressAnchor.active ||
              this.tail.isTailPinned() ||
              this.tail.tailRangeReleased))
        ) {
          if (this.pressAnchor.active) this.pressAnchor.end();
          this.intendedOffsetY = nativeOffset;
          this.lastObservedOffsetY = nativeOffset;
          return;
        }
        if (!coveredByLease) {
          this.tail.holdUndeclaredContraction(intended, "layoutCorrection");
        }
        const allowedMax = this.extent.maxOffsetY();
        const restoreTarget = Math.min(intended, allowedMax);
        if (restoreTarget > nativeOffset + SCROLL_EPSILON_PX) {
          this.commit(restoreTarget, "layout_compensation");
          this.tail.deferTailBoundConfirmation(TAIL_BOUND_CONFIRM_FRAMES);
        } else {
          this.intendedOffsetY = nativeOffset;
          this.lastObservedOffsetY = nativeOffset;
          if (this.tail.tailCanRecedeSilently()) {
            this.tail.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
          }
        }
      } else if (Math.abs(nativeOffset - intended) > SCROLL_EPSILON_PX) {
        this.intendedOffsetY = nativeOffset;
        this.lastObservedOffsetY = nativeOffset;
      }

      if (anchorSample && this.pressAnchor.active) {
        if (anchorSample.keepObserving) {
          this.scheduleLayoutCorrection();
        } else {
          this.pressAnchor.end();
        }
      }
    });
  };

  private noteObservedOffset = (offset: number): void => {
    this.lastObservedOffsetY = offset;
    if (this.input.isThumbGestureActive() || !this.isNativelyClamped(offset)) {
      this.intendedOffsetY = offset;
      this.clampDetected = false;
      return;
    }
    this.clampDetected = true;
    this.scheduleLayoutCorrection();
  };

  offsetY(): number {
    return this.lastObservedOffsetY;
  }

  private syncPendingCorrection(wanted: number, caller: string): void {
    const floor = Math.max(0, wanted);
    if (this.pendingCorrectionLease) {
      if (floor > this.pendingCorrectionFloor) {
        this.pendingCorrectionFloor = floor;
        this.pendingCorrectionLease.raise(floor, caller);
      } else if (floor < this.pendingCorrectionFloor) {
        this.pendingCorrectionFloor = floor;
        this.pendingCorrectionLease.lower(floor, caller);
      } else if (floor > this.extent.nativeMaxOffsetY()) {
        this.extent.publishRetainedExtent(caller);
      }
      return;
    }
    if (floor > this.extent.nativeMaxOffsetY()) {
      this.pendingCorrectionFloor = floor;
      this.pendingCorrectionLease = this.extent.acquire("pending_correction", floor, { caller });
    }
  }

  private releasePendingCorrection(caller: string): void {
    cancelScrollportFrame(this.viewport, this.reconcilePendingCorrection);
    const lease = this.pendingCorrectionLease;
    if (!lease) return;
    this.pendingCorrectionLease = undefined;
    this.pendingCorrectionFloor = 0;
    lease.release(caller);
  }

  private schedulePendingCorrectionReconcile(): void {
    if (this.disposed) return;
    scheduleScrollportFrame(this.viewport, "measure", this.reconcilePendingCorrection);
  }

  private readonly reconcilePendingCorrection = (): void => {
    if (this.disposed || !this.pendingCorrectionLease) return;
    this.extent.measureGeometry(() => {
      if (this.pendingCorrectionFloor <= this.extent.tailOffsetY() + SCROLL_EPSILON_PX) {
        this.releasePendingCorrection("pending_correction:covered");
        return;
      }
      this.tail.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
    });
  };

  commit(
    nextOffset: number,
    source: ScrollportCommitSource,
    opts?: {
      axis?: "x" | "y" | "both";
      /** Known range avoids another layout read. */
      measuredMaxOffset?: number;
    },
  ): void {
    this.write({ offset: nextOffset }, source, opts);
  }

  commitShift(
    delta: number,
    fromOffset: number,
    source: ScrollportCommitSource,
  ): number {
    return this.extent.measureGeometry(() => {
      const lostOffset = fromOffset - this.viewport.scrollTop;
      // A measured offset beyond the native range proves a clamp, even for a one-pixel shrink.
      const reclaimed = lostOffset > 0 &&
        (fromOffset > this.extent.nativeMaxOffsetY() ||
          (!this.input.isDirectInputActive() && lostOffset > SCROLL_EPSILON_PX));
      if (reclaimed) {
        return this.write({ offset: Math.max(0, fromOffset + delta) }, source) - fromOffset;
      }
      const before = this.viewport.scrollTop;
      const moved = this.write({ delta }, source) - before;
      // Quantized offsets land a fraction either side of the request; that fraction is this
      // correction's to carry. A whole pixel beyond it is travel the scrolling thread made.
      if (Math.abs(moved - delta) < 1) return moved;
      return delta >= 0 ? Math.min(delta, Math.max(0, moved)) : Math.max(delta, Math.min(0, moved));
    });
  }

  private write(
    request: { offset: number } | { delta: number },
    source: ScrollportCommitSource,
    opts?: {
      axis?: "x" | "y" | "both";
      /** Known range avoids another layout read. */
      measuredMaxOffset?: number;
    },
  ): number {
    // Deliberate moves end a press anchor; the tail pin waits for it and its settle glide.
    if (ANCHOR_ENDING_SOURCES.has(source)) this.pressAnchor.end();
    else if (source === "repin_tail" && (this.pressAnchor.active || this.tail.glidingToTail || this.input.nativeStreamLive())) {
      // A native stream drives the offset; the pin lands once it goes quiet.
      return this.viewport.scrollTop;
    }
    return this.extent.measureGeometry(() => {
      // A relative write moves one axis and lands wherever the scroller already was.
      const relative = "delta" in request;
      const axis = relative ? "y" : opts?.axis ?? "y";
      const beforeX = this.viewport.scrollLeft;
      const beforeY = this.viewport.scrollTop;
      const wanted = relative ? beforeY + request.delta : request.offset;
      const holdsTarget =
        source === "layout_compensation" || source === "content_shift";
      if (holdsTarget && axis !== "x") {
        this.syncPendingCorrection(wanted, `write:${source}`);
      }
      const measuredMax = opts?.measuredMaxOffset;
      const maxX = axis === "y"
        ? beforeX
        : axis === "x" && measuredMax !== undefined
          ? measuredMax
          : this.extent.maxOffsetX();
      // A caller's measured range already includes any retained extent, so the tail needs no read.
      const maxY = axis === "x"
        ? beforeY
        : axis === "y" && measuredMax !== undefined
          ? measuredMax
          : this.commitClampMaxY(source, holdsTarget ? wanted : 0);
      const nextX =
        axis === "y" ? beforeX : Math.max(0, Math.min(maxX, wanted));
      const nextY =
        axis === "x" ? beforeY : Math.max(0, Math.min(maxY, wanted));

      // Every physical write gets its own record, before it happens.
      const traceWrite = (from: number, delta?: number): void => {
        if (!isStreamScrollTraceVerbose()) return;
        denScrollDebugLog("scroll", "commit", {
          host: this.trace.hostLabel(),
          source,
          from: Math.round(from),
          to: Math.round(nextY),
          delta: delta === undefined ? undefined : Math.round(delta),
          maxTop: maxY,
          clientHeight: this.extent.geometry("clientHeight"),
          scrollHeight: this.viewport.scrollHeight,
          extentHold: this.extent.extentHoldAppliedPx,
          thumbDrag: this.input.isThumbGestureActive() ? 1 : 0,
          directInput: this.input.isDirectInputActive() ? 1 : 0,
        });
      };
      traceWrite(beforeY, relative ? request.delta : undefined);

      if (axis !== "x") {
        if (source !== "content_shift" && source !== "layout_compensation") this.contentShiftRemainder = 0;
        if (source === "tail_bound") this.tail.tailRangeReleased = true;
        else if (source !== "layout_compensation" && source !== "content_shift") this.tail.tailRangeReleased = false;
        if (!holdsTarget) {
          this.releasePendingCorrection(`write:${source}`);
          if (source === "repin_tail" || source === "jump" || source === "tail_bound") {
            this.tail.releaseContractionLease(`write:${source}`);
          }
        }
      }
      if (relative ? request.delta === 0 : beforeX === nextX && beforeY === nextY) {
        if (axis !== "x") {
          this.intendedOffsetY = beforeY;
          this.clampDetected = false;
        }
        return beforeY;
      }

      if (relative) {
        // The scroller clamps a relative move itself, against the position it holds.
        this.viewport.scrollBy(0, request.delta);
      } else if (axis === "both") {
        this.viewport.scrollLeft = nextX;
        this.viewport.scrollTop = nextY;
      } else if (axis === "x") {
        this.viewport.scrollLeft = nextX;
      } else {
        this.viewport.scrollTop = nextY;
      }
      // Synchronize scroller geometry after programmatic offset changes.
      void this.viewport.offsetHeight;
      // Native layout can clamp or reject an absolute write without emitting a scroll event.
      let landedY = this.viewport.scrollTop;
      if (holdsTarget && axis === "y" && this.pendingCorrectionLease && landedY < nextY - SCROLL_EPSILON_PX) {
        // The write's reflow landed a contraction the held extent was not sized for, so it
        // is sized again against the laid-out content and the target placed once more.
        this.extent.invalidateGeometry();
        this.extent.publishRetainedExtent(`write:${source}:reflow`);
        traceWrite(landedY);
        this.viewport.scrollTop = nextY;
        void this.viewport.offsetHeight;
        landedY = this.viewport.scrollTop;
      }
      // Restore point for native clamps during contraction.
      if (axis !== "x") {
        this.lastObservedOffsetY = landedY;
        this.intendedOffsetY = landedY;
        this.clampDetected = false;
        this.trace.noteCommit(source, beforeY, landedY, this.pressAnchor.active || this.tail.glidingToTail);
        this.trace.noteFrameWrite(source, beforeY, landedY);
        if (source === "thumb_drag") {
          this.input.noteThumbOffset(landedY);
        }
        if (holdsTarget && this.pendingCorrectionLease) {
          if (
            this.extent.hasActiveLease("direct_input") ||
            this.extent.hasActiveLease("undeclared_contraction") ||
            landedY <= this.extent.tailOffsetY() + SCROLL_EPSILON_PX
          ) {
            this.releasePendingCorrection(`write:${source}:landed`);
          } else {
            // Ensure a correction past the tail either releases once runway catches up or settles to the tail.
            this.schedulePendingCorrectionReconcile();
          }
        }
      }
      const position = { top: landedY, left: this.viewport.scrollLeft };
      for (const [handler, subscription] of [...this.commitHandlers]) {
        if (this.commitHandlers.get(handler) === subscription) handler(source, position);
      }
      // Editor paint can change measured content after an offset commit.
      if (this.commitHandlers.size > 0) this.extent.invalidateGeometry();
      return landedY;
    });
  }

  revealOffset(offset: number, options: ScrollportRevealOptions = {}): Promise<boolean> {
    this.cancelReveal();
    if (this.disposed) return Promise.resolve(false);
    const coordinates = options.coordinates ?? {
      read: () => this.intendedOffsetY,
      publish: (offset: number) => this.commit(offset, "reveal"),
    };
    const reveal = animateScrollportReveal({
      ...options, coordinates,
      target: () => options.coordinates ? offset : Math.min(this.extent.maxOffsetY(), offset),
      reducedMotion: prefersReducedMotion(this.viewport.ownerDocument.defaultView),
    });
    this.reveal = reveal;
    reveal.begin();
    return reveal.finished.finally(() => {
      if (this.reveal === reveal) this.reveal = undefined;
    });
  }

  cancelReveal = (): void => {
    this.reveal?.cancel();
    this.reveal = undefined;
  };

  revealElement(
    element: Element,
    opts?: { block?: ScrollLogicalPosition; glide?: boolean },
  ): void {
    const { top, bottom } = element.getBoundingClientRect();
    this.revealSpan(top, bottom, opts);
  }

  /** Reveals the vertical span between two client coordinates. */
  revealSpan(
    top: number,
    bottom: number,
    opts?: { block?: ScrollLogicalPosition; glide?: boolean },
  ): void {
    const delta = scrollportRevealDelta(
      this.viewport.getBoundingClientRect(),
      { top, bottom },
      opts?.block,
    );
    if (Math.abs(delta) < SCROLL_EPSILON_PX) return;
    this.cancelApplicationMotion();
    if (opts?.glide) void this.revealOffset(this.viewport.scrollTop + delta);
    else this.commit(this.viewport.scrollTop + delta, "reveal");
  }

  shiftContent(deltaY: number, fromOffset: number): number {
    if (!Number.isFinite(deltaY) || !Number.isFinite(fromOffset)) return 0;
    if (this.input.isThumbGestureActive()) {
      denScrollDebugLog("scroll", "content-shift", {
        from: Math.round(this.viewport.scrollTop),
        delta: Math.round(deltaY),
        applied: 0,
        thumbDrag: 1,
      });
      return 0;
    }
    return this.extent.measureGeometry(() => {
      const before = this.viewport.scrollTop;
      if (this.tail.pinControlsOffset()) {
        // The tail pin absorbs content shifts.
        this.extent.invalidateGeometry();
        this.tail.reconcilePinnedTail();
        return this.viewport.scrollTop - before;
      }
      const requested = deltaY + this.contentShiftRemainder;
      const applied = this.commitShift(requested, fromOffset, "content_shift");
      this.lastObservedOffsetY = this.viewport.scrollTop;
      const remainder = requested - applied;
      // Boundary clamps discard excess fractional movement.
      this.contentShiftRemainder = Math.abs(remainder) < 1 ? remainder : 0;
      denScrollDebugLog("scroll", "content-shift", {
        from: Math.round(before),
        delta: Math.round(deltaY),
        applied: Math.round(applied),
      });
      return applied;
    });
  }

  subscribeCommits(
    handler: CommitHandler,
  ): () => void {
    const subscription = this.commitHandlers.get(handler) ?? {};
    this.commitHandlers.set(handler, subscription);
    return () => {
      if (this.commitHandlers.get(handler) === subscription) this.commitHandlers.delete(handler);
    };
  }

  cancelApplicationMotion(): void {
    this.pressAnchor.end();
    this.trace.resetDisclosure();
    this.cancelReveal();
    if (isStreamScrollTraceVerbose()) {
      denScrollDebugLog("scroll", "application-motion-cancelled", {
        from: Math.round(this.viewport.scrollTop),
      });
    }
    this.input.cancelApplicationInput();
  }

  dispose(): void {
    this.cancelReveal();
    this.host.removeEventListener("pointerdown", this.cancelReveal);
    this.host.removeEventListener("keydown", this.cancelReveal);
    this.disposed = true;
    this.input.dispose();
    this.cancelLayoutReconcile();
    this.tail.dispose();
    this.commitHandlers.clear();
    this.stopOffsetObservation();
    this.activeCloseChanges = 0;
    this.closeChangeSettling = false;
    cancelScrollportFrame(this.viewport, this.finishCloseChangeSettle);
    this.clampDetected = false;
    cancelScrollportFrame(this.viewport, this.runLayoutCorrection);
    this.releasePendingCorrection("dispose");
    this.pressAnchor.dispose();
    this.extent.dispose();
    this.trace.dispose();
  }

  scheduleLayoutReconcile(): void {
    this.extent.invalidateGeometry();
    if (this.disposed || this.layoutReconcileFrame !== undefined) return;
    this.layoutReconcileFrame = requestAnimationFrame(() => {
      this.layoutReconcileFrame = undefined;
      if (!this.disposed) this.notifyLayoutMutated();
    });
  }

  private cancelLayoutReconcile(): void {
    if (this.layoutReconcileFrame === undefined) return;
    cancelAnimationFrame(this.layoutReconcileFrame);
    this.layoutReconcileFrame = undefined;
  }

  notifyLayoutMutated(): void {
    // A resize observation already supplies the settled layout for this frame.
    this.cancelLayoutReconcile();
    this.extent.invalidateGeometry();
    this.extent.measureGeometry(() => {
      this.input.reconcileLease();
      if (!this.pendingCorrectionLease) this.input.reconcileGrowingViewportTail();
      const clampedOnLayout = this.isNativelyClamped(this.viewport.scrollTop);
      if (clampedOnLayout) {
        this.clampDetected = true;
        this.scheduleLayoutCorrection();
      }
      this.tail.noteLayoutContraction(
        !this.isDeclaredCloseActive() &&
          !this.pressAnchor.active &&
          !this.pendingCorrectionLease &&
          !this.clampDetected,
      );
      this.extent.refreshRetainedExtent("notifyLayoutMutated");
      if (isStreamScrollDebugEnabled()) {
        this.trace.observeNaturalHeight(this.extent.contentHeight());
      }
      this.pressAnchor.noteLayout();
      this.tail.reconcilePinnedTail();
      // Releases a held offset once geometry stops moving.
      if (this.tail.tailCanRecedeSilently()) {
        this.tail.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
      }
    });
  }

  private commitClampMaxY(
    source: ScrollportCommitSource,
    extraCeiling: number,
  ): number {
    if (source === "thumb_drag" || source === "track_click") {
      return this.extent.inputMaxOffsetY();
    }
    // Application tail movement excludes retained blank extent.
    if (
      source === "repin_tail" ||
      source === "jump" ||
      source === "tail_bound"
    ) {
      return this.extent.tailOffsetY();
    }
    return Math.max(this.extent.maxOffsetY(), extraCeiling);
  }
}

export type { ScrollportMotion };

export function bindScrollportMotion(
  host: HTMLElement,
  viewport: HTMLElement,
  content: HTMLElement,
): ScrollportMotion {
  const existing = motionByHost.get(host);
  if (existing && existing.viewport === viewport && existing.content === content) {
    return existing;
  }
  const viewportMotion = motionByViewport.get(viewport);
  if (viewportMotion && viewportMotion.host !== host) {
    throw new Error("A scroll viewport can belong to only one host.");
  }
  if (existing) {
    existing.dispose();
    motionByViewport.delete(existing.viewport);
  }
  const motion = new ScrollportMotion(host, viewport, content);
  motion.tail.applyTailPolicy(tailPolicyByHost.get(host));
  motionByHost.set(host, motion);
  motionByViewport.set(viewport, motion);
  return motion;
}

/** Tail policy persists across scrollport bindings. */
export function setScrollportTailPolicy(
  host: HTMLElement,
  policy: ScrollportTailPolicy | null,
): void {
  if (policy) tailPolicyByHost.set(host, policy);
  else tailPolicyByHost.delete(host);
  motionByHost.get(host)?.tail.applyTailPolicy(policy ?? undefined);
}

export function unbindScrollportMotion(host: HTMLElement): void {
  const motion = motionByHost.get(host);
  if (!motion) return;
  motion.dispose();
  motionByViewport.delete(motion.viewport);
  motionByHost.delete(host);
}

export function scrollportMotionForHost(
  host: HTMLElement,
): ScrollportMotion | undefined {
  return motionByHost.get(host);
}

export function scrollportMotionForViewport(
  viewport: HTMLElement,
): ScrollportMotion | undefined {
  return motionByViewport.get(viewport);
}

export function scrollportMotionContaining(
  element: Element,
): ScrollportMotion | undefined {
  let current: Element | null = element;
  while (current) {
    if (current instanceof HTMLElement) {
      const motion = motionByHost.get(current);
      if (motion) return motion;
    }
    current = current.parentElement;
  }
  return undefined;
}

/** Reveals an element through its scrollport's application writer. */
export function revealElementInScrollport(
  element: Element,
  opts?: { block?: ScrollLogicalPosition },
): void {
  const block = opts?.block ?? "nearest";
  const motion = scrollportMotionContaining(element);
  if (motion) {
    motion.revealElement(element, { block });
    return;
  }
  element.scrollIntoView({ block, inline: "nearest" });
}

export function requireScrollportMotionForViewport(
  viewport: HTMLElement,
): ScrollportMotion {
  const motion = motionByViewport.get(viewport);
  if (!motion) {
    throw new Error("Scrollport motion is not attached to this viewport.");
  }
  return motion;
}

/** Events already claimed by the innermost scrollport they passed through. */
const claimedInputEvents = new WeakMap<Event, ScrollportMotion>();

/** Unscrollable axes pass input to the parent when CSS allows it. */
export function wheelPassesThroughScrollport(
  viewport: HTMLElement,
  event: WheelEvent,
): boolean {
  const horizontal = Math.abs(event.deltaX) > Math.abs(event.deltaY);
  const style = getComputedStyle(viewport);
  const chaining = horizontal ? style.overscrollBehaviorX : style.overscrollBehaviorY;
  if (chaining !== "auto") return false;
  const overflow = horizontal ? style.overflowX : style.overflowY;
  if (overflow === "hidden" || overflow === "clip") return true;
  return horizontal
    ? viewport.scrollWidth <= viewport.clientWidth
    : viewport.scrollHeight <= viewport.clientHeight;
}

/** The innermost scrollport claims native input before layout reconciliation. */
export function bindScrollportNativeInput(motion: ScrollportMotion): () => void {
  const onInput = (event: Event) => {
    // Pinch input changes zoom.
    if (event instanceof WheelEvent && event.ctrlKey) return;
    if (event instanceof WheelEvent && wheelPassesThroughScrollport(motion.viewport, event)) return;
    if (claimedInputEvents.has(event)) return;
    claimedInputEvents.set(event, motion);
    if (event instanceof WheelEvent && motion.extent.refusesWheelPastTail(event)) return;
    motion.input.noteNativeInput(event.type === "touchmove" ? "touch" : "wheel");
  };
  motion.host.addEventListener("wheel", onInput, { passive: true });
  motion.host.addEventListener("touchmove", onInput, { passive: true });
  return () => {
    motion.host.removeEventListener("wheel", onInput);
    motion.host.removeEventListener("touchmove", onInput);
    motion.input.interruptDirectInput();
  };
}
