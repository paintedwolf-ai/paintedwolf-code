import { writeFile } from "node:fs/promises";
import { expect, type Page, type Route, type TestInfo } from "@playwright/test";
import { LIVE_CHAT_STAGE_SELECTOR } from "../shared/stage-selectors.ts";
import { bootstrapChatSession, liveChatStage, webE2e } from "./helpers.ts";

const IDEA = "Build a tic tac game with AI I can beat";
const VIEWPORT = { width: 1500, height: 900 };
/** Rounding allowance for one CSS pixel. */
const TOLERANCE_PX = 1;

type Box = { left: number; right: number; top: number; bottom: number };
type IdeaRow = { kind: "pending" | "bound"; pane: Box; covered: string | null };
type Frame = {
  phase: string;
  split: boolean;
  chatColumn: Box | null;
  stageColumn: Box | null;
  divider: Box | null;
  ideas: IdeaRow[];
  home: boolean;
  veil: boolean;
  pending: string;
  revealed: boolean;
  focus: string;
};
type Run = Frame & { firstFrame: number; frames: number };

async function hold(page: Page, pattern: string, method: string): Promise<() => void> {
  let release!: () => void;
  const released = new Promise<void>((resolve) => { release = resolve; });
  await page.route(pattern, async (route: Route) => {
    if (route.request().method() !== method) return route.fallback();
    await released;
    await route.fallback();
  });
  return release;
}

/** Samples what is painted on every animation frame, merging identical consecutive frames. */
async function observeFrames(page: Page): Promise<void> {
  await page.evaluate(({ idea, liveStage }) => {
    const box = (el: Element | null): Box | null => {
      if (!el) return null;
      const r = el.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) return null;
      const round = (n: number) => Math.round(n * 100) / 100;
      return { left: round(r.left), right: round(r.right), top: round(r.top), bottom: round(r.bottom) };
    };
    const shown = (el: Element): boolean => {
      if (el.closest('[inert], [aria-hidden="true"], .den-resident-surface[data-resident="idle"]')) return false;
      const r = el.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) return false;
      if (r.right <= 0 || r.bottom <= 0 || r.left >= innerWidth || r.top >= innerHeight) return false;
      return getComputedStyle(el).visibility !== "hidden";
    };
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
      const ideas: IdeaRow[] = [];
      for (const [kind, rowId, paneSelector] of [
        ["pending", "pending-send-bubble", '[data-testid="launch-conversation"]'],
        ["pending", "pending-send-bubble", liveStage],
        ["bound", "transcript-article-user", liveStage],
      ] as const) {
        for (const pane of document.querySelectorAll(paneSelector)) {
          for (const row of pane.querySelectorAll(`[data-testid="${rowId}"]`)) {
            if (!row.textContent?.includes(idea) || !shown(row)) continue;
            const paneBox = box(pane);
            if (paneBox) ideas.push({ kind, pane: paneBox, covered: covering(row) });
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
        chatColumn: visibleBox(one("split-col-chat")),
        stageColumn: visibleBox(one("split-col-stage")),
        divider: visibleBox(one("split-divider")),
        ideas,
        home: homeInput != null && shown(homeInput),
        veil: veil != null && !veil.classList.contains("den-shell-workspace-veil--hidden"),
        pending: shell?.getAttribute("data-workspace-pending") ?? "",
        revealed: shell?.hasAttribute("data-workspace-revealed") ?? false,
        focus: describe(document.activeElement),
      };
    };
    const state = { phase: "home", frame: 0, runs: [] as Run[], last: "", stopped: false };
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
    (window as unknown as { __launchFrames: typeof state }).__launchFrames = state;
    requestAnimationFrame(tick);
  }, { idea: IDEA, liveStage: LIVE_CHAT_STAGE_SELECTOR });
}

/** Names the journey phase and lets a number of frames paint in it. */
async function phase(page: Page, name: string, frames = 20): Promise<void> {
  await page.evaluate(async ({ name, frames }) => {
    (window as unknown as { __launchFrames: { phase: string } }).__launchFrames.phase = name;
    for (let i = 0; i < frames; i++) await new Promise((resolve) => requestAnimationFrame(resolve));
  }, { name, frames });
}

async function collectFrames(page: Page, testInfo: TestInfo): Promise<Run[]> {
  const runs = await page.evaluate(() => {
    const state = (window as unknown as { __launchFrames: { stopped: boolean; runs: Run[] } }).__launchFrames;
    state.stopped = true;
    return state.runs;
  });
  const path = testInfo.outputPath("home-launch-frames.json");
  await writeFile(path, JSON.stringify({ viewport: VIEWPORT, idea: IDEA, runs }, null, 2));
  await testInfo.attach("home-launch-frames", { path, contentType: "application/json" });
  return runs;
}

