import { cancelScrollportFrame, scheduleScrollportFrame } from "./scrollport-frame.ts";
import { denScrollDebugLog, isStreamScrollTraceVerbose } from "../../chat/stream/den-scroll-debug.ts";
import { SCROLL_EPSILON_PX, TAIL_BOUND_CONFIRM_FRAMES, SCROLLPORT_EXTENT_HOLD_ATTR, scrollportClientHeight } from "./scrollport-motion-types.ts";
import { scrollportHostLabel } from "./scrollport-trace.ts";

export type ExtentLeaseOwner =
  | "direct_input"
  | "pending_correction"
  | "undeclared_contraction";

export interface ExtentLease {
  readonly owner: ExtentLeaseOwner;
  /** Raises the lease floor to at least `offset` and republishes retained extent. */
  raise(offset: number, caller?: string): void;
  /** Lowers the lease floor to at most `offset` and republishes retained extent. */
  lower(offset: number, caller?: string): void;
  /** Releases this lease and republishes retained extent. */
  release(caller?: string): void;
}

type LiveLease = {
  readonly owner: ExtentLeaseOwner;
  floorOffset: number;
};

type ExtentPorts = {
  isDirectInputActive(): boolean;
  isThumbGestureActive(): boolean;
  isTailPinned(): boolean;
  pressActive(): boolean;
  lastObservedOffset(): number;
  resolveTail(natural: number): number | null | undefined;
  scheduleTailBoundReconcile(attempts: number): void;
  reconcilePendingCorrection?(): void;
  claimsInput(event: Event): boolean;
  observeNaturalHeight?(natural: number): void;
};

export class ScrollportExtent {
  private extentHoldEl: HTMLElement | null = null;
  extentHoldAppliedPx = 0;
  private extentHoldContributionPx = 0;
  private extentHoldUnsupported = false;
  private geometryCache: Partial<Record<"scrollHeight" | "scrollWidth" | "clientHeight" | "clientWidth" | "exactClientHeight", number>> = {};
  private tailOffsetCache: number | undefined;
  private measureDepth = 0;
  private extentReclaimRequest: object | undefined;
  private lastNaturalHeight = 0;
  private readonly leases = new Set<LiveLease>();
  private readonly extentHandlers = new Set<() => void>();
  private disposed = false;
  constructor(readonly host: HTMLElement, readonly viewport: HTMLElement, readonly content: HTMLElement, private readonly ports: ExtentPorts) {}

  subscribeExtent(handler: () => void): () => void {
    this.extentHandlers.add(handler);
    return () => {
      this.extentHandlers.delete(handler);
    };
  }

  acquire(
    owner: ExtentLeaseOwner,
    floorOffset: number,
    opts?: { caller?: string; publish?: boolean },
  ): ExtentLease {
    const initialFloor = Number.isFinite(floorOffset) ? Math.max(0, floorOffset) : 0;
    const entry: LiveLease = { owner, floorOffset: initialFloor };
    if (!this.disposed) {
      this.leases.add(entry);
      if (opts?.publish !== false) {
        this.measureGeometry(() => this.publishRetainedExtent(opts?.caller ?? `${owner}:acquire`));
      }
    }
    return {
      owner,
      raise: (offset: number, caller = `${owner}:raise`) => {
        if (!this.leases.has(entry) || !Number.isFinite(offset)) return;
        const next = Math.max(0, offset);
        if (next <= entry.floorOffset) return;
        entry.floorOffset = next;
        this.measureGeometry(() => this.publishRetainedExtent(caller));
      },
      lower: (offset: number, caller = `${owner}:lower`) => {
        if (!this.leases.has(entry) || !Number.isFinite(offset)) return;
        const next = Math.max(0, offset);
        if (next >= entry.floorOffset) return;
        entry.floorOffset = next;
        if (this.extentHoldAppliedPx > 0) {
          this.measureGeometry(() => this.publishRetainedExtent(caller));
        }
      },
      release: (caller = `${owner}:release`) => {
        if (!this.leases.delete(entry)) return;
        if (this.extentHoldAppliedPx > 0) {
          this.measureGeometry(() => this.publishRetainedExtent(caller));
        }
      },
    };
  }

