import { expect, type Page } from "@playwright/test";
import {
  apiSeedSessionTranscript,
  bootstrapChatSession,
  liveChatStage,
  modelIndependentWebE2e,
  settledChatSessionId,
  transcriptMessages,
} from "../helpers.ts";
import { directInputSettled, settleTranscriptLayout } from "../fixtures/settle.ts";

type FrameSample = {
  naturalHeight: number;
  scrollHeight: number;
  extentHoldPx: number;
  beforeRunwayPx: number;
  afterRunwayPx: number;
  scrollTop: number;
  mountedKeys: string[];
  rowHeights: Record<string, number>;
};

async function startFrameSampler(page: Page) {
  await liveChatStage(page).locator(".den-chat-stream").evaluate((stream) => {
    const win = window as unknown as {
      __cb08Sampler?: { stop: () => FrameSample[] };
    };
    win.__cb08Sampler?.stop();
    const samples: FrameSample[] = [];
    let running = true;
    let rafId = 0;
    const sample = () => {
      if (!running) return;
      const holdEl = stream.querySelector<HTMLElement>("[data-scrollport-extent-hold]");
      const extentHoldPx = holdEl ? holdEl.getBoundingClientRect().height : 0;
      const beforeEl = stream.querySelector<HTMLElement>('[data-transcript-runway="before"]');
      const afterEl = stream.querySelector<HTMLElement>('[data-transcript-runway="after"]');
      const rows = [...stream.querySelectorAll<HTMLElement>(".transcript-viewport-row")];
      const mountedKeys: string[] = [];
      const rowHeights: Record<string, number> = {};
      for (const row of rows) {
        const key = row.dataset.msgId ?? row.dataset.timeRow ?? "";
        if (!key) continue;
        mountedKeys.push(key);
        rowHeights[key] = row.getBoundingClientRect().height;
      }
      const scrollHeight = stream.scrollHeight;
      samples.push({
        naturalHeight: scrollHeight - extentHoldPx,
        scrollHeight,
        extentHoldPx,
        beforeRunwayPx: beforeEl ? beforeEl.getBoundingClientRect().height : 0,
        afterRunwayPx: afterEl ? afterEl.getBoundingClientRect().height : 0,
        scrollTop: stream.scrollTop,
        mountedKeys,
        rowHeights,
      });
      rafId = requestAnimationFrame(sample);
    };
    rafId = requestAnimationFrame(sample);
    win.__cb08Sampler = {
      stop: () => {
        running = false;
        cancelAnimationFrame(rafId);
        return samples;
      },
    };
  });
}

async function stopFrameSampler(page: Page): Promise<FrameSample[]> {
  return page.evaluate(() => {
    const win = window as unknown as {
      __cb08Sampler?: { stop: () => FrameSample[] };
    };
    const samples = win.__cb08Sampler?.stop() ?? [];
    delete win.__cb08Sampler;
    return samples;
  });
}

async function waitFrames(page: Page, count: number) {
  await page.evaluate(
    (n) =>
      new Promise<void>((resolve) => {
        let remaining = n;
        const step = () => {
          remaining -= 1;
          if (remaining <= 0) resolve();
          else requestAnimationFrame(step);
        };
        requestAnimationFrame(step);
      }),
    count,
  );
}

