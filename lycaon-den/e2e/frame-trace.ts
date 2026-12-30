import { writeFile } from "node:fs/promises";
import { expect, type Page, type Route, type TestInfo } from "@playwright/test";
import { LIVE_CHAT_STAGE_SELECTOR } from "../shared/stage-selectors.ts";

/** Rounding allowance for one CSS pixel. */
const TOLERANCE_PX = 1;

export type Box = { left: number; right: number; top: number; bottom: number };
type MessageRow = { kind: "pending" | "bound"; pane: Box; covered: string | null };
type Frame = {
  phase: string;
  split: boolean;
  mirrored: boolean;
  navColumn: Box | null;
  chatColumn: Box | null;
  stageColumn: Box | null;
  divider: Box | null;
  /** Visible rows carrying the traced message, pending or in a transcript. */
  messages: MessageRow[];
  home: boolean;
  /** Home is painted, even while it waits behind a surface that is preparing. */
  homePainted: boolean;
  veil: boolean;
  pending: string;
  revealed: boolean;
  focus: string;
  /** Each mounted resident surface as key=presence/presentation, with "+" when it paints. */
  surfaces: string[];
};
export type FrameRun = Frame & { firstFrame: number; frames: number };

type TraceState = { phase: string; frame: number; runs: FrameRun[]; last: string; stopped: boolean };
type TraceWindow = { __frameTrace: TraceState };

/** Holds every matching request until released. */
export async function hold(page: Page, pattern: string, method: string): Promise<() => void> {
  let release!: () => void;
  const released = new Promise<void>((resolve) => { release = resolve; });
  await page.route(pattern, async (route: Route) => {
    if (route.request().method() !== method) return route.fallback();
    await released;
    // A request the page abandoned meanwhile has nothing left to continue.
    await route.fallback().catch(() => undefined);
  });
  return release;
}

/** Samples what is painted on every animation frame, merging identical consecutive frames. */
export async function observeFrames(page: Page, message: string): Promise<void> {
  await page.evaluate(({ message, liveStage }) => {
    const box = (el: Element | null): Box | null => {
      if (!el) return null;
      const r = el.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) return null;
      const round = (n: number) => Math.round(n * 100) / 100;
      return { left: round(r.left), right: round(r.right), top: round(r.top), bottom: round(r.bottom) };
    };
    const painted = (el: Element): boolean => {
      if (el.closest('.den-resident-surface[data-resident="idle"], .den-resident-surface[data-presentation="preparing"]')) return false;
      const r = el.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) return false;
      if (r.right <= 0 || r.bottom <= 0 || r.left >= innerWidth || r.top >= innerHeight) return false;
      return getComputedStyle(el).visibility !== "hidden";
    };
    const shown = (el: Element): boolean => painted(el) && !el.closest('[inert], [aria-hidden="true"]');
    const describe = (el: Element | null): string => {
      if (!el) return "none";
      const owner = el.closest("[data-testid]");
      return owner?.getAttribute("data-testid") ?? el.tagName.toLowerCase();
    };
    /** Names the surface painted over the row's centre, when one is. */
    const covering = (el: Element): string | null => {
      const r = el.getBoundingClientRect();
      const top = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
      return top && (el.contains(top) || top.contains(el)) ? null : describe(top);
    };
    const one = (testId: string) => document.querySelector(`[data-testid="${testId}"]`);
    const sample = (phase: string): Frame => {
      const messages: MessageRow[] = [];
      for (const [kind, rowId, paneSelector] of [
        ["pending", "pending-send-bubble", '[data-testid="launch-conversation"]'],
        ["pending", "pending-send-bubble", liveStage],
        ["bound", "transcript-article-user", liveStage],
      ] as const) {
        for (const pane of document.querySelectorAll(paneSelector)) {
          for (const row of pane.querySelectorAll(`[data-testid="${rowId}"]`)) {
            if (!row.textContent?.includes(message) || !shown(row)) continue;
            const paneBox = box(pane);
            if (paneBox) messages.push({ kind, pane: paneBox, covered: covering(row) });
          }
        }
      }
      const host = one("shell-stage-host");
      const shell = one("shell");
      const veil = one("shell-workspace-veil");
      const visibleBox = (el: Element | null) => (el && shown(el) ? box(el) : null);
      const homeInput = one("home-idea-input");
      return {
        phase,
        split: host?.classList.contains("den-shell-stage-host--split") ?? false,
        mirrored: shell?.classList.contains("den-shell--orientation-mirrored") ?? false,
        navColumn: visibleBox(document.querySelector(".den-shell-aside")),
        chatColumn: visibleBox(one("split-col-chat")),
        stageColumn: visibleBox(one("split-col-stage")),
        divider: visibleBox(one("split-divider")),
        messages,
        home: homeInput != null && shown(homeInput),
        homePainted: homeInput != null && painted(homeInput),
        veil: veil != null && !veil.classList.contains("den-shell-workspace-veil--hidden"),
        pending: shell?.getAttribute("data-workspace-pending") ?? "",
        revealed: shell?.hasAttribute("data-workspace-revealed") ?? false,
        focus: describe(document.activeElement),
        surfaces: [...document.querySelectorAll("[data-resident-key]")].map((el) =>
          `${el.getAttribute("data-resident-key")}=${el.getAttribute("data-resident")}/${el.getAttribute("data-presentation")}${shown(el) ? "+" : ""}`),
      };
    };
    const state: TraceState = { phase: "start", frame: 0, runs: [], last: "", stopped: false };
    const tick = () => {
      if (state.stopped) return;
      const frame = sample(state.phase);
      const key = JSON.stringify(frame);
      const run = state.runs[state.runs.length - 1];
      if (run && key === state.last) run.frames++;
      else state.runs.push({ ...frame, firstFrame: state.frame, frames: 1 });
      state.last = key;
      state.frame++;
      requestAnimationFrame(tick);
    };
    (window as unknown as TraceWindow).__frameTrace = state;
    requestAnimationFrame(tick);
  }, { message, liveStage: LIVE_CHAT_STAGE_SELECTOR });
}

