import { expect, type APIRequestContext, type Locator, type Page } from "@playwright/test";
import {
  apiSeedSessionTranscript,
  bootstrapChatSession,
  liveChatStage,
  settledChatSessionId,
  transcriptMessages,
  webE2e,
} from "./helpers.ts";
import { directInputSettled, scrollSettled, settleFrames } from "./fixtures/settle.ts";
import { SCROLLPORT_EXTENT_HOLD_ATTR } from "../src/platform/scrolling/scrollport-motion-types.ts";

const PROBE_PX = 240;

/**
 * Past any fill, growing a zero-width spacer at the end of a scrollport's extent grows its
 * range at least as much; shrinkable or row-flex extents absorb it instead.
 */
async function scrollportsAbsorbingRetainedRange(
  page: Page,
): Promise<{ measuredCount: number; measuredChatStream: boolean; failures: string[] }> {
  return page.evaluate((probePx) => {
    const failures: string[] = [];
    let measuredCount = 0;
    let measuredChatStream = false;
    for (const frame of document.querySelectorAll<HTMLElement>('[data-den-scrollport="y"], [data-den-scrollport="both"]')) {
      const viewport = frame.querySelector<HTMLElement>(":scope > .den-scrollport__viewport");
      const extent = viewport?.querySelector<HTMLElement>(":scope > .den-scrollport__content");
      if (!viewport || !extent || viewport.clientHeight === 0) continue;
      measuredCount++;
      if (viewport.classList.contains("den-chat-stream")) measuredChatStream = true;
      const probe = document.createElement("div");
      probe.style.cssText = `height:${viewport.clientHeight}px;width:0;flex-shrink:0;pointer-events:none`;
      extent.appendChild(probe);
      const pastFill = viewport.scrollHeight;
      probe.style.height = `${viewport.clientHeight + probePx}px`;
      const grown = viewport.scrollHeight - pastFill;
      probe.remove();
      if (grown < probePx - 1) failures.push(`${frame.className.trim()}: +${grown}px of ${probePx}px`);
    }
    return { measuredCount, measuredChatStream, failures };
  }, PROBE_PX);
}

async function seedActivityAtTail(page: Page, request: APIRequestContext): Promise<void> {
  const sessionId = await settledChatSessionId(page);
  const assistantId = crypto.randomUUID();
  const paths = ["README.md", "main.go", "go.mod"];
  const earlier = "The earlier answer walks through the layout, the spacing scale, and the icon set in enough detail to fill the window. ".repeat(6);
  // Earlier exchanges make the transcript overflow, so the card sits at the tail of a scrolled view.
  const history = Array.from({ length: 4 }, (_, index) => [
    { id: crypto.randomUUID(), role: "user" as const, content: `Question ${index + 1}`, created_at: "2026-09-22T11:00:00Z", seq: 2 * index + 1, ord: 2 * index + 1 },
    { id: crypto.randomUUID(), role: "assistant" as const, content: earlier, created_at: "2026-09-22T11:00:01Z", seq: 2 * index + 2, ord: 2 * index + 2 },
  ]).flat();
  const base = history.length;
  await apiSeedSessionTranscript(
    request,
    sessionId,
    transcriptMessages([
      ...history,
      { id: crypto.randomUUID(), role: "user", content: "Can we make the interface look more professional?", created_at: "2026-09-22T12:00:00Z", seq: base + 1, ord: base + 1 },
      {
        id: assistantId,
        role: "assistant",
        content: "",
        tool_calls: paths.map((path, index) => ({ id: `tc-read-${index}`, name: "read", args: { path } })),
        created_at: "2026-09-22T12:00:01Z",
        seq: base + 2,
        ord: base + 2,
      },
      ...paths.map((path, index) => ({
        id: crypto.randomUUID(),
        role: "tool" as const,
        content: `contents of ${path}`,
        tool_result: { content: `contents of ${path}`, tool: "read", tool_call_id: `tc-read-${index}`, assistant_message_id: assistantId },
        created_at: "2026-09-22T12:00:02Z",
        seq: base + 3 + index,
        ord: base + 3 + index,
      })),
      { id: crypto.randomUUID(), role: "assistant", content: "Done.", created_at: "2026-09-22T12:00:03Z", seq: base + 6, ord: base + 6 },
    ]),
  );
}

const stream = (page: Page) => liveChatStage(page).locator(".den-scrollport__viewport.den-chat-stream");

webE2e("every vertical scrollport extends its range with retained extent", async ({ page, request }) => {
  await page.setViewportSize({ width: 1100, height: 520 });
  await bootstrapChatSession(page, request);
  await seedActivityAtTail(page, request);
  await expect(liveChatStage(page).getByTestId("activity-span-card").first()).toBeVisible({ timeout: 30_000 });

  expect(await liveChatStage(page).locator('[data-den-scrollport="y"] > .den-scrollport__viewport.den-chat-stream').count()).toBe(1);
  const probe = await scrollportsAbsorbingRetainedRange(page);
  expect(probe.measuredCount).toBeGreaterThan(0);
  expect(probe.measuredChatStream).toBe(true);
  expect(probe.failures).toEqual([]);
});