async function seedLongConversation(
  page: Page,
  request: Parameters<typeof apiSeedSessionTranscript>[0],
) {
  await bootstrapChatSession(page, request);
  const sessionId = await settledChatSessionId(page);
  const assistantId = crypto.randomUUID();
  const historyCount = 36;
  const toolCount = 4;
  await apiSeedSessionTranscript(
    request,
    sessionId,
    transcriptMessages([
      ...Array.from({ length: historyCount }, (_, index) => ({
        id: crypto.randomUUID(),
        role: index % 2 ? ("assistant" as const) : ("user" as const),
        content: `Turn ${index + 1}. ${"Paragraph content that wraps cleanly over multiple lines for virtualizer height coverage. ".repeat(
          index % 3 === 0 ? 6 : 12,
        )}`,
        created_at: new Date(Date.UTC(2026, 8, 13, 12, 0, index)).toISOString(),
        seq: index + 1,
        ord: index + 1,
      })),
      {
        id: assistantId,
        role: "assistant",
        content: "",
        created_at: "2026-09-13T12:05:00Z",
        seq: historyCount + 1,
        ord: historyCount + 1,
        tool_calls: Array.from({ length: toolCount }, (_, index) => ({
          id: `runway-read-${index}`,
          name: "read",
          args: { path: `file-${index}.txt` },
        })),
      },
      ...Array.from({ length: toolCount }, (_, index) => ({
        id: crypto.randomUUID(),
        role: "tool" as const,
        content: "Result",
        created_at: "2026-09-13T12:05:01Z",
        seq: historyCount + 2 + index,
        ord: historyCount + 2 + index,
        tool_result: {
          tool: "read",
          tool_call_id: `runway-read-${index}`,
          assistant_message_id: assistantId,
          content: Array.from({ length: 12 }, (_, line) => `Line ${line + 1} of file-${index}`).join("\n"),
        },
      })),
    ]),
  );

  const stage = liveChatStage(page);
  const stream = stage.locator(".den-chat-stream");
  const activity = stage.getByTestId("activity-span-card").last();
  await expect(activity).toBeAttached();
  await expect(activity).toHaveAttribute("data-count", String(toolCount));
  await expect(activity).toHaveAttribute("data-status", "done");
  await expect(stage.getByTestId("composer-chrome-slot-launcher")).toHaveCount(0);

  await stream.focus();
  await page.keyboard.press("End");
  await settleTranscriptLayout(page);

  // Confirm rows are paged out above (non-zero before runway).
  await expect
    .poll(() =>
      stream.evaluate((el) => {
        const before = el.querySelector<HTMLElement>('[data-transcript-runway="before"]');
        return before ? before.getBoundingClientRect().height : 0;
      }),
    )
    .toBeGreaterThan(200);

  return { stream, activity };
}

