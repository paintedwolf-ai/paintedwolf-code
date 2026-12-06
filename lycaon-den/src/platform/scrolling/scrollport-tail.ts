import { cancelScrollportFrame, scheduleScrollportFrame } from "./scrollport-frame.ts";
import { SCROLL_EPSILON_PX, TAIL_BOUND_CONFIRM_FRAMES, devicePixelTolerance, type ScrollportCommitSource, type ScrollportTailPolicy } from "./scrollport-motion-types.ts";
import type { ExtentLease, ExtentLeaseOwner } from "./scrollport-extent.ts";
import type { ScrollportRevealOptions } from "./scrollport-reveal.ts";

type TailPorts = {
  invalidateGeometry(): void;
  measureGeometry<T>(run: () => T): T;
  tailOffsetY(): number;
  intendedOffsetY(): number;
  extentHeld(): number;
  isDirectInputActive(): boolean;
  isThumbGestureActive(): boolean;
  nativeStreamLive(): boolean;
  inputDeadline(): number;
  pressActive(): boolean;
  commit(offset: number, source: ScrollportCommitSource, opts?: { measuredMaxOffset?: number }): void;
  revealOffset(offset: number, options?: ScrollportRevealOptions): Promise<boolean>;
  acquireExtentLease(
    owner: ExtentLeaseOwner,
    floorOffset: number,
    opts?: { caller?: string; publish?: boolean },
  ): ExtentLease;
};

const MAX_INTERRUPTED_GLIDE_RETRIES = 2;

export class ScrollportTail {
  private tailBound: { attempts: number; sampled: number } | undefined;
  private tailBoundTimer: ReturnType<typeof setTimeout> | undefined;
  private deferredTailBoundAttempts = 0;
  private interruptedGlideRetries = 0;
  private contractionLease: ExtentLease | undefined;
  private glideTailFloor = 0;
  tailRangeReleased = false;
  glidingToTail = false;
  private tailPin: (() => boolean) | null = null;
  tailOffsetResolver: ((naturalTailOffset: number) => number | null) | undefined;
  private disposed = false;
  constructor(readonly viewport: HTMLElement, private readonly ports: TailPorts) {}

  setTailPin(pin: (() => boolean) | null): void {
    this.tailPin = pin;
  }

  applyTailPolicy(policy: ScrollportTailPolicy | undefined): void {
    this.setTailOffsetResolver(policy?.resolveTail);
    this.setTailPin(policy?.pinned ?? null);
  }

  isTailPinned(): boolean {
    return this.tailPin?.() ?? false;
  }

  private gestureControlsOffset(): boolean {
    return this.ports.isThumbGestureActive() || this.ports.nativeStreamLive();
  }

  pinControlsOffset(): boolean {
    return (
      this.isTailPinned() &&
      !this.gestureControlsOffset() &&
      !this.ports.pressActive() &&
      !this.glidingToTail
    );
  }

  tailCanRecedeSilently(): boolean {
    return (
      this.tailOffsetResolver !== undefined ||
      this.ports.extentHeld() > 0 ||
      this.contractionLease !== undefined ||
      this.ports.isDirectInputActive()
    );
  }

  holdUndeclaredContraction(floorOffset: number, caller = "undeclared_contraction:acquire"): void {
    if (this.disposed) return;
    if (!this.contractionLease) {
      this.contractionLease = this.ports.acquireExtentLease("undeclared_contraction", floorOffset, { caller });
    } else {
      this.contractionLease.raise(floorOffset, caller);
    }
  }

  releaseContractionLease(caller = "undeclared_contraction:release"): void {
    const lease = this.contractionLease;
    if (!lease) return;
    this.contractionLease = undefined;
    lease.release(caller);
  }

