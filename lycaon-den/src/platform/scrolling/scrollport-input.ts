import { cancelScrollportFrame, scheduleScrollportFrame } from "./scrollport-frame.ts";
import { denScrollDebugLog, isStreamScrollTraceVerbose } from "../../chat/stream/den-scroll-debug.ts";
import {
  SCROLL_EPSILON_PX,
  TAIL_BOUND_CONFIRM_FRAMES,
  DEN_SCROLLPORT_INPUT_EVENT,
} from "./scrollport-motion-types.ts";
import { scrollportHostLabel } from "./scrollport-trace.ts";
import type { ExtentLease, ExtentLeaseOwner } from "./scrollport-extent.ts";

type InputPorts = {
  invalidateGeometry(): void;
  measureGeometry<T>(run: () => T): T;
  nativeMaxOffsetY(): number;
  reconcilePinnedTail(): void;
  measuredTail(refresh: boolean): { height: number; offset: number } | undefined;
  commitTailBound(offset: number): void;
  scheduleTailBoundReconcile(attempts: number): void;
  handOffHeldRange(offset: number, caller: string): void;
  directInputFloor(): number;
  resetApplicationClaim(floorOffset: number): void;
  acquireExtentLease(
    owner: ExtentLeaseOwner,
    floorOffset: number,
    opts?: { caller?: string; publish?: boolean },
  ): ExtentLease;
  extentHeld(): number;
};
const DIRECT_INPUT_SETTLE_MS = 600;
const NATIVE_INPUT_QUIET_MS = 150;

export class ScrollportInput {
  private thumbGestureActive = false;
  private directInputActiveUntil = 0;
  private inputSettledTimer: ReturnType<typeof setTimeout> | undefined;
  private inputSettledDeadline = 0;
  private readonly inputSettledHandlers = new Set<() => void>();
  private touchInputActiveUntil = 0;
  private nativeInputQuietTimer: ReturnType<typeof setTimeout> | undefined;
  private nativeInputQuietAt = 0;
  private pointerReseatArmed = false;
  private directInputLease: ExtentLease | undefined;
  private lastViewportTail: { height: number; offset: number } | undefined;
  private disposed = false;
  constructor(readonly host: HTMLElement, readonly viewport: HTMLElement, private readonly ports: InputPorts) {}

  noteNativeInput(kind: "wheel" | "touch"): void {
    // The stream drives the offset again; its settle re-arms the reseat.
    this.disarmPointerReseat();
    this.noteDirectInputActivity();
    if (kind === "touch") {
      this.touchInputActiveUntil = performance.now() + DIRECT_INPUT_SETTLE_MS;
    }
    this.dispatchDirectInput();
    this.nativeInputQuietAt = performance.now() + NATIVE_INPUT_QUIET_MS;
    // A pending timer re-arms itself until the stream goes quiet.
    if (this.nativeInputQuietTimer === undefined) {
      this.nativeInputQuietTimer = setTimeout(this.settleNativeStream, NATIVE_INPUT_QUIET_MS);
    }
  }

  noteThumbOffset(offset: number): void {
    if (!this.thumbGestureActive) return;
    this.syncDirectInputLease(offset, "direct_input:thumb_drag");
  }

  nativeStreamLive(): boolean {
    const now = performance.now();
    return now < this.nativeInputQuietAt || now < this.touchInputActiveUntil;
  }

  private settleNativeStream = (): void => {
    this.nativeInputQuietTimer = undefined;
    if (this.disposed || this.thumbGestureActive) return;
    const remaining = Math.max(this.nativeInputQuietAt, this.touchInputActiveUntil) - performance.now();
    if (remaining > 0) {
      this.nativeInputQuietTimer = setTimeout(this.settleNativeStream, Math.ceil(remaining));
      return;
    }
    this.ports.invalidateGeometry();
    this.ports.measureGeometry(() => {
      this.ports.reconcilePinnedTail();
      const offset = this.viewport.scrollTop;
      if (offset < 1 || offset < this.ports.nativeMaxOffsetY() - SCROLL_EPSILON_PX) return;
      this.reseatScrollingThread("range_end_reseat");
    });
    this.armPointerReseat();
  };