async function openFilesBesideChat(page: Page): Promise<void> {
  await page.getByRole("region", { name: "Project context", exact: true })
    .getByRole("button", { name: "Files", exact: true }).click();
  await page.getByTestId("layout-dock-btn").click();
  await page.getByTestId("layout-tile-split").click();
  await page.getByTestId("layout-dock-btn").click();
  await expect(page.getByTestId("split-divider")).toBeVisible();
}

const near = (a: number, b: number) => Math.abs(a - b) <= TOLERANCE_PX;
const sameEdges = (a: Box | null, b: Box | null) =>
  a != null && b != null && near(a.left, b.left) && near(a.right, b.right);

/** Every frame from the first painted idea must already hold the settled frame. */
function expectStableWorkspace(runs: Run[]): void {
  const first = runs.findIndex((run) => run.ideas.length > 0);
  expect(first, "the idea was painted").toBeGreaterThanOrEqual(0);
  const settled = runs[runs.length - 1];
  const settledIdea = settled?.ideas[0];
  if (!settled || !settledIdea) throw new Error("The journey ended without a visible idea");
  expect(settled.ideas.map((idea) => idea.kind), "the journey settles on the bound idea").toEqual(["bound"]);
  const broken = runs.slice(first).flatMap((run) => {
    const faults = [
      run.ideas.length !== 1 && `${run.ideas.length} visible ideas`,
      run.ideas.some((idea) => idea.covered) && `idea covered by ${run.ideas.map((idea) => idea.covered).join()}`,
      run.ideas.some((idea) => !sameEdges(idea.pane, settledIdea.pane)) && "conversation pane moved",
      !sameEdges(run.stageColumn, settled.stageColumn) && "companion moved",
      !sameEdges(run.divider, settled.divider) && "divider moved",
      run.veil && "veil shown",
      run.home && "Home shown",
    ].filter((fault): fault is string => typeof fault === "string");
    return faults.length > 0 ? [`frame ${run.firstFrame} (${run.phase}, ${run.frames} frames): ${faults.join("; ")}`] : [];
  });
  expect(broken).toEqual([]);
}

webE2e("a Home idea opens in the settled split frame while its reservation is held", async ({ page, request }, testInfo) => {
  await page.setViewportSize(VIEWPORT);
  await bootstrapChatSession(page, request);
  await openFilesBesideChat(page);
  await page.getByRole("button", { name: "Painted Wolf Code", exact: true }).click();
  const input = page.getByRole("textbox", { name: "Describe your idea…", exact: true });
  const release = await hold(page, "**/v1/home-starts/*", "PUT");
  await input.fill(IDEA);
  await observeFrames(page);
  await input.press("Enter");

  await expect(page.getByTestId("pending-send-bubble").filter({ hasText: IDEA }).first()).toBeVisible();
  await phase(page, "reservation-held");
  release();
  await phase(page, "released", 1);
  await expect(liveChatStage(page).getByTestId("transcript-article-user")).toContainText(IDEA, { timeout: 60_000 });
  await expect(page.getByTestId("shell")).toHaveAttribute("data-workspace-revealed");
  await phase(page, "settled");

  expectStableWorkspace(await collectFrames(page, testInfo));
});

webE2e("a Home idea keeps its frame while the bound transcript is held", async ({ page, request }, testInfo) => {
  await page.setViewportSize(VIEWPORT);
  await bootstrapChatSession(page, request);
  await openFilesBesideChat(page);
  await page.getByRole("button", { name: "Painted Wolf Code", exact: true }).click();
  const input = page.getByRole("textbox", { name: "Describe your idea…", exact: true });
  const admitted = page.waitForResponse((response) =>
    response.request().method() === "POST" && /\/v1\/sessions\/[^/]+\/prompts$/.test(response.url()));
  const release = await hold(page, "**/v1/sessions/*/messages*", "GET");
  await input.fill(IDEA);
  await observeFrames(page);
  await input.press("Enter");

  await admitted;
  await phase(page, "transcript-held", 40);
  release();
  await phase(page, "released", 1);
  await expect(liveChatStage(page).getByTestId("transcript-article-user")).toContainText(IDEA, { timeout: 60_000 });
  await expect(page.getByTestId("shell")).toHaveAttribute("data-workspace-revealed");
  await phase(page, "settled");

  expectStableWorkspace(await collectFrames(page, testInfo));
});