  hasActiveLease(owner?: ExtentLeaseOwner): boolean {
    if (!owner) return this.leases.size > 0;
    for (const lease of this.leases) {
      if (lease.owner === owner) return true;
    }
    return false;
  }

  maxLeaseFloor(): number {
    let max = 0;
    for (const lease of this.leases) {
      if (lease.floorOffset > max) max = lease.floorOffset;
    }
    return max;
  }

  activeLeaseOwners(): ExtentLeaseOwner[] {
    const owners = new Set<ExtentLeaseOwner>();
    for (const lease of this.leases) owners.add(lease.owner);
    return [...owners];
  }

  private hasRetentionClaim(): boolean {
    return (
      this.leases.size > 0 ||
      this.ports.isTailPinned() ||
      this.ports.pressActive() ||
      this.extentHoldAppliedPx > 0
    );
  }

  canRetainExtent(): boolean {
    return !this.extentHoldUnsupported;
  }

  private hostLabel(): string {
    return scrollportHostLabel(this.host);
  }

  private leaseHoldersLabel(): string {
    if (this.leases.size === 0) return "none";
    return this.activeLeaseOwners().join(",");
  }

  refreshRetainedExtent(caller = "refreshRetainedExtent"): void {
    // Unclaimed range requires no layout measurement.
    if (!this.canRetainExtent() || !this.hasRetentionClaim()) return;
    this.measureGeometry(() => {
      const natural = this.contentHeight();
      this.noteLayoutContraction(natural);
      this.ports.observeNaturalHeight?.(natural);
      this.publishRetainedExtent(caller);
    });
  }

  resizeRetainedExtent(caller = "resizeRetainedExtent"): void {
    if (this.extentHoldAppliedPx === 0) return;
    this.refreshRetainedExtent(caller);
  }

  private noteLayoutContraction(natural: number): void {
    const previous = this.lastNaturalHeight;
    this.lastNaturalHeight = natural;
    if (previous <= 0 || natural >= previous) return;
    const offset = Math.max(this.ports.lastObservedOffset(), this.viewport.scrollTop);
    const viewportHeight = this.geometry("clientHeight");
    if (offset + viewportHeight <= natural + SCROLL_EPSILON_PX) return;
    denScrollDebugLog("scroll", "layout-contraction", {
      host: this.hostLabel(),
      from: Math.round(previous),
      to: Math.round(natural),
      lost: Math.round(previous - natural),
      offset: Math.round(offset),
      clientHeight: viewportHeight,
      hold: Math.round(this.extentHoldAppliedPx),
      tailPinned: this.ports.isTailPinned(),
      directInput: this.ports.isDirectInputActive(),
    });
  }

  maxOffsetY(): number {
    return this.measureGeometry(() => {
      return Math.max(this.tailOffsetY(), this.maxLeaseFloor(), this.viewport.scrollTop);
    });
  }

  tailOffsetY(): number {
    if (this.measureDepth > 0 && this.tailOffsetCache !== undefined) return this.tailOffsetCache;
    const naturalTail = Math.max(
      0,
      this.contentHeight() - this.exactClientHeight(),
    );
    const resolved = this.ports.resolveTail(naturalTail);
    const tail = resolved === null || resolved === undefined || !Number.isFinite(resolved)
      ? naturalTail : Math.max(0, Math.min(naturalTail, resolved));
    if (this.measureDepth > 0) this.tailOffsetCache = tail;
    return tail;
  }

  contentHeight(): number {
    return Math.max(0, this.geometry("scrollHeight") - this.extentHoldContributionPx);
  }

  inputMaxOffsetY(): number {
    return Math.max(this.viewport.scrollTop, this.tailOffsetY());
  }

  nativeMaxOffsetY(): number {
    return Math.max(0, this.geometry("scrollHeight") - this.exactClientHeight());
  }

  maxOffsetX(): number {
    return Math.max(0, this.geometry("scrollWidth") - this.geometry("clientWidth"));
  }

