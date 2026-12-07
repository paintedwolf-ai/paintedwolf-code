import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it, vi } from "vitest";
import { render } from "@solidjs/testing-library";
import { SessionTranscript } from "./transcript-viewport-test-harness.tsx";
import { resetSessionTranscriptChatTest } from "./session-transcript-chat-test-harness.ts";
import type { Message } from "../../api/types.ts";
import { flushScrollportFrameForTests } from "../../platform/scrolling/scrollport-frame.ts";

const geometry = vi.hoisted(() => ({ width: 700 }));
vi.mock("../../layout/shared-resize-observer.ts", async (original) => {
  const actual = await original<typeof import("../../layout/shared-resize-observer.ts")>();
  return {
    ...actual,
    observeSharedContentBox: (
      element: Element,
      listener: import("../../layout/shared-resize-observer.ts").SharedResizeListener,
    ) => {
      if (geometry.width > 0 && element.classList.contains("den-chat-stream-inner")) {
        listener({ width: geometry.width, height: 800 });
      }
      return actual.observeSharedContentBox(element, listener);
    },
  };
});

type CssTransitionState = {
  property: string;
  durationMs: number;
};

function parseDurationMs(raw: string): number {
  const trimmed = raw.trim().replace(/!important$/i, "").trim();
  const match = /^([0-9]*\.?[0-9]+)(ms|s)$/i.exec(trimmed);
  if (!match) return 0;
  const value = Number.parseFloat(match[1]!);
  return match[2]!.toLowerCase() === "s" ? value * 1000 : value;
}

/**
 * Resolves the effective CSS transition on `.den-transcript-virtual-runway` from the
 * app's real stylesheets (`global.css` + `transcript-rows-utilities.css`), modeling
 * CSS Transitions Level 1 initial values (`transition-property: all`, `duration: 0s`)
 * and `@media (prefers-reduced-motion: reduce)` cascade precedence.
 */