/** A transcript scrolled to its end with the last activity card expanded, and the pointer on its header. */
async function expandedCardAtBottom(page: Page, request: APIRequestContext) {
  await page.setViewportSize({ width: 1100, height: 520 });
  await bootstrapChatSession(page, request);
  await seedActivityAtTail(page, request);
  const card = liveChatStage(page).getByTestId("activity-span-card").last();
  const summary = card.locator(":scope > .den-transcript-disclosure-header");
  await expect(summary).toBeVisible({ timeout: 30_000 });
  await summary.click();
  await expect(card).not.toHaveAttribute("data-animating", "true");
  await page.mouse.move(600, 200);
  for (let i = 0; i < 8; i += 1) await page.mouse.wheel(0, 200);
  await expect.poll(() => stream(page).evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop)).toBeLessThan(2);
  await directInputSettled(stream(page));
  await scrollSettled(stream(page));
  const box = (await summary.boundingBox())!;
  const x = box.x + 40;
  const y = box.y + box.height - 8;
  await page.mouse.move(x, y);
  return { card, summary, x, y, top: box.y };
}

/**
 * Records the pressed header's top as each frame is painted: a task queued from a frame callback
 * runs after that frame renders, so a clamp repaired later in the frame is not hidden.
 */
async function trackPaintedTop(page: Page, summary: Locator): Promise<() => Promise<number[]>> {
  await summary.evaluate((el) => {
    const w = window as unknown as { __paintedTops: number[]; __stopPainted: boolean };
    w.__paintedTops = [];
    w.__stopPainted = false;
    const tick = () => setTimeout(() => {
      w.__paintedTops.push(el.getBoundingClientRect().top);
      if (!w.__stopPainted) requestAnimationFrame(tick);
    }, 0);
    requestAnimationFrame(tick);
  });
  return () => page.evaluate(() => {
    const w = window as unknown as { __paintedTops: number[]; __stopPainted: boolean };
    w.__stopPainted = true;
    return w.__paintedTops;
  });
}

/**
 * Records painted viewport geometry on every frame: a task queued from a frame callback
 * runs after that frame renders, so a clamp or spacer repaired later in the frame is not hidden.
 */
async function trackPaintedClose(page: Page): Promise<() => Promise<Array<{ top: number; gap: number | null; holdCount: number }>>> {
  await stream(page).evaluate((el) => {
    const w = window as unknown as {
      __paintedClose: Array<{ top: number; gap: number | null; holdCount: number }>;
      __stopPaintedClose: boolean;
    };
    w.__paintedClose = [];
    w.__stopPaintedClose = false;
    const sample = () => {
      const end = el.querySelector("[data-transcript-end]");
      const gap = end ? Math.max(0, el.getBoundingClientRect().bottom - end.getBoundingClientRect().bottom) : null;
      const holdCount = el.querySelectorAll("[data-scrollport-extent-hold]").length;
      w.__paintedClose.push({ top: el.scrollTop, gap, holdCount });
    };
    const tick = () => setTimeout(() => {
      sample();
      if (!w.__stopPaintedClose) requestAnimationFrame(tick);
    }, 0);
    requestAnimationFrame(tick);
  });
  return () => page.evaluate(() => {
    const w = window as unknown as {
      __paintedClose: Array<{ top: number; gap: number | null; holdCount: number }>;
      __stopPaintedClose: boolean;
    };
    w.__stopPaintedClose = true;
    return w.__paintedClose;
  });
}