for (const reducedMotion of ["reduce", "no-preference"] as const) {
  modelIndependentWebE2e(
    `mounted rows and virtual runway change together across jumps and tail close (${reducedMotion} motion)`,
    async ({ page, request }) => {
      await page.addInitScript(() => {
        localStorage.setItem("den:scroll-debug", "2");
      });
      await page.emulateMedia({ reducedMotion });

      const commits: string[] = [];
      page.on("console", (msg) => {
        const text = msg.text();
        if (text.includes("[den:scroll]") && text.includes("commit ")) {
          commits.push(text);
        }
      });

      const { stream, activity } = await seedLongConversation(page, request);
      const box = await stream.boundingBox();
      expect(box).not.toBeNull();
      const cx = box!.x + box!.width / 2;
      const cy = box!.y + box!.height / 2;

      // Pre-visit the upper jump range once so row heights in this span are measured
      // (zero estimate error), isolating runway-vs-row desynchronization.
      await page.mouse.move(cx, cy);
      for (const deltaY of [-900, -900, 900, 900]) {
        await page.mouse.wheel(0, deltaY);
        await directInputSettled(stream);
        await waitFrames(page, 6);
      }
      await settleTranscriptLayout(page);

      // Phase 1: Real wheel jumps up and down mounting/unmounting several rows at once.
      commits.length = 0;
      let multiRowEnters = 0;
      let multiRowLeaves = 0;

      for (const deltaY of [-900, 900, -1200, 1200]) {
        await startFrameSampler(page);
        await page.mouse.wheel(0, deltaY);
        await directInputSettled(stream);
        await waitFrames(page, 8);
        const samples = await stopFrameSampler(page);

        expect(samples.length).toBeGreaterThan(3);
        const settled = samples[samples.length - 1]!;
        const initialKeys = new Set(samples[0]!.mountedKeys);
        const finalKeys = new Set(settled.mountedKeys);
        const enteredCount = [...finalKeys].filter((k) => !initialKeys.has(k)).length;
        const leftCount = [...initialKeys].filter((k) => !finalKeys.has(k)).length;
        if (enteredCount >= 2) multiRowEnters += 1;
        if (leftCount >= 2) multiRowLeaves += 1;

        // Every sampled frame must match the settled natural height within subpixel rounding
        // (never off by a row's height).
        for (let i = 0; i < samples.length; i += 1) {
          const sample = samples[i]!;
          const diff = Math.abs(sample.naturalHeight - settled.naturalHeight);
          expect(
            diff,
            `I8 violated during wheel(${deltaY}) (${reducedMotion}) at frame ${i}/${samples.length}: natural=${sample.naturalHeight} settled=${settled.naturalHeight} diff=${diff} beforeRunway=${sample.beforeRunwayPx} mounted=${sample.mountedKeys.length}`,
          ).toBeLessThanOrEqual(4);
        }
      }

      expect(multiRowEnters).toBeGreaterThan(0);
      expect(multiRowLeaves).toBeGreaterThan(0);
      expect(
        commits.filter((c) => c.includes("source=repin_tail") || c.includes("source=tail_bound")),
        `unexpected commits during wheel jumps (${reducedMotion}): ${commits.join(" | ")}`,
      ).toEqual([]);

      // Phase 2: Open the activity card at the tail, wheel to the tail, then close it.
      const summary = activity.locator(":scope > .den-transcript-disclosure-header");
      await summary.click();
      await expect(activity).toHaveAttribute("data-expanded", "true");
      await expect(activity).not.toHaveAttribute("data-animating", "true");
      await page.mouse.move(cx, cy);
      await page.mouse.wheel(0, 600);
      await directInputSettled(stream);
      await waitFrames(page, 8);
      await settleTranscriptLayout(page);

      commits.length = 0;
      await startFrameSampler(page);
      await summary.click();
      await expect(activity).not.toHaveAttribute("data-expanded", "true");
      await expect(activity).not.toHaveAttribute("data-animating", "true");
      await waitFrames(page, 10);
      const closeSamples = await stopFrameSampler(page);

      expect(closeSamples.length).toBeGreaterThan(3);
      const closeBefore = closeSamples[0]!.naturalHeight;
      const closeSettled = closeSamples[closeSamples.length - 1]!.naturalHeight;
      expect(closeBefore - closeSettled).toBeGreaterThan(40);

      // During and after the close, naturalHeight must stay monotonically within
      // [closeSettled, closeBefore] (never spiking above closeBefore or bouncing after settling).
      for (let i = 0; i < closeSamples.length; i += 1) {
        const s = closeSamples[i]!;
        expect(
          s.naturalHeight,
          `I8 spike above pre-close height (${reducedMotion}) at frame ${i}: natural=${s.naturalHeight} before=${closeBefore} settled=${closeSettled}`,
        ).toBeLessThanOrEqual(closeBefore + 4);
        expect(
          s.naturalHeight,
          `I8 dip below settled height (${reducedMotion}) at frame ${i}: natural=${s.naturalHeight} before=${closeBefore} settled=${closeSettled}`,
        ).toBeGreaterThanOrEqual(closeSettled - 4);
      }

      // After the contraction reaches closeSettled, it must not jump back up.
      const firstSettledIdx = closeSamples.findIndex(
        (s) => Math.abs(s.naturalHeight - closeSettled) <= 4,
      );
      expect(firstSettledIdx).toBeGreaterThanOrEqual(0);
      for (let i = firstSettledIdx; i < closeSamples.length; i += 1) {
        const s = closeSamples[i]!;
        const diff = Math.abs(s.naturalHeight - closeSettled);
        expect(
          diff,
          `I8 post-close transient (${reducedMotion}) at frame ${i}: natural=${s.naturalHeight} settled=${closeSettled} diff=${diff} beforeRunway=${s.beforeRunwayPx}`,
        ).toBeLessThanOrEqual(4);
      }

      expect(
        commits.filter((c) => c.includes("source=repin_tail")),
        `unexpected repin_tail commit on tail close (${reducedMotion}): ${commits.join(" | ")}`,
      ).toEqual([]);
    },
  );
}