function resolveRunwayCssTransition(reducedMotion: boolean): CssTransitionState {
  const srcRoot = resolve(process.cwd(), "src");
  const files = [
    readFileSync(resolve(srcRoot, "global.css"), "utf8"),
    readFileSync(resolve(srcRoot, "styling/chat/transcript-rows-utilities.css"), "utf8"),
  ];

  // CSS Transitions Level 1 initial values.
  let property = "all";
  let propertyImportant = false;
  let durationMs = 0;
  let durationImportant = false;

  const applyDecl = (name: string, rawValue: string) => {
    const important = /!important\s*$/i.test(rawValue);
    const value = rawValue.replace(/!important\s*$/i, "").trim().toLowerCase();
    if (name === "transition") {
      if (value === "none") {
        if (important || !propertyImportant) {
          property = "none";
          propertyImportant = important;
        }
        if (important || !durationImportant) {
          durationMs = 0;
          durationImportant = important;
        }
      }
      return;
    }
    if (name === "transition-property") {
      if (important || !propertyImportant) {
        property = value;
        propertyImportant = important;
      }
      return;
    }
    if (name === "transition-duration") {
      if (important || !durationImportant) {
        durationMs = parseDurationMs(value);
        durationImportant = important;
      }
    }
  };

  const applyBlock = (css: string) => {
    const ruleRe = /([^{}@]+)\{([^{}]+)\}/g;
    let match: RegExpExecArray | null;
    while ((match = ruleRe.exec(css)) !== null) {
      const selector = match[1]!.trim();
      const targetsRunway = selector
        .split(",")
        .map((s) => s.trim())
        .some((s) => s === "*" || s === ".den-transcript-virtual-runway");
      if (!targetsRunway) continue;
      for (const decl of match[2]!.split(";")) {
        const colon = decl.indexOf(":");
        if (colon < 0) continue;
        const prop = decl.slice(0, colon).trim().toLowerCase();
        const val = decl.slice(colon + 1).trim();
        applyDecl(prop, val);
      }
    }
  };

  for (const css of files) {
    const stripped = css.replace(/\/\*[\s\S]*?\*\//g, "");
    // Extract @media (prefers-reduced-motion: reduce) blocks separately.
    const mediaRe = /@media\s*\(\s*prefers-reduced-motion\s*:\s*reduce\s*\)\s*\{((?:[^{}]|\{[^{}]*\})*)\}/g;
    const baseCss = stripped.replace(mediaRe, "");
    applyBlock(baseCss);
    if (reducedMotion) {
      let mediaMatch: RegExpExecArray | null;
      while ((mediaMatch = mediaRe.exec(stripped)) !== null) {
        applyBlock(mediaMatch[1]!);
      }
    }
  }

  return { property, durationMs };
}

function transitionsHeight(t: CssTransitionState): boolean {
  if (t.durationMs <= 0) return false;
  const props = t.property.split(",").map((p) => p.trim());
  return props.some((p) => p === "all" || p === "height");
}

function mulberry32(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = Math.imul(state ^ (state >>> 15), 1 | state);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

/**
 * Injected frame-clock layout model for the transcript runway spacers.
 * Models CSS Transitions Level 1: if the runway has a non-zero height transition,
 * writing `style.height` starts a transition whose t=0 layout height is still the
 * previous height for one frame before settling on the next frame.
 */
class RunwayLayoutModel {
  private readonly rendered = new Map<"before" | "after", number>([
    ["before", 0],
    ["after", 0],
  ]);
  private readonly pending = new Map<"before" | "after", { target: number; remainingMs: number }>();

  constructor(private readonly transition: CssTransitionState) {}

  syncInitial(beforePx: number, afterPx: number): void {
    this.rendered.set("before", beforePx);
    this.rendered.set("after", afterPx);
    this.pending.clear();
  }

  /** Called when DOM `style.height` updates on the current frame before layout/paint. */
  commitStyleHeights(beforePx: number, afterPx: number): void {
    for (const [side, next] of [
      ["before", beforePx],
      ["after", afterPx],
    ] as const) {
      const current = this.rendered.get(side) ?? 0;
      if (Math.abs(next - current) < 1e-6) {
        this.pending.delete(side);
        continue;
      }
      if (transitionsHeight(this.transition)) {
        // CSS transition starts at t=0 with the previous computed height.
        this.pending.set(side, { target: next, remainingMs: this.transition.durationMs });
      } else {
        this.rendered.set(side, next);
        this.pending.delete(side);
      }
    }
  }

  /** Advances the injected frame clock by one frame (e.g. 16 ms). */
  advanceFrame(dtMs = 16): boolean {
    let changed = false;
    for (const [side, active] of [...this.pending]) {
      const remaining = active.remainingMs - dtMs;
      if (remaining <= 0) {
        this.rendered.set(side, active.target);
        this.pending.delete(side);
        changed = true;
      } else {
        this.pending.set(side, { target: active.target, remainingMs: remaining });
      }
    }
    return changed;
  }

  renderedHeight(side: "before" | "after"): number {
    return this.rendered.get(side) ?? 0;
  }

  hasPendingTransition(): boolean {
    return this.pending.size > 0;
  }
}

describe("I8 · mounted rows and runway change together", () => {
  afterEach(() => resetSessionTranscriptChatTest());

  it.each([
    { label: "no-preference", reducedMotion: false },
    { label: "reduce", reducedMotion: true },
  ])(
    "holds I8 at every layout notification across generated offset jumps (prefers-reduced-motion: $label)",
    async ({ reducedMotion }) => {
      const rng = mulberry32(reducedMotion ? 0x517cc1b7 : 0x2f6e2b1);
      const transition = resolveRunwayCssTransition(reducedMotion);
      const rowHeights = new Map<string, number>();
      const messages: Message[] = Array.from({ length: 48 }, (_, i) => {
        const id = `i8-m-${i}`;
        // Varied row heights (35 px to 240 px) mirroring user/assistant/turn-tail rows.
        const height = i % 3 === 0 ? 35 : i % 2 === 0 ? 115 : 201;
        rowHeights.set(id, height);
        return {
          id,
          role: i % 2 === 0 ? "user" : "assistant",
          origin: i % 2 === 0 ? "user" : "model",
          authority: i % 2 === 0 ? "user" : "none",
          trust_tier: "trusted",
          content: `message ${i}`,
          created_at: new Date(Date.UTC(2026, 0, 1, 0, 0, i)).toISOString(),
          ord: i + 1,
        };
      });

      const descriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
      Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
        configurable: true,
        get(this: HTMLElement) {
          if (this.classList.contains("transcript-viewport-row")) {
            const key = this.dataset.msgId ?? this.dataset.timeRow ?? "";
            return rowHeights.get(key) ?? 35;
          }
          if (this.classList.contains("den-transcript-virtual-runway")) {
            return Number.parseFloat(this.style.height) || 0;
          }
          return 0;
        },
      });

      try {
        const [msgs] = createSignal(messages);
        const { container } = render(() => (
          <SessionTranscript layout="chat" sessionId={`s-i8-${reducedMotion ? "reduce" : "normal"}`} messages={msgs()} />
        ));
        flush();
        await Promise.resolve();

        const host = container.querySelector<HTMLElement>(".den-chat-stream")!;
        const inner = container.querySelector<HTMLElement>(".den-chat-stream-inner")!;
        Object.defineProperty(host, "clientHeight", { configurable: true, value: 800 });

        const readStyleRunways = () => ({
          beforePx:
            Number.parseFloat(
              inner.querySelector<HTMLElement>('[data-transcript-runway="before"]')?.style.height ?? "0",
            ) || 0,
          afterPx:
            Number.parseFloat(
              inner.querySelector<HTMLElement>('[data-transcript-runway="after"]')?.style.height ?? "0",
            ) || 0,
        });

        const readMountedRows = () =>
          [...inner.querySelectorAll<HTMLElement>(".transcript-viewport-row")].map((el) => ({
            key: el.dataset.msgId ?? el.dataset.timeRow ?? "",
            height: el.offsetHeight,
          }));

        const layout = new RunwayLayoutModel(transition);
        const initial = readStyleRunways();
        layout.syncInitial(initial.beforePx, initial.afterPx);

        const maxOffset = 4800;
        let currentOffset = 0;
        let windowChangesObserved = 0;
        let multiRowChangesObserved = 0;

        // Generate 30 offset jumps of varying sizes and directions (single-row, multi-row, and full jumps).
        for (let step = 0; step < 30; step += 1) {
          const kind = step % 3;
          let nextOffset: number;
          if (kind === 0) {
            // Multi-row jump (100..600 px) in either direction.
            const delta = (100 + Math.floor(rng() * 500)) * (rng() < 0.5 ? -1 : 1);
            nextOffset = Math.max(0, Math.min(maxOffset, currentOffset + delta));
          } else if (kind === 1) {
            // Large random jump anywhere in the transcript.
            nextOffset = Math.floor(rng() * maxOffset);
          } else {
            // Small step (30..120 px) in either direction.
            const delta = (30 + Math.floor(rng() * 90)) * (rng() < 0.5 ? -1 : 1);
            nextOffset = Math.max(0, Math.min(maxOffset, currentOffset + delta));
          }
          currentOffset = nextOffset;

          const rowsBefore = readMountedRows();
          const keysBefore = new Set(rowsBefore.map((r) => r.key));

          host.scrollTop = nextOffset;
          host.dispatchEvent(new Event("scroll"));
          flushScrollportFrameForTests(host);
          flush();

          const styleAfter = readStyleRunways();
          layout.commitStyleHeights(styleAfter.beforePx, styleAfter.afterPx);

          const rowsAfter = readMountedRows();
          const keysAfter = new Set(rowsAfter.map((r) => r.key));

          const entered = rowsAfter.filter((r) => !keysBefore.has(r.key));
          const left = rowsBefore.filter((r) => !keysAfter.has(r.key));
          if (entered.length > 0 || left.length > 0) windowChangesObserved += 1;
          if (entered.length >= 2 || left.length >= 2) multiRowChangesObserved += 1;

          // Frame 0 layout notification (immediately after the virtualizer/Solid commit).
          const mountedSum = rowsAfter.reduce((sum, r) => sum + r.height, 0);
          const frame0Natural =
            layout.renderedHeight("before") + mountedSum + layout.renderedHeight("after");

          // Advance the injected frame clock until any CSS transition settles.
          const notifications: number[] = [frame0Natural];
          for (let f = 0; f < 4 && layout.hasPendingTransition(); f += 1) {
            layout.advanceFrame(16);
            notifications.push(
              layout.renderedHeight("before") + mountedSum + layout.renderedHeight("after"),
            );
          }
          const settledNatural = styleAfter.beforePx + mountedSum + styleAfter.afterPx;

          // Because `settledNatural` uses the same `mountedSum`, any difference between
          // `notifications[i]` and `settledNatural` is runway/row desync (never estimate error).
          for (let frameIdx = 0; frameIdx < notifications.length; frameIdx += 1) {
            const deltaFromSettled = Math.abs(notifications[frameIdx]! - settledNatural);
            expect(
              deltaFromSettled,
              `I8 violated at step ${step} (offset=${nextOffset}, frame=${frameIdx}, reducedMotion=${reducedMotion}, entered=${entered.length}, left=${left.length}): natural=${notifications[frameIdx]} settled=${settledNatural} delta=${deltaFromSettled}`,
            ).toBeLessThanOrEqual(1e-6);
          }

          await Promise.resolve();
        }

        expect(windowChangesObserved).toBeGreaterThan(5);
        expect(multiRowChangesObserved).toBeGreaterThan(3);
      } finally {
        if (descriptor) Object.defineProperty(HTMLElement.prototype, "offsetHeight", descriptor);
        else Reflect.deleteProperty(HTMLElement.prototype, "offsetHeight");
      }
    },
  );
});
