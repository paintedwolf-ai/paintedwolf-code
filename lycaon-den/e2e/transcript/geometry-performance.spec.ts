import { mkdirSync, writeFileSync } from "node:fs";
import { dirname } from "node:path";
import { expect } from "@playwright/test";
import { apiSeedSessionTranscript, bootstrapChatSession, liveChatStage, modelIndependentWebE2e as test, settledChatSessionId, transcriptMessages } from "../helpers.ts";
import { scrollSettled } from "../fixtures/settle.ts";

test("transcript geometry keeps measurement work bounded during scrolling and resizing", async ({ page, request }, info) => {
  await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  await apiSeedSessionTranscript(request, sessionId, transcriptMessages(Array.from({ length: 180 }, (_, index) => ({
    id: crypto.randomUUID(), role: index % 2 ? "assistant" as const : "user" as const,
    content: `Message ${index}. ${"Measured reading content. ".repeat(30)}`,
    created_at: "2026-09-15T12:00:00Z", seq: index + 1, ord: index + 1,
  }))));
  const stream = liveChatStage(page).locator(".den-chat-stream");
  await expect(stream.locator(".transcript-viewport-row").getByText("Message 179.", { exact: false })).toBeAttached();
  await stream.focus();
  await page.keyboard.press("End");
  await page.evaluate(async () => { for (let n = 0; n < 30; n++) await new Promise(requestAnimationFrame); });
  await stream.press("PageUp");
  await scrollSettled(stream);
  await stream.evaluate((host) => { host.scrollTop = host.scrollHeight - host.clientHeight * 2; });
  await expect(page.getByTestId("stream-scroll-jump")).toHaveAttribute("aria-hidden", "false");
  const sample = await stream.evaluate(async (host) => {
    const rect = Element.prototype.getBoundingClientRect;
    const computedStyle = window.getComputedStyle;
    let styleReads = 0;
    window.getComputedStyle = (...args) => {
      if (args[0] === document.documentElement || args[0] === host || host.contains(args[0])) styleReads++;
      return computedStyle(...args);
    };
    let reads = 0;
    let maxRows = 0;
    let minRows = Number.POSITIVE_INFINITY;
    const distinctRows = new Set<string>();
    const frameTimes: number[] = [];
    Element.prototype.getBoundingClientRect = function () {
      if (this === host || host.contains(this)) reads++;
      return rect.call(this);
    };
    let before = performance.now();
    const frame = async () => {
      await new Promise(requestAnimationFrame);
      const now = performance.now();
      frameTimes.push(now - before);
      before = now;
      const rows = host.querySelectorAll<HTMLElement>(".transcript-viewport-row[data-index]");
      maxRows = Math.max(maxRows, rows.length);
      minRows = Math.min(minRows, rows.length);
      for (const row of rows) {
        const idx = row.dataset.index;
        if (idx !== undefined) distinctRows.add(idx);
      }
    };
    try {
      const startScrollTop = host.scrollTop;
      for (let index = 0; index < 60; index++) {
        host.scrollTop = Math.max(0, host.scrollTop - 60);
        await frame();
      }
      const endScrollTop = host.scrollTop;
      const scrollReads = reads;
      const scrollStyleReads = styleReads;
      const body = host.querySelector<HTMLElement>(".den-chat-stream-inner")!;
      let minWidth = Number.POSITIVE_INFINITY;
      let maxWidth = 0;
      for (let index = 0; index < 30; index++) {
        body.style.width = `${100 - Math.sin(index / 29 * Math.PI) * 25}%`;
        await frame();
        const w = rect.call(body).width;
        minWidth = Math.min(minWidth, w);
        maxWidth = Math.max(maxWidth, w);
      }
      body.style.removeProperty("width");
      for (let index = 0; index < 10; index++) await frame();
      const resizeReads = reads - scrollReads;
      const resizeStyleReads = styleReads - scrollStyleReads;
      const idleStyleStart = styleReads;
      const idleStart = reads;
      for (let index = 0; index < 30; index++) await frame();
      return {
        startScrollTop,
        endScrollTop,
        minRows: Number.isFinite(minRows) ? minRows : 0,
        distinctRowCount: distinctRows.size,
        widthDelta: Number.isFinite(minWidth) ? maxWidth - minWidth : 0,
        scrollReads,
        resizeReads,
        idleReads: reads - idleStart,
        scrollStyleReads,
        resizeStyleReads,
        idleStyleReads: styleReads - idleStyleStart,
        maxRows,
        frameTimes,
      };
    } finally {
      Element.prototype.getBoundingClientRect = rect;
      window.getComputedStyle = computedStyle;
    }
  });
  const report = { browser: info.project.use.browserName, ...sample };
  const output = process.env.TRANSCRIPT_PERF_REPORT ?? info.outputPath("transcript-performance.json");
  mkdirSync(dirname(output), { recursive: true });
  writeFileSync(output, JSON.stringify(report, null, 2));
  expect(sample.startScrollTop - sample.endScrollTop).toBeGreaterThan(0);
  expect(sample.minRows).toBeGreaterThan(0);
  expect(sample.distinctRowCount).toBeGreaterThan(sample.maxRows);
  expect(sample.widthDelta).toBeGreaterThan(20);
  expect(sample.maxRows).toBeLessThan(30);
  expect(sample.scrollReads).toBeLessThan(800);
  expect(sample.resizeReads).toBeLessThan(1000);
  expect(sample.scrollStyleReads).toBeLessThan(450);
  expect(sample.resizeStyleReads).toBeLessThan(450);
  expect(sample.idleReads).toBe(0);
  expect(sample.idleStyleReads).toBe(0);
});