webE2e("a card collapsed at the tail follows the painted content end in-frame without hold or delayed glide", async ({ page, request }) => {
  const { card, summary, x, y } = await expandedCardAtBottom(page, request);
  const inset = await spaceBelowNewest(page);
  const beforeTop = await stream(page).evaluate((el) => el.scrollTop);
  const stopCloseTrace = await trackPaintedClose(page);

  await page.mouse.click(x, y);
  await expect(card).toHaveAttribute("data-expanded", "false");
  await expect(card).not.toHaveAttribute("data-animating", "true");
  const samples = await stopCloseTrace();

  // Fail closed if any sampled frame missed the transcript end, held a spacer, or left blank area.
  expect(samples.length).toBeGreaterThan(0);
  const missingEndFrames = samples.filter((s) => s.gap === null || !Number.isFinite(s.gap));
  expect(missingEndFrames, `frames missing transcript end ${JSON.stringify(missingEndFrames)}`).toEqual([]);
  const heldFrames = samples.filter((s) => s.holdCount > 0 || (s.gap ?? Infinity) > inset + 2);
  expect(heldFrames, `held frames ${JSON.stringify(heldFrames)}`).toEqual([]);
  await expect(stream(page).locator(`[${SCROLLPORT_EXTENT_HOLD_ATTR}]`)).toHaveCount(0);

  // Offset followed the contracting tail in-frame without reversing or waiting for a delayed glide.
  const reversals = samples.slice(1).filter((s, idx) => s.top > samples[idx]!.top + 1);
  expect(reversals, `close offsets ${samples.map((s) => Math.round(s.top)).join(", ")}`).toEqual([]);
  const settledTop = await stream(page).evaluate((el) => el.scrollTop);
  expect(settledTop).toBeLessThan(beforeTop - 20);
  expect(await stream(page).evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop)).toBeLessThan(2);

  await settleFrames(page);
  await scrollSettled(stream(page));
  const afterSettleTop = await stream(page).evaluate((el) => el.scrollTop);
  expect(Math.abs(afterSettleTop - settledTop)).toBeLessThanOrEqual(1);

  // Re-opening at the tail retains press anchoring: the clicked header stays stationary on every frame.
  const openBox = (await summary.boundingBox())!;
  await page.mouse.move(openBox.x + 40, openBox.y + openBox.height - 8);
  const stopOpenTrace = await trackPaintedTop(page, summary);
  await page.mouse.click(openBox.x + 40, openBox.y + openBox.height - 8);
  await expect(card).toHaveAttribute("data-expanded", "true");
  await expect(card).not.toHaveAttribute("data-animating", "true");
  const openTops = await stopOpenTrace();
  expect(openTops.length).toBeGreaterThan(0);
  expect(Math.abs((await summary.boundingBox())!.y - openBox.y)).toBeLessThanOrEqual(1);
  const openMoved = openTops.filter((frameTop) => Math.abs(frameTop - openBox.y) > 1);
  expect(openMoved, `painted open header tops ${openTops.map(Math.round).join(", ")}`).toEqual([]);
});

webE2e("wheeling up after a collapse at the tail never pulls back", async ({ page, request }) => {
  const { x, y } = await expandedCardAtBottom(page, request);
  await page.mouse.click(x, y);
  const offsets = [await stream(page).evaluate((el) => el.scrollTop)];
  for (let notch = 0; notch < 8; notch += 1) {
    await page.mouse.wheel(0, -60);
    await settleFrames(page);
    offsets.push(await stream(page).evaluate((el) => el.scrollTop));
  }
  // The held range is released once the reader has left it; a pull-back would follow that release.
  await expect(stream(page).locator(`[${SCROLLPORT_EXTENT_HOLD_ATTR}]`)).toHaveCount(0);
  await scrollSettled(stream(page));
  offsets.push(await stream(page).evaluate((el) => el.scrollTop));
  const pulledBack = offsets.slice(1).filter((offset, index) => offset > offsets[index]! + 1);
  expect(pulledBack, `offsets ${offsets.map(Math.round).join(", ")}`).toEqual([]);
  expect(offsets.at(-1)!).toBeLessThan(offsets[0]! - 100);
});

/** Blank space between the newest content and the bottom of the chat viewport. */
function spaceBelowNewest(page: Page): Promise<number> {
  return stream(page).evaluate((el) => {
    const end = el.querySelector("[data-transcript-end]");
    if (!end) return 0;
    return Math.max(0, el.getBoundingClientRect().bottom - end.getBoundingClientRect().bottom);
  });
}

webE2e("the newest card is the end of the chat: a wheel never scrolls further past it", async ({ page, request }) => {
  const { card, x, y } = await expandedCardAtBottom(page, request);
  // At the tail, the chat's own end inset is all that lies below the newest card.
  const inset = await spaceBelowNewest(page);
  await page.mouse.click(x, y);
  await expect(card).not.toHaveAttribute("data-animating", "true");
  // Collapsing at the tail leaves no blank space beyond the normal inset and no extent-hold spacer.
  expect(await spaceBelowNewest(page)).toBeLessThanOrEqual(inset + 1);
  await expect(stream(page).locator(`[${SCROLLPORT_EXTENT_HOLD_ATTR}]`)).toHaveCount(0);
  // Reading back up and then wheeling back down never scrolls past the newest card.
  const seen = [await spaceBelowNewest(page)];
  for (const deltaY of [-60, -60, 120, 120, 120, 120, 120, 120]) {
    await page.mouse.wheel(0, deltaY);
    await settleFrames(page);
    seen.push(await spaceBelowNewest(page));
  }
  const pastEnd = seen.filter((gap) => gap > inset + 1);
  expect(pastEnd, `space below the newest card ${seen.map(Math.round).join(", ")}`).toEqual([]);
  await expect.poll(() => spaceBelowNewest(page), { timeout: 30_000 }).toBeLessThanOrEqual(inset + 1);
});