  private reseatScrollingThread(source: "range_end_reseat" | "pointer_reseat"): void {
    const offset = this.viewport.scrollTop;
    const nativeMax = this.ports.nativeMaxOffsetY();
    const away = offset >= 1 ? offset - 1 : offset + 1;
    if (away > nativeMax) return;
    if (isStreamScrollTraceVerbose()) {
      const host = scrollportHostLabel(this.host);
      denScrollDebugLog("scroll", "commit", {
        host,
        source,
        from: Math.round(offset),
        to: Math.round(away),
        maxTop: nativeMax,
      });
    }
    this.viewport.scrollTop = away;
    if (isStreamScrollTraceVerbose()) {
      const host = scrollportHostLabel(this.host);
      denScrollDebugLog("scroll", "commit", {
        host,
        source,
        from: Math.round(away),
        to: Math.round(offset),
        maxTop: nativeMax,
      });
    }
    this.viewport.scrollTop = offset;
  }

  private armPointerReseat(): void {
    if (this.pointerReseatArmed) return;
    this.pointerReseatArmed = true;
    this.host.addEventListener("pointermove", this.onPointerReseat, { passive: true });
  }

  private disarmPointerReseat(): void {
    if (!this.pointerReseatArmed) return;
    this.pointerReseatArmed = false;
    this.host.removeEventListener("pointermove", this.onPointerReseat);
    cancelScrollportFrame(this.viewport, this.pointerReseat);
  }

  private onPointerReseat = (): void => {
    this.host.removeEventListener("pointermove", this.onPointerReseat);
    // The frame's measure phase shares the layout its other reads already pay for.
    scheduleScrollportFrame(this.viewport, "measure", this.pointerReseat);
  };

  private pointerReseat = (): void => {
    this.pointerReseatArmed = false;
    if (this.disposed || this.thumbGestureActive || this.nativeStreamLive()) return;
    this.ports.measureGeometry(() => this.reseatScrollingThread("pointer_reseat"));
  };

  beginThumbGesture(): void {
    this.thumbGestureActive = true;
    this.noteDirectInputActivity();
    this.dispatchDirectInput();
  }

  subscribeInputSettled(handler: () => void): () => void {
    this.inputSettledHandlers.add(handler);
    if (this.isDirectInputActive()) this.scheduleInputSettled();
    return () => {
      this.inputSettledHandlers.delete(handler);
      if (!this.inputSettledHandlers.size && !this.directInputLease) this.cancelInputSettled();
    };
  }

  private scheduleInputSettled(): void {
    if (this.disposed || (!this.inputSettledHandlers.size && !this.directInputLease) || this.thumbGestureActive) {
      this.cancelInputSettled();
      return;
    }
    const deadline = Math.max(performance.now(), this.directInputActiveUntil);
    // A pending timer that fires no later than the deadline re-arms itself while input stays active.
    if (this.inputSettledTimer !== undefined) {
      if (this.inputSettledDeadline <= deadline) return;
      clearTimeout(this.inputSettledTimer);
    }
    this.inputSettledDeadline = deadline;
    this.inputSettledTimer = setTimeout(() => {
      this.inputSettledTimer = undefined;
      if (this.isDirectInputActive()) { this.scheduleInputSettled(); return; }
      const hadHold = this.directInputLease !== undefined && this.ports.extentHeld() > 0;
      if (hadHold) {
        this.ports.handOffHeldRange(this.ports.directInputFloor(), "direct_input:settled");
      }
      this.releaseDirectInputLease("direct_input:settled");
      if (hadHold) this.ports.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
      for (const handler of this.inputSettledHandlers) handler();
    }, Math.max(0, Math.ceil(deadline - performance.now())));
  }

  private cancelInputSettled(): void {
    if (this.inputSettledTimer === undefined) return;
    clearTimeout(this.inputSettledTimer);
    this.inputSettledTimer = undefined;
  }

  endThumbGesture(): void {
    this.thumbGestureActive = false;
    this.noteDirectInputActivity();
    this.dispatchDirectInput();
  }

  interruptDirectInput(): void {
    if (isStreamScrollTraceVerbose()) {
      denScrollDebugLog("scroll", "direct-input-interrupted", {
        from: Math.round(this.viewport.scrollTop),
      });
    }
    this.directInputActiveUntil = 0;
    this.touchInputActiveUntil = 0;
    this.nativeInputQuietAt = 0;
    const hadHold = this.ports.extentHeld() > 0;
    this.releaseDirectInputLease("direct_input:interrupted");
    this.scheduleInputSettled();
    if (hadHold) this.ports.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
  }