/** Names the journey phase and lets a number of frames paint in it. */
export async function phase(page: Page, name: string, frames = 20): Promise<void> {
  await page.evaluate(async ({ name, frames }) => {
    (window as unknown as TraceWindow).__frameTrace.phase = name;
    for (let i = 0; i < frames; i++) await new Promise((resolve) => requestAnimationFrame(resolve));
  }, { name, frames });
}

/** Stops sampling and attaches the trace to the test. */
export async function collectFrames(page: Page, testInfo: TestInfo, name: string): Promise<FrameRun[]> {
  const runs = await page.evaluate(() => {
    const state = (window as unknown as TraceWindow).__frameTrace;
    state.stopped = true;
    return state.runs;
  });
  const path = testInfo.outputPath(`${name}.json`);
  await writeFile(path, JSON.stringify({ viewport: page.viewportSize(), runs }, null, 2));
  await testInfo.attach(name, { path, contentType: "application/json" });
  return runs;
}

const near = (a: number, b: number) => Math.abs(a - b) <= TOLERANCE_PX;
const sameEdges = (a: Box | null, b: Box | null) =>
  a == null || b == null
    ? a == b
    : near(a.left, b.left) && near(a.right, b.right) && near(a.top, b.top) && near(a.bottom, b.bottom);

export type StableWorkspaceOptions = {
  from?: string;
  coldStart?: boolean;
  /** Expected settled split state when specified. */
  split?: boolean;
  /** Expected horizontal column order in split mode. */
  chatOrder?: "left-of-stage" | "right-of-stage";
  /** Expected settled navigation sidebar side. */
  navSide?: "left" | "right";
  /** Expected settled chat column width (within tolerance). */
  chatWidth?: number;
};

/**
 * Until the message first paints, Home keeps its frame. Every frame from the first
 * painted message, or from the first frame of `from`, must already hold the settled
 * workspace: one uncovered message, a still pane, companion and divider, no veil or
 * Home, monotonic pending->bound handoff, and focus somewhere. `coldStart` allows
 * an unfocused page before first focus.
 */