  /** Acquires or lowers an undeclared-contraction lease when layout finds the offset past the tail. */
  noteLayoutContraction(undeclared: boolean): void {
    if (this.glidingToTail) {
      if (!this.disposed) {
        this.glideTailFloor = Math.max(this.glideTailFloor, this.ports.tailOffsetY());
      }
      return;
    }
    if (
      this.disposed ||
      !undeclared ||
      this.ports.isDirectInputActive() ||
      this.isTailPinned() ||
      this.tailRangeReleased
    ) {
      return;
    }
    const offset = this.viewport.scrollTop;
    if (this.contractionLease) {
      this.contractionLease.lower(offset, "undeclared_contraction:lower");
      return;
    }
    if (offset <= SCROLL_EPSILON_PX || this.ports.extentHeld() > 0) return;
    const tail = this.ports.tailOffsetY();
    if (offset > tail + SCROLL_EPSILON_PX) {
      this.contractionLease = this.ports.acquireExtentLease("undeclared_contraction", offset, {
        caller: "undeclared_contraction:acquire",
      });
    }
  }

  reconcilePinnedTail(): void {
    if (!this.pinControlsOffset()) return;
    const tail = this.ports.tailOffsetY();
    const tolerance = devicePixelTolerance(this.viewport.ownerDocument.defaultView);
    if (Math.abs(this.viewport.scrollTop - tail) <= tolerance) return;
    this.ports.commit(tail, "repin_tail");
  }

  setTailOffsetResolver(
    resolver: ((naturalTailOffset: number) => number | null) | undefined,
  ): void {
    this.tailOffsetResolver = resolver;
    this.ports.invalidateGeometry();
    // Boundary changes require a fresh tail measurement before offset correction.
    this.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
  }

  releaseTailRange(): void {
    this.tailRangeReleased = true;
    this.releaseContractionLease("releaseTailRange");
    this.reconcileTailBound();
  }

  reconcileTailBound(): void {
    this.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
  }

  /** Cancels a queued confirmation frame so a pending layout correction runs first. */
  cancelPendingTailBoundConfirmation(): void {
    if (!this.tailBound) return;
    this.tailBound = undefined;
    cancelScrollportFrame(this.viewport, this.confirmTailBound);
  }

  /** Defers any in-flight confirmation to a fresh frame after a layout correction commits. */
  deferTailBoundConfirmation(attempts: number): void {
    this.cancelPendingTailBoundConfirmation();
    this.scheduleTailBoundReconcile(attempts);
  }

  scheduleTailBoundReconcile(attempts: number): void {
    if (this.disposed || attempts <= 0) return;
    if (this.tailBound) {
      this.tailBound.attempts = Math.max(this.tailBound.attempts, attempts);
      return;
    }
    // Claims can expire without another layout notification.
    if (this.ports.isDirectInputActive()) {
      this.deferTailBoundReconcile(attempts);
      return;
    }
    const overrun = this.ports.measureGeometry(() => this.tailOverrunTail());
    if (overrun !== null) this.awaitTailBoundConfirmation(attempts, overrun);
    else if (this.contractionLease && !this.glidingToTail && !this.ports.isDirectInputActive()) {
      this.awaitTailBoundConfirmation(attempts, this.ports.measureGeometry(() => this.ports.tailOffsetY()));
    }
  }

  private awaitTailBoundConfirmation(attempts: number, sampled: number): void {
    this.tailBound = { attempts, sampled };
    scheduleScrollportFrame(this.viewport, "measure", this.confirmTailBound);
  }