  isThumbGestureActive(): boolean {
    return this.thumbGestureActive;
  }

  isDirectInputActive(): boolean {
    return (
      this.thumbGestureActive || performance.now() < this.directInputActiveUntil
    );
  }

  reconcileLease(): void {
    if (this.directInputLease && !this.isDirectInputActive()) {
      const hadHold = this.ports.extentHeld() > 0;
      this.releaseDirectInputLease("direct_input:expired");
      if (hadHold) this.ports.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
    }
  }

  reconcileGrowingViewportTail(): void {
    if (!this.directInputLease || this.thumbGestureActive) return;
    const previous = this.lastViewportTail;
    const current = this.ports.measuredTail(true);
    this.lastViewportTail = current;
    if (!previous || !current || current.height <= previous.height) return;
    const { height, offset: tail } = current;
    // Native layout can clamp scrollTop before the resize observer sees the wheel's old floor.
    const floor = this.ports.directInputFloor();
    if (floor <= tail || floor > previous.offset + SCROLL_EPSILON_PX) return;
    // Growing into an unchanged content end must not turn a wheel's old offset into blank range.
    if (Math.abs(height + tail - previous.height - previous.offset) > SCROLL_EPSILON_PX) return;
    this.directInputLease.lower(tail, "direct_input:viewport_grew_at_tail");
    this.ports.commitTailBound(tail);
  }

  private dispatchDirectInput(): void {
    this.host.dispatchEvent(
      new CustomEvent(DEN_SCROLLPORT_INPUT_EVENT, { bubbles: false }),
    );
  }

  private syncDirectInputLease(offset: number, caller: string): void {
    if (this.disposed) return;
    if (!this.directInputLease) {
      this.directInputLease = this.ports.acquireExtentLease("direct_input", offset, {
        caller,
        publish: false,
      });
      this.lastViewportTail = this.thumbGestureActive ? undefined : this.ports.measuredTail(false);
      return;
    }
    if (this.ports.extentHeld() === 0) {
      // On real content with no spacer held, track the gesture's current offset without reading layout.
      this.directInputLease.release(caller);
      this.directInputLease = this.ports.acquireExtentLease("direct_input", offset, {
        caller,
        publish: false,
      });
      return;
    }
    this.directInputLease.lower(offset, caller);
  }

  private releaseDirectInputLease(caller: string): void {
    const lease = this.directInputLease;
    if (!lease) return;
    this.directInputLease = undefined;
    lease.release(caller);
  }

  private noteDirectInputActivity(now = performance.now()): void {
    // Acquire or lower the direct_input lease before releasing prior application claims
    // so any held range transfers without dropping to zero.
    const floor = this.ports.directInputFloor();
    this.syncDirectInputLease(floor, "direct_input:active");
    // Direct input resets the anchor and its fractional compensation.
    this.ports.resetApplicationClaim(floor);
    this.directInputActiveUntil = Math.max(
      this.directInputActiveUntil,
      now + DIRECT_INPUT_SETTLE_MS,
    );
    this.scheduleInputSettled();
  }

  inputDeadline(): number { return this.directInputActiveUntil; }
  cancelApplicationInput(): void {
    this.thumbGestureActive = false;
    this.directInputActiveUntil = 0;
    this.touchInputActiveUntil = 0;
    this.nativeInputQuietAt = 0;
    const hadHold = this.ports.extentHeld() > 0;
    this.releaseDirectInputLease("direct_input:cancelled");
    this.scheduleInputSettled();
    if (hadHold) this.ports.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
  }
  dispose(): void {
    if (this.nativeInputQuietTimer !== undefined) clearTimeout(this.nativeInputQuietTimer);
    this.disarmPointerReseat();
    this.disposed = true;
    this.cancelInputSettled();
    this.releaseDirectInputLease("dispose");
    this.inputSettledHandlers.clear();
    this.thumbGestureActive = false;
    this.directInputActiveUntil = 0;
    this.touchInputActiveUntil = 0;
    this.nativeInputQuietAt = 0;
  }
}