  geometry(key: "scrollHeight" | "scrollWidth" | "clientHeight" | "clientWidth"): number {
    if (this.measureDepth === 0) return this.viewport[key];
    return this.geometryCache[key] ??= this.viewport[key];
  }

  private exactClientHeight(): number {
    if (this.measureDepth === 0) return scrollportClientHeight(this.viewport);
    return this.geometryCache.exactClientHeight ??= scrollportClientHeight(this.viewport);
  }

  invalidateGeometry(): void {
    this.geometryCache = {};
    this.tailOffsetCache = undefined;
  }

  measureGeometry<T>(run: () => T): T {
    this.measureDepth += 1;
    try {
      return run();
    } finally {
      this.measureDepth -= 1;
      if (this.measureDepth === 0) this.invalidateGeometry();
    }
  }

  publishRetainedExtent(caller = "publishRetainedExtent"): void {
    if (!this.canRetainExtent()) {
      this.clearExtentHoldSpacer(caller);
      return;
    }
    const natural = this.contentHeight();
    this.ports.observeNaturalHeight?.(natural);
    const maxFloor = this.maxLeaseFloor();
    if (this.leases.size === 0 || maxFloor <= 0) {
      this.clearExtentHoldSpacer(caller);
      return;
    }
    const naturalMax = Math.max(
      0,
      natural - this.geometry("clientHeight"),
    );
    const wanted = Math.max(0, Math.ceil(maxFloor - naturalMax));
    if (wanted <= 0) {
      this.clearExtentHoldSpacer(caller);
      return;
    }
    if (this.extentHoldAppliedPx > 0 && Math.abs(this.extentHoldContributionPx - wanted) <= SCROLL_EPSILON_PX) return;
    // Range grows as max(0, B + h - clientHeight), so one write that adds range solves h exactly;
    // one that adds none sits in fill slack and retries a viewport taller.
    const clientHeight = this.geometry("clientHeight");
    const holders = this.leaseHoldersLabel();
    let offsetPx = this.extentHoldAppliedPx > 0
      ? this.extentHoldAppliedPx - this.extentHoldContributionPx
      : 0;
    let contributed = 0;
    let height = 0;
    for (let attempt = 0; attempt < 3; attempt += 1) {
      height = Math.max(1, Math.ceil(wanted + offsetPx));
      contributed = this.writeExtentHold(height, holders, caller);
      // A growing viewport cannot retain blank space without changing layout.
      if (Math.abs(this.viewport.clientHeight - clientHeight) > SCROLL_EPSILON_PX) {
        this.extentHoldUnsupported = true;
        this.clearExtentHoldSpacer(`${caller}:viewport-grew`);
        return;
      }
      if (Math.abs(contributed - wanted) <= SCROLL_EPSILON_PX) break;
      if (contributed > SCROLL_EPSILON_PX) offsetPx = height - contributed;
      else if (attempt === 0) offsetPx += clientHeight;
      else break;
    }
    if (Math.abs(contributed - wanted) > SCROLL_EPSILON_PX && contributed < wanted) {
      this.extentHoldUnsupported = true;
      denScrollDebugLog("scroll", "extent-hold-unsupported", {
        host: this.hostLabel(),
        hold: height,
        required: wanted,
        added: contributed,
      });
      this.clearExtentHoldSpacer(`${caller}:unsupported`);
      return;
    }
    this.notifyExtentChanged();
  }