  private confirmTailBound = (): void => {
    const pending = this.tailBound;
    this.tailBound = undefined;
    if (!pending || this.disposed) return;
    if (this.ports.isDirectInputActive()) {
      this.deferTailBoundReconcile(Math.max(pending.attempts, TAIL_BOUND_CONFIRM_FRAMES));
      return;
    }
    const overrun = this.ports.measureGeometry(() => this.tailOverrunTail());
    if (overrun === null) {
      this.interruptedGlideRetries = 0;
      this.releaseContractionLease("confirmTailBound:cleared");
      return;
    }
    if (Math.abs(overrun - pending.sampled) > SCROLL_EPSILON_PX && pending.attempts > 1) {
      // Changing geometry needs another confirmation; this sample is the next baseline.
      this.awaitTailBoundConfirmation(pending.attempts - 1, overrun);
      return;
    }
    // Unheld overrun, or a glide interrupted past the retry cap, settles immediately.
    if (this.ports.extentHeld() === 0 || this.interruptedGlideRetries >= MAX_INTERRUPTED_GLIDE_RETRIES) {
      this.interruptedGlideRetries = 0;
      this.tailRangeReleased = true;
      this.ports.commit(overrun, "tail_bound");
      this.releaseContractionLease("confirmTailBound");
      this.ports.measureGeometry(() => {
        this.reconcilePinnedTail();
      });
      return;
    }
    // Range this scrollport held closes smoothly under the reader; the lease keeps its floor
    // through the glide and releases once when the glide ends.
    this.glidingToTail = true;
    this.glideTailFloor = overrun;
    const startOffset = this.viewport.scrollTop;
    if (!this.contractionLease) {
      this.contractionLease = this.ports.acquireExtentLease("undeclared_contraction", startOffset, {
        caller: "confirmTailBound:glide",
      });
    }
    void this.ports.revealOffset(overrun, {
      motion: "settle",
      coordinates: {
        read: () => this.ports.intendedOffsetY(),
        publish: (offset: number) => {
          const target = Math.max(this.glideTailFloor, offset);
          this.ports.commit(target, "reveal", { measuredMaxOffset: startOffset });
        },
      },
    }).then(
      (arrived) => this.finishTailGlide(arrived),
      () => this.finishTailGlide(false),
    );
  };

  private finishTailGlide(arrived: boolean): void {
    this.glidingToTail = false;
    this.glideTailFloor = 0;
    if (this.disposed) return;
    // A press that interrupted the glide keeps the content under it; other interruptions retry up to the cap.
    if (!arrived) {
      if (this.ports.pressActive()) {
        this.interruptedGlideRetries = 0;
        this.releaseContractionLease("finishTailGlide:press");
        return;
      }
      this.interruptedGlideRetries += 1;
      this.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
      return;
    }
    this.interruptedGlideRetries = 0;
    this.tailRangeReleased = true;
    this.releaseContractionLease("finishTailGlide");
    this.ports.measureGeometry(() => {
      this.reconcilePinnedTail();
      const tail = this.ports.tailOffsetY();
      if (this.viewport.scrollTop > tail + SCROLL_EPSILON_PX) {
        this.ports.commit(tail, "tail_bound");
      }
    });
    if (this.ports.extentHeld() > 0) {
      this.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
    }
  }

  private deferTailBoundReconcile(attempts: number): void {
    this.deferredTailBoundAttempts = Math.max(
      this.deferredTailBoundAttempts,
      attempts,
      TAIL_BOUND_CONFIRM_FRAMES,
    );
    if (this.tailBoundTimer !== undefined) return;
    const remaining = Math.max(
      16,
      Math.ceil(this.ports.inputDeadline() - performance.now()),
    );
    this.tailBoundTimer = setTimeout(() => {
      this.tailBoundTimer = undefined;
      if (this.disposed) return;
      if (this.ports.isDirectInputActive()) {
        this.deferTailBoundReconcile(this.deferredTailBoundAttempts);
        return;
      }
      const nextAttempts = this.deferredTailBoundAttempts;
      this.deferredTailBoundAttempts = 0;
      // Geometry retries begin after the input claim expires.
      this.scheduleTailBoundReconcile(nextAttempts);
    }, remaining);
  }

  private cancelTailBoundReconcile(): void {
    this.tailBound = undefined;
    this.deferredTailBoundAttempts = 0;
    cancelScrollportFrame(this.viewport, this.confirmTailBound);
    if (this.tailBoundTimer !== undefined) {
      clearTimeout(this.tailBoundTimer);
      this.tailBoundTimer = undefined;
    }
  }

  private tailOverrunTail(): number | null {
    if (this.disposed || this.ports.isDirectInputActive() || this.ports.pressActive() || this.glidingToTail) return null;
    const tail = this.ports.tailOffsetY();
    if (this.viewport.scrollTop <= tail + SCROLL_EPSILON_PX) return null;
    return tail;
  }

  dispose(): void {
    this.disposed = true;
    this.tailPin = null;
    this.releaseContractionLease("dispose");
    this.cancelTailBoundReconcile();
  }
}