export function expectStableWorkspace(runs: FrameRun[], options: StableWorkspaceOptions = {}): FrameRun {
  const start = options.from
    ? runs.findIndex((run) => run.phase === options.from)
    : runs.findIndex((run) => run.messages.length > 0);
  expect(start, options.from ? `the ${options.from} phase was sampled` : "the message was painted").toBeGreaterThanOrEqual(0);
  const firstMessage = runs.findIndex((run) => run.messages.length > 0);
  const blank = runs.slice(0, Math.max(firstMessage, 0)).filter((run) => !run.homePainted || run.veil);
  expect(blank.map((run) => `frame ${run.firstFrame} (${run.phase}, ${run.frames} frames)`), "frames before the idea show Home").toEqual([]);
  const settled = runs[runs.length - 1];
  const settledMessage = settled?.messages[0];
  if (!settled || !settledMessage) throw new Error("The journey ended without a visible message");
  expect(settled.messages.map((row) => row.kind), "the journey settles on the bound message").toEqual(["bound"]);
  if (options.split !== undefined) {
    expect(settled.split, "settled split mode matches expected layout").toBe(options.split);
  }
  if (options.chatOrder) {
    expect(settled.chatColumn, "settled chat column is visible").not.toBeNull();
    expect(settled.stageColumn, "settled stage column is visible").not.toBeNull();
    expect(settled.divider, "settled split divider is visible").not.toBeNull();
    if (settled.chatColumn && settled.stageColumn && settled.divider) {
      if (options.chatOrder === "left-of-stage") {
        expect(settled.chatColumn.right).toBeLessThanOrEqual(settled.divider.left + TOLERANCE_PX);
        expect(settled.divider.right).toBeLessThanOrEqual(settled.stageColumn.left + TOLERANCE_PX);
      } else {
        expect(settled.stageColumn.right).toBeLessThanOrEqual(settled.divider.left + TOLERANCE_PX);
        expect(settled.divider.right).toBeLessThanOrEqual(settled.chatColumn.left + TOLERANCE_PX);
      }
    }
  }
  if (options.navSide) {
    expect(settled.mirrored, "settled mirrored orientation matches expected nav side").toBe(options.navSide === "right");
    expect(settled.navColumn, "settled navigation sidebar is visible").not.toBeNull();
    if (settled.navColumn && settled.chatColumn && settled.stageColumn) {
      if (options.navSide === "left") {
        expect(settled.navColumn.right).toBeLessThanOrEqual(
          Math.min(settled.chatColumn.left, settled.stageColumn.left) + TOLERANCE_PX,
        );
      } else {
        expect(Math.max(settled.chatColumn.right, settled.stageColumn.right)).toBeLessThanOrEqual(
          settled.navColumn.left + TOLERANCE_PX,
        );
      }
    }
  }
  if (options.chatWidth !== undefined) {
    expect(settled.chatColumn, "settled chat column is visible for custom width check").not.toBeNull();
    if (settled.chatColumn) {
      const actualWidth = settled.chatColumn.right - settled.chatColumn.left;
      expect(Math.abs(actualWidth - options.chatWidth), `settled chat width ${actualWidth} matches custom width ${options.chatWidth}`).toBeLessThanOrEqual(2);
    }
  }
  const focused = options.coldStart ? runs.findIndex((run, index) => index >= start && run.focus !== "body") : start;
  let seenBound = false;
  const broken = runs.slice(start).flatMap((run, offset) => {
    const kinds = run.messages.map((row) => row.kind);
    const regressed = seenBound && kinds.includes("pending");
    if (kinds.includes("bound")) seenBound = true;
    const faults = [
      run.messages.length !== 1 && `${run.messages.length} visible messages`,
      regressed && "message regressed from bound back to pending",
      run.messages.some((row) => row.covered) && `message covered by ${run.messages.map((row) => row.covered).join()}`,
      run.messages.some((row) => !sameEdges(row.pane, settledMessage.pane)) && "conversation pane moved",
      !sameEdges(run.stageColumn, settled.stageColumn) && "companion moved",
      !sameEdges(run.divider, settled.divider) && "divider moved",
      options.navSide != null && run.mirrored !== settled.mirrored && "orientation flipped",
      options.navSide != null && !sameEdges(run.navColumn, settled.navColumn) && "navigation sidebar moved",
      run.veil && "veil shown",
      run.home && "Home shown",
      run.focus === "body" && (focused < 0 || start + offset >= focused) && "focus dropped",
    ].filter((fault): fault is string => typeof fault === "string");
    return faults.length > 0 ? [`frame ${run.firstFrame} (${run.phase}, ${run.frames} frames): ${faults.join("; ")}`] : [];
  });
  expect(broken).toEqual([]);
  return settled;
}