  private writeExtentHold(height: number, holders: string, caller: string): number {
    const previousHeight = this.extentHoldAppliedPx;
    const natural = this.viewport.scrollHeight - this.extentHoldContributionPx;
    let hold = this.extentHoldEl;
    if (!hold) {
      hold = document.createElement("div");
      hold.setAttribute(SCROLLPORT_EXTENT_HOLD_ATTR, "");
      hold.setAttribute("aria-hidden", "true");
      hold.style.pointerEvents = "none";
      hold.style.flexShrink = "0";
      hold.style.width = "0";
      this.content.appendChild(hold);
      this.extentHoldEl = hold;
      // Blocking wheel listeners cost scroll latency, so one exists only while range is held.
      this.host.addEventListener("wheel", this.refuseInputPastTail, { passive: false });
    }
    hold.style.height = `${height}px`;
    this.extentHoldAppliedPx = height;
    this.invalidateGeometry();
    this.extentHoldContributionPx = Math.max(0, this.viewport.scrollHeight - natural);
    if (isStreamScrollTraceVerbose()) {
      denScrollDebugLog("scroll", "extent-hold", {
        host: this.hostLabel(),
        from: Math.round(previousHeight),
        to: Math.round(height),
        contribution: Math.round(this.extentHoldContributionPx),
        natural: Math.round(natural),
        clientHeight: this.viewport.clientHeight,
        offset: Math.round(this.viewport.scrollTop),
        holders,
        caller,
      });
    }
    return this.extentHoldContributionPx;
  }

  private clearExtentHoldSpacer(caller = "clearExtentHoldSpacer"): void {
    if (!this.extentHoldEl && this.extentHoldAppliedPx === 0) return;
    const previousHeight = this.extentHoldAppliedPx;
    const natural = Math.max(0, this.viewport.scrollHeight - this.extentHoldContributionPx);
    const clientHeight = this.viewport.clientHeight;
    const offset = this.viewport.scrollTop;
    const holders = this.leaseHoldersLabel();
    this.host.removeEventListener("wheel", this.refuseInputPastTail);
    this.extentHoldEl?.remove();
    this.extentHoldEl = null;
    this.extentHoldAppliedPx = 0;
    this.extentHoldContributionPx = 0;
    this.invalidateGeometry();
    if (isStreamScrollTraceVerbose()) {
      denScrollDebugLog("scroll", "extent-hold", {
        host: this.hostLabel(),
        from: Math.round(previousHeight),
        to: 0,
        contribution: 0,
        natural: Math.round(natural),
        clientHeight,
        offset: Math.round(offset),
        holders,
        caller,
      });
    }
    this.notifyExtentChanged();
  }

  refusesWheelPastTail(event: WheelEvent): boolean {
    if (this.extentHoldAppliedPx <= 0) return false;
    if (event.ctrlKey || event.deltaY <= 0 || Math.abs(event.deltaX) > Math.abs(event.deltaY)) return false;
    // An inner scrollport that claimed the wheel scrolls itself.
    if (!this.ports.claimsInput(event)) return false;
    return this.viewport.scrollTop >= this.tailOffsetY() - SCROLL_EPSILON_PX;
  }

  private refuseInputPastTail = (event: WheelEvent): void => {
    if (this.refusesWheelPastTail(event)) event.preventDefault();
  };

  private notifyExtentChanged(): void {
    for (const handler of [...this.extentHandlers]) handler();
  }

  private reclaimExtent = (): void => {
    this.extentReclaimRequest = undefined;
    if (this.disposed || this.ports.isThumbGestureActive()) return;
    this.ports.reconcilePendingCorrection?.();
    this.resizeRetainedExtent("reclaimExtent");
    this.ports.scheduleTailBoundReconcile(TAIL_BOUND_CONFIRM_FRAMES);
  };

  scheduleRetainedExtentReclaim(): void {
    if (this.disposed || this.ports.isThumbGestureActive()) return;
    this.resizeRetainedExtent("scheduleRetainedExtentReclaim");
    if (this.extentReclaimRequest) return;
    const request = this.extentReclaimRequest = {};
    queueMicrotask(() => {
      if (this.disposed || this.extentReclaimRequest !== request) return;
      scheduleScrollportFrame(this.viewport, "measure", this.reclaimExtent);
    });
  }

  private cancelRetainedExtentReclaim(): void {
    this.extentReclaimRequest = undefined;
    cancelScrollportFrame(this.viewport, this.reclaimExtent);
  }

  dispose(): void {
    this.disposed = true;
    this.leases.clear();
    this.extentHandlers.clear();
    this.cancelRetainedExtentReclaim();
    this.clearExtentHoldSpacer("dispose");
  }
}
